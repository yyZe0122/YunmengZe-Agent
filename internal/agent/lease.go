package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/contextpack"
	"github.com/yyZe0122/yunmengze-agent/internal/session"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

// acquireSession keeps exclusive ownership for the entire operation, including
// slow provider requests, and joins renewal before releasing the lease.
func (e *Engine) acquireSession(ctx context.Context, id string) (context.Context, string, func(), error) {
	token, err := e.store.Acquire(ctx, id)
	if err != nil {
		return nil, "", nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if e.store.Renew(ctx, id, token) != nil {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, token, func() {
		cancel()
		<-done
		cleanup, finish := context.WithTimeout(context.Background(), 3*time.Second)
		defer finish()
		_ = e.store.Release(cleanup, id, token)
	}, nil
}

// recoverToolResults runs under the session lease before writing a new turn or summary.
func (e *Engine) recoverToolResults(ctx context.Context, s session.Session, token string) error {
	calls, err := e.store.PendingTailToolCalls(ctx, s.ID, s.SummaryThrough)
	if err != nil {
		return fmt.Errorf("recover tool results: %w", err)
	}
	for _, call := range calls {
		if _, err := e.store.AppendWithLease(ctx, s.ID, token, contextpack.UnknownToolResult(call), providerapi.Usage{}); err != nil {
			return fmt.Errorf("recover tool result %q: %w", call.ID, err)
		}
	}
	return nil
}
