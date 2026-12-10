package tui

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

var coreModelDrivers = [...]string{driver.NativeID, providerconfig.CodexDriver, providerconfig.ClaudeDriver, providerconfig.ACPDriver}

type coreModelRow struct {
	driverID   string
	ref        string
	instanceID string
	clear      bool
}

type coreModelPicker struct {
	rows      []coreModelRow
	declared  []providerconfig.ProviderInstance
	available bool
	focus     int
	editor    *coreAnswerEditor
	notice    string
}

func (m *coreModel) loadModelSnapshot() *providerconfig.Snapshot {
	if m.cfg.ConfigDir == "" {
		return nil
	}
	snapshot, _ := providerconfig.LoadSnapshot(m.cfg.ConfigDir)
	return snapshot
}

func (m *coreModel) openModelPicker() {
	picker := &coreModelPicker{}
	if snapshot := m.loadModelSnapshot(); snapshot != nil {
		picker.available = true
		picker.declared = snapshot.ProviderInstances()
		for _, model := range snapshot.Models {
			if _, _, ok := driver.SplitModelRef(model.ID); ok {
				id, _ := snapshot.ModelDriver(model.ID)
				picker.rows = append(picker.rows, coreModelRow{ref: model.ID, driverID: id})
			}
		}
		for _, instance := range picker.declared {
			if instance.Driver != driver.NativeID {
				picker.rows = append(picker.rows, coreModelRow{instanceID: instance.ID, driverID: instance.Driver})
			}
		}
	}
	picker.rows = append(picker.rows, coreModelRow{})
	for _, id := range coreModelDrivers {
		picker.rows = append(picker.rows, coreModelRow{driverID: id})
	}
	picker.rows = append(picker.rows, coreModelRow{clear: true})
	m.setPanel(coreNoPanel)
	m.modelPicker = picker
	m.refresh(false)
}

func (m *coreModel) modelCommand(tail string) {
	if strings.TrimSpace(tail) == "" {
		m.input.Reset()
		m.openModelPicker()
		return
	}
	// Consume just the argument delimiter so model references keep their exact bytes.
	_, n := utf8.DecodeRuneInString(tail)
	ref, driverID := tail[n:], ""
	if i := strings.IndexFunc(ref, unicode.IsSpace); i >= 0 && slices.Contains(coreModelDrivers[:], ref[:i]) {
		_, n := utf8.DecodeRuneInString(ref[i:])
		driverID, ref = ref[:i], ref[i+n:]
	}
	notice, err := m.stageModelFromConfig(ref, driverID)
	if err != nil {
		m.selectionNotice(err.Error())
		return
	}
	m.input.Reset()
	m.selectionNotice(notice)
}

func (m *coreModel) stageModelFromConfig(ref, driverID string) (string, error) {
	var declared []providerconfig.ProviderInstance
	if driverID == "" {
		if snapshot := m.loadModelSnapshot(); snapshot != nil {
			declared = snapshot.ProviderInstances()
		}
	}
	return m.stageModel(ref, driverID, declared)
}

func (m *coreModel) modelPickerKey(msg tea.KeyPressMsg) {
	p := m.modelPicker
	row := p.rows[p.focus]
	pressed := msg.String()
	if p.editor != nil {
		if pressed == "enter" {
			ref := p.editor.text
			if row.instanceID != "" {
				ref = row.instanceID + "/" + ref
			}
			m.pickModel(ref, row.driverID)
		} else {
			before := p.editor.text
			p.editor.key(msg)
			if before != p.editor.text {
				p.notice = ""
			}
			m.refresh(false)
		}
		return
	}
	switch pressed {
	case "up":
		p.focus = max(0, p.focus-1)
	case "down":
		p.focus = min(len(p.rows)-1, p.focus+1)
	case "enter":
		if row.clear {
			m.setModelSelection(nil)
			m.modelPicker = nil
			m.selectionNotice("")
			return
		}
		if m.needsPersistentDriver(row.driverID) {
			p.notice = row.driverID + " 需要持久 Core"
			m.refresh(false)
			return
		}
		if row.ref != "" {
			m.pickModel(row.ref, "")
			return
		}
		p.editor = &coreAnswerEditor{}
	default:
		return
	}
	p.notice = ""
	m.refresh(false)
}

func (m *coreModel) pickModel(ref, driverID string) {
	notice, err := m.stageModel(ref, driverID, m.modelPicker.declared)
	if err != nil {
		m.modelPicker.notice = err.Error()
		m.refresh(false)
		return
	}
	m.modelPicker = nil
	m.selectionNotice(notice)
}

func (m *coreModel) modelPickerText() string {
	p := m.modelPicker
	lines := []string{"选择下一轮模型"}
	if !p.available {
		lines = append(lines, "本地候选不可用")
	}
	if p.notice != "" {
		lines = append(lines, p.notice)
	}
	if p.editor != nil {
		row := p.rows[p.focus]
		prompt := "输入 provider/model"
		if row.instanceID != "" {
			prompt = "输入 " + row.instanceID + " 的模型名"
		} else if row.driverID != "" {
			prompt += " · " + row.driverID
		}
		return strings.Join(append(lines, prompt, coreAnswerEditorText(*p.editor, m.width)), "\n")
	}
	selected := ansi.Hardwrap("› "+m.modelPickerLabel(p.rows[p.focus]), m.width, true)
	visible := min(len(p.rows), max(1, m.outputAndPanelHeight()-len(lines)-2-strings.Count(selected, "\n")))
	start := min(max(0, p.focus-visible/2), len(p.rows)-visible)
	for i := start; i < start+visible; i++ {
		if i == p.focus {
			lines = append(lines, selected)
		} else {
			lines = append(lines, ansi.Truncate("  "+m.modelPickerLabel(p.rows[i]), m.width, "…"))
		}
	}
	return strings.Join(lines, "\n")
}

func (m *coreModel) modelPickerLabel(row coreModelRow) string {
	label := "手输 provider/model"
	switch {
	case row.clear:
		label = "清除模型选择"
	case row.ref != "":
		label = row.ref
		if row.driverID != "" {
			label += " · " + row.driverID
		}
	case row.instanceID != "":
		label = "实例 " + row.instanceID + " · " + row.driverID
	case row.driverID != "":
		label += " · 指定 " + row.driverID
	}
	if m.needsPersistentDriver(row.driverID) {
		label = "需要持久 Core · " + label
	}
	return cleanCoreText(answerLine.Replace(label))
}
