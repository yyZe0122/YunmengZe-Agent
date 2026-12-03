package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/session"
	"github.com/yyZe0122/yunmengze-agent/internal/tools"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func (e *Engine) stream(ctx context.Context, b binding, request providerapi.CompletionRequest, options RunOptions) (providerapi.CompletionResponse, providerapi.CompletionResponse, error) {
	for attempt := 0; ; attempt++ {
		if err := runExpiry(ctx); err != nil {
			return providerapi.CompletionResponse{}, providerapi.CompletionResponse{}, err
		}
		var acc providerapi.StreamAccumulator
		emitted := false
		err := b.provider.Stream(ctx, request, func(event providerapi.StreamEvent) error {
			if err := acc.Add(event); err != nil {
				return err
			}
			emitted = true
			switch event.Type {
			case providerapi.StreamDelta:
				options.emit(Event{Type: "delta", Text: event.ContentDelta})
			case providerapi.StreamThinking:
				options.emit(Event{Type: "thinking", Text: event.ThinkingDelta})
			case providerapi.StreamComplete:
				options.emit(Event{Type: "usage", Usage: event.Usage})
			}
			return ctx.Err()
		})
		if err == nil {
			if err := ctx.Err(); err != nil {
				if result, completeErr := acc.Response(); completeErr == nil {
					return result, acc.Partial(), nil
				}
				return providerapi.CompletionResponse{}, acc.Partial(), err
			}
			result, err := acc.Response()
			return result, acc.Partial(), err
		}
		if ctxErr := ctx.Err(); ctxErr != nil && (errors.Is(err, ctxErr) || errors.Is(err, context.Cause(ctx))) {
			if result, completeErr := acc.Response(); completeErr == nil {
				return result, acc.Partial(), nil
			}
		}
		var remote *providerapi.ProviderError
		retryable := errors.As(err, &remote) && remote.Retryable || errors.Is(err, io.ErrUnexpectedEOF)
		if emitted || attempt >= 2 || !retryable || runExpired(ctx) {
			return providerapi.CompletionResponse{}, acc.Partial(), err
		}
		delay := time.Duration(1<<attempt) * time.Second
		if remote != nil && remote.RetryAfter > delay {
			delay = remote.RetryAfter
		}
		if delay > 30*time.Second {
			return providerapi.CompletionResponse{}, acc.Partial(), err
		}
		options.emit(Event{Type: "info", Text: "Temporary provider failure; retrying before any output was received"})
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return providerapi.CompletionResponse{}, acc.Partial(), ctx.Err()
		case <-timer.C:
		}
	}
}
func (e *Engine) executeTools(ctx context.Context, id, token string, registry *tools.Registry, env tools.Env, calls []providerapi.ToolCall, options RunOptions) ([]tools.Result, error) {
	results := make([]tools.Result, len(calls))
	dispatched := make([]bool, len(calls))
	run := func(index int) {
		call := calls[index]
		if runExpired(ctx) {
			return
		}
		options.emit(Event{Type: "tool_start", Tool: call.Name, Text: call.Arguments})
		if runExpired(ctx) {
			return
		}
		dispatched[index] = true
		callEnv := env
		callEnv.Progress = func(text string) { options.emit(Event{Type: "tool_progress", Tool: call.Name, Text: text}) }
		result, err := registry.Execute(ctx, callEnv, call.Name, json.RawMessage(call.Arguments))
		if err != nil {
			raw, _ := json.Marshal(map[string]string{"error": err.Error()})
			result = tools.Result{Text: string(raw), Failed: true, Digest: sha256.Sum256(raw)}
		}
		results[index] = result
		options.emit(Event{Type: "tool_end", Tool: call.Name, Text: result.Text})
	}
	var saveErr error
	stopSaving := false
	save := func(index int) bool {
		if stopSaving {
			return false
		}
		if !dispatched[index] {
			text := `{"error":"not_executed","status":"not_executed","detail":"not executed because the turn was canceled"}`
			if saveErr != nil {
				text = `{"error":"not_executed","status":"not_executed","detail":"not executed because a previous tool result could not be saved"}`
			}
			results[index] = tools.Result{Text: text}
		}
		call := calls[index]
		message := providerapi.Message{Role: providerapi.RoleTool, ToolCallID: call.ID, Content: results[index].Text}
		if err := e.saveResult(ctx, id, token, message, providerapi.Usage{}); err != nil {
			saveErr = errors.Join(saveErr, fmt.Errorf("save tool result %q: %w", call.ID, err))
			stopSaving = errors.Is(err, session.ErrBusy) || errors.Is(err, context.DeadlineExceeded)
		}
		return saveErr == nil
	}
	saveDispatched := func(index int) bool {
		return !dispatched[index] || save(index)
	}
	for i := 0; i < len(calls); {
		end := i + 1
		if saveErr == nil && !runExpired(ctx) {
			if groupEnd := dispatchIndependentTasks(ctx, calls, i, run, saveDispatched); groupEnd > i {
				end = groupEnd
			} else {
				run(i)
				saveDispatched(i)
			}
		}
		// Fill gaps only after saving the results from dispatched calls.
		for index := i; index < end && !stopSaving; index++ {
			if !dispatched[index] {
				save(index)
			}
		}
		if stopSaving {
			return nil, saveErr
		}
		i = end
	}
	return results, saveErr
}

// Retry only when a cancellation prevented the append from starting. The
// file Store reports a committed append as successful even if cancellation
// occurred while syncing it.
func (e *Engine) saveResult(ctx context.Context, id, token string, message providerapi.Message, usage providerapi.Usage) error {
	run := lifetimeOf(ctx)
	for {
		deadline, hasDeadline := ctx.Deadline()
		err := context.Cause(ctx)
		if err == nil {
			if hasDeadline && !deadline.After(time.Now()) {
				err = context.DeadlineExceeded
			} else {
				_, err = e.appendResult(ctx, id, token, message, usage)
			}
		}
		if err == nil || run == nil || errors.Is(err, session.ErrBusy) {
			return err
		}
		if !errors.Is(err, context.Cause(ctx)) && !errors.Is(err, ctx.Err()) &&
			!(errors.Is(err, context.DeadlineExceeded) && hasDeadline && !deadline.After(time.Now())) {
			return err
		}
		// The run latches its own deadline here, even before Err is published.
		next := run.resultContext()
		if next == ctx {
			return err
		}
		ctx = next
	}
}
