package driver

import (
	"context"

	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

type Event struct {
	TaskID  string             `json:"task_id,omitempty"`
	Purpose string             `json:"purpose,omitempty"`
	Type    string             `json:"type"`
	Text    string             `json:"text,omitempty"`
	Tool    string             `json:"tool,omitempty"`
	Usage   *providerapi.Usage `json:"usage,omitempty"`
	State   TaskTerminal       `json:"state,omitempty"`
}

type TurnRequest struct {
	SessionID string
	Input     string
}

type TurnOptions struct {
	Emit         func(Event)
	Tasks        TaskHooks
	RulesApplied RuleReceipt
	TaskStarted  func(RuleSummary) (RuleReceipt, error)
}

type TurnRunner interface {
	RunTurn(ctx context.Context, req TurnRequest, opts TurnOptions) (string, error)
}

// Driver opens or resumes a backend session with a binding for one turn.
type Driver interface {
	Describe() Capabilities
	Open(ctx context.Context, spec TurnSpec) (Handle, error)
	Resume(ctx context.Context, backendRef string, spec TurnSpec) (Handle, error)
}

type TurnSpec struct {
	Workspace string
	Selection Selection
	ModelID   string // provider wire ID, independent of Selection.Model
	Rules     RuleBundle
}

// Handle is owned by the caller. Ref is a non-sensitive continuation ID.
type Handle interface {
	Ref() string
	RunTurn(ctx context.Context, input string, opts TurnOptions) (string, error)
	Close(ctx context.Context) error
}

// TaskHooks are bound to one invocation, including each resumed child.
type TaskHooks struct {
	Parent    ParentRef
	BindMeter func(BudgetMeter)
	// Lookup verifies ownership for the active parent. An owned legacy Native
	// child may have a zero Selection if its history predates selections.
	Lookup   func(taskID string) (Selection, bool)
	Admit    func(context.Context, NodeSpec) (AdmittedNode, error)
	Dispatch func(context.Context, []TaskWork) []TaskResult
	Cancel   func(Cancellation)
}
