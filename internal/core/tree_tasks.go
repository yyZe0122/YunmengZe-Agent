package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/acp"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/driver/codex"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

type ParentRef = driver.ParentRef
type NodeSpec = driver.NodeSpec
type AdmittedNode = driver.AdmittedNode

type treeLimits struct {
	MaxDepth     int `json:"max_depth"`
	MaxTreeNodes int `json:"max_tree_nodes"`
}

func (l *treeLimits) UnmarshalJSON(raw []byte) error {
	return decodeRecordFields(raw, map[string]any{"max_depth": &l.MaxDepth, "max_tree_nodes": &l.MaxTreeNodes}, nil)
}

type taskSource string

const (
	hostTask   taskSource = "host"
	nativeTask taskSource = "native_sync"
	admitted              = "admitted"
)

type taskAdmissionRecord struct {
	RunID         string           `json:"run_id"`
	TaskID        string           `json:"task_id"`
	ParentID      string           `json:"parent_task_id"`
	ParentSeq     int64            `json:"parent_seq"`
	Depth         int              `json:"depth"`
	Op            string           `json:"op"`
	Source        taskSource       `json:"source"`
	Selection     selectionRecord  `json:"selection"`
	SampledAt     utcTime          `json:"sampled_at"`
	Remaining     budgetRecord     `json:"remaining"`
	Budget        budgetRecord     `json:"budget"`
	FirstDeadline utcTime          `json:"first_deadline,omitzero"`
	WorktreeMode  string           `json:"worktree_mode,omitempty"`
	Worktree      *worktreeBinding `json:"worktree,omitempty"`
}

func (r *taskAdmissionRecord) UnmarshalJSON(raw []byte) error {
	return decodeRecordFields(raw, map[string]any{
		"run_id": &r.RunID, "task_id": &r.TaskID, "parent_task_id": &r.ParentID, "parent_seq": &r.ParentSeq,
		"depth": &r.Depth, "op": &r.Op, "source": &r.Source, "selection": &r.Selection,
		"sampled_at": &r.SampledAt, "remaining": &r.Remaining, "budget": &r.Budget,
	}, map[string]any{"first_deadline": &r.FirstDeadline, "worktree_mode": &r.WorktreeMode, "worktree": &r.Worktree})
}

type taskNode struct {
	parent        string
	depth         int
	source        taskSource
	selection     driver.Selection
	budget        budgetRecord      // first ceiling, with only the first explicit deadline
	started       bool              // a task_start was confirmed in some run
	usage         providerapi.Usage // usage of this node's confirmed official binding
	worktreeOwner string
	worktree      worktreeBinding
	retained      worktreeAllocationRecord
}

type taskCall struct {
	seq           int64
	parentSeq     int64
	state         string
	selection     driver.Selection
	budget        budgetRecord
	started       bool
	usageRecorded bool // Claude reports at most one increment per admission
	children      []int64
	cancelReason  cancelReason
	interaction   localipc.Pending
}

func (s *treeState) checkTreeFit(limits treeLimits) error {
	for _, node := range s.nodes {
		if node.depth > limits.MaxDepth {
			return driver.TreeDepthLimit
		}
	}
	if len(s.nodes) > limits.MaxTreeNodes {
		return driver.TreeNodeLimit
	}
	return nil
}

func (s *treeState) checkRootBudget(row startRecord) error {
	if row.Limits == nil && row.Budget == nil && s.limits == (treeLimits{}) {
		return nil // Legacy prefixes do not bind the tree or its budgets.
	}
	if row.Limits == nil || row.Budget == nil || row.Selection.Driver == "" || row.Rules == nil {
		return errors.New("missing committed tree limits, budget, selection or rules")
	}
	l := *row.Limits
	b := *row.Budget
	if l.MaxDepth < 0 || l.MaxDepth > providerconfig.MaxTaskDepth ||
		l.MaxTreeNodes < 1 || l.MaxTreeNodes > providerconfig.MaxTaskTreeNodes ||
		(s.limits != (treeLimits{}) && s.limits != l) ||
		(l.MaxDepth == 0 && row.Selection.Permission&driver.Task != 0) {
		return errors.New("invalid committed tree limits or root permissions")
	}
	if b.Duration < time.Second || b.Duration > 24*time.Hour ||
		(b.LimitedSteps && (b.Steps < 1 || b.Steps > 256)) {
		return errors.New("invalid committed root budget")
	}
	return s.checkTreeFit(l)
}

