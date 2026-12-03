package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/yyZe0122/yunmengze-agent/internal/contextpack"
	"github.com/yyZe0122/yunmengze-agent/internal/session"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func (e *Engine) acquireAndRecover(ctx context.Context, id string) (session.Session, string, func() error, error) {
	token, release, err := e.acquireSession(ctx, id)
	if err != nil {
		return session.Session{}, "", nil, err
	}
	s, err := e.store.Get(ctx, id)
	if err == nil {
		err = e.recoverToolResults(ctx, s, token)
	}
	if err != nil {
		return session.Session{}, "", nil, errors.Join(err, release())
	}
	return s, token, release, nil
}

// acquireSession holds the turn lock for the full operation, including provider requests.
func (e *Engine) acquireSession(ctx context.Context, id string) (string, func() error, error) {
	token, err := e.store.Acquire(ctx, id)
	if err != nil {
		return "", nil, err
	}
	return token, func() error {
		releaseCtx := ctx
		if run := lifetimeOf(ctx); run != nil && ctx.Err() != nil {
			releaseCtx = run.resultContext()
		}
		if err := e.store.Release(releaseCtx, id, token); err != nil {
			return fmt.Errorf("release session lease: %w", err)
		}
		return nil
	}, nil
}

// recoverToolResults runs under the turn lock before writing a new user input or summary.
func (e *Engine) recoverToolResults(ctx context.Context, s session.Session, token string) error {
	calls, err := e.store.PendingTailToolCalls(ctx, s.ID, s.SummaryThrough)
	if err != nil {
		return fmt.Errorf("recover tool results: %w", err)
	}
	for _, call := range calls {
		if _, err := e.appendResult(ctx, s.ID, token, contextpack.UnknownToolResult(call), providerapi.Usage{}); err != nil {
			return fmt.Errorf("recover tool result %q: %w", call.ID, err)
		}
	}
	return nil
}
