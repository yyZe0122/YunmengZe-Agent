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

func (e *Engine) Run(ctx context.Context, id, input string, options RunOptions) (string, error) {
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
	ctx, token, release, err := e.acquireSession(ctx, id)
	if err != nil {
		return "", err
	}
	defer release()
	s, err := e.store.Get(ctx, id)
	if err != nil {
		return "", err
	}
	if err = e.recoverToolResults(ctx, s, token); err != nil {
		return "", err
	}
	b, err := e.resolve(s.Model)
	if err != nil {
		return "", err
	}
	catalog, diagnostics := e.Skills(s.Workspace)
	for _, diagnostic := range diagnostics {
		options.emit(Event{Type: "info", Text: "Skill skipped: " + diagnostic.Error()})
	}
	registry, err := e.registry(s, options, catalog)
	if err != nil {
		return "", err
	}
	userText := input
	input, err = e.expand(input, catalog)
	if err != nil {
		return "", err
	}
	var original *string
	if s.ParentID == "" && s.Mode == session.Agent && !strings.HasPrefix(userText, "/") {
		original = &userText
	}
	if _, err = e.store.AppendWithLease(ctx, id, token, providerapi.Message{Role: providerapi.RoleUser, Content: input, UserText: original}, providerapi.Usage{}); err != nil {
		return "", err
	}
	env := tools.Env{Workspace: s.Workspace, SessionID: id, ReadOnly: s.Mode == session.Plan, Child: s.ParentID != ""}
	defs := registry.Definitions(env)
	e.RefreshMemory(s.ID)
	prefix := e.prefix(ctx, s, catalog)
	var records []session.Record
	after := s.SummaryThrough
	last := ""
	overflowRetried := false
	for step := 0; ; step++ {
		if err = ctx.Err(); err != nil {
			return last, err
		}
		if e.Config.MaxIterations > 0 && step >= e.Config.MaxIterations {
			return last, fmt.Errorf("turn reached max_iterations=%d; send another message to continue", e.Config.MaxIterations)
		}
		for {
			select {
			case text, ok := <-options.Inbox:
				if !ok {
					options.Inbox = nil
					continue
				}
				if strings.TrimSpace(text) != "" {
					rawText := text
					text, err = e.expand(text, catalog)
					if err != nil {
						return last, err
					}
					var original *string
					if s.ParentID == "" && s.Mode == session.Agent && !strings.HasPrefix(rawText, "/") {
						original = &rawText
					}
					if _, err = e.store.AppendWithLease(ctx, id, token, providerapi.Message{Role: providerapi.RoleUser, Content: text, UserText: original}, providerapi.Usage{}); err != nil {
						return last, err
					}
					options.emit(Event{Type: "steer", Text: text})
				}
			default:
				goto collected
			}
		}
	collected:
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
		messages := e.messages(s, records, prefix, b.config)
		budget := contextpack.UsableWindow(b.config.ContextWindow, b.config.MaxTokens, 0) - contextpack.EstimateTools(defs)
		if budget <= 0 {
			return last, errors.New("tool definitions exceed the model context window")
		}
		if e.Config.CompactionEnabled() && contextpack.EstimateMessages(messages) > budget*3/4 {
			if changed, compactErr := e.compact(ctx, &s, token, records, "", options); errors.Is(compactErr, session.ErrBusy) {
				return last, compactErr
			} else if compactErr != nil {
				options.emit(Event{Type: "info", Text: "Compaction failed: " + compactErr.Error()})
			} else if changed {
				for len(records) > 0 && records[0].ID <= s.SummaryThrough {
					records = records[1:]
				}
				messages = e.messages(s, records, prefix, b.config)
				options.emit(Event{Type: "info", Text: "Context compacted"})
			}
		}
		packed := contextpack.Pack(messages, contextpack.PackOptions{Budget: budget})
		if packed.OverBudget {
			return last, errors.New("current turn exceeds the model context window; use a model with a larger window")
		}
		response, partial, streamErr := e.stream(ctx, b, providerapi.CompletionRequest{Model: b.config.ModelID, Messages: packed.Messages, Tools: defs}, options)
		if streamErr != nil {
			if partial.Content == "" && partial.Thinking == "" && !overflowRetried && e.Config.CompactionEnabled() && providerapi.IsContextOverflow(streamErr) {
				overflowRetried = true
				if changed, ce := e.compact(ctx, &s, token, records, "", options); errors.Is(ce, session.ErrBusy) {
					return last, ce
				} else if ce == nil && changed {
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
		if err = e.executeTools(ctx, id, token, registry, env, assistant.ToolCalls, options); err != nil {
			return last, err
		}
		if ctx.Err() != nil {
			return last, ctx.Err()
		}
		if len(assistant.ToolCalls) == 0 {
			if options.Inbox != nil && len(options.Inbox) > 0 {
				continue
			}
			e.curateMemory(ctx, s, options)
			return last, nil
		}
	}
}

func (e *Engine) prefix(ctx context.Context, s session.Session, catalog *skillcatalog.Catalog) string {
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
	prefix += e.memoryBlock(ctx, s.ID)
	if e.Config.TaskEnabled() && s.ParentID == "" {
		prefix += "\nUse task only when substantial independent work benefits from delegation. Set independent only for tasks with no dependencies and no overlapping files; never delegate routine small edits. The parent integrates results.\n"
	}
	prefix += "\nUTC date: " + time.Now().UTC().Format("2006-01-02")
	return prefix
}
func (e *Engine) messages(s session.Session, records []session.Record, prefix string, model providerconfig.Resolved) []providerapi.Message {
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
	for _, r := range records {
		if r.Message.Role == providerapi.RoleAssistant && r.Message.Content == "" && len(r.Message.ToolCalls) == 0 {
			if r.Message.ReplayFor(replayProvider, model.ModelID) == nil || !providerapi.HasReplayContent(r.Message.Replay) {
				// Keep the stored record and skip an empty assistant request message.
				continue
			}
		}
		out = append(out, r.Message)
	}
	return out
}
