package core

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/codex"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

func (c *Core) PrepareHandoff(params localipc.PrepareHandoffParams) (localipc.PrepareHandoffResult, error) {
	var result localipc.PrepareHandoffResult
	if !idPattern.MatchString(params.TreeID) {
		return result, errUnsupportedTree
	}
	if !c.beginActivity() {
		return result, errClosing
	}
	defer c.endActivity()
	path, info, id, err := resolveWorkspace(params.Workspace)
	if err != nil {
		return result, commandError(errInvalidWorkspace, err)
	}
	t := c.tree(params.TreeID)
	defer c.releaseTree(t)
	if current := t.lease.Load(); current != nil {
		if current.workspaceID != id || !workspaceMatches(current.workspace, info, id) {
			return result, errWorkspaceMismatch
		}
		return result, errRunBusy
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.problem != nil {
		return result, t.problem
	}
	state, err := c.loadTree(t)
	if err != nil {
		return result, err
	}
	if state.workspaceID != id || !workspaceMatches(state.workspace, info, id) {
		return result, errWorkspaceMismatch
	}
	if t.lease.Load() != nil {
		return result, errRunBusy
	}
	if state.active != "" {
		return result, errRunUnresolved
	}
	target := localipc.StartTurnParams{Workspace: path, Driver: &params.Driver, Model: &params.Model, Provider: params.Provider, Mode: params.Mode}
	choice, err := c.chooseHandoff(state, target)
	if err != nil {
		return result, err
	}
	body := ""
	if params.Body == nil {
		body = state.handoffDraft()
	} else {
		body = *params.Body
	}
	payload, err := driver.NewHandoff(body)
	if err != nil {
		return result, selectionFailure(err)
	}
	record := c.prepareHandoffRecord(state, choice.spec.Selection, payload)
	return localipc.PrepareHandoffResult{HandoffMetadata: record.view(choice.spec.Selection), Body: body}, nil
}

func (c *Core) chooseHandoff(state *treeState, params localipc.StartTurnParams) (rootChoice, error) {
	if !state.handoffBoundary() || params.Driver == nil || params.Model == nil {
		return rootChoice{}, selectionFailure(driver.InvalidHandoff)
	}
	if err := checkRootSelection(params); err != nil {
		return rootChoice{}, selectionFailure(err)
	}
	adapter, known := c.drivers[*params.Driver]
	if !known {
		return rootChoice{}, selectionFailure(driver.UnknownDriver)
	}
	if !supportsHandoff(adapter) || !supportsHandoff(c.drivers[state.selection.Driver]) {
		return rootChoice{}, selectionFailure(driver.HandoffUnsupported)
	}
	choice, err := c.chooseRoot(params, state.workspace, state.selection, state.rootPermissionLimit(), state.limits, true)
	if err != nil {
		return rootChoice{}, err
	}
	target := choice.spec.Selection
	if !switchesBackend(state.selection, target) {
		return rootChoice{}, selectionFailure(driver.BindingMismatch)
	}
	if target.Driver == codex.ID && !c.log.Persistent() {
		return rootChoice{}, selectionFailure(fmt.Errorf("%w: Codex requires persistent authentication; ephemeral turns are unsupported", providerconfig.ConfigError))
	}
	return choice, nil
}

func supportsHandoff(adapter registeredDriver) bool {
	return adapter.capabilities.SupportsHandoff && adapter.capabilities.NativeResume
}

func switchesBackend(source, target driver.Selection) bool {
	return source.Driver != target.Driver || (target.Driver != driver.NativeID && source.Model != target.Model)
}

func (s *treeState) handoffDraft() string {
	const excerptBytes = 4 << 10
	model := s.calls[s.view.TreeID].selection.Model
	if model == "" {
		model = s.selection.Model
	}
	model, shortened := handoffExcerpt(model, 1024)
	if shortened {
		model += " [truncated]"
	}
	reply := "(no visible reply)"
	if i := slices.IndexFunc(s.view.PartialText, func(text localipc.PartialText) bool { return text.TaskID == s.view.TreeID }); i >= 0 {
		text := s.view.PartialText[i]
		reply, shortened = handoffExcerpt(text.Text, excerptBytes)
		if shortened || text.Truncated {
			reply += "\n[Reply excerpt truncated]"
		}
	}
	return fmt.Sprintf("Previous turn status: %s\nPrevious turn model: %s\n\nVisible reply excerpt:\n%s", s.runs[s.lastRun], model, reply)
}

func handoffExcerpt(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	for !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit], true
}