// parentPath follows this run's admissions, as opposed to the permanent
// parent edges alone. A completed or superseded invocation cannot be reused.
func (s *treeState) parentPath(p ParentRef) ([]string, error) {
	if p.TreeID != s.view.TreeID || s.active == "" || p.RunID != s.active || p.Seq <= 0 || !s.handoffReady() {
		return nil, driver.TaskParentMismatch
	}
	var path []string
	for id, seq := p.TaskID, p.Seq; ; {
		node, exists := s.nodes[id]
		call := s.calls[id]
		valid := call.state == running || call.state == admitted
		if s.schedulerVersion != 0 {
			valid = call.cancelReason == "" && (call.state == running || (id != p.TaskID && call.state == waiting))
		}
		if !exists || call.seq != seq || !valid {
			return nil, driver.TaskParentMismatch
		}
		path = append(path, id)
		if id == p.TreeID {
			break
		}
		id, seq = node.parent, call.parentSeq
	}
	if id := s.calls[p.TaskID].selection.Driver; isOfficialDriver(id) && !s.rulesReady(p.TaskID) {
		return nil, fmt.Errorf("%s task admission requires confirmed per-turn rules", officialName(id))
	}
	slices.Reverse(path)
	return path, nil
}

func (s *treeState) childBinding(id, parent string, source taskSource) (taskNode, bool, error) {
	if !idPattern.MatchString(id) || id == s.view.TreeID {
		return taskNode{}, false, driver.TaskParentMismatch
	}
	node, exists := s.nodes[id]
	if exists {
		current := s.calls[id]
		matchesSource := node.source == source || (s.schedulerVersion != 0 && node.source == nativeTask && source == hostTask)
		if node.parent != parent || !matchesSource || liveTaskState(current.state) {
			return taskNode{}, false, driver.TaskParentMismatch
		}
	}
	return node, exists, nil
}

