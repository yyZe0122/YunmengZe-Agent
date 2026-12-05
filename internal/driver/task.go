package driver

import "time"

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

type AdmittedNode struct {
	ParentRef
	ParentTaskID string
	Depth        int
	Lineage      []string
	Selection    Selection
	Budget       TaskBudget
}

const (
	TaskParentMismatch SelectionError = "task_parent_mismatch"
	TreeDepthLimit     SelectionError = "tree_depth_limit"
	TreeNodeLimit      SelectionError = "tree_node_limit"
	TaskBudgetExceeded SelectionError = "task_budget_exceeded"
)
