package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// ParentRef identifies one admission in an active run. The host supplies it.
type ParentRef struct {
	TreeID string
	RunID  string
	TaskID string
	Seq    int64
}

type NodeSpec struct {
	TaskID     string // empty for a new node
	Selection  Selection
	Permission *Permission
	Budget     BudgetRequest
	Worktree   *bool
}

type BudgetRequest struct {
	Steps    *int
	Duration *time.Duration
	Deadline *time.Time
}

// TaskBudget represents a ceiling or a sampled remainder. LimitedSteps
// distinguishes an exhausted finite budget from an unlimited one.
type TaskBudget struct {
	Steps        int
	LimitedSteps bool
	Duration     time.Duration
	Deadline     time.Time
}

type BudgetSample struct {
	At        time.Time
	Remaining TaskBudget
}

// BudgetMeter samples an active call. A false result means it has no separate meter.
type BudgetMeter func(ParentRef) (BudgetSample, bool)

// InteractionClock freezes or resumes one admission's effective duration at
// the time the host yields or grants its slot. Absolute deadlines still apply.
type InteractionClock func(call ParentRef, at time.Time, pause bool) error

type AdmittedNode struct {
	ParentRef
	ParentTaskID         string
	Depth                int
	Lineage              []string
	Selection            Selection
	Budget               TaskBudget
	Workspace            string // actual workspace at dispatch
	WorktreeKey          string // present only for a retained worktree
	BaseCommit           string
	CreateMissingSession bool // a retained binding resumed before its first task_start
}

// TaskArguments is the task tool's input for both Native and official drivers.
type TaskArguments struct {
	Prompt      string
	Kind        *string
	Model       *string
	ID          string
	Independent bool
	Worktree    *bool
}

func ParseTaskArguments(raw json.RawMessage) (TaskArguments, error) {
	var args TaskArguments
	var invalid TaskArguments
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') || !json.Valid(raw) {
		return invalid, InvalidSelection
	}
	fields := map[string]any{
		"prompt": &args.Prompt, "kind": &args.Kind, "model": &args.Model,
		"task_id": &args.ID, "independent": &args.Independent, "worktree": &args.Worktree,
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return invalid, InvalidSelection
		}
		field, ok := fields[key.(string)]
		if !ok {
			return invalid, InvalidSelection
		}
		delete(fields, key.(string))
		var value json.RawMessage
		if d.Decode(&value) != nil || bytes.Equal(value, []byte("null")) || json.Unmarshal(value, field) != nil {
			return invalid, InvalidSelection
		}
	}
	if strings.TrimSpace(args.Prompt) == "" {
		return invalid, errors.New("prompt is required")
	}
	if args.Kind != nil && !SelectionValue(*args.Kind) {
		return invalid, InvalidSelection
	}
	if args.Model != nil {
		if _, _, ok := SplitModelRef(*args.Model); !ok {
			return invalid, InvalidSelection
		}
	}
	return args, nil
}

func (a TaskArguments) Spec() NodeSpec {
	var selected Selection
	if a.Kind != nil {
		selected.Role = *a.Kind
	}
	if a.Model != nil {
		selected.Model = *a.Model
	}
	return NodeSpec{TaskID: a.ID, Selection: selected, Worktree: a.Worktree}
}

// TaskWork has passed tool validation. The host selects the driver for a
// tool prompt. Run lets Native reuse its parent's meter for a Native child.
type TaskWork struct {
	Spec     NodeSpec
	Prompt   string
	Deadline time.Time
	Run      func(context.Context, AdmittedNode, TurnOptions) (string, error)
	// Settled can record a result while the parent is waiting. Dispatch
	// calls it serially as results become available, outside scheduler and tree locks.
	Settled func(TaskResult)
}

type TaskResult struct {
	Node     AdmittedNode
	Text     string
	Err      error
	Executed bool
}

type TaskTerminal string

const (
	TaskCompleted TaskTerminal = "completed"
	TaskFailed    TaskTerminal = "failed"
	TaskCancelled TaskTerminal = "cancelled"
)

func (s TaskTerminal) Valid() bool {
	return s == TaskCompleted || s == TaskFailed || s == TaskCancelled
}

// Cancellation carries the triggering time through asynchronous context wakeups.
type Cancellation struct {
	At    time.Time
	Cause error
}

func (c Cancellation) Error() string { return c.Cause.Error() }
func (c Cancellation) Unwrap() error { return c.Cause }

const (
	TaskParentMismatch      SelectionError = "task_parent_mismatch"
	TreeDepthLimit          SelectionError = "tree_depth_limit"
	TreeNodeLimit           SelectionError = "tree_node_limit"
	TaskBudgetExceeded      SelectionError = "task_budget_exceeded"
	WorktreeRequiresHost    SelectionError = "worktree_requires_persistent_host"
	WorktreeNested          SelectionError = "worktree_nested_forbidden"
	WorktreeBindingMismatch SelectionError = "worktree_binding_mismatch"
	WorktreeUnresolved      SelectionError = "worktree_unresolved"
)

const WorktreeForbiddenEffects = Shell | MCP
