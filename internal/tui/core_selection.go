package tui

import (
	"fmt"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

// Each edit replaces one field. A start receipt consumes only the edits it sent,
// even if the user picked the same value again while that receipt was pending.
type coreTurnSelection struct {
	model *coreModelTarget
	mode  *driver.Mode
}

type coreModelTarget struct {
	ref, driverID  string
	explicitDriver bool
}

func (s coreTurnSelection) needsHandoff(source localipc.HandoffSelection) bool {
	if s.model == nil || source.Driver == "" {
		return false
	}
	driverID := s.model.targetDriver(source.Driver)
	return source.Driver != driverID || driverID != driver.NativeID && source.Model != s.model.ref
}

func (t coreModelTarget) targetDriver(current string) string {
	if t.driverID == "" {
		return current
	}
	return t.driverID
}

func (m *coreModel) saveSelection(treeID string, s coreTurnSelection) {
	if s == (coreTurnSelection{}) {
		delete(m.selections, treeID)
	} else {
		m.selections[treeID] = s
	}
}

func (m *coreModel) moveBlankSelection(treeID string) {
	if _, exists := m.selections[treeID]; !exists {
		m.saveSelection(treeID, m.selections[""])
	}
	delete(m.selections, "")
}

func (m *coreModel) consumeSelection(w *coreWork) {
	selection := m.selections[w.draftKey]
	if selection.model == w.selection.model {
		selection.model = nil
	}
	if selection.mode == w.selection.mode {
		selection.mode = nil
	}
	m.saveSelection(w.draftKey, selection)
}

func (m *coreModel) currentDriver() string {
	if id := m.binding.selection.Driver; id != "" || m.target.TreeID != "" || m.target.Continue {
		return id
	}
	return driver.NativeID
}

func (m *coreModel) stageModel(ref, driverID string, declared []providerconfig.ProviderInstance) (string, error) {
	providerID, _, ok := driver.SplitModelRef(ref)
	if !ok {
		return "", fmt.Errorf("%w · provider/model 的两段均须为非空 UTF-8 且无首尾空白", driver.InvalidSelection)
	}
	explicit := driverID != ""
	if !explicit {
		for _, instance := range declared {
			if instance.ID == providerID {
				driverID = instance.Driver
				break
			}
		}
	}
	var notice string
	if driverID == "" {
		driverID = m.currentDriver()
		notice = "沿用当前 Driver"
		if driverID != "" {
			notice += " · " + driverID
		}
	}
	if m.needsPersistentDriver(driverID) {
		return "", fmt.Errorf("%s 需要持久 Core", driverID)
	}
	m.setModelSelection(&coreModelTarget{ref: ref, driverID: driverID, explicitDriver: explicit})
	return notice, nil
}

func (m *coreModel) setModelSelection(target *coreModelTarget) {
	selection := m.selections[m.draftKey]
	selection.model = target
	m.saveSelection(m.draftKey, selection)
	m.initialModelError = ""
}

func (m *coreModel) needsPersistentDriver(driverID string) bool {
	return !m.cfg.Persistent && (driverID == providerconfig.CodexDriver ||
		driverID == providerconfig.ClaudeDriver || driverID == providerconfig.ACPDriver)
}

func (m *coreModel) modeCommand(args []string) {
	if len(args) == 0 {
		m.input.Reset()
		m.toggleMode()
		return
	}
	mode := driver.Mode(args[0])
	if len(args) != 1 || !mode.Valid() {
		m.selectionNotice("invalid_selection · 用法 /mode [agent|plan]")
		return
	}
	m.input.Reset()
	m.stageMode(mode)
}

func (m *coreModel) toggleMode() {
	mode := driver.Mode(m.binding.selection.RequestedMode)
	if staged := m.selections[m.draftKey].mode; staged != nil {
		mode = *staged
	} else if m.currentDriver() == "" {
		return // There is no committed mode to toggle yet.
	}
	if mode == driver.Plan {
		m.stageMode(driver.Agent)
	} else {
		m.stageMode(driver.Plan)
	}
}

func (m *coreModel) stageMode(mode driver.Mode) {
	selection := m.selections[m.draftKey]
	selection.mode = new(mode)
	m.saveSelection(m.draftKey, selection)
	m.selectionNotice("")
}

func (m *coreModel) selectionNotice(notice string) {
	m.confirm = coreRunView{}
	m.notice = notice
	m.reconcileHandoff()
	m.refresh(true)
}
