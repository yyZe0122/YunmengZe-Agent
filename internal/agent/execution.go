package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/session"
	"github.com/yyZe0122/yunmengze-agent/internal/tools"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func (e *Engine) stream(ctx context.Context, b binding, request providerapi.CompletionRequest, options RunOptions) (providerapi.CompletionResponse, providerapi.CompletionResponse, error) {
	for attempt := 0; ; attempt++ {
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
			result, err := acc.Response()
			return result, acc.Partial(), err
		}
		var remote *providerapi.ProviderError
		retryable := errors.As(err, &remote) && remote.Retryable || errors.Is(err, io.ErrUnexpectedEOF)
		if emitted || attempt >= 2 || ctx.Err() != nil || !retryable {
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
	run := func(index int) {
		call := calls[index]
		options.emit(Event{Type: "tool_start", Tool: call.Name, Text: call.Arguments})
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
	save := func(index int) error {
		call, result := calls[index], results[index]
		saveCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer done()
		_, err := e.appendToolResult(saveCtx, id, token, providerapi.Message{Role: providerapi.RoleTool, ToolCallID: call.ID, Content: result.Text}, providerapi.Usage{})
		return err
	}
	var saveErrors []error
	for i := 0; i < len(calls); {
		end, next := i+1, i
		if len(saveErrors) == 0 && ctx.Err() == nil {
			if groupEnd, groupNext := dispatchIndependentTasks(ctx, calls, i, run); groupEnd > i {
				end, next = groupEnd, groupNext
			} else if ctx.Err() == nil {
				run(i)
				next = end
			}
		}
		// Save in call order before running more tools.
		for index := i; index < end; index++ {
			if index >= next {
				text := `{"error":"not_executed","status":"not_executed","detail":"not executed because the turn was canceled"}`
				if len(saveErrors) > 0 {
					text = `{"error":"not_executed","status":"not_executed","detail":"not executed because a previous tool result could not be saved"}`
				}
				results[index] = tools.Result{Text: text}
			}
			if err := save(index); err != nil {
				saveErrors = append(saveErrors, err)
				if errors.Is(err, session.ErrBusy) {
					return nil, errors.Join(saveErrors...)
				}
			}
		}
		i = end
	}
	return results, errors.Join(saveErrors...)
}
