package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/contextpack"
	"github.com/yyZe0122/yunmengze-agent/internal/providerconfig"
	"github.com/yyZe0122/yunmengze-agent/internal/session"
	"github.com/yyZe0122/yunmengze-agent/internal/skillcatalog"
	"github.com/yyZe0122/yunmengze-agent/internal/tools"
	"github.com/yyZe0122/yunmengze-agent/internal/version"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func (e *Engine) Run(ctx context.Context, id, input string, options RunOptions) (_ string, err error) {
	emit := options.Emit
	var emitMu sync.Mutex
	if emit != nil {
		options.Emit = func(event Event) { emitMu.Lock(); defer emitMu.Unlock(); emit(event) }
	}
	if strings.TrimSpace(input) == "" {
		return "", errors.New("message is required")
	}
	ctx, finish, err := e.beginRun(ctx)
	if err != nil {
		return "", err
	}
	defer finish()
	ctx, budget := newRunBudget(ctx, e.Config)
	defer func() {
		budget.finish()
		err = runBudgetError(ctx, err)
	}()
	return e.run(ctx, id, input, options, budget)
}

func (e *Engine) run(ctx context.Context, id, input string, options RunOptions, budget *runBudget) (string, error) {
	s, token, release, err := e.acquireAndRecover(ctx, id)
	if err != nil {
		return "", err
	}
	defer release()
	b, err := e.resolve(s.Model)
	if err != nil {
		return "", err
	}
	catalog, diagnostics := e.Skills(s.Workspace)
	for _, diagnostic := range diagnostics {
		options.emit(Event{Type: "info", Text: "Skill skipped: " + diagnostic.Error()})
	}
	registry := e.registry(s, options, catalog, budget)
	input, err = e.expand(input, catalog)
	if err != nil {
		return "", err
	}
	if _, err = e.store.AppendWithLease(ctx, id, token, providerapi.Message{Role: providerapi.RoleUser, Content: input}, providerapi.Usage{}); err != nil {
		return "", err
	}
	env := tools.Env{Workspace: s.Workspace, SessionID: id, ReadOnly: s.Mode == session.Plan, Child: s.ParentID != ""}
	defs := registry.Definitions(env)
	toolTokens := contextpack.EstimateTools(defs)
	inputWindow := contextpack.UsableWindow(b.config.ContextWindow, b.config.MaxTokens, 0)
	key := calibrationKey{b.config.ProviderID, b.config.ModelID, requestMain}
	if env.Child {
		key.kind = requestChild
	}
	prefix := e.prefix(s, catalog)
	var records []session.Record
	after := s.SummaryThrough
	last := ""
	overflowAttempted, retryingOverflow := false, false
	repeats := repeatWindow{limit: e.Config.RepeatLimit}
	if repeats.limit <= 0 {
		repeats.limit = providerconfig.DefaultRepeatLimit
	}
	needsSteering := false
	for {
		if err = ctx.Err(); err != nil {
			return last, err
		}
		for {
			select {
			case <-ctx.Done():
				return last, ctx.Err()
			case text, ok := <-options.Inbox:
				if !ok {
					options.Inbox = nil
					continue
				}
				text, err = e.expand(text, catalog)
				if err != nil {
					return last, err
				}
				if strings.TrimSpace(text) == "" {
					continue
				}
				if _, err = e.store.AppendWithLease(ctx, id, token, providerapi.Message{Role: providerapi.RoleUser, Content: text}, providerapi.Usage{}); err != nil {
					return last, err
				}
				needsSteering = false
				repeats.batches = repeats.batches[:0]
				options.emit(Event{Type: "steer", Text: text})
			default:
				goto collected
			}
		}
	collected:
		if needsSteering {
			return last, nil
		}
		if repeats.repeated(1) || repeats.repeated(2) {
			return last, fmt.Errorf("turn stopped after repeated tool batches (repeat_limit=%d); send another message to continue", repeats.limit)
		}
		next, err := e.store.Records(ctx, id, after)
		if err != nil {
			return last, err
		}
		records = append(records, next...)
		if len(next) > 0 {
			after = next[len(next)-1].ID
		}
		for len(records) > 0 && records[0].ID <= s.SummaryThrough {
			records = records[1:]
		}
		messages, historyStart := e.contextMessages(s, records, prefix, b.config)
		window := e.messageBudget(inputWindow, key, toolTokens)
		if window.Known && window.Tokens == 0 {
			return last, errors.New("output limit and tool definitions leave no input budget in the model context window")
		}
		// Compute floor(3*B/4) without overflowing a large window.
		threshold := window.Tokens/4*3 + window.Tokens%4*3/4
		if window.Known && !retryingOverflow && e.Config.CompactionEnabled() && contextpack.EstimateMessages(messages) > threshold {
			changed, compactErr := e.compactWithTail(ctx, &s, token, records, b, window.Tokens/3, "", options, budget)
			if cause := context.Cause(ctx); cause != nil {
				return last, cause
			}
			if errors.Is(compactErr, session.ErrBusy) || isRunLimit(compactErr) {
				return last, compactErr
			} else if compactErr != nil {
				options.emit(Event{Type: "info", Text: "Compaction failed: " + compactErr.Error()})
			} else if changed {
				for len(records) > 0 && records[0].ID <= s.SummaryThrough {
					records = records[1:]
				}
				messages, historyStart = e.contextMessages(s, records, prefix, b.config)
				options.emit(Event{Type: "info", Text: "Context compacted"})
			}
		}
		retryingOverflow = false
		packed := contextpack.Pack(messages, contextpack.PackOptions{Budget: window, HistoryStart: historyStart})
		if packed.OverBudget {
			return last, errors.New("current turn exceeds the model context window; use a model with a larger window")
		}
		if err := budget.claim(ctx); err != nil {
			return last, err
		}
		response, partial, streamErr := e.stream(ctx, b, providerapi.CompletionRequest{
			Model: b.config.ModelID, Messages: packed.Messages, Tools: defs, MaxOutputTokens: b.config.MaxTokens,
		}, options)
		if streamErr != nil {
			if partial.Content == "" && partial.Thinking == "" && !overflowAttempted && e.Config.CompactionEnabled() && providerapi.IsContextOverflow(streamErr) {
				overflowAttempted = true
				tailBudget := compactionTailBudget(window, records)
				changed, ce := e.compactWithTail(ctx, &s, token, records, b, tailBudget, "", options, budget)
				if cause := context.Cause(ctx); cause != nil {
					return last, cause
				}
				if errors.Is(ce, session.ErrBusy) || isRunLimit(ce) {
					return last, ce
				}
				if ce != nil {
					return partial.Content, errors.Join(streamErr, ce)
				}
				if changed {
					retryingOverflow = true
					continue
				}
			}
			if partial.Content != "" || partial.Thinking != "" {
				save, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				_, saveErr := e.store.AppendWithLease(save, id, token, providerapi.Message{Role: providerapi.RoleAssistant, Content: partial.Content, Thinking: partial.Thinking}, providerapi.Usage{})
				done()
				if saveErr != nil {
					return partial.Content, errors.Join(streamErr, saveErr)
				}
			}
			return partial.Content, streamErr
		}
		assistant := providerapi.Message{Role: providerapi.RoleAssistant, Content: response.Content, Thinking: response.Thinking}
		var terminalErr error
		switch response.Outcome {
		case providerapi.CompletionComplete:
			seen := map[string]bool{}
			for _, call := range response.ToolCalls {
				id := strings.TrimSpace(call.ID)
				if seen[id] {
					terminalErr = errors.New("provider returned duplicate tool call IDs")
					break
				}
				seen[id] = true
			}
		case providerapi.CompletionTruncated:
			terminalErr = fmt.Errorf("model reached its output limit (finish reason %q). Increase maxTokens or send a message to continue", response.FinishReason)
		default:
			if response.FinishReason == "" {
				terminalErr = errors.New("model response did not report a finish reason")
			} else {
				terminalErr = fmt.Errorf("model did not complete normally (finish reason %q)", response.FinishReason)
			}
		}
		if terminalErr == nil {
			assistant.ToolCalls, assistant.Replay = response.ToolCalls, response.Replay
			e.recordPromptUsage(key, packed.EstimateTokens+toolTokens, response.Usage)
		}
		if terminalErr == nil || assistant.Content != "" || assistant.Thinking != "" || response.Usage != (providerapi.Usage{}) {
			if _, saveErr := e.store.AppendWithLease(ctx, id, token, assistant, response.Usage); saveErr != nil {
				if terminalErr != nil {
					return response.Content, errors.Join(terminalErr, saveErr)
				}
				return last, saveErr
			}
			options.emit(Event{Type: "assistant_end"})
		}
		last = response.Content
		if terminalErr != nil {
			return last, terminalErr
		}
		results, err := e.executeTools(ctx, id, token, registry, env, assistant.ToolCalls, options)
		if err != nil {
			return last, err
		}
		if ctx.Err() != nil {
			return last, ctx.Err()
		}
		needsSteering = len(assistant.ToolCalls) == 0
		if !needsSteering {
			repeats.add(toolBatchSignature(assistant.ToolCalls, results))
		}
	}
}

