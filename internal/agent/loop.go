package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/yyZe0122/starscode/v2/internal/contextpack"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/tools"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

var errMessageRequired = errors.New("message is required")

func (e *Engine) Run(ctx context.Context, id, input string, options RunOptions) (_ string, err error) {
	emit := options.Emit
	var emitMu sync.Mutex
	if emit != nil {
		options.Emit = func(event Event) { emitMu.Lock(); defer emitMu.Unlock(); emit(event) }
	}
	if strings.TrimSpace(input) == "" {
		return "", errMessageRequired
	}
	ctx, finish, err := e.beginRun(ctx)
	if err != nil {
		return "", err
	}
	defer finish()
	ctx, budget := newRunBudget(ctx, e.Config)
	defer func() { err = budget.finish(ctx, err) }()
	defer observeTaskCancellation(ctx, options.Tasks)()
	budget.bindTaskHooks(options.Tasks, true)
	text, err := e.run(ctx, id, input, options, budget)
	if options.Tasks.Cancel != nil {
		budget.expire()
		if cause := context.Cause(ctx); cause != nil {
			options.Tasks.Cancel(driver.Cancellation{At: cancellationTime(ctx), Cause: cause})
		}
	}
	return text, err
}

func (e *Engine) run(ctx context.Context, id, input string, options RunOptions, budget *runBudget) (_ string, err error) {
	token, release, err := e.acquireSession(ctx, id)
	if err != nil {
		if options.taskParentID != "" && errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("private task session %s is missing: %w", id, err)
		}
		return "", err
	}
	var startedTask bool
	defer func() {
		if releaseErr := release(); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
		if startedTask && options.taskEnd != nil {
			options.taskEnd(runContextError(ctx, err))
		}
	}()
	s, err := e.store.Get(ctx, id)
	if err != nil {
		return "", err
	}
	if options.taskParentID != "" {
		if s.ParentID != options.taskParentID || s.Workspace != options.taskWorkspace {
			return "", driver.TaskParentMismatch
		}
		selected := options.Selection
		if s.Kind != selected.Role || (s.Mode == session.Plan && selected.Mode != driver.Plan) {
			return "", driver.BindingMismatch
		}
		if s.Model != selected.Model {
			b, err := e.resolve(s.Model)
			if err != nil || b.config.SelectionRef != selected.Model {
				return "", driver.BindingMismatch
			}
		}
	}
	permission := providerconfig.EffectPermissions(e.Config, e.mcp)
	if selected := options.Selection; selected != nil {
		// The tree event is the binding. Apply it only to this leased run.
		s.Mode, s.Model, s.Kind = session.Mode(selected.Mode), selected.Model, selected.Role
		permission &= selected.Permission
	} else if depth, _ := e.Config.TaskLimits(); depth == 0 {
		permission &^= driver.Task
	}
	if s.Kind == driver.RoleExplore {
		s.Mode = session.Plan
	}
	if s.Mode == session.Plan {
		permission &^= driver.MutatingEffects
	}
	if options.worktree != nil {
		permission &^= driver.WorktreeForbiddenEffects
	}
	if s.ParentID != "" && (options.Tasks.Dispatch == nil || options.taskParentID == "") {
		permission &^= driver.Task
	}
	b, err := e.resolve(s.Model)
	if err != nil {
		return "", err
	}
	rules := options.Rules
	if rules == nil {
		role := s.Kind
		if role == "" {
			role = driver.RoleGeneral
		}
		resolved, err := providerconfig.ResolveRules(e.ConfigDir, s.Workspace, driver.Selection{
			Driver: driver.NativeID, Provider: b.config.ProviderID, Model: b.config.SelectionRef, Role: role,
		})
		if err != nil {
			return "", err
		}
		rules = &resolved
	}
	confirmRules := options.RulesApplied
	if options.taskStart != nil {
		if err := runExpiry(ctx); err != nil {
			return "", err
		}
		confirmRules, err = options.taskStart()
		if err != nil {
			return "", err
		}
		startedTask = true
	}
	catalog, diagnostics := e.skills(s.Workspace, options.worktree)
	for _, diagnostic := range diagnostics {
		options.emit(Event{Type: "info", Text: "Skill skipped: " + diagnostic.Error()})
	}
	input, err = e.expandInput(input, catalog)
	if err != nil {
		return "", err
	}
	if input == "" {
		return "", errMessageRequired
	}
	firstHandoff := options.Handoff != nil
	if firstHandoff {
		if s.ParentID != "" || options.HandoffApplied == nil || options.Handoff.Bytes() == 0 {
			return "", driver.InvalidHandoff
		}
		input = options.Handoff.UserMessage(input)
	}
	if err := e.recoverToolResults(ctx, s, token); err != nil {
		return "", err
	}
	registry := e.registry(s, options, catalog, budget)
	if _, err = e.store.AppendWithLease(ctx, id, token, providerapi.Message{Role: providerapi.RoleUser, Content: input}, providerapi.Usage{}); err != nil {
		return "", err
	}
	env := tools.Env{Workspace: s.Workspace, SessionID: id, ReadOnly: s.Mode == session.Plan, Child: s.ParentID != "", Permission: &permission, Worktree: options.worktree}
	defs := registry.Definitions(env)
	toolTokens := contextpack.EstimateTools(defs)
	inputWindow := contextpack.UsableWindow(b.config.ContextWindow, b.config.MaxTokens, 0)
	system := systemMessages(s, catalog, skillCatalogBudget(inputWindow, toolTokens), rules.Text, permission)
	if options.worktree != nil {
		system[1].Content += "\nThis task uses an isolated worktree. Use workspace-relative file paths. Shell and MCP are unavailable."
	}
	key := calibrationKey{b.config.ProviderID, b.config.ModelID, requestMain}
	if env.Child {
		key.kind = requestChild
	}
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
		if err = runExpiry(ctx); err != nil {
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
				text, err = e.expandInput(text, catalog)
				if err != nil {
					return last, err
				}
				if text == "" {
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
			return last, runExpiry(ctx)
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
		messages, historyStart := appendHistory(system, s, records, b.config)
		window := e.messageBudget(inputWindow, key, toolTokens)
		if firstHandoff && window.Known && contextpack.EstimateMessages(messages) > window.Tokens {
			return last, driver.HandoffContextOverflow
		}
		if window.Known && window.Tokens == 0 {
			return last, errors.New("output limit and tool definitions leave no input budget in the model context window")
		}
		// Compute floor(3*B/4) without overflowing a large window.
		threshold := window.Tokens/4*3 + window.Tokens%4*3/4
		if !firstHandoff && window.Known && !retryingOverflow && e.Config.CompactionEnabled() && contextpack.EstimateMessages(messages) > threshold {
			changed, compactErr := e.compactWithTail(ctx, &s, token, records, b, window.Tokens/3, "", options, budget)
			if runExpired(ctx) {
				return last, compactErr
			}
			if errors.Is(compactErr, session.ErrBusy) || isRunLimit(compactErr) {
				return last, compactErr
			} else if compactErr != nil {
				options.emit(Event{Type: "info", Text: "Compaction failed: " + compactErr.Error()})
			} else if changed {
				for len(records) > 0 && records[0].ID <= s.SummaryThrough {
					records = records[1:]
				}
				messages, historyStart = appendHistory(system, s, records, b.config)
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
		request := providerapi.CompletionRequest{
			Model: b.config.ModelID, Messages: packed.Messages, Tools: defs, MaxOutputTokens: b.config.MaxTokens,
		}
		if confirmRules != nil && rules.Text != "" {
			if err := runExpiry(ctx); err != nil {
				return last, err
			}
			if err := confirmRules(rules.SHA256()); err != nil {
				return last, err
			}
			confirmRules = nil
		}
		if firstHandoff {
			if err := runExpiry(ctx); err != nil {
				return last, err
			}
			if err := options.HandoffApplied(options.Handoff.SHA256()); err != nil {
				return last, err
			}
		}
		response, partial, streamErr := e.stream(ctx, b, request, options)
		if streamErr != nil {
			if !firstHandoff && partial.Content == "" && partial.Thinking == "" && !overflowAttempted && e.Config.CompactionEnabled() && providerapi.IsContextOverflow(streamErr) && !runExpired(ctx) {
				overflowAttempted = true
				tailBudget := compactionTailBudget(window, records)
				changed, ce := e.compactWithTail(ctx, &s, token, records, b, tailBudget, "", options, budget)
				if runExpired(ctx) {
					return last, errors.Join(streamErr, ce)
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
				message := providerapi.Message{Role: providerapi.RoleAssistant, Content: partial.Content, Thinking: partial.Thinking}
				if err := e.saveResult(ctx, id, token, message, partial.Usage); err != nil {
					streamErr = errors.Join(streamErr, fmt.Errorf("save partial response: %w", err))
				}
			}
			return partial.Content, streamErr
		}
		firstHandoff = false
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
			if saveErr := e.saveResult(ctx, id, token, assistant, response.Usage); saveErr != nil {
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
		// A committed terminal response still needs its undispatched results
		// when the deadline passed during the append.
		expiry := runExpiry(ctx)
		results, err := e.executeTools(ctx, id, token, registry, env, assistant.ToolCalls, options)
		if err != nil {
			return last, err
		}
		if expiry != nil {
			return last, expiry
		}
		if err := runExpiry(ctx); err != nil {
			return last, err
		}
		needsSteering = len(assistant.ToolCalls) == 0
		if !needsSteering {
			repeats.add(toolBatchSignature(assistant.ToolCalls, results))
		}
	}
}
