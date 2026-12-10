package core

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/acp"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/driver/codex"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

type turn struct {
	id            string
	tree          *turnTree
	workspace     string
	workspaceID   string
	engine        *workspace
	root          *scheduledCall // protected by Core.mu
	calls         map[string]*scheduledCall
	cancellations []*scheduledCall
}

func (c *Core) StartTurn(params localipc.StartTurnParams) (_ localipc.StartTurnResult, resultErr error) {
	var noRun localipc.StartTurnResult
	if !c.beginActivity() {
		return noRun, errClosing
	}
	defer c.endActivity()
	if strings.TrimSpace(params.Input) == "" || !utf8.ValidString(params.Input) {
		return noRun, localipc.CommandError("invalid_input")
	}
	if err := params.ValidateTimeout(); err != nil {
		return noRun, commandError("invalid_timeout", err)
	}
	if err := checkRootSelection(params); err != nil {
		return noRun, selectionFailure(err)
	}
	var payload *driver.Handoff
	if h := params.Handoff; h != nil {
		if params.SessionID == nil || !h.Confirmed {
			return noRun, selectionFailure(driver.InvalidHandoff)
		}
		confirmed, err := driver.NewHandoff(h.Body)
		if err != nil {
			return noRun, selectionFailure(err)
		}
		payload = &confirmed
	}
	path, info, id, err := resolveWorkspace(params.Workspace)
	if err != nil {
		return noRun, commandError(errInvalidWorkspace, err)
	}

	var (
		w          *workspace
		t          *turnTree
		r          *turn
		treeID     string
		handle     driver.Handle
		selection  driver.Selection
		rules      rulesRecord
		limits     treeLimits
		budget     budgetRecord
		handoff    *handoffRecord
		acpProfile *acpProfileRecord
		accepted   bool
	)
	var closeCtx context.Context = c.cutoff
	var stopClose context.CancelFunc
	defer func() {
		if stopClose != nil {
			defer stopClose()
		}
		if handle != nil {
			if err := handle.Close(closeCtx); err != nil {
				c.recordShutdownError(err)
				switch handle.(type) {
				case *codex.Handle, *claude.Handle, *acp.Handle:
					resultErr = errors.Join(resultErr, err)
				}
			}
		}
		if t != nil {
			if r != nil && !accepted {
				t.mu.Lock()
				t.lease.Store(nil)
				t.mu.Unlock()
			}
			c.releaseTree(t)
		}
	}()
	fresh := params.SessionID == nil
	if fresh {
		choice, err := c.chooseRoot(params, path, driver.Selection{}, nil, treeLimits{}, false)
		if err != nil {
			return noRun, err
		}
		selection = choice.spec.Selection
		rules = rulesRecord(choice.spec.Rules.Summary())
		limits, budget = choice.limits, choice.budget
		acpProfile = choice.acpProfile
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
	var root session.Session
	if !fresh && payload == nil {
		state := t.state
		limits = state.limits
		if limits == (treeLimits{}) {
			snapshot, err := c.loadSnapshot()
			if err != nil {
				return noRun, err
			}
			limits.MaxDepth, limits.MaxTreeNodes = snapshot.Chat.TaskLimits()
		}
		if err := state.checkTreeFit(limits); err != nil {
			return noRun, selectionFailure(err)
		}
		if previous := state.selection; previous.Driver == "" || previous.Driver == driver.NativeID {
			w, err = c.workspace(r.workspace, info, id)
			if errors.Is(err, errInvalidWorkspace) {
				return noRun, errWorkspaceMismatch
			}
			if err != nil {
				return noRun, err
			}
			root, err = c.readNativeRoot(w, nativeRootRef(treeID, previous), info, id)
			if err != nil {
				return noRun, err
			}
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !fresh {
		if t.problem != nil {
			return noRun, t.problem
		}
		state, err := c.syncTree(c.life, t, nil)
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
		previous := state.selection
		var choice rootChoice
		if payload != nil {
			if params.Handoff.BaseSeq != state.view.Seq {
				return noRun, selectionFailure(driver.InvalidHandoff)
			}
			choice, err = c.chooseHandoff(state, params)
			if err != nil {
				return noRun, err
			}
			record := c.prepareHandoffRecord(state, choice.spec.Selection, *payload)
			if record.ConfirmationSHA256 != params.Handoff.ConfirmationSHA256 {
				return noRun, selectionFailure(driver.InvalidHandoff)
			}
			handoff = &record
		} else {
			if (previous.Driver == "" || previous.Driver == driver.NativeID) && root.ID != nativeRootRef(treeID, previous) {
				return noRun, selectionFailure(driver.BindingMismatch)
			}
			if previous.Driver == "" {
				previous, err = legacyRoot(root)
				if err != nil {
					return noRun, commandError(errStorage, err)
				}
			}
			if isOfficialDriver(previous.Driver) {
				previous.Permission = state.rootBackends[identityOf(previous)].permission
			}
			choice, err = c.chooseRoot(params, state.workspace, previous, state.rootPermissionLimit(), limits, false)
			if err != nil {
				return noRun, err
			}
		}
		limits, budget = choice.limits, choice.budget
		acpProfile = choice.acpProfile
		if err := state.checkTreeFit(limits); err != nil {
			return noRun, selectionFailure(err)
		}
		selection = choice.spec.Selection
		if handoff != nil && selection.Driver == driver.NativeID {
			w, err = c.workspace(state.workspace, info, id)
			if errors.Is(err, errInvalidWorkspace) {
				return noRun, errWorkspaceMismatch
			}
			if err != nil {
				return noRun, err
			}
			choice.spec.Workspace = w.path
		}
		backend, err := choice.backend(w)
		if err != nil {
			return noRun, selectionFailure(err)
		}
		if c.life.Err() != nil {
			return noRun, errClosing
		}
		if handoff != nil {
			handle, err = backend.Open(c.life, choice.spec)
		} else {
			bound := state.rootBackends[identityOf(previous)]
			if acpProfile != nil {
				if bound.acpProfile != *acpProfile {
					return noRun, selectionFailure(driver.BindingMismatch)
				}
				if bound.ruleFree {
					backend = backend.(acp.Driver).WithVerifiedRuleFreeRef(previous.BackendRef)
				}
			}
			choice.spec.PriorUsage = bound.usage
			choice.spec.TaskRegistered = bound.permission&driver.Task != 0
			handle, err = backend.Resume(c.life, previous.BackendRef, choice.spec)
		}
		if err != nil {
			return noRun, c.driverFailure(err)
		}
		selection.BackendRef = handle.Ref()
		if handoff != nil {
			if !validBackendReference(selection) || state.backendRefUsed("", selection) {
				return noRun, selectionFailure(driver.BindingMismatch)
			}
		} else if selection.BackendRef != previous.BackendRef {
			return noRun, c.driverFailure(errors.New("driver changed the backend reference on resume"))
		}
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
	if !validBackendReference(selection) {
		return noRun, c.driverFailure(errors.New("driver returned an invalid backend reference"))
	}
	if !c.beginActivity() {
		return noRun, errClosing
	}
	started := startRecord{
		RunID: r.id, InstanceID: c.instance, Workspace: r.workspace, WorkspaceID: r.workspaceID,
		Selection: selectionRecord(selection), Handoff: handoff, Rules: &rules, Limits: &limits, Budget: &budget, SchedulerVersion: schedulerVersion,
		WorktreeVersion: worktreeVersion, InteractionVersion: interactionVersion, ACPProfile: acpProfile,
	}
	at := time.Now()
	appendCtx := c.life
	if params.TimeoutMS != nil {
		budget.Deadline = at.Add(time.Duration(*params.TimeoutMS) * time.Millisecond).UTC()
		cutoff := budget.Deadline.Add(closeGrace)
		var stopAppend context.CancelFunc
		appendCtx, stopAppend = context.WithDeadline(appendCtx, cutoff)
		defer stopAppend()
		commitCtx, stopConfirm := context.WithDeadline(c.cutoff, cutoff)
		closeCtx, stopClose = commitCtx, stopConfirm
	}
	if err := c.commitWithConfirmation(appendCtx, closeCtx, t, runStarted, started); err != nil {
		c.endActivity()
		if err == context.Canceled {
			return noRun, errClosing
		}
		if err == context.DeadlineExceeded || err == errAppendDeadline {
			return noRun, commandError(errTeardownDeadline, err)
		}
		return noRun, commandError(errStorage, err)
	}
	r.engine = w
	accepted = true
	c.startScheduled(r, t.state.view.Seq, at, budget, handle, params.Input, selection.Driver, payload)
	handle = nil
	return localipc.StartTurnResult{TreeID: treeID, RunID: r.id}, nil
}

func nativeRootRef(treeID string, selection driver.Selection) string {
	if selection.BackendRef == "" {
		return treeID
	}
	return selection.BackendRef
}

func (c *Core) readNativeRoot(w *workspace, ref string, info os.FileInfo, workspaceID string) (session.Session, error) {
	root, err := w.engine.GetSession(c.life, ref)
	if errors.Is(err, fs.ErrNotExist) {
		return session.Session{}, errNotFound
	}
	if err != nil {
		return session.Session{}, commandError(errStorage, err)
	}
	if root.ID != ref || root.ParentID != "" {
		return session.Session{}, errUnsupportedTree
	}
	if !workspaceMatches(root.Workspace, info, workspaceID) {
		return session.Session{}, errWorkspaceMismatch
	}
	return root, nil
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
		var cleanup *proctree.CleanupError
		if errors.As(err, &cleanup) {
			c.recordShutdownError(cleanup)
			return commandError(errClosing, cleanup)
		}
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
	r := &turn{id: session.NewID(), tree: t, workspace: path, workspaceID: id}
	t.lease.Store(r)
	return r, nil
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
	if known, err := c.runningCommand(t, params.RunID, cancel); known {
		return running, err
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
			_, err := c.runningCommand(t, params.RunID, true)
			return current, err
		}
	}
	return current, nil
}
