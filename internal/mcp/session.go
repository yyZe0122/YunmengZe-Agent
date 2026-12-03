// Package mcp implements on-demand stdio and remote MCP clients.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/platform/proctree"
)

const maxRPCMessageBytes = 8 << 20

// ToolDesc is a tool advertised by tools/list.
type ToolDesc struct {
	Name        string
	Description string
	InputSchema json.RawMessage
}

// Session is one connected MCP server. Both clients also expose CloseContext.
type Session interface {
	ListTools(ctx context.Context) ([]ToolDesc, error)
	CallTool(ctx context.Context, name string, arguments json.RawMessage) (json.RawMessage, error)
	Close() error
}

type closeState struct {
	started atomic.Bool

	mu       sync.Mutex
	deadline time.Time
	timer    *time.Timer
	cancel   context.CancelCauseFunc
	done     chan struct{}
	finished time.Time
	err      error
}

func (c *closeState) cleanupDeadline() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deadline
}

func (c *closeState) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished.IsZero() {
		c.timer.Stop()
		c.cancel(context.DeadlineExceeded)
	}
}

func (c *closeState) run(ctx context.Context, name string, cleanup func(context.Context) error) error {
	calledAt := time.Now()
	callerErr := ctx.Err()
	deadline := proctree.TeardownDeadline(ctx)
	if waitUntil, ok := ctx.Deadline(); ok && waitUntil.Before(deadline) {
		deadline = waitUntil
	}

	c.mu.Lock()
	if c.done == nil {
		c.deadline = deadline
		c.done = make(chan struct{})
		cleanupCtx, cancel := context.WithCancelCause(context.Background())
		c.cancel = cancel
		expire := func() { cancel(context.DeadlineExceeded) }
		remaining := time.Until(deadline)
		c.timer = time.AfterFunc(remaining, expire)
		if remaining <= 0 {
			expire()
		}
		c.started.Store(true)
		go func() {
			err := cleanup(cleanupCtx)
			finished := time.Now()
			c.mu.Lock()
			c.err, c.finished = err, finished
			c.timer.Stop()
			cancel(nil)
			close(c.done)
			c.mu.Unlock()
		}()
	} else if deadline.Before(c.deadline) && c.finished.IsZero() {
		c.deadline = deadline
		if remaining := time.Until(deadline); remaining > 0 {
			c.timer.Reset(remaining)
		} else {
			c.timer.Stop()
			c.cancel(context.DeadlineExceeded)
		}
	}
	c.mu.Unlock()

	// Callers keep their own wait budget so a later Close can collect the
	// result even when the shared cleanup deadline has already expired.
	select {
	case <-c.done:
		if callerErr != nil {
			return c.err
		}
	default:
		if callerErr != nil {
			return fmt.Errorf("mcp %s teardown incomplete: %w", name, callerErr)
		}
		limit, cancel := proctree.TeardownContext(ctx, deadline)
		defer cancel()
		stop := context.AfterFunc(ctx, func() {
			if ctx.Err() == context.DeadlineExceeded {
				c.expire()
			}
		})
		defer stop()
		var waitErr error
		select {
		case <-c.done:
		case <-ctx.Done():
			waitErr = ctx.Err()
		case <-limit.Done():
			waitErr = limit.Err()
		}
		if waitErr != nil {
			// The waiter can resume before its deadline callback runs.
			if waitErr == context.DeadlineExceeded {
				c.expire()
			}
			select {
			case <-c.done:
			default:
				return fmt.Errorf("mcp %s teardown incomplete: %w", name, waitErr)
			}
		}
	}
	// A deadline that expired during this call still applies if the cleanup
	// and the timer both became ready before this goroutine resumed.
	if waitUntil, ok := ctx.Deadline(); ok && waitUntil.Before(deadline) {
		deadline = waitUntil
	}
	if c.err == nil && c.finished.After(calledAt) && c.finished.After(deadline) {
		return fmt.Errorf("mcp %s teardown incomplete: %w", name, context.DeadlineExceeded)
	}
	return c.err
}

// parseToolList decodes a tools/list result into ToolDesc values.
func parseToolList(result struct {
	Tools []struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"inputSchema"`
	} `json:"tools"`
}) []ToolDesc {
	out := make([]ToolDesc, 0, len(result.Tools))
	for _, tool := range result.Tools {
		schema := tool.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, ToolDesc{
			Name: tool.Name, Description: tool.Description, InputSchema: schema,
		})
	}
	return out
}

func idEqual(raw any, want int64) bool {
	switch v := raw.(type) {
	case float64:
		return v == float64(want)
	case json.Number:
		n, err := v.Int64()
		return err == nil && n == want
	case int64:
		return v == want
	case int:
		return int64(v) == want
	case string:
		n, err := strconv.ParseInt(v, 10, 64)
		return err == nil && n == want
	default:
		return false
	}
}

func readRPCBody(reader io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(reader, maxRPCMessageBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxRPCMessageBytes {
		return nil, errors.New("mcp response exceeds 8 MiB")
	}
	return body, nil
}

func decodeRPCResult(server, method string, msg map[string]any, result any) error {
	value, hasResult := msg["result"]
	errObj, hasError := msg["error"]
	if hasResult == hasError || hasError && errObj == nil {
		return fmt.Errorf("mcp %s %s: response must contain either result or error", server, method)
	}
	if hasError {
		return fmt.Errorf("mcp %s %s: %v", server, method, errObj)
	}
	if value == nil {
		return fmt.Errorf("mcp %s %s: null result", server, method)
	}
	if result == nil {
		return nil
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(payload, result)
}
