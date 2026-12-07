package native

import (
	"context"
	"errors"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
)

type turnRunner struct {
	run func(context.Context, string, string, agent.RunOptions) (string, error)
}

// NewTurnRunner binds an Engine opened by the caller.
func NewTurnRunner(engine *agent.Engine) (driver.TurnRunner, error) {
	if engine == nil {
		return nil, errors.New("engine is required")
	}
	return turnRunner{run: engine.Run}, nil
}

func (r turnRunner) RunTurn(ctx context.Context, req driver.TurnRequest, opts driver.TurnOptions) (string, error) {
	return r.run(ctx, req.SessionID, req.Input, agent.RunOptions{Emit: opts.Emit, Ask: nativeAsk(opts.Ask)})
}

func nativeAsk(ask func(context.Context, driver.Question) (string, error)) func(context.Context, agent.Question) (string, error) {
	if ask == nil {
		return nil
	}
	return func(ctx context.Context, q agent.Question) (string, error) {
		return ask(ctx, driver.Question{Question: q.Question, Options: q.Options, Multiple: q.Multiple})
	}
}

// Engine is the workspace-owned Native session and turn API.
type Engine interface {
	NewSelectedSession(context.Context, driver.Selection) (string, error)
	Run(context.Context, string, string, agent.RunOptions) (string, error)
}

type Driver struct{ engine Engine }

func NewDriver(engine Engine) Driver { return Driver{engine: engine} }

func (Driver) Describe() driver.Capabilities {
	caps := agent.NativeCapabilities()
	caps.HostTasks = true
	caps.SupportsHandoff = true
	return caps
}

func (d Driver) Open(ctx context.Context, spec driver.TurnSpec) (driver.Handle, error) {
	if spec.Selection.BackendRef != "" {
		return nil, driver.BindingMismatch
	}
	ref, err := d.engine.NewSelectedSession(ctx, spec.Selection)
	if err != nil {
		return nil, err
	}
	handle := d.handle(ref, spec)
	handle.opened = true
	return handle, nil
}

func (d Driver) Resume(ctx context.Context, ref string, spec driver.TurnSpec) (driver.Handle, error) {
	// Core has checked ownership of this private root. The run will acquire
	// its Engine session lease before it uses the new selection.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return d.handle(ref, spec), nil
}

func (d Driver) handle(ref string, spec driver.TurnSpec) turnHandle {
	spec.Selection.BackendRef = ref
	return turnHandle{engine: d.engine, selection: spec.Selection, rules: spec.Rules}
}

type turnHandle struct {
	engine    Engine
	selection driver.Selection
	rules     driver.RuleBundle
	opened    bool
}

func (h turnHandle) Ref() string { return h.selection.BackendRef }

func (h turnHandle) RunTurn(ctx context.Context, input string, opts driver.TurnOptions) (string, error) {
	if opts.Handoff != nil && !h.opened {
		return "", driver.InvalidHandoff
	}
	return h.engine.Run(ctx, h.Ref(), input, agent.RunOptions{
		Emit: opts.Emit, Ask: nativeAsk(opts.Ask), Selection: &h.selection, Tasks: opts.Tasks, Rules: &h.rules,
		RulesApplied: opts.RulesApplied, Handoff: opts.Handoff, HandoffApplied: opts.HandoffApplied,
	})
}

// Close releases the turn handle. Core owns the shared workspace Engine.
func (turnHandle) Close(context.Context) error { return nil }
