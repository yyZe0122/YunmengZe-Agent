package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/acp"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

const (
	runStarted        = "run.started"
	taskAdmitted      = "task.admitted"
	worktreeAllocated = "worktree.allocated"
	taskState         = "task.state"
	taskCancel        = "task.cancel_requested"
	driverOutput      = "driver.event"
	rulesApplied      = "rules.applied"
	handoffApplied    = "handoff.applied"
	runFinished       = "run.finished"

	running   = "running"
	queued    = "queued"
	waiting   = "waiting"
	completed = "completed"
	failed    = "failed"
	cancelled = "cancelled"

	partialTextLimit = 8 * 1024
)

const (
	errNotFound          = localipc.CommandError("not_found")
	errUnsupportedTree   = localipc.CommandError("unsupported_session")
	errWorkspaceMismatch = localipc.CommandError("workspace_mismatch")
	errRunBusy           = localipc.CommandError("run_busy")
	errRunUnresolved     = localipc.CommandError("run_unresolved")
	errStorage           = localipc.CommandError("storage_error")
)

var (
	idPattern           = regexp.MustCompile(`^[0-9a-f]{32}$`)
	longestSubscription = strings.Repeat("s", 64)
)

type treeLog interface {
	Persistent() bool
	AppendEvent(context.Context, string, int64, string, json.RawMessage) (session.TreeEvent, error)
	ConfirmEvent(context.Context, string, session.TreeEvent) (session.TreeEvent, error)
	OpenReplay(context.Context, string, int64) (*session.TreeReplay, error)
	FirstEvent(context.Context, string) (session.TreeEvent, error)
	ReadPage(context.Context, string, int64, int64, int) ([]session.TreeEvent, error)
	LatestTreeID(context.Context, func(session.TreeEvent) (bool, error)) (string, bool, error)
	ListTrees(context.Context, func(session.TreeEvent) (bool, error)) (session.TreeList, error)
}

type turnTree struct {
	mu              treeLock
	id              string
	state           *treeState
	seeded          bool
	lease           atomic.Pointer[turn] // assigned under mu, also read by contenders
	problem         error
	problemRecorded bool

	refs   int  // protected by Core.mu
	cached bool // protected by Core.mu
}

// A cancellation marker can give up waiting for the writer at its cutoff.
type treeLock chan struct{}

func (m treeLock) Lock()   { m <- struct{}{} }
func (m treeLock) Unlock() { <-m }