func (s *treeState) checkAdmission(row taskAdmissionRecord, drivers map[string]registeredDriver) error {
	path, err := s.parentPath(ParentRef{TreeID: s.view.TreeID, RunID: row.RunID, TaskID: row.ParentID, Seq: row.ParentSeq})
	if err != nil {
		return err
	}
	first, exists, err := s.childBinding(row.TaskID, row.ParentID, row.Source)
	if err != nil {
		return err
	}
	if s.limits == (treeLimits{}) || row.Depth != len(path) || row.Depth > s.limits.MaxDepth ||
		(row.Op == "create" && (exists || len(s.nodes) >= s.limits.MaxTreeNodes)) ||
		(row.Op == "resume" && !exists) || (row.Op != "create" && row.Op != "resume") {
		return errors.New("invalid committed task operation, depth or count")
	}
	next := driver.Selection(row.Selection)
	if err := validateRecordedSelection(next); err != nil {
		return err
	}
	if next.Driver == acp.ID {
		return errors.New("ACP cannot be admitted as a child")
	}
	parent := s.calls[row.ParentID].selection
	switch row.Source {
	case nativeTask:
		if s.schedulerVersion != 0 || row.ParentID != s.view.TreeID || parent.Driver != driver.NativeID || next.Driver != driver.NativeID ||
			next.RequestedMode != parent.Mode || next.Permission&driver.Task != 0 {
			return errors.New("invalid committed native leaf")
		}
	case hostTask:
		if first.source == nativeTask && (next.Driver != driver.NativeID || next.RequestedMode != parent.Mode || next.Permission&driver.Task != 0) {
			return errors.New("resumed native leaf exceeded its legacy binding")
		}
		if next.Permission&driver.Task != 0 {
			adapter, known := drivers[next.Driver]
			if !known || !adapter.capabilities.HostTasks || (s.schedulerVersion == 0 && next.Driver == driver.NativeID) {
				return errors.New("committed host task driver cannot delegate")
			}
		}
	default:
		return errors.New("invalid committed task source")
	}
	if parent.Permission&driver.Task == 0 ||
		next.Permission&^parent.Permission != 0 || (parent.Mode == driver.Plan && next.Mode != driver.Plan) ||
		(row.Depth == s.limits.MaxDepth && next.Permission&driver.Task != 0) {
		return errors.New("invalid committed task permissions")
	}
	if isOfficialDriver(next.Driver) {
		if row.Source != hostTask || s.schedulerVersion == 0 || s.interactionVersion == 0 ||
			checkOfficialSelection(next) != nil || row.Remaining.LimitedSteps || row.Budget.LimitedSteps ||
			(row.Op == "create" && next.BackendRef != "") ||
			(row.Op == "resume" && (!first.started || !validBackendReference(next) ||
				next.BackendRef != first.selection.BackendRef || next.Permission != first.selection.Permission)) {
			return fmt.Errorf("invalid committed %s admission", officialName(next.Driver))
		}
	} else if next.BackendRef != row.TaskID {
		return errors.New("invalid committed child backend reference")
	} else if next.Driver == driver.NativeID && s.backendRefUsed(row.TaskID, next) {
		return errors.New("committed Native child reuses a root backend reference")
	}
	if err := s.checkWorktreeAdmission(row, first, next); err != nil {
		return err
	}
	if first.selection.Driver != "" &&
		(!sameTaskBinding(first.selection, next) || next.Permission&^first.selection.Permission != 0 ||
			(first.selection.Mode == driver.Plan && next.Mode != driver.Plan)) {
		return errors.New("committed task binding changed or exceeded its permission ceiling")
	}
	at := time.Time(row.SampledAt)
	if at.IsZero() || !row.Remaining.available(at) || !row.Budget.available(at) || !row.Budget.within(row.Remaining) {
		return errors.New("invalid committed task budget or sample")
	}
	for _, id := range path {
		if !row.Remaining.within(s.calls[id].budget) {
			return errors.New("committed sample exceeds an ancestor budget")
		}
	}
	if first.budget.Duration != 0 && !row.Budget.within(first.budget) {
		return errors.New("committed task exceeded its first budget")
	}
	if deadline := time.Time(row.FirstDeadline); !deadline.IsZero() {
		if !first.budget.Deadline.IsZero() || !deadline.Equal(row.Budget.Deadline) {
			return errors.New("invalid committed first task deadline")
		}
	} else if first.budget.Deadline.IsZero() && !row.Budget.Deadline.IsZero() &&
		(row.Remaining.Deadline.IsZero() || row.Budget.Deadline.Before(row.Remaining.Deadline)) {
		return errors.New("missing committed first task deadline")
	}
	return nil
}

func sameTaskBinding(a, b driver.Selection) bool {
	return a.Driver == b.Driver && a.Role == b.Role && a.Model == b.Model && a.Provider == b.Provider
}

// AdmitChild commits one host admission against the active parent's lease.
func (c *Core) AdmitChild(parent ParentRef, req NodeSpec) (AdmittedNode, error) {
	return c.admitChild(context.Background(), parent, req)
}

func (c *Core) admitChild(callCtx context.Context, parent ParentRef, req NodeSpec) (AdmittedNode, error) {
	var none AdmittedNode
	if !idPattern.MatchString(parent.TreeID) {
		return none, selectionFailure(driver.TaskParentMismatch)
	}
	t := c.tree(parent.TreeID)
	defer c.releaseTree(t)
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.lease.Load()
	if r == nil || r.id != parent.RunID {
		return none, selectionFailure(driver.TaskParentMismatch)
	}
	deadline, _ := callCtx.Deadline()
	return c.admitLocked(t, r, parent, req, callCtx, deadline)
}