func (c *Core) prepareHandoffRecord(s *treeState, target driver.Selection, payload driver.Handoff) handoffRecord {
	record := handoffRecord{Source: s.rootBinding(), BaseSeq: s.view.Seq, Bytes: payload.Bytes(), SHA256: payload.SHA256()}
	record.ConfirmationSHA256 = record.digest(c.instance, s.view.TreeID, s.workspace, s.workspaceID, target)
	return record
}

func (r handoffRecord) digest(instance, treeID, workspace, workspaceID string, target driver.Selection) string {
	// The backend reference does not exist at confirmation time.
	target.BackendRef = ""
	encoded, _ := json.Marshal(struct {
		InstanceID  string
		TreeID      string
		Workspace   string
		WorkspaceID string
		BaseSeq     int64
		Source      rootBinding
		Target      driver.Selection
		Bytes       int
		SHA256      string
	}{instance, treeID, workspace, workspaceID, r.BaseSeq, r.Source, target, r.Bytes, r.SHA256})
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

func (r handoffRecord) view(target driver.Selection) localipc.HandoffMetadata {
	return localipc.HandoffMetadata{
		Source: r.Source.view(), Target: handoffSelection(target), BaseSeq: r.BaseSeq,
		Bytes: r.Bytes, SHA256: r.SHA256, ConfirmationSHA256: r.ConfirmationSHA256,
	}
}

func (b rootBinding) view() localipc.HandoffBinding {
	return localipc.HandoffBinding{Seq: b.Seq, Selection: handoffSelection(driver.Selection(b.Selection))}
}

func handoffSelection(s driver.Selection) localipc.HandoffSelection {
	return localipc.HandoffSelection{
		Driver: s.Driver, Provider: s.Provider, Model: s.Model, Role: s.Role, RequestedMode: string(s.RequestedMode),
		Mode: string(s.Mode), Permission: uint8(s.Permission), BackendRef: s.BackendRef,
	}
}

func (a handoffAttempt) deliveryState(run string) string {
	if a.appliedSeq > 0 {
		return localipc.HandoffApplied
	}
	if run == running {
		return localipc.HandoffPending
	}
	return localipc.HandoffUnconfirmed
}

func (c *Core) GetTurnHandoff(params localipc.RunParams) (localipc.TurnHandoffResult, error) {
	var result localipc.TurnHandoffResult
	if !idPattern.MatchString(params.TreeID) || !idPattern.MatchString(params.RunID) {
		return result, errNotFound
	}
	if !c.beginActivity() {
		return result, errClosing
	}
	defer c.endActivity()
	t := c.tree(params.TreeID)
	defer c.releaseTree(t)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.problem != nil {
		return result, t.problem
	}
	state, err := c.loadTree(t)
	if err != nil {
		return result, err
	}
	run, known := state.runs[params.RunID]
	if !known {
		return result, errNotFound
	}
	if attempt, ok := state.handoffs[params.RunID]; ok {
		view := localipc.TurnHandoffRecord{HandoffMetadata: attempt.record.view(attempt.target),
			State: attempt.deliveryState(run), Effective: attempt.record.Source.view()}
		if view.State == localipc.HandoffApplied {
			view.Effective = rootBinding{Seq: attempt.appliedSeq, Selection: selectionRecord(attempt.target)}.view()
		}
		result.Handoff = &view
	}
	return result, nil
}
