package core

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

const (
	turnClaimed uint32 = iota
	turnRunning
	turnCancelling
	turnSealed
)

type turn struct {
	id              string
	workspace       string
	workspaceID     string
	ctx             context.Context
	cancel          context.CancelFunc
	phase           atomic.Uint32
	failure         error // protected by turnTree.mu
	startSeq        int64
	startedAt       time.Time
	meter           driver.BudgetMeter       // protected by turnTree.mu
	timeAtAdmission map[string]time.Duration // protected by turnTree.mu
}

// A running lease can record cancellation even while an event append holds
// the tree lock. Sealing the lease fixes the winner before terminal I/O.
func (r *turn) requestCancel() bool {
	if r.phase.CompareAndSwap(turnRunning, turnCancelling) {
		r.cancel()
		return true
	}
	return r.phase.Load() == turnCancelling
}

func (c *Core) StartTurn(params localipc.StartTurnParams) (localipc.StartTurnResult, error) {
	var noRun localipc.StartTurnResult
	if !c.beginActivity() {
		return noRun, errClosing
	}
	defer c.endActivity()
	if strings.TrimSpace(params.Input) == "" || !utf8.ValidString(params.Input) {
		return noRun, localipc.CommandError("invalid_input")
	}
	if err := checkRootSelection(params); err != nil {
		return noRun, selectionFailure(err)
	}
	path, info, id, err := resolveWorkspace(params.Workspace)
	if err != nil {
		return noRun, commandError(errInvalidWorkspace, err)
	}

	var (
		w         *workspace
		t         *turnTree
		r         *turn
		treeID    string
		handle    driver.Handle
		selection driver.Selection
		rules     rulesRecord
		limits    treeLimits
		budget    budgetRecord
		accepted  bool
	)
	defer func() {
		if handle != nil {
			c.recordShutdownError(handle.Close(c.cutoff))
		}
		if t != nil {
			if r != nil && !accepted {
				r.cancel()
				t.mu.Lock()
				t.lease.Store(nil)
				t.mu.Unlock()
			}
			c.releaseTree(t)
		}
	}()
	fresh := params.SessionID == nil
	if fresh {
		choice, err := c.chooseRoot(params, path, driver.Selection{}, nil, treeLimits{})
		if err != nil {
			return noRun, err
		}
		selection = choice.spec.Selection
		rules = rulesRecord(choice.spec.Rules.Summary())
		limits, budget = choice.limits, choice.budget
		if selection.Driver == driver.NativeID {
			w, err = c.workspace(path, info, id)
			if err != nil {
				return noRun, err
			}
			path = w.path
			choice.spec.Workspace = path
		}
		backend, err := choice.backend(w)
		if err != nil {
			return noRun, selectionFailure(err)
		}
		if c.life.Err() != nil {
			return noRun, errClosing
		}
		handle, err = backend.Open(c.life, choice.spec)
		if err != nil {
			return noRun, c.driverFailure(err)
		}
		selection.BackendRef = handle.Ref()
		if selection.Driver == driver.NativeID {
			treeID = selection.BackendRef
			if !idPattern.MatchString(treeID) {
				return noRun, c.driverFailure(errors.New("native driver returned an invalid session ID"))
			}
		} else {
			treeID = session.NewID()
		}
	} else {
		treeID = *params.SessionID
		if !idPattern.MatchString(treeID) {
			return noRun, errUnsupportedTree
		}
	}
	t = c.tree(treeID)
	r, err = c.claim(t, fresh, path, info, id)
	if err != nil {
		return noRun, err
	}
	if !fresh {
		limits = t.state.limits
		if limits == (treeLimits{}) {
			snapshot, err := c.loadSnapshot()
			if err != nil {
				return noRun, err
			}
			limits.MaxDepth, limits.MaxTreeNodes = snapshot.Chat.TaskLimits()
			if err := t.state.checkTreeFit(limits); err != nil {
				return noRun, selectionFailure(err)
			}
		}
	}
	var root session.Session
	if !fresh && (t.state.selection.Driver == "" || t.state.selection.Driver == driver.NativeID) {
		w, err = c.workspace(path, info, id)
		if errors.Is(err, errInvalidWorkspace) {
			return noRun, errWorkspaceMismatch
		}
		if err != nil {
			return noRun, err
		}
		root, err = w.engine.GetSession(c.life, treeID)
		if errors.Is(err, fs.ErrNotExist) {
			return noRun, errNotFound
		}
		if err != nil {
			return noRun, commandError(errStorage, err)
		}
		if root.ID != treeID || root.ParentID != "" {
			return noRun, errUnsupportedTree
		}
		if !workspaceMatches(root.Workspace, info, id) {
			return noRun, errWorkspaceMismatch
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	state := t.state
	if !fresh {
		if t.problem != nil {
			return noRun, t.problem
		}
		state, err = c.syncTree(t)
		if err != nil {
			return noRun, err
		}
		if state.active != "" {
			return noRun, errRunUnresolved
		}
		if state.workspaceID != id || !workspaceMatches(state.workspace, info, id) {
			return noRun, errWorkspaceMismatch
		}
		if state.limits != (treeLimits{}) {
			limits = state.limits
		}
		if err := state.checkTreeFit(limits); err != nil {
			return noRun, selectionFailure(err)
		}
		previous := state.selection
		if previous.Driver == "" {
			previous, err = legacyRoot(root)
			if err != nil {
				return noRun, commandError(errStorage, err)
			}
		}
		var limit *driver.Permission
		if state.firstRoot.Driver != "" && state.firstRoot.Role == driver.RoleExplore {
			limit = &state.firstRoot.Permission
		}
		choice, err := c.chooseRoot(params, state.workspace, previous, limit, limits)
		if err != nil {
			return noRun, err
		}
		limits, budget = choice.limits, choice.budget
		backend, err := choice.backend(w)
		if err != nil {
			return noRun, selectionFailure(err)
		}
		if c.life.Err() != nil {
			return noRun, errClosing
		}
		handle, err = backend.Resume(c.life, previous.BackendRef, choice.spec)
		if err != nil {
			return noRun, c.driverFailure(err)
		}
		if handle.Ref() != previous.BackendRef {
			return noRun, c.driverFailure(errors.New("driver changed the backend reference on resume"))
		}
		selection = choice.spec.Selection
		rules = rulesRecord(choice.spec.Rules.Summary())
	}
	if !workspaceMatches(path, info, id) || (w != nil && !workspaceMatches(w.path, info, id)) {
		if w != nil {
			c.markWorkspaceStale(w)
		}
		if fresh {
			return noRun, workspaceChanged(path)
		}
		return noRun, errWorkspaceMismatch
	}
	if !driver.SelectionValue(selection.BackendRef) {
		return noRun, c.driverFailure(errors.New("driver returned an invalid backend reference"))
	}
	if !c.beginActivity() {
		return noRun, errClosing
	}
	started := startRecord{
		RunID: r.id, InstanceID: c.instance, Workspace: r.workspace, WorkspaceID: r.workspaceID,
		Selection: selectionRecord(selection), Rules: &rules, Limits: &limits, Budget: &budget,
	}
	if deadline, ok := r.ctx.Deadline(); ok {
		budget.Deadline = deadline.UTC()
	}
	if err := c.commit(c.life, t, runStarted, started); err != nil {
		c.endActivity()
		if err == context.Canceled {
			return noRun, errClosing
		}
		return noRun, commandError(errStorage, err)
	}
	r.startSeq, r.startedAt = t.state.view.Seq, time.Now()
	r.timeAtAdmission = make(map[string]time.Duration)
	r.phase.Store(turnRunning)
	accepted = true
	var receipt driver.RuleReceipt
	if selection.Driver == driver.NativeID {
		receipt = c.ruleReceipt(t, r, t.id, t.state.view.Seq)
	}
	go c.run(t, r, handle, params.Input, receipt, selection.Driver)
	handle = nil
	return localipc.StartTurnResult{TreeID: treeID, RunID: r.id}, nil
}

func legacyRoot(root session.Session) (driver.Selection, error) {
	provider, _, _ := strings.Cut(root.Model, "/")
	mode := driver.Mode(root.Mode)
	if !providerconfig.ValidModelRef(root.Model) || !mode.Valid() || !driver.ValidRole(root.Kind) || root.Kind == driver.RoleWeb {
		return driver.Selection{}, errors.New("legacy native root has an invalid selection")
	}
	return driver.Selection{
		Driver: driver.NativeID, Provider: strings.TrimSpace(provider), Model: root.Model, Role: root.Kind, RequestedMode: mode, BackendRef: root.ID,
	}, nil
}

func (c *Core) driverFailure(err error) error {
	if c.life.Err() != nil {
		return errClosing
	}
	return selectionFailure(err)
}

func (c *Core) claim(t *turnTree, fresh bool, path string, info os.FileInfo, id string) (*turn, error) {
	if current := t.lease.Load(); !fresh && current != nil {
		// A competing request must see the lease even when its owner is
		// still holding the tree lock to commit an event.
		if current.workspaceID != id || !workspaceMatches(current.workspace, info, id) {
			return nil, errWorkspaceMismatch
		}
		return nil, errRunBusy
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.problem != nil {
		return nil, t.problem
	}
	if fresh {
		if t.state != nil {
			return nil, commandError(errStorage, errors.New("new session ID already belongs to a tree"))
		}
		t.state = emptyTree(t.id)
	} else {
		state, err := c.loadTree(t)
		if err != nil {
			return nil, err
		}
		if state.workspaceID != id || !workspaceMatches(state.workspace, info, id) {
			return nil, errWorkspaceMismatch
		}
		if t.lease.Load() != nil {
			return nil, errRunBusy
		}
		if state.active != "" {
			return nil, errRunUnresolved
		}
		path = state.workspace
	}
	ctx, cancel := context.WithCancel(c.life)
	r := &turn{id: session.NewID(), workspace: path, workspaceID: id, ctx: ctx, cancel: cancel}
	t.lease.Store(r)
	return r, nil
}

func (c *Core) run(t *turnTree, r *turn, handle driver.Handle, input string, receipt driver.RuleReceipt, driverID string) {
	defer c.endActivity()
	defer r.cancel()
	// A published start can race shutdown before its executor gets to run.
	c.mu.Lock()
	dispatch := !c.closing && r.phase.Load() == turnRunning && r.ctx.Err() == nil
	c.mu.Unlock()
	var runErr error
	if dispatch {
		parent := ParentRef{TreeID: t.id, RunID: r.id, TaskID: t.id, Seq: r.startSeq}
		source := hostTask
		if driverID == driver.NativeID {
			source = nativeTask
		}
		_, runErr = handle.RunTurn(r.ctx, input, driver.TurnOptions{
			Emit:         func(event driver.Event) { c.emit(t, r, outputRecord{RunID: r.id, Event: event}) },
			RulesApplied: receipt,
			Tasks: driver.TaskHooks{
				Parent: parent,
				BindMeter: func(meter driver.BudgetMeter) {
					t.mu.Lock()
					defer t.mu.Unlock()
					if t.lease.Load() == r && r.phase.Load() == turnRunning && r.meter == nil {
						r.meter = meter
					}
				},
				Lookup: func(taskID string) (driver.Selection, bool) {
					t.mu.Lock()
					defer t.mu.Unlock()
					node := t.state.nodes[taskID]
					return node.selection, node.parent == t.id && node.selection.Driver != ""
				},
				Admit: func(ctx context.Context, req NodeSpec) (AdmittedNode, error) {
					return c.admitChild(ctx, parent, req, source)
				},
				Start: func(node AdmittedNode, summary driver.RuleSummary) (driver.RuleReceipt, error) {
					t.mu.Lock()
					defer t.mu.Unlock()
					if node.TreeID != t.id || node.RunID != r.id {
						return nil, selectionFailure(driver.TaskParentMismatch)
					}
					rules := rulesRecord(summary.Clone())
					record := outputRecord{
						RunID: r.id, Event: driver.Event{Type: "task_start", TaskID: node.TaskID, Text: node.Selection.Role},
						Selection: selectionRecord(node.Selection), Rules: &rules, AdmissionSeq: &node.Seq,
					}
					if err := t.state.checkTaskOutput(record); err != nil {
						return nil, commandError(errStorage, err)
					}
					err := c.commitRunning(t, r, driverOutput, record)
					if err != nil {
						return nil, err
					}
					return c.ruleReceipt(t, r, node.TaskID, t.state.view.Seq), nil
				},
			},
		})
	}
	phase := r.phase.Swap(turnSealed)
	if err := handle.Close(c.cutoff); err != nil {
		c.recordShutdownError(err)
		runErr = errors.Join(runErr, err)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	defer t.lease.Store(nil)
	if t.problem != nil {
		if !t.problemRecorded && c.recordShutdownError(t.problem) {
			t.problemRecorded = true
		}
		return
	}
	state := completed
	switch {
	case r.failure != nil:
		state = failed
	case phase == turnCancelling || r.ctx.Err() != nil:
		state = cancelled
	case runErr != nil:
		state = failed
	}
	if err := c.commit(c.cutoff, t, runFinished, finishRecord{RunID: r.id, State: state}); err != nil {
		c.stopTree(t, err)
	}
}

func (c *Core) emit(t *turnTree, r *turn, record outputRecord) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.state.checkTaskOutput(record); err != nil {
		return commandError(errStorage, err)
	}
	return c.commitRunning(t, r, driverOutput, record)
}

func (c *Core) ruleReceipt(t *turnTree, r *turn, taskID string, startSeq int64) driver.RuleReceipt {
	return func(sha256 string) error {
		t.mu.Lock()
		defer t.mu.Unlock()
		return c.commitRunning(t, r, rulesApplied, rulesReceiptRecord{
			RunID: r.id, TaskID: taskID, StartSeq: startSeq, SHA256: sha256,
		})
	}
}

// The caller holds the tree lock and keeps the receipt bound to this lease.
func (c *Core) commitRunning(t *turnTree, r *turn, typ string, record any) error {
	if t.lease.Load() != r || r.phase.Load() != turnRunning || r.ctx.Err() != nil {
		return context.Canceled
	}
	err := c.commit(r.ctx, t, typ, record)
	if err != nil && err != context.Canceled {
		if !errors.Is(err, errStorage) {
			err = commandError(errStorage, err)
		}
		r.failure = err
		r.cancel()
	}
	return err
}

func (c *Core) Status(params localipc.RunParams) (localipc.StatusResult, error) {
	state, err := c.lookupRun(params, false)
	return localipc.StatusResult{State: state}, err
}

func (c *Core) CancelRun(params localipc.RunParams) error {
	_, err := c.lookupRun(params, true)
	return err
}

func (c *Core) lookupRun(params localipc.RunParams, cancel bool) (string, error) {
	if !idPattern.MatchString(params.TreeID) || !idPattern.MatchString(params.RunID) {
		return "", errNotFound
	}
	if !c.beginActivity() {
		return "", errClosing
	}
	defer c.endActivity()
	t := c.tree(params.TreeID)
	defer c.releaseTree(t)
	if cancel {
		if r := t.lease.Load(); r != nil && r.id == params.RunID && r.requestCancel() {
			return running, nil
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.problem != nil {
		if t.state == nil {
			return "", t.problem
		}
		switch state := t.state.runs[params.RunID]; state {
		case running:
			return "", t.problem
		case "":
			return "", errNotFound
		default:
			return state, nil
		}
	}
	state, err := c.loadTree(t)
	if err != nil {
		if errors.Is(err, errUnsupportedTree) {
			return "", errNotFound
		}
		return "", err
	}
	current, known := state.runs[params.RunID]
	if !known {
		return "", errNotFound
	}
	if current == running {
		r := t.lease.Load()
		if r == nil || r.id != params.RunID {
			return "", errRunUnresolved
		}
		if cancel {
			r.requestCancel()
		}
	}
	return current, nil
}

func (c *Core) AnswerApproval(localipc.ApprovalParams) error {
	return localipc.CommandError("unsupported_command")
}

func (c *Core) AnswerQuestion(localipc.QuestionParams) error {
	return localipc.CommandError("unsupported_command")
}