func (m treeLock) lockUntil(ctx context.Context) bool {
	select {
	case m <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

type treeState struct {
	view               localipc.TreeView
	workspace          string
	workspaceID        string
	active             string
	instance           string
	lastRun            string
	runs               map[string]string
	runEnds            map[string]int64
	selection          driver.Selection
	selectionSeq       int64
	firstRoot          driver.Selection
	rootBackends       map[backendIdentity]rootBackend
	handoffs           map[string]handoffAttempt
	limits             treeLimits
	nodes              map[string]taskNode        // permanent parent edges and first ceilings
	calls              map[string]taskCall        // current run only
	ruleStarts         map[string][]turnRuleStart // run ID, then committed start sequence
	recordedRules      bool                       // rules appeared on a root start
	schedulerVersion   int
	worktreeVersion    int
	interactionVersion int
}

type startRecord struct {
	RunID              string            `json:"run_id"`
	InstanceID         string            `json:"instance_id"`
	Workspace          string            `json:"workspace"`
	WorkspaceID        string            `json:"workspace_id"`
	Selection          selectionRecord   `json:"selection,omitzero"`
	Handoff            *handoffRecord    `json:"handoff,omitempty"`
	Rules              *rulesRecord      `json:"rules,omitempty"`
	Limits             *treeLimits       `json:"tree_limits,omitempty"`
	Budget             *budgetRecord     `json:"budget,omitempty"`
	SchedulerVersion   int               `json:"scheduler_version,omitempty"`
	WorktreeVersion    int               `json:"worktree_version,omitempty"`
	InteractionVersion int               `json:"interaction_version,omitempty"`
	ACPProfile         *acpProfileRecord `json:"acp_profile,omitempty"`
}

func (r startRecord) validIdentity() bool {
	return idPattern.MatchString(r.RunID) && idPattern.MatchString(r.InstanceID) &&
		r.Workspace != "" && utf8.ValidString(r.Workspace) && r.WorkspaceID != "" && utf8.ValidString(r.WorkspaceID)
}

type outputRecord struct {
	RunID              string          `json:"run_id"`
	Event              driver.Event    `json:"event"`
	Selection          selectionRecord `json:"selection,omitzero"`
	Rules              *rulesRecord    `json:"rules,omitempty"`
	AdmissionSeq       *int64          `json:"admission_seq,omitempty"`
	ReclaimScope       string          `json:"reclaim_scope,omitempty"`
	ReclaimError       string          `json:"reclaim_error,omitempty"`
	BackendInterrupted bool            `json:"backend_interrupted,omitempty"`
}

type finishRecord struct {
	RunID              string             `json:"run_id"`
	State              string             `json:"state"`
	Error              string             `json:"error,omitempty"`
	ReclaimScope       string             `json:"reclaim_scope,omitempty"`
	ReclaimError       string             `json:"reclaim_error,omitempty"`
	BackendInterrupted bool               `json:"backend_interrupted,omitempty"`
	Usage              *providerapi.Usage `json:"usage,omitempty"`
}

func (c *Core) tree(id string) *turnTree {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.trees[id]
	if t == nil {
		t = &turnTree{id: id, mu: make(treeLock, 1)}
		c.trees[id] = t
	}
	t.refs++
	return t
}

func (c *Core) releaseTree(t *turnTree) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t.refs--
	if t.refs == 0 && !t.cached {
		delete(c.trees, t.id)
	}
}

func (c *Core) retainTree(t *turnTree) {
	c.mu.Lock()
	t.cached = true
	c.mu.Unlock()
}

func (c *Core) stopTree(t *turnTree, err error) error {
	if t.problem == nil {
		t.problem = commandError(errStorage, err)
		c.mu.Lock()
		if r := t.lease.Load(); r != nil && r.root != nil {
			trigger := time.Now()
			var signal driver.Cancellation
			if errors.As(err, &signal) {
				trigger = signal.At
			}
			c.cancelCallLocked(r.root, cancelFailure, driver.Cancellation{At: trigger, Cause: t.problem})
			c.grantSlotsLocked()
		}
		c.mu.Unlock()
		c.retainTree(t)
	}
	if !t.problemRecorded && c.recordShutdownError(t.problem) {
		t.problemRecorded = true
	}
	return t.problem
}

func emptyTree(id string) *treeState {
	return &treeState{
		view: localipc.TreeView{TreeID: id}, runs: make(map[string]string), nodes: make(map[string]taskNode),
		ruleStarts: make(map[string][]turnRuleStart), rootBackends: make(map[backendIdentity]rootBackend),
		handoffs: make(map[string]handoffAttempt), runEnds: make(map[string]int64),
	}
}

// loadTree runs with t.mu held. The local lease owns the in-memory head
// until it is released. An idle tree can still advance on disk.
func (c *Core) loadTree(t *turnTree) (*treeState, error) {
	if t.lease.Load() != nil {
		return t.state, nil
	}
	return c.syncTree(c.life, t, nil)
}

// syncTree validates and confirms the whole new boundary before publishing
// any part of it. matchWorkspace, when supplied, gates the first cold event.
// The caller holds t.mu.
func (c *Core) syncTree(ctx context.Context, t *turnTree, matchWorkspace func(path, id string) bool) (*treeState, error) {
	state := t.state
	if !t.seeded {
		state = emptyTree(t.id)
	}
	replay, err := c.log.OpenReplay(ctx, t.id, state.view.Seq)
	if !t.seeded && errors.Is(err, fs.ErrNotExist) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, commandError(errStorage, err)
	}
	defer replay.Close()

	type publication struct {
		row    session.TreeEvent
		view   localipc.TreeView
		record any
	}
	var pending []publication
	var last session.TreeEvent
	for {
		page, err := replay.Next(ctx, 64)
		if err != nil {
			return nil, commandError(errStorage, err)
		}
		if len(page) == 0 {
			break
		}
		if t.seeded && len(pending) == 0 {
			draft := *state
			draft.runs = maps.Clone(state.runs)
			draft.runEnds = maps.Clone(state.runEnds)
			draft.nodes = maps.Clone(state.nodes)
			draft.calls = maps.Clone(state.calls)
			draft.ruleStarts = maps.Clone(state.ruleStarts)
			draft.rootBackends = maps.Clone(state.rootBackends)
			draft.handoffs = maps.Clone(state.handoffs)
			// Receipts and task ends can mutate starts only in the active run.
			if state.active != "" {
				draft.ruleStarts[state.active] = slices.Clone(state.ruleStarts[state.active])
			}
			state = &draft
		}
		for _, row := range page {
			if row.Seq == 1 && row.Type != runStarted {
				return nil, errUnsupportedTree
			}
			record, err := decodeVersionedTreeRecord(row, state.interactionVersion)
			if err != nil {
				return nil, commandError(errStorage, err)
			}
			view, err := state.project(row.Seq, record, c.drivers)
			if err != nil {
				return nil, commandError(errStorage, err)
			}
			if row.Seq == 1 && matchWorkspace != nil {
				start := record.(startRecord)
				if !matchWorkspace(start.Workspace, start.WorkspaceID) {
					return nil, errNotFound
				}
			}
			if err := checkFrames(view, row.Type, row.Payload); err != nil {
				return nil, commandError(errStorage, err)
			}
			state.apply(view, record)
			last = row
			if t.seeded {
				pending = append(pending, publication{row: row, view: view, record: record})
			}
		}
	}
	if last.Seq == 0 {
		return state, nil
	}
	if _, err := c.log.ConfirmEvent(ctx, t.id, last); err != nil {
		return nil, commandError(errStorage, err)
	}
	if err := context.Cause(ctx); err != nil {
		return nil, commandError(errStorage, err)
	}
	if t.seeded {
		for _, event := range pending {
			if err := c.server.Publish(t.id, ipcEvent(t.id, event.row), event.view); err != nil {
				return nil, c.stopTree(t, err)
			}
			t.state.apply(event.view, event.record)
		}
		return t.state, nil
	}
	if err := c.server.Seed(t.id, state.view.Seq, state.view); err != nil {
		return nil, c.stopTree(t, err)
	}
	t.state = state
	t.seeded = true
	c.retainTree(t)
	return state, nil
}