func (e *Engine) prefix(s session.Session, catalog *skillcatalog.Catalog) string {
	prefix := fmt.Sprintf("YunmengZe %s is a local coding agent. Complete the user's task using the available tools. Tool errors are observations; use them to correct your next step.\nMode: %s. Workspace: %s. Model: %s.\n", version.Version, s.Mode, s.Workspace, s.Model)
	if s.Mode == session.Plan {
		prefix += "Plan mode is read-only. Inspect and explain; do not try to bypass unavailable tools.\n"
	} else {
		prefix += "Agent tools execute directly without approval prompts. Work within the user's request.\n"
	}
	prefix += providerconfig.OverlayAgents(e.ConfigDir, s.Workspace)
	skills := catalog.Skills()
	if len(skills) > 0 {
		prefix += "\nAvailable skills (load with skill_view):\n"
		for _, sk := range skills {
			prefix += sk.ID + ": " + sk.Description + "\n"
		}
	}
	if e.Config.TaskEnabled() && s.ParentID == "" {
		prefix += "\nUse task only when substantial independent work benefits from delegation. Set independent only for tasks with no dependencies and no overlapping files; never delegate routine small edits. The parent integrates results.\n"
	}
	prefix += "\nUTC date: " + time.Now().UTC().Format("2006-01-02")
	return prefix
}

