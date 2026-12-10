package core

import (
	"errors"
	"slices"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

// RootView returns the current committed root and its subscription boundary.
func (c *Core) RootView(params localipc.RootViewParams) (localipc.RootViewResult, error) {
	var result localipc.RootViewResult
	if !c.beginActivity() {
		return result, errClosing
	}
	defer c.endActivity()
	_, info, id, err := resolveWorkspace(params.Workspace)
	if err != nil {
		return result, commandError(errInvalidWorkspace, err)
	}
	if !idPattern.MatchString(params.TreeID) {
		return result, errNotFound
	}
	t := c.tree(params.TreeID)
	defer c.releaseTree(t)
	if !t.mu.lockUntil(c.life) {
		return result, errClosing
	}
	defer t.mu.Unlock()
	if c.life.Err() != nil {
		return result, errClosing
	}

	matchWorkspace := func(path, storedID string) bool {
		return storedID == id && workspaceMatches(path, info, id)
	}
	state := t.state
	if state != nil && state.view.Seq != 0 && !matchWorkspace(state.workspace, state.workspaceID) {
		return result, errNotFound
	}
	if t.problem != nil {
		return result, t.problem
	}
	if t.lease.Load() == nil {
		state, err = c.syncTree(c.life, t, matchWorkspace)
		if c.life.Err() != nil {
			return result, errClosing
		}
		if errors.Is(err, errUnsupportedTree) {
			return result, errNotFound
		}
		if err != nil {
			return result, err
		}
	}

	run := state.lastRun
	if run == "" {
		return result, errNotFound
	}
	if state.active != "" {
		lease := t.lease.Load()
		if state.instance != c.instance || lease == nil || lease.id != state.active {
			return result, errRunUnresolved
		}
		run = state.active
	}
	if state.selection.Driver == "" {
		return result, errUnsupportedTree
	}
	starts := state.ruleStarts[run]
	if len(starts) == 0 || starts[0].taskID != t.id {
		return result, commandError(errStorage, errors.New("committed run has no root start"))
	}
	view := state.view
	snapshot := localipc.RootViewSnapshot{
		TreeID: t.id, RunID: run, StartSeq: starts[0].seq, HeadSeq: view.Seq, State: state.runs[run],
		Selection: handoffSelection(state.selection),
		TreeState: slices.Clone(view.TreeState), Pending: slices.Clone(view.Pending),
	}
	if attempt, ok := state.handoffs[run]; ok {
		snapshot.HandoffState = attempt.deliveryState(snapshot.State)
	}
	for _, reply := range view.PartialText {
		if reply.TaskID == t.id {
			snapshot.RootReply = localipc.RootReply{Text: reply.Text, Truncated: reply.Truncated}
			break
		}
	}
	return localipc.RootViewResult{RootView: snapshot}, nil
}