func decodeTreeRecord(row session.TreeEvent) (any, error) {
	return decodeVersionedTreeRecord(row, 0)
}

type strictCost providerapi.Cost

func (c *strictCost) UnmarshalJSON(raw []byte) error {
	return decodeRecordFields(raw, nil, map[string]any{
		"currency": &c.Currency, "micros": &c.Micros,
	})
}

type strictUsage providerapi.Usage

func (u *strictUsage) UnmarshalJSON(raw []byte) error {
	var cost strictCost
	err := decodeRecordFields(raw, nil, map[string]any{
		"input_tokens": &u.InputTokens, "output_tokens": &u.OutputTokens, "total_tokens": &u.TotalTokens,
		"cache_read_tokens": &u.CacheReadTokens, "cache_write_tokens": &u.CacheWriteTokens, "cost": &cost,
	})
	if err == nil {
		u.Cost = providerapi.Cost(cost)
	}
	return err
}

type strictDriverEvent driver.Event

func (e *strictDriverEvent) UnmarshalJSON(raw []byte) error {
	var usage *strictUsage
	err := decodeRecordFields(raw, map[string]any{"type": &e.Type}, map[string]any{
		"task_id": &e.TaskID, "purpose": &e.Purpose, "text": &e.Text,
		"tool": &e.Tool, "usage": &usage, "state": &e.State,
	})
	if err == nil && usage != nil {
		u := providerapi.Usage(*usage)
		e.Usage = &u
	}
	return err
}

func decodeVersionedTreeRecord(row session.TreeEvent, interactions int) (any, error) {
	switch row.Type {
	case runStarted:
		var record startRecord
		var version, worktrees, interactions *int
		err := decodeRecordFields(row.Payload, map[string]any{
			"run_id": &record.RunID, "instance_id": &record.InstanceID,
			"workspace": &record.Workspace, "workspace_id": &record.WorkspaceID,
		}, map[string]any{"selection": &record.Selection, "rules": &record.Rules, "tree_limits": &record.Limits,
			"budget": &record.Budget, "scheduler_version": &version, "worktree_version": &worktrees,
			"interaction_version": &interactions, "handoff": &record.Handoff, "acp_profile": &record.ACPProfile})
		if err == nil && version != nil {
			record.SchedulerVersion = *version
			if *version != schedulerVersion {
				return nil, errors.New("unsupported committed scheduler version")
			}
		}
		if err == nil && worktrees != nil {
			record.WorktreeVersion = *worktrees
			if *worktrees != worktreeVersion {
				return nil, errors.New("unsupported committed worktree version")
			}
		}
		if err == nil && interactions != nil {
			record.InteractionVersion = *interactions
			if *interactions != interactionVersion {
				return nil, errors.New("unsupported committed interaction version")
			}
		}
		return record, err
	case taskAdmitted:
		var record taskAdmissionRecord
		err := json.Unmarshal(row.Payload, &record)
		return record, err
	case worktreeAllocated:
		var record worktreeAllocationRecord
		err := decodeRecordFields(row.Payload, map[string]any{
			"run_id": &record.RunID, "task_id": &record.TaskID, "admission_seq": &record.AdmissionSeq,
			"key": &record.Key, "oid": &record.OID, "directory_id": &record.DirectoryID, "registration_id": &record.RegistrationID,
		}, nil)
		return record, err
	case driverOutput:
		var record outputRecord
		event := any(&record.Event)
		if interactions != 0 {
			event = (*strictDriverEvent)(&record.Event)
		}
		err := decodeRecordFields(row.Payload, map[string]any{"run_id": &record.RunID, "event": event},
			map[string]any{"selection": &record.Selection, "rules": &record.Rules, "admission_seq": &record.AdmissionSeq,
				"reclaim_scope": &record.ReclaimScope, "reclaim_error": &record.ReclaimError, "backend_interrupted": &record.BackendInterrupted})
		return record, err
	case taskState:
		var record taskStateRecord
		err := decodeRecordFields(row.Payload, map[string]any{
			"run_id": &record.RunID, "task_id": &record.TaskID, "admission_seq": &record.Seq, "state": &record.State,
		}, map[string]any{"children": &record.Children})
		return record, err
	case taskCancel:
		var record taskCancelRecord
		err := decodeRecordFields(row.Payload, map[string]any{
			"run_id": &record.RunID, "task_id": &record.TaskID, "admission_seq": &record.Seq, "reason": &record.Reason,
		}, nil)
		return record, err
	case interactionRequested:
		var record interactionRequestRecord
		err := decodeRecordFields(row.Payload, record.fields(), map[string]any{
			"effects": &record.Effects, "option_count": &record.OptionCount, "multiple": &record.Multiple,
		})
		return record, err
	case interactionAnswered:
		var record interactionAnswerRecord
		err := decodeRecordFields(row.Payload, record.fields(), map[string]any{"decision": &record.Decision})
		return record, err
	case rulesApplied:
		var record rulesReceiptRecord
		err := decodeRecordFields(row.Payload, map[string]any{
			"run_id": &record.RunID, "task_id": &record.TaskID, "start_seq": &record.StartSeq, "sha256": &record.SHA256,
		}, nil)
		return record, err
	case handoffApplied:
		var record handoffReceiptRecord
		err := decodeRecordFields(row.Payload, map[string]any{
			"run_id": &record.RunID, "task_id": &record.TaskID, "start_seq": &record.StartSeq,
			"backend_ref": &record.BackendRef, "sha256": &record.SHA256,
		}, nil)
		return record, err
	case runFinished:
		var record finishRecord
		var usage *strictUsage
		err := decodeRecordFields(row.Payload, map[string]any{"run_id": &record.RunID, "state": &record.State}, map[string]any{
			"error": &record.Error, "reclaim_scope": &record.ReclaimScope,
			"reclaim_error": &record.ReclaimError, "backend_interrupted": &record.BackendInterrupted, "usage": &usage,
		})
		record.Usage = (*providerapi.Usage)(usage)
		return record, err
	default:
		return nil, fmt.Errorf("unexpected Core event type %q", row.Type)
	}
}