func (e *Engine) messages(s session.Session, records []session.Record, prefix string, model providerconfig.Resolved) []providerapi.Message {
	messages, _ := e.contextMessages(s, records, prefix, model)
	return messages
}

// contextMessages returns the provider view and the start of its stored history.
func (e *Engine) contextMessages(s session.Session, records []session.Record, prefix string, model providerconfig.Resolved) ([]providerapi.Message, int) {
	out := []providerapi.Message{{Role: providerapi.RoleSystem, Content: prefix}}
	replayProtocol := string(model.Protocol)
	switch model.Protocol {
	case providerconfig.ProtocolAnthropicMessages:
		replayProtocol = "anthropic"
	case providerconfig.ProtocolGeminiGenerate:
		replayProtocol = "gemini"
	}
	replayProvider := model.ProviderID + "/" + replayProtocol
	native := model.Protocol == providerconfig.ProtocolOpenAIResponses && s.SummaryReplay != nil && s.SummaryReplay.Provider == replayProvider && s.SummaryReplay.Model == model.ModelID
	if native {
		out = append(out, providerapi.Message{Role: providerapi.RoleAssistant, Replay: s.SummaryReplay})
	}
	if !native && s.Summary != "" {
		out = append(out, providerapi.Message{Role: providerapi.RoleSystem, Content: "Earlier conversation summary:\n" + s.Summary})
	}
	if !native && len(records) > 0 && records[0].Message.Role != providerapi.RoleUser {
		out = append(out, providerapi.Message{Role: providerapi.RoleUser, Content: "Continue the current task described in the summary, observing all user constraints."})
	}
	historyStart := len(out)
	for _, r := range records {
		msg := r.Message
		if msg.Replay != nil && !providerapi.HasReplayContent(msg.Replay) {
			msg.Replay = nil
		}
		if msg.Role == providerapi.RoleAssistant && msg.Content == "" && len(msg.ToolCalls) == 0 &&
			msg.ReplayFor(replayProvider, model.ModelID) == nil {
			continue
		}
		out = append(out, msg)
	}
	return out, historyStart
}