func (c *Core) admitLocked(t *turnTree, r *turn, parent ParentRef, req NodeSpec, callCtx context.Context, deadline time.Time) (AdmittedNode, error) {
	var none AdmittedNode
	if t.problem != nil {
		return none, t.problem
	}
	c.mu.Lock()
	owner := r.calls[parent.TaskID]
	active := owner != nil && owner.ref == parent && owner.held && c.allowedLocked(owner)
	c.mu.Unlock()
	if !active {
		return none, selectionFailure(driver.TaskParentMismatch)
	}
	s := t.state
	path, err := s.parentPath(parent)
	if err != nil {
		return none, selectionFailure(err)
	}
	p := s.calls[parent.TaskID]
	id, op := req.TaskID, "resume"
	var first taskNode
	mode := inheritWorktree
	wantsWorktree := req.Worktree != nil && *req.Worktree
	if id == "" {
		op = "create"
		if wantsWorktree {
			mode = isolateWorktree
		}
	} else {
		var exists bool
		first, exists, err = s.childBinding(id, parent.TaskID, hostTask)
		if err != nil || !exists {
			return none, selectionFailure(driver.TaskParentMismatch)
		}
		if first.worktreeOwner == id {
			mode = isolateWorktree
		}
		if req.Worktree != nil && wantsWorktree != (mode == isolateWorktree) {
			return none, selectionFailure(driver.WorktreeBindingMismatch)
		}
	}
	depth := len(path)
	if depth > s.limits.MaxDepth {
		return none, selectionFailure(driver.TreeDepthLimit)
	}
	if p.selection.Permission&driver.Task == 0 {
		if first.started && first.selection.Driver == claude.ID && first.selection.Permission&driver.Task != 0 {
			return none, selectionFailure(driver.PermissionUnsupported)
		}
		return none, selectionFailure(driver.PermissionEscalation)
	}
	if op == "create" && len(s.nodes) >= s.limits.MaxTreeNodes {
		return none, selectionFailure(driver.TreeNodeLimit)
	}
	if id == "" {
		for {
			id = session.NewID()
			if _, exists := s.nodes[id]; !exists && !s.backendRefUsed("", driver.Selection{Driver: driver.NativeID, BackendRef: id}) {
				break
			}
		}
	}
	worktreeOwner := s.nodes[parent.TaskID].worktreeOwner
	freshWorktree := op == "create" && mode == isolateWorktree
	if freshWorktree && worktreeOwner != "" {
		return none, selectionFailure(driver.WorktreeNested)
	}
	if mode == isolateWorktree {
		worktreeOwner = id
	}
	selected, err := c.chooseChild(req, p.selection, first, id, depth == s.limits.MaxDepth, worktreeOwner != "")
	if err != nil {
		return none, selectionFailure(err)
	}
	if freshWorktree && !c.log.Persistent() {
		return none, selectionFailure(driver.WorktreeRequiresHost)
	}
	at, remaining := c.sampleBudget(r, s, path)
	if !deadline.IsZero() {
		callLimit := remaining
		callLimit.Deadline = deadline.UTC()
		remaining = remaining.intersect(callLimit)
	}
	ceiling := remaining
	if first.budget.Duration != 0 {
		ceiling = ceiling.intersect(first.budget)
	}
	budget, err := ceiling.narrow(req.Budget, at)
	if err != nil {
		return none, selectionFailure(err)
	}
	if budget.LimitedSteps {
		switch selected.Driver {
		case claude.ID:
			return none, selectionFailure(claude.LimitedSteps)
		case codex.ID:
			return none, selectionFailure(codex.LimitedSteps)
		}
	}
	var binding *worktreeBinding
	var retained taskNode
	workspace := r.workspace
	if worktreeOwner != "" {
		gitCtx, cancel := context.WithCancelCause(callCtx)
		stop := context.AfterFunc(owner.ctx, func() { cancel(context.Cause(owner.ctx)) })
		defer stop()
		defer cancel(nil)
		gitCtx = proctree.WithTeardownContextSource(gitCtx, func() context.Context { return owner.cleanup })
		if freshWorktree {
			if selected.Permission&driver.FileWrite == 0 {
				return none, selectionFailure(driver.PermissionUnsupported)
			}
			pinned, err := c.pinWorktree(gitCtx, r, id)
			if err != nil {
				return none, err
			}
			binding, workspace = &pinned, ""
		} else {
			retained = s.nodes[worktreeOwner]
			workspace, err = c.verifyRetainedWorktree(gitCtx, retained)
			if err != nil {
				return none, err
			}
		}
	}
	if !c.canExecute(owner) {
		return none, selectionFailure(driver.TaskParentMismatch)
	}
	if !budget.Deadline.IsZero() && !budget.Deadline.After(time.Now()) {
		return none, selectionFailure(driver.TaskBudgetExceeded)
	}
	if err := callCtx.Err(); err != nil {
		if err == context.DeadlineExceeded {
			return none, selectionFailure(driver.TaskBudgetExceeded)
		}
		return none, err
	}
	row := taskAdmissionRecord{
		RunID: r.id, TaskID: id, ParentID: parent.TaskID, ParentSeq: parent.Seq, Depth: depth, Op: op, Source: hostTask,
		Selection: selectionRecord(selected), SampledAt: utcTime(at.UTC()), Remaining: remaining, Budget: budget,
		WorktreeMode: mode, Worktree: binding,
	}
	if first.budget.Deadline.IsZero() && req.Budget.Deadline != nil {
		row.FirstDeadline = utcTime(budget.Deadline)
	}
	if err := c.commitWithConfirmation(owner.ctx, owner.cleanup, t, taskAdmitted, row); err != nil {
		if errors.Is(err, errStorage) {
			return none, err
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, driver.TaskBudgetExceeded) {
			return none, selectionFailure(driver.TaskBudgetExceeded)
		}
		if callAppendCanceled(owner.ctx, err) {
			return none, err
		}
		return none, commandError(errStorage, err)
	}
	node := AdmittedNode{
		ParentRef:    ParentRef{TreeID: t.id, RunID: r.id, TaskID: id, Seq: s.view.Seq},
		ParentTaskID: parent.TaskID, Depth: depth, Lineage: append(path, id), Selection: selected, Budget: driver.TaskBudget(budget),
		Workspace: workspace, WorktreeKey: retained.worktree.Key, BaseCommit: retained.worktree.BaseCommit,
		CreateMissingSession: op == "resume" && retained.retained.AdmissionSeq != 0 && !first.started,
	}
	c.mu.Lock()
	c.newCallLocked(r, node.ParentRef, owner, at, budget)
	c.mu.Unlock()
	return node, nil
}