// commit serializes projection, durable append and publication under t.mu.
func (c *Core) commit(ctx context.Context, t *turnTree, typ string, record any) error {
	return c.commitWithConfirmation(ctx, c.cutoff, t, typ, record)
}

// A known uncommitted append can be handed off to a live ancestor.
var errAppendDeadline = fmt.Errorf("tree append reached its deadline before committing: %w", context.DeadlineExceeded)

func treeAppendContextError(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		if cause == context.DeadlineExceeded {
			return errAppendDeadline
		}
		return cause
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return errAppendDeadline
	}
	return nil
}

func callAppendCanceled(ctx context.Context, err error) bool {
	return !errors.Is(err, errStorage) && (errors.Is(err, context.Cause(ctx)) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

func (c *Core) commitWithConfirmation(ctx, confirmation context.Context, t *turnTree, typ string, record any) error {
	_, err := c.commitTreeRecord(ctx, t, typ, record, func(event session.TreeEvent) (session.TreeEvent, error) {
		return c.confirmTreeEvent(confirmation, t, event)
	})
	return err
}

func (c *Core) confirmTreeEvent(ctx context.Context, t *turnTree, event session.TreeEvent) (session.TreeEvent, error) {
	if err := ctx.Err(); err != nil {
		return session.TreeEvent{}, err
	}
	return c.log.ConfirmEvent(ctx, t.id, event)
}

// preserve is true when the row is committed or its ownership is uncertain.
// An external allocation must survive either outcome, even if publishing fails.
func (c *Core) commitTreeRecord(ctx context.Context, t *turnTree, typ string, record any, confirm func(session.TreeEvent) (session.TreeEvent, error)) (preserve bool, err error) {
	stop := func(err error, preserve bool) error {
		if allocation, ok := record.(worktreeAllocationRecord); ok {
			if preserve {
				err = worktreeProblem{key: allocation.Key, status: "checkout preserved, allocation confirmation or publication incomplete", cause: err}
			} else {
				err = fmt.Errorf("worktree %s: %w", allocation.Key, err)
			}
		}
		return c.stopTree(t, err)
	}
	if err := treeAppendContextError(ctx); err != nil {
		return false, err
	}
	state := t.state
	seq := state.view.Seq + 1
	view, err := state.project(seq, record, c.drivers)
	if err != nil {
		return false, commandError(errStorage, err)
	}
	payload, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	if err := checkFrames(view, typ, payload); err != nil {
		return false, err
	}
	if err := treeAppendContextError(ctx); err != nil {
		return false, err
	}
	event, err := c.log.AppendEvent(ctx, t.id, state.view.Seq, typ, payload)
	if errors.Is(err, session.ErrTreeCommitUnknown) {
		event, err = confirm(event)
		if err != nil {
			return true, stop(errors.Join(session.ErrTreeCommitUnknown, err), true)
		}
	}
	if err != nil {
		if errors.Is(err, session.ErrInvalidTreeInput) {
			return false, err
		}
		if event.Seq == 0 {
			if stopped := treeAppendContextError(ctx); stopped != nil && (errors.Is(err, stopped) || errors.Is(err, ctx.Err()) ||
				errors.Is(stopped, context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded)) {
				return false, stopped
			}
			if typ == handoffApplied {
				return false, err
			}
		}
		return false, stop(err, false)
	}
	if event.Seq != seq || event.Type != typ || !bytes.Equal(event.Payload, payload) {
		return true, stop(errors.New("committed event does not match the pending projection"), true)
	}
	if !t.seeded {
		if err := c.server.Seed(t.id, 0, state.view); err != nil {
			return true, stop(err, true)
		}
		t.seeded = true
		c.retainTree(t)
	}
	if err := c.server.Publish(t.id, ipcEvent(t.id, event), view); err != nil {
		return true, stop(err, true)
	}
	state.apply(view, record)
	return true, nil
}

func ipcEvent(treeID string, row session.TreeEvent) localipc.TreeEvent {
	return localipc.TreeEvent{TreeID: treeID, Seq: row.Seq, At: row.At, Type: row.Type, Payload: row.Payload}
}

func checkFrames(view localipc.TreeView, typ string, payload json.RawMessage) error {
	// Use the longest timestamp and subscription ID the committed event can have.
	event := session.TreeEvent{Seq: view.Seq, At: "2000-01-01T00:00:00.123456789Z", Type: typ, Payload: payload}
	if _, err := localipc.EncodeFrame(localipc.Event{SubscriptionID: longestSubscription, Event: ipcEvent(view.TreeID, event)}); err != nil {
		return err
	}
	if typ != runFinished {
		if view.Seq == math.MaxInt64 {
			return errors.New("tree cannot reserve a terminal sequence")
		}
		// The next sequence and the longest terminal state can only make
		// this snapshot larger. The terminal event itself has fixed size.
		view.Seq++
		view.TreeState = slices.Clone(view.TreeState)
		for i := range view.TreeState {
			if liveTaskState(view.TreeState[i].State) {
				view.TreeState[i].State = cancelled
			}
		}
	}
	_, err := localipc.EncodeFrame(localipc.Snapshot{SubscriptionID: longestSubscription, View: view})
	return err
}

func (s *treeState) project(seq int64, record any, drivers map[string]registeredDriver) (localipc.TreeView, error) {
	var bad localipc.TreeView
	if seq <= 0 || seq != s.view.Seq+1 {
		return bad, errors.New("nonconsecutive Core event sequence")
	}
	view := s.view
	view.Seq = seq
	switch row := record.(type) {
	case startRecord:
		if s.active != "" || s.runs[row.RunID] != "" || !row.validIdentity() ||
			(s.workspace != "" && (row.Workspace != s.workspace || row.WorkspaceID != s.workspaceID)) {
			return bad, errors.New("invalid run start")
		}
		if err := s.checkRootSelection(row, drivers); err != nil {
			return bad, err
		}
		if err := s.checkRootRules(row); err != nil {
			return bad, err
		}
		if err := s.checkACPProfile(row); err != nil {
			return bad, err
		}
		if isOfficialDriver(row.Selection.Driver) && (row.SchedulerVersion != schedulerVersion || row.Budget == nil || row.Budget.LimitedSteps ||
			(row.Selection.Driver == claude.ID || row.Selection.Driver == acp.ID || row.Selection.Permission&driver.Task != 0) &&
				row.InteractionVersion != interactionVersion) {
			return bad, errors.New("invalid committed official root scheduler, interaction version or step budget")
		}
		if err := s.checkRootBudget(row); err != nil {
			return bad, err
		}
		rootState := running
		if row.SchedulerVersion != 0 {
			if row.SchedulerVersion != schedulerVersion || row.Limits == nil {
				return bad, errors.New("invalid scheduler version or missing tree limits")
			}
			rootState = queued
		} else if s.schedulerVersion != 0 {
			return bad, errors.New("committed scheduler version disappeared")
		}
		if row.WorktreeVersion == 0 && s.worktreeVersion != 0 ||
			row.WorktreeVersion != 0 && (row.WorktreeVersion != worktreeVersion || row.SchedulerVersion == 0) {
			return bad, errors.New("invalid committed worktree version")
		}
		if row.InteractionVersion == 0 && s.interactionVersion != 0 ||
			row.InteractionVersion != 0 && (row.InteractionVersion != interactionVersion || row.WorktreeVersion != worktreeVersion) {
			return bad, errors.New("invalid committed interaction version")
		}
		view.TreeState = []localipc.TreeNode{{TaskID: view.TreeID, State: rootState}}
		view.PartialText = nil
		view.Pending = nil
	case taskAdmissionRecord:
		if err := s.checkAdmission(row, drivers); err != nil {
			return bad, err
		}
		view.TreeState = setNode(view.TreeState, localipc.TreeNode{
			TaskID: row.TaskID, ParentTaskID: row.ParentID, State: admitted,
		})
	case taskStateRecord:
		return s.projectTaskState(view, row)
	case taskCancelRecord:
		if err := s.checkTaskCancel(row); err != nil {
			return bad, err
		}
		view.Pending = removePending(view.Pending, func(p localipc.Pending) bool {
			return s.inTaskScope(p.TaskID, row.TaskID)
		})
	case interactionRequestRecord:
		return s.projectInteractionRequest(view, row)
	case interactionAnswerRecord:
		return s.projectInteractionAnswer(view, row)
	case worktreeAllocationRecord:
		if err := s.checkWorktreeAllocation(row); err != nil {
			return bad, err
		}
	case outputRecord:
		e := row.Event
		if s.active == "" || s.active != row.RunID || e.Type == "" || !utf8.ValidString(e.Type) ||
			!utf8.ValidString(e.TaskID) || !utf8.ValidString(e.Purpose) ||
			!utf8.ValidString(e.Text) || !utf8.ValidString(e.Tool) {
			return bad, errors.New("invalid driver event")
		}
		if err := s.checkTaskOutput(row); err != nil {
			return bad, err
		}
		if err := s.checkTaskRules(row); err != nil {
			return bad, err
		}
		id := s.outputTaskID(e)
		driverID := s.calls[id].selection.Driver
		if driverID == acp.ID && (e.Type == "usage" || e.Usage != nil) {
			return bad, errors.New("ACP does not record billable usage")
		}
		if isOfficialDriver(driverID) && e.Type == "task_end" {
			if err := checkReclaim(string(e.State), row.ReclaimScope, row.ReclaimError); err != nil {
				return bad, err
			}
			if len(e.Text) > maxTurnErrorBytes || e.Tool != "" || e.Purpose != "" ||
				(e.State == driver.TaskCompleted && e.Text != completed) ||
				(e.State != driver.TaskCompleted && e.Text == completed) ||
				((e.State == driver.TaskCompleted || row.BackendInterrupted) && !s.rulesReady(id)) {
				return bad, fmt.Errorf("invalid committed %s child finish details", officialName(driverID))
			}
		} else if row.ReclaimScope != "" || row.ReclaimError != "" || row.BackendInterrupted {
			return bad, errors.New("unexpected official child finish details")
		} else if isOfficialDriver(driverID) && e.Type != "task_start" {
			if !s.rulesReady(id) {
				return bad, errors.New("official driver output requires confirmed per-turn rules")
			}
			switch {
			case driverID == claude.ID && e.Type == "usage":
				if err := s.checkClaudeUsage(id, e.Usage); err != nil {
					return bad, err
				}
			case driverID == claude.ID && e.Usage != nil:
				return bad, errors.New("unexpected Claude usage on non-usage output")
			case e.Type == "usage":
				if _, ok := addBackendUsage(s.backendUsage(id), e.Usage); !ok {
					return bad, errors.New("invalid committed backend usage")
				}
			}
		}
		view = s.projectOutput(view, e)
	case rulesReceiptRecord:
		if err := s.checkRulesReceipt(row); err != nil {
			return bad, err
		}
	case handoffReceiptRecord:
		if err := s.checkHandoffReceipt(row); err != nil {
			return bad, err
		}
	case finishRecord:
		if s.active == "" || s.active != row.RunID {
			return bad, errors.New("run finish does not match the active run")
		}
		if err := s.checkRunFinishDetails(row); err != nil {
			return bad, err
		}
		if s.schedulerVersion != 0 {
			return s.projectRunFinish(view, row)
		}
		switch row.State {
		case completed, failed, cancelled:
			view.TreeState = finishNodes(view.TreeState, row.State)
		default:
			return bad, errors.New("invalid run terminal state")
		}
	}
	return view, nil
}

func (s *treeState) checkRunFinishDetails(row finishRecord) error {
	if (row.State == completed || row.BackendInterrupted) && !s.handoffReady() {
		return errors.New("completed or backend-interrupted handoff run requires a delivery receipt")
	}
	_, handoff := s.handoffs[row.RunID]
	if handoff && !validHandoffFinishError(row.State, row.Error, s.handoffReady()) {
		return errors.New("invalid committed handoff error")
	}
	root := s.view.TreeID
	driverID := s.calls[root].selection.Driver
	if err := s.checkFinishUsage(root, row.BackendInterrupted, row.Usage); err != nil {
		return err
	}
	if !isOfficialDriver(driverID) {
		if (!handoff && row.Error != "") || row.ReclaimScope != "" || row.ReclaimError != "" || row.BackendInterrupted {
			return errors.New("unexpected official driver run finish details")
		}
		return nil
	}
	if err := checkReclaim(row.State, row.ReclaimScope, row.ReclaimError); err != nil {
		return err
	}
	if len(row.Error) > maxTurnErrorBytes || (row.State == completed && row.Error != "") ||
		((row.State == completed || row.BackendInterrupted) && !s.rulesReady(root)) {
		return errors.New("invalid official driver run finish details")
	}
	return nil
}

func (s *treeState) checkFinishUsage(id string, interrupted bool, usage *providerapi.Usage) error {
	call := s.calls[id]
	if usage == nil {
		if interrupted && call.selection.Driver == claude.ID && call.usageRecorded {
			return errors.New("Claude interruption follows committed turn usage")
		}
		return nil
	}
	if call.selection.Driver != claude.ID || !interrupted {
		return errors.New("finish usage requires an official Claude interruption")
	}
	return s.checkClaudeUsage(id, usage)
}

func (s *treeState) checkClaudeUsage(id string, usage *providerapi.Usage) error {
	if s.calls[id].usageRecorded {
		return errors.New("repeated committed Claude turn usage")
	}
	if _, ok := addBackendUsage(s.backendUsage(id), usage); !ok ||
		usage.TotalTokens-usage.PromptTokens() != usage.OutputTokens || usage.Cost != (providerapi.Cost{}) {
		return errors.New("invalid committed Claude usage")
	}
	return nil
}

func checkReclaim(state, scope, cause string) error {
	switch scope {
	case proctree.Tree:
	case proctree.RootOnly, proctree.Unconfirmed:
		if cause == "" {
			return errors.New("incomplete process reclamation requires a cause")
		}
	default:
		return errors.New("invalid process reclamation scope")
	}
	if len(cause) > maxTurnErrorBytes || (state == completed && cause != "") {
		return errors.New("invalid committed reclamation error")
	}
	return nil
}

func addBackendUsage(total providerapi.Usage, delta *providerapi.Usage) (providerapi.Usage, bool) {
	if delta == nil {
		return total, false
	}
	for _, count := range []struct {
		total *providerapi.TokenCount
		delta providerapi.TokenCount
	}{
		{&total.TotalTokens, delta.TotalTokens},
		{&total.InputTokens, delta.InputTokens},
		{&total.OutputTokens, delta.OutputTokens},
		{&total.CacheReadTokens, delta.CacheReadTokens},
		{&total.CacheWriteTokens, delta.CacheWriteTokens},
	} {
		if count.delta < 0 || *count.total > math.MaxInt64-count.delta {
			return total, false
		}
		*count.total += count.delta
	}
	return total, total.InputTokens <= math.MaxInt64-total.CacheReadTokens &&
		total.InputTokens+total.CacheReadTokens <= math.MaxInt64-total.CacheWriteTokens
}

func (s *treeState) apply(view localipc.TreeView, record any) {
	s.view = view
	switch row := record.(type) {
	case startRecord:
		s.workspace = row.Workspace
		s.workspaceID = row.WorkspaceID
		s.active = row.RunID
		s.instance = row.InstanceID
		s.lastRun = row.RunID
		s.runs[row.RunID] = running
		selected := driver.Selection(row.Selection)
		s.rememberRootBackend(selected, row)
		if row.Handoff != nil {
			s.handoffs[row.RunID] = handoffAttempt{record: *row.Handoff, target: selected}
		} else {
			s.setRootBinding(view.Seq, selected)
		}
		s.schedulerVersion = row.SchedulerVersion
		s.worktreeVersion = row.WorktreeVersion
		s.interactionVersion = row.InteractionVersion
		s.recordedRules = row.Rules != nil
		s.ruleStarts[row.RunID] = []turnRuleStart{{seq: view.Seq, taskID: view.TreeID, rules: row.Rules}}
		root := taskCall{seq: view.Seq, state: view.TreeState[0].State, selection: selected}
		if row.Limits != nil {
			s.limits = *row.Limits
			root.budget = *row.Budget
		}
		s.calls = map[string]taskCall{view.TreeID: root}
		if s.firstRoot.Driver == "" && row.Selection.Driver != "" {
			s.firstRoot = selected
		}
	case taskAdmissionRecord:
		node := s.nodes[row.TaskID]
		if node.budget.Duration == 0 {
			first := row.Budget
			first.Deadline = time.Time{}
			if node.selection.Driver == "" {
				node.selection = driver.Selection(row.Selection)
			}
			node.parent, node.depth, node.budget = row.ParentID, row.Depth, first
			if node.source == "" {
				node.source = row.Source
			}
		}
		if node.budget.Deadline.IsZero() && !row.FirstDeadline.IsZero() {
			node.budget.Deadline = time.Time(row.FirstDeadline)
		}
		if row.Op == "create" {
			node.worktreeOwner = s.nodes[row.ParentID].worktreeOwner
			if row.Worktree != nil {
				node.worktreeOwner = row.TaskID
				node.worktree = *row.Worktree
			}
		}
		s.nodes[row.TaskID] = node
		s.calls[row.TaskID] = taskCall{seq: view.Seq, parentSeq: row.ParentSeq, state: admitted,
			selection: driver.Selection(row.Selection), budget: row.Budget}
	case worktreeAllocationRecord:
		node := s.nodes[row.TaskID]
		node.retained = row
		s.nodes[row.TaskID] = node
	case taskStateRecord:
		call := s.calls[row.TaskID]
		if row.State == running {
			call.started = true
			call.interaction = localipc.Pending{}
		}
		call.children = row.Children
		s.calls[row.TaskID] = call
		s.applyTaskStates(view.TreeState)
	case taskCancelRecord:
		call := s.calls[row.TaskID]
		call.cancelReason = row.Reason
		s.calls[row.TaskID] = call
		for id, call := range s.calls {
			if call.interaction.ID != "" && s.inTaskScope(id, row.TaskID) {
				call.interaction = localipc.Pending{}
				s.calls[id] = call
			}
		}
	case interactionRequestRecord:
		call := s.calls[row.TaskID]
		call.interaction, call.state = row.pending(), waiting
		s.calls[row.TaskID] = call
	case interactionAnswerRecord:
		call := s.calls[row.TaskID]
		call.state = queued
		s.calls[row.TaskID] = call
	case outputRecord:
		id := s.outputTaskID(row.Event)
		call := s.calls[id]
		if isOfficialDriver(call.selection.Driver) && (row.Event.Type == "usage" || row.Event.Type == "task_end" && row.Event.Usage != nil) {
			s.recordBackendUsage(id, row.Event.Usage)
			if call.selection.Driver == claude.ID {
				call.usageRecorded = true
				s.calls[id] = call
			}
		}
		if event := row.Event; event.Type == "task_start" && s.schedulerVersion != 0 || s.nativeTaskStart(event) {
			call := s.calls[event.TaskID]
			call.state = running
			call.started = true
			node := s.nodes[event.TaskID]
			if s.limits == (treeLimits{}) && node.selection.Driver == "" {
				node = taskNode{parent: view.TreeID, depth: 1, source: nativeTask, selection: driver.Selection(row.Selection)}
			}
			if isOfficialDriver(call.selection.Driver) {
				call.selection.BackendRef = row.Selection.BackendRef
				node.selection.BackendRef = row.Selection.BackendRef
			}
			s.calls[event.TaskID] = call
			node.started = true
			s.nodes[event.TaskID] = node
			s.ruleStarts[row.RunID] = append(s.ruleStarts[row.RunID], turnRuleStart{seq: view.Seq, taskID: event.TaskID, rules: row.Rules})
		} else if event.Type == "task_end" && event.TaskID != "" && event.TaskID != view.TreeID {
			if call, ok := s.calls[event.TaskID]; ok {
				call.state = taskEndState(event)
				s.calls[event.TaskID] = call
			}
			if s.schedulerVersion != 0 {
				s.applyTaskStates(view.TreeState)
			}
			starts := s.ruleStarts[row.RunID]
			for i, start := range slices.Backward(starts) {
				if start.taskID == event.TaskID {
					starts[i].ended = true
					break
				}
			}
		}
	case rulesReceiptRecord:
		starts := s.ruleStarts[row.RunID]
		i := nextRuleStart(starts, row.StartSeq-1)
		starts[i].applied = true
	case handoffReceiptRecord:
		attempt := s.handoffs[row.RunID]
		attempt.appliedSeq = view.Seq
		s.handoffs[row.RunID] = attempt
		s.setRootBinding(view.Seq, attempt.target)
	case finishRecord:
		if row.Usage != nil {
			s.recordBackendUsage(view.TreeID, row.Usage)
		}
		s.active = ""
		s.runs[row.RunID] = row.State
		s.runEnds[row.RunID] = view.Seq
		if s.schedulerVersion != 0 {
			s.applyTaskStates(view.TreeState)
		} else {
			s.calls = nil
		}
	}
}

func finishNodes(nodes []localipc.TreeNode, state string) []localipc.TreeNode {
	nodes = slices.Clone(nodes)
	for i := range nodes {
		if nodes[i].State == running {
			nodes[i].State = state
		}
	}
	return nodes
}

func setNode(nodes []localipc.TreeNode, next localipc.TreeNode) []localipc.TreeNode {
	index := slices.IndexFunc(nodes, func(node localipc.TreeNode) bool { return node.TaskID == next.TaskID })
	nodes = slices.Clone(nodes)
	if index < 0 {
		return append(nodes, next)
	}
	nodes[index] = next
	return nodes
}

func taskEndState(event driver.Event) string {
	if event.State.Valid() {
		return string(event.State)
	}
	if event.Text == completed {
		return completed
	}
	return failed
}

func (s *treeState) projectOutput(view localipc.TreeView, event driver.Event) localipc.TreeView {
	taskID := s.outputTaskID(event)
	if taskID != view.TreeID {
		index := slices.IndexFunc(view.TreeState, func(node localipc.TreeNode) bool { return node.TaskID == taskID })
		if index < 0 {
			if !s.nativeTaskStart(event) {
				return view
			}
			// Only old Native start events establish a node by starting it.
			view.TreeState = setNode(view.TreeState, localipc.TreeNode{TaskID: taskID, ParentTaskID: view.TreeID, State: running})
		} else if event.Type == "task_start" || event.Type == "task_end" {
			node := view.TreeState[index]
			node.State = running
			if event.Type == "task_end" {
				node.State = taskEndState(event)
			}
			view.TreeState = setNode(view.TreeState, node)
			if event.Type == "task_end" && s.schedulerVersion != 0 {
				view.TreeState = s.wakeParent(view.TreeState, taskID)
			}
		}
	}
	if event.Type == "delta" && event.Text != "" {
		escapedLimit := 0
		if s.limits.MaxTreeNodes > 1 && taskID != view.TreeID {
			// The 128 KiB reserve covers 8 KiB of root text at 6x escape
			// expansion, and up to 256 nodes, text headers and pending
			// entries (286 bytes per node at their longest), plus framing.
			escapedLimit = (localipc.MaxPayloadBytes - 128*1024) / (s.limits.MaxTreeNodes - 1)
		}
		view.PartialText = appendPartial(view.PartialText, taskID, event.Text, escapedLimit)
	}
	return view
}

func (s *treeState) outputTaskID(event driver.Event) string {
	if event.TaskID == "" {
		return s.view.TreeID
	}
	return event.TaskID
}

func appendPartial(texts []localipc.PartialText, taskID, delta string, escapedLimit int) []localipc.PartialText {
	i := slices.IndexFunc(texts, func(text localipc.PartialText) bool { return text.TaskID == taskID })
	if i >= 0 && texts[i].Truncated {
		return texts
	}
	texts = slices.Clone(texts)
	if i < 0 {
		i = len(texts)
		texts = append(texts, localipc.PartialText{TaskID: taskID})
	}
	item := &texts[i]
	end := partialTextLimit - len(item.Text)
	if len(delta) > end {
		for end > 0 && !utf8.RuneStart(delta[end]) {
			end--
		}
		delta = delta[:end]
		item.Truncated = true
	}
	if escapedLimit != 0 {
		remaining := escapedLimit - escapedTextSize(item.Text)
		for offset, char := range delta {
			remaining -= escapedRuneSize(char)
			if remaining < 0 {
				delta, item.Truncated = delta[:offset], true
				break
			}
		}
	}
	item.Text += delta
	return texts
}

func escapedTextSize(text string) int {
	size := 0
	for _, char := range text {
		size += escapedRuneSize(char)
	}
	return size
}

func escapedRuneSize(char rune) int {
	switch char {
	case '"', '\\', '\b', '\f', '\n', '\r', '\t':
		return 2
	case '<', '>', '&', '\u2028', '\u2029':
		return 6
	default:
		if char < ' ' {
			return 6
		}
		return utf8.RuneLen(char)
	}
}
