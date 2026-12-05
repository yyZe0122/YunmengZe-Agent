package core

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

const (
	turnClaimed uint32 = iota
	turnRunning
	turnCancelling
	turnSealed
)

type turn struct {
	id          string
	workspace   string
	workspaceID string
	ctx         context.Context
	cancel      context.CancelFunc
	phase       atomic.Uint32
	failure     error // protected by turnTree.mu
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
	path, info, id, err := resolveWorkspace(params.Workspace)
	if err != nil {
		return noRun, commandError(errInvalidWorkspace, err)
	}

	var w *workspace
	var treeID string
	fresh := params.SessionID == nil
	if fresh {
		w, err = c.workspace(path, info, id)
		if err != nil {
			return noRun, err
		}
		root, err := w.engine.NewSession(c.life, session.Agent, "")
		if err != nil {
			return noRun, commandError("engine_error", err)
		}
		treeID = root.ID
	} else {
		treeID = *params.SessionID
		if !idPattern.MatchString(treeID) {
			return noRun, errUnsupportedTree
		}
	}
	t := c.tree(treeID)
	defer c.releaseTree(t)

	if fresh {
		path = w.path
	}
	r, err := c.claim(t, fresh, path, info, id)
	if err != nil {
		return noRun, err
	}
	accepted := false
	defer func() {
		if !accepted {
			r.cancel()
			t.mu.Lock()
			t.lease.Store(nil)
			t.mu.Unlock()
		}
	}()
	if !fresh {
		w, err = c.workspace(path, info, id)
		if errors.Is(err, errInvalidWorkspace) {
			return noRun, errWorkspaceMismatch
		}
		if err != nil {
			return noRun, err
		}
		root, err := w.engine.GetSession(c.life, treeID)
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
	}
	if !workspaceMatches(w.path, info, id) {
		c.markWorkspaceStale(w)
		if fresh {
			return noRun, workspaceChanged(w.path)
		}
		return noRun, errWorkspaceMismatch
	}
	if !fresh && (state.workspaceID != id || !workspaceMatches(state.workspace, info, id)) {
		return noRun, errWorkspaceMismatch
	}
	if !c.beginActivity() {
		return noRun, errClosing
	}
	started := startRecord{RunID: r.id, InstanceID: c.instance, Workspace: r.workspace, WorkspaceID: r.workspaceID}
	if err := c.commit(c.life, t, runStarted, started); err != nil {
		c.endActivity()
		if err == context.Canceled {
			return noRun, errClosing
		}
		return noRun, commandError(errStorage, err)
	}
	r.phase.Store(turnRunning)
	accepted = true
	go c.run(t, r, w.engine, params.Input)
	return localipc.StartTurnResult{TreeID: treeID, RunID: r.id}, nil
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

func (c *Core) run(t *turnTree, r *turn, runner driver.TurnRunner, input string) {
	defer c.endActivity()
	defer r.cancel()
	// A published start can race shutdown before its executor gets to run.
	c.mu.Lock()
	dispatch := !c.closing && r.phase.Load() == turnRunning && r.ctx.Err() == nil
	c.mu.Unlock()
	var runErr error
	if dispatch {
		_, runErr = runner.RunTurn(r.ctx, driver.TurnRequest{SessionID: t.id, Input: input},
			driver.TurnOptions{Emit: func(event driver.Event) { c.emit(t, r, event) }})
	}
	phase := r.phase.Swap(turnSealed)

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

func (c *Core) emit(t *turnTree, r *turn, event driver.Event) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lease.Load() != r || r.phase.Load() != turnRunning || r.ctx.Err() != nil {
		return
	}
	if err := c.commit(r.ctx, t, driverOutput, outputRecord{RunID: r.id, Event: event}); err != nil && err != context.Canceled {
		r.failure = err
		r.cancel()
	}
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
