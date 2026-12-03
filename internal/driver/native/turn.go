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
	return r.run(ctx, req.SessionID, req.Input, agent.RunOptions{Emit: opts.Emit})
}