func (c *Core) sampleBudget(r *turn, s *treeState, path []string) (time.Time, budgetRecord) {
	rootID := path[0]
	at := time.Now()
	actual := s.calls[rootID].budget
	for _, id := range path {
		projected := s.calls[id]
		limit := projected.budget
		c.mu.Lock()
		call := r.calls[id]
		c.mu.Unlock()
		sample, metered := call.sampleMeter()
		if metered && sample.At.After(at) {
			at = sample.At
		}
		c.mu.Lock()
		if !metered {
			limit.Duration = call.remainingDuration(at)
		} else {
			if call.clock == nil {
				c.tightenMeterBudgetLocked(call, sample)
				sample.Remaining.Duration = call.remainingDuration(at)
			}
			limit = limit.intersect(budgetRecord(sample.Remaining))
		}
		c.mu.Unlock()
		actual = actual.intersect(limit)
	}
	return at, actual
}

func (c *Core) chooseChild(req NodeSpec, parent driver.Selection, first taskNode, id string, atLimit, isolated bool) (driver.Selection, error) {
	selected := req.Selection
	snapshot, err := c.loadSnapshot()
	if err != nil {
		return driver.Selection{}, err
	}
	if selected.Driver == "" {
		selected, err = chooseTaskModel(snapshot, selected, parent, first.selection)
		if err != nil {
			return driver.Selection{}, err
		}
	}
	if selected.Driver == acp.ID {
		return driver.Selection{}, driver.PermissionUnsupported
	}
	provider, model, valid := driver.SplitModelRef(selected.Model)
	if !valid || provider != selected.Provider || !driver.ValidRole(selected.Role) || !selected.RequestedMode.Valid() {
		return driver.Selection{}, driver.InvalidSelection
	}
	adapter, ok := c.drivers[selected.Driver]
	if !ok {
		return driver.Selection{}, driver.UnknownDriver
	}
	if first.selection.Driver != "" && !sameTaskBinding(first.selection, selected) {
		return driver.Selection{}, driver.BindingMismatch
	}
	if selected.Driver == claude.ID && !claude.ValidModelID(model) {
		return driver.Selection{}, driver.InvalidSelection
	}
	if selected.Driver == claude.ID && req.TaskID != "" && req.Selection.Provider != "" && req.Selection.Provider != selected.Provider {
		return driver.Selection{}, driver.BindingMismatch
	}
	if first.source == nativeTask && selected.Driver != driver.NativeID {
		return driver.Selection{}, driver.InvalidSelection
	}
	if !snapshot.HasRole(selected.Role) {
		return driver.Selection{}, driver.UnknownRole
	}
	if selected.Role == driver.RoleWeb && !snapshot.Chat.WebEnabled() {
		return driver.Selection{}, driver.PermissionEscalation
	}
	ancestor := parent.Permission
	official := isOfficialDriver(selected.Driver)
	if official && (selected.RequestedMode == driver.Plan || selected.Role == driver.RoleExplore || parent.Mode == driver.Plan ||
		(selected.Driver == claude.ID && req.Selection.RequestedMode == driver.Plan)) {
		return driver.Selection{}, driver.StrictPlanUnsupported
	}
	if isolated {
		if selected.Driver != driver.NativeID || req.Permission != nil && *req.Permission&driver.WorktreeForbiddenEffects != 0 {
			return driver.Selection{}, driver.PermissionUnsupported
		}
		ancestor &^= driver.WorktreeForbiddenEffects
	}
	if first.selection.Driver != "" {
		ancestor &= first.selection.Permission
	}
	if req.Permission != nil && *req.Permission&^ancestor != 0 {
		if official {
			return driver.Selection{}, driver.PermissionUnsupported
		}
		return driver.Selection{}, driver.PermissionEscalation
	}
	// Native can signal the stricter mode of a verified legacy private
	// session. It can only narrow what Core grants.
	if parent.Mode == driver.Plan || first.selection.Mode == driver.Plan || (selected.Driver == driver.NativeID && selected.Mode == driver.Plan) {
		ancestor &^= driver.MutatingEffects
	}
	requested := providerconfig.EffectPermissions(snapshot.Chat, snapshot.MCP)
	if req.Permission != nil {
		requested &= *req.Permission
	}
	if atLimit || first.source == nativeTask {
		requested &^= driver.Task
	} else if !adapter.capabilities.HostTasks {
		if req.Permission != nil && requested&driver.Task != 0 {
			return driver.Selection{}, driver.PermissionUnsupported
		}
		requested &^= driver.Task
	}
	selected, err = selected.Admit(adapter.capabilities, driver.Admission{
		Ancestor: ancestor, Requested: requested, Resume: req.TaskID != "", ApprovalBridge: c.bindInteractions != nil,
	})
	if err != nil {
		return driver.Selection{}, err
	}
	if !official {
		selected.BackendRef = id
		if req.Selection.BackendRef != "" && req.Selection.BackendRef != selected.BackendRef {
			return driver.Selection{}, driver.BindingMismatch
		}
		resolved, err := snapshot.Resolve(selected.Model)
		if err != nil {
			return driver.Selection{}, err
		}
		selected.Model, selected.Provider = resolved.SelectionRef, resolved.ProviderID
		return selected, nil
	}
	if err := checkOfficialSelection(selected); err != nil {
		return driver.Selection{}, err
	}
	if !c.log.Persistent() {
		return driver.Selection{}, fmt.Errorf("%w: %s requires persistent authentication; ephemeral turns are unsupported", providerconfig.ConfigError, officialName(selected.Driver))
	}
	if _, err := snapshot.OfficialInstance(selected.Driver, selected.Provider); err != nil {
		return driver.Selection{}, err
	}
	selected.BackendRef = ""
	if req.TaskID != "" {
		if !first.started || !validBackendReference(first.selection) {
			return driver.Selection{}, driver.BindingMismatch
		}
		if selected.Permission != first.selection.Permission {
			return driver.Selection{}, driver.PermissionUnsupported
		}
		selected.BackendRef = first.selection.BackendRef
	}
	if req.Selection.BackendRef != "" && req.Selection.BackendRef != selected.BackendRef {
		return driver.Selection{}, driver.BindingMismatch
	}
	return selected, nil
}

func chooseTaskModel(snapshot *providerconfig.Snapshot, requested, parent, saved driver.Selection) (driver.Selection, error) {
	if saved.Driver != "" {
		if (requested.Role != "" && requested.Role != saved.Role) || (requested.Model != "" && requested.Model != saved.Model) {
			return driver.Selection{}, driver.BindingMismatch
		}
		saved.RequestedMode = parent.Mode
		return saved, nil
	}
	if requested.Role == "" {
		requested.Role = driver.RoleGeneral
	}
	if requested.Model == "" {
		requested.Model = snapshot.TaskModel(parent.Model, requested.Role)
	}
	driverID, err := snapshot.ModelDriver(requested.Model)
	if err != nil {
		return driver.Selection{}, err
	}
	requested.Driver = driverID
	requested.Provider, _, _ = driver.SplitModelRef(requested.Model)
	requested.RequestedMode = parent.Mode
	return requested, nil
}
