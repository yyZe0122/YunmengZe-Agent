package agent

import (
	"context"
	"fmt"

	"github.com/yyZe0122/yunmengze-agent/internal/contextpack"
	"github.com/yyZe0122/yunmengze-agent/internal/session"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

// acquireSession holds the turn lock for the full operation, including provider requests.
func (e *Engine) acquireSession(ctx context.Context, id string) (string, func(), error) {
	token, err := e.store.Acquire(ctx, id)
	if err != nil {
		return "", nil, err
	}
	return token, func() { _ = e.store.Release(ctx, id, token) }, nil
}

// recoverToolResults runs under the turn lock before writing a new user input or summary.
func (e *Engine) recoverToolResults(ctx context.Context, s session.Session, token string) error {
	calls, err := e.store.PendingTailToolCalls(ctx, s.ID, s.SummaryThrough)
	if err != nil {
		return fmt.Errorf("recover tool results: %w", err)
	}
	for _, call := range calls {
		if _, err := e.appendToolResult(ctx, s.ID, token, contextpack.UnknownToolResult(call), providerapi.Usage{}); err != nil {
			return fmt.Errorf("recover tool result %q: %w", call.ID, err)
		}
	}
	return nil
}
