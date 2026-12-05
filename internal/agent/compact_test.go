package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/contextpack"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/tools"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

type textCompactionProvider struct {
	runTestProvider
	summarize func(context.Context, providerapi.CompletionRequest) (providerapi.CompletionResponse, error)
}

func (p textCompactionProvider) Complete(ctx context.Context, req providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
	return p.summarize(ctx, req)
}

type nativeCompactionProvider struct {
	providerapi.Provider
	compact func(context.Context, providerapi.CompletionRequest, string) (*providerapi.Replay, error)
	usage   providerapi.Usage
}

func (p nativeCompactionProvider) Compact(ctx context.Context, req providerapi.CompletionRequest, focus string) (*providerapi.Replay, providerapi.Usage, error) {
	replay, err := p.compact(ctx, req, focus)
	return replay, p.usage, err
}

func summaryResponse(content string) providerapi.CompletionResponse {
	return providerapi.CompletionResponse{Content: content, Outcome: providerapi.CompletionComplete}
}

func capturedSummary(request *providerapi.CompletionRequest) textCompactionProvider {
	return textCompactionProvider{summarize: func(_ context.Context, req providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
		*request = req
		return summaryResponse("new summary"), nil
	}}
}

func compactionBinding(p providerapi.Provider) binding {
	b := runBinding(p)
	b.config.ContextWindow, b.config.MaxTokens = 8192, 1024
	return b
}

func setCompactModel(e *Engine, p providerapi.Provider, window, output int64) {
	b := runBinding(p)
	b.config.ModelID, b.config.ContextWindow, b.config.MaxTokens = "summary-model", window, output
	e.Roles = map[string]string{providerconfig.RoleCompact: "test/summary"}
	e.providers["test/summary"] = b
}

func summaryPromptRecords(t *testing.T, request providerapi.CompletionRequest, previous, focus string) []providerapi.Message {
	t.Helper()
	if len(request.Messages) != 2 || request.Messages[0].Role != providerapi.RoleSystem || request.Messages[1].Role != providerapi.RoleUser {
		t.Fatalf("invalid summary request: %+v", request)
	}
	body := request.Messages[1].Content
	raw, hasPrevious := strings.CutPrefix(body, "Previous summary:\n"+previous+"\nConversation:\n")
	raw, hasFocus := strings.CutSuffix(raw, "\nFocus:\n"+focus)
	var messages []providerapi.Message
	if !hasPrevious || !hasFocus || json.Unmarshal([]byte(raw), &messages) != nil {
		t.Fatalf("summary request lost the previous summary, focus or conversation: %q", body)
	}
	return messages
}

func TestTextCompactKeepsLargestContinuousPrefix(t *testing.T) {
	var request providerapi.CompletionRequest
	engine, s := newTestEngine(t, compactionBinding(runTestProvider{}))
	setCompactModel(engine, capturedSummary(&request), 6144, 2048)
	const previous = "Previous decision: retain /old/path in full."
	const focus = "请保留 \"这个路径\"\n并检查失败原因"
	s = seedCompactionSummary(t, engine, s, previous, oldCompactionReplay())
	a := providerapi.Message{Role: providerapi.RoleAssistant, Content: "A: 中文 \"路径\"\n<done>", Thinking: "visible reasoning", Replay: oldCompactionReplay()}
	aID := appendTestMessage(t, engine, s.ID, a)
	bID := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("B", 12000)})
	cID := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "C: after the large record"})
	tailID := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("tail", 2500)})

	if err := engine.Compact(t.Context(), s.ID, focus); err != nil {
		t.Fatal(err)
	}
	a.Replay = nil
	if got := summaryPromptRecords(t, request, previous, focus); !reflect.DeepEqual(got, []providerapi.Message{a}) {
		t.Fatalf("summary prefix = %+v", got)
	}
	if request.Model != "summary-model" || request.MaxOutputTokens != 2048 || contextpack.EstimateMessages(request.Messages) > 3072 {
		t.Fatalf("summary model = %q, output = %d, estimated input = %d", request.Model, request.MaxOutputTokens, contextpack.EstimateMessages(request.Messages))
	}
	saved := readCompactionSession(t, engine, s.ID)
	assertCompactionState(t, saved, session.Session{Summary: "new summary", SummaryThrough: aID})
	rest, err := engine.store.Records(t.Context(), s.ID, saved.SummaryThrough)
	if err != nil || len(rest) != 3 || rest[0].ID != bID || rest[1].ID != cID || rest[2].ID != tailID {
		t.Fatalf("records after summary anchor = %d, error = %v", len(rest), err)
	}
	if original := sessionRecords(t, engine, s.ID)[1].Message; !reflect.DeepEqual(original.Replay, oldCompactionReplay()) {
		t.Fatalf("original replay changed: %+v", original.Replay)
	}
}

func TestTextCompactIncludesExactRequestAndOutputInBudget(t *testing.T) {
	const old, focus = "既有摘要", "保留 \"引号\"\n第二行"
	const output = 1536
	head := []providerapi.Message{
		{Role: providerapi.RoleUser, Content: "A"},
		{Role: providerapi.RoleAssistant, Content: strings.Repeat("\"\\<\n中", 650)},
	}
	raw, err := json.Marshal(head)
	if err != nil {
		t.Fatal(err)
	}
	input := contextpack.EstimateMessages([]providerapi.Message{
		{Role: providerapi.RoleSystem, Content: summaryInstruction},
		{Role: providerapi.RoleUser, Content: "Previous summary:\n" + old + "\nConversation:\n" + string(raw) + "\nFocus:\n" + focus},
	})
	for _, test := range []struct {
		name  string
		extra int64
		want  int
	}{
		{"exact", 0, 2},
		{"one token short", -1, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var request providerapi.CompletionRequest
			engine, s := newMemoryTestEngine(t, compactionBinding(runTestProvider{}))
			wantInput := input + test.extra
			window := output + wantInput + min(output, wantInput/3)
			setCompactModel(engine, capturedSummary(&request), window, output)
			s = seedCompactionSummary(t, engine, s, old, oldCompactionReplay())
			for _, m := range head {
				appendTestMessage(t, engine, s.ID, m)
			}
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("tail", 2500)})
			if err := engine.Compact(t.Context(), s.ID, focus); err != nil {
				t.Fatal(err)
			}
			if got := summaryPromptRecords(t, request, old, focus); !reflect.DeepEqual(got, head[:test.want]) {
				t.Fatalf("summary contains %d records, want %d", len(got), test.want)
			}
			actual := contextpack.EstimateMessages(request.Messages)
			if request.MaxOutputTokens != output || actual > input+test.extra || (test.extra == 0 && actual != input) {
				t.Fatalf("estimated input = %d, input limit = %d, output = %d", actual, input+test.extra, request.MaxOutputTokens)
			}
			assertCompactionState(t, readCompactionSession(t, engine, s.ID),
				session.Session{Summary: "new summary", SummaryThrough: s.SummaryThrough + int64(test.want)})
		})
	}
}

func TestTextCompactUsesResolvedOutputLimit(t *testing.T) {
	for _, tc := range []struct {
		window, configured, output int64
		first                      string
	}{
		{1024, 768, 768, "first question"},
		{4500, 4096, 2048, strings.Repeat("old ", 400)},
		{3072, 0, 2048, "first question"},
	} {
		t.Run(fmt.Sprint(tc.configured), func(t *testing.T) {
			var request providerapi.CompletionRequest
			main := compactionBinding(runTestProvider{})
			main.config.ContextWindow, main.config.MaxTokens = 1024, 768
			engine, s := newMemoryTestEngine(t, main)
			setCompactModel(engine, capturedSummary(&request), tc.window, tc.configured)
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: tc.first})
			through := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "old answer"})
			// A manual compaction uses 192/3 tokens for the tail of the main model.
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("tail", 64)})
			if err := engine.Compact(t.Context(), s.ID, ""); err != nil {
				t.Fatal(err)
			}
			limit := contextpack.UsableWindow(tc.window, tc.output, 0).Tokens
			if got := summaryPromptRecords(t, request, "", ""); len(got) != 2 || request.MaxOutputTokens != tc.output || contextpack.EstimateMessages(request.Messages) > limit {
				t.Fatalf("summary records = %d, output limit = %d, input estimate = %d (limit %d)", len(got), request.MaxOutputTokens, contextpack.EstimateMessages(request.Messages), limit)
			}
			assertCompactionState(t, readCompactionSession(t, engine, s.ID), session.Session{Summary: "new summary", SummaryThrough: through})
		})
	}
}

func TestTextCompactCalibratesFromFinalPromptAndKeepsMainMultiplier(t *testing.T) {
	main := compactionBinding(runTestProvider{})
	main.config.ModelID = "summary-model" // Both request kinds use the same provider and model IDs.
	engine, s := newMemoryTestEngine(t, main)
	mainKey := calibrationKey{main.config.ProviderID, main.config.ModelID, requestMain}
	textKey := mainKey
	textKey.kind = requestCompactText
	engine.recordPromptUsage(mainKey, 100, providerapi.Usage{InputTokens: 200})
	calls := 0
	var wantRatio promptRatio
	setCompactModel(engine, textCompactionProvider{summarize: func(_ context.Context, req providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
		calls++
		got := summaryPromptRecords(t, req, "", "")
		if calls > 2 || len(got) != 3-calls || got[0].Content != "first" {
			t.Fatalf("summary request %d contains %d records", calls, len(got))
		}
		result := summaryResponse("new summary")
		if calls == 1 {
			estimate := contextpack.EstimateMessages(req.Messages)
			input := providerapi.TokenCount(estimate)
			result.Usage = providerapi.Usage{InputTokens: input, CacheReadTokens: input / 2, TotalTokens: input * 4}
			wantRatio = promptRatio{estimate, int64(result.Usage.PromptTokens())}
		} else {
			result.Usage = providerapi.Usage{TotalTokens: 50_000}
		}
		return result, nil
	}}, 3072, 2048)
	next, err := engine.NewSession(t.Context(), s.Mode, s.Model)
	if err != nil {
		t.Fatal(err)
	}
	for _, current := range []session.Session{s, next} {
		first := appendTestMessage(t, engine, current.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "first"})
		second := appendTestMessage(t, engine, current.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: strings.Repeat("B", 2000)})
		appendTestMessage(t, engine, current.ID, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("tail", 2500)})
		if err := engine.Compact(t.Context(), current.ID, ""); err != nil {
			t.Fatal(err)
		}
		through := first
		if current.ID == s.ID {
			through = second
		}
		assertCompactionState(t, readCompactionSession(t, engine, current.ID), session.Session{Summary: "new summary", SummaryThrough: through})
		if got := engine.promptRatio(textKey); got != wantRatio {
			t.Fatalf("text ratio = %+v, want %+v", got, wantRatio)
		}
	}
	if got := engine.promptRatio(mainKey); calls != 2 || got != (promptRatio{1, 2}) {
		t.Fatalf("summary requests = %d, main ratio = %+v", calls, got)
	}
}

func TestTextCompactKeepsToolBatchesAtomic(t *testing.T) {
	a := providerapi.Message{Role: providerapi.RoleUser, Content: "before tool batch"}
	calls := providerapi.Message{Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{questionCall("one"), questionCall("two")}}
	two := providerapi.Message{Role: providerapi.RoleTool, ToolCallID: "two", Content: strings.Repeat("2", 6000)}
	one := providerapi.Message{Role: providerapi.RoleTool, ToolCallID: "one", Content: "first call result"}
	orphan := providerapi.Message{Role: providerapi.RoleTool, ToolCallID: "stray", Content: "unmatched result"}
	for _, test := range []struct {
		name      string
		history   []providerapi.Message
		cut, want int
		window    int64
	}{
		{"cut after assistant", []providerapi.Message{a, calls, two, one}, 2, 1, 8192},
		{"cut after first result", []providerapi.Message{a, calls, two, one}, 3, 1, 8192},
		{"cut after whole batch", []providerapi.Message{a, calls, two, one}, 4, 4, 8192},
		{"missing result", []providerapi.Message{a, calls, two}, 3, 1, 8192},
		{"orphan before batch completes", []providerapi.Message{a, calls, orphan, two, one}, 5, 1, 8192},
		{"orphan after complete batch", []providerapi.Message{a, calls, two, one, orphan}, 5, 4, 8192},
		{"batch over budget", []providerapi.Message{a, calls, two, one}, 4, 1, 3072},
	} {
		t.Run(test.name, func(t *testing.T) {
			var request providerapi.CompletionRequest
			engine, s := newMemoryTestEngine(t, compactionBinding(runTestProvider{}))
			setCompactModel(engine, capturedSummary(&request), test.window, 2048)
			for _, m := range test.history {
				appendTestMessage(t, engine, s.ID, m)
			}
			// Make the nominal tail reach its token target at the given record boundary.
			tailTokens := 2048 - contextpack.EstimateMessages(test.history[test.cut:]) - contextpack.PerMessageOverhead
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("t", int(tailTokens*4))})
			if err := engine.Compact(t.Context(), s.ID, ""); err != nil {
				t.Fatal(err)
			}
			if got := summaryPromptRecords(t, request, "", ""); !reflect.DeepEqual(got, test.history[:test.want]) {
				t.Fatalf("summary contains %d records, want %d", len(got), test.want)
			}
			assertCompactionState(t, readCompactionSession(t, engine, s.ID), session.Session{Summary: "new summary", SummaryThrough: int64(test.want)})
		})
	}
}

func TestTextCompactPairsRecoveredToolResult(t *testing.T) {
	var request providerapi.CompletionRequest
	engine, s := newTestEngine(t, compactionBinding(capturedSummary(&request)))
	first, second := questionCall("first"), questionCall("second")
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "start"})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{first, second}})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleTool, ToolCallID: second.ID, Content: "recorded"})
	s, token, records, release := lockCompactionHistory(t, engine, s.ID)
	defer release()
	if len(records) != 4 {
		t.Fatalf("recovered records = %d", len(records))
	}
	assertUnknownToolResult(t, records[3].Message, first)
	_, err := engine.store.AppendWithLease(t.Context(), s.ID, token, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("tail", 2500)}, providerapi.Usage{})
	if err != nil {
		t.Fatal(err)
	}
	records = sessionRecords(t, engine, s.ID)
	if changed, err := engine.compact(t.Context(), &s, token, records, "", RunOptions{}, nil); !changed || err != nil {
		t.Fatalf("compact = %t, %v", changed, err)
	}
	got := summaryPromptRecords(t, request, "", "")
	if len(got) != 4 || got[2].ToolCallID != second.ID {
		t.Fatalf("archived tool batch = %+v", got)
	}
	assertUnknownToolResult(t, got[3], first)
	assertCompactionState(t, s, session.Session{Summary: "new summary", SummaryThrough: records[3].ID})
	assertCompactionState(t, readCompactionSession(t, engine, s.ID), s)
}

func TestTextCompactSkipsEmptyAndRetainedHistory(t *testing.T) {
	for _, count := range []int{0, 2, 3} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			p := textCompactionProvider{summarize: func(context.Context, providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
				t.Fatal("unexpected summary request")
				return providerapi.CompletionResponse{}, nil
			}}
			engine, s := newTestEngine(t, runBinding(p))
			s = seedCompactionSummary(t, engine, s, "old text summary", oldCompactionReplay())
			for range count {
				appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "short"})
			}
			assertSkippedCompaction(t, engine, s, "focus")
		})
	}
}

func TestTextCompactDoesNotCallOrChargeWhenPromptCannotFit(t *testing.T) {
	for _, test := range []struct {
		name, old, focus, first, want string
		window                        int64
	}{
		{"fixed prompt", strings.Repeat("旧", 950), strings.Repeat("点", 150), "short", "previous summary and focus", 3456},
		{"hard zero", "old", "focus", "short", "previous summary and focus", 2048},
		{"first record", "old", "focus", strings.Repeat("large", 1600), "first compaction record", 4096},
		{"small window", "old", "focus", strings.Repeat("a", 2100), "first compaction record", 2560},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine, s := newTestEngine(t, compactionBinding(runTestProvider{}))
			p := textCompactionProvider{summarize: func(context.Context, providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
				t.Fatal("unsendable prompt reached Complete")
				return providerapi.CompletionResponse{}, nil
			}}
			setCompactModel(engine, p, test.window, 2048)
			s = seedCompactionSummary(t, engine, s, test.old, oldCompactionReplay())
			addCompactionCandidates(t, engine, s.ID, test.first)
			before, token, records, release := lockCompactionHistory(t, engine, s.ID)
			defer release()
			actual := before
			ctx, budget := newRunBudget(t.Context(), providerconfig.ChatConfig{MaxIterations: 1})
			defer budget.finish(ctx, nil)
			if changed, err := engine.compact(ctx, &actual, token, records, test.focus, RunOptions{}, budget); changed || err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("compact = %t, %v", changed, err)
			}
			if err := budget.claim(ctx); err != nil {
				t.Fatalf("preflight charged a step: %v", err)
			}
			assertCompactionState(t, actual, before)
			assertCompactionState(t, readCompactionSession(t, engine, s.ID), before)
		})
	}
}

func TestTextCompactPreservesOldSummaryOnFailure(t *testing.T) {
	overflow := errors.New("context_length_exceeded")
	for _, test := range []struct {
		name                 string
		result               providerapi.CompletionResponse
		providerErr, wantErr error
		wantText             string
	}{
		{name: "truncated", result: providerapi.CompletionResponse{Content: "partial", Outcome: providerapi.CompletionTruncated, FinishReason: "length"}, wantText: "length"},
		{name: "refusal", result: providerapi.CompletionResponse{Content: "declined", FinishReason: "refusal"}, wantText: "refusal"},
		{name: "unknown terminal", result: providerapi.CompletionResponse{Content: "draft", FinishReason: "unknown"}, wantText: "unknown"},
		{name: "blank", result: summaryResponse(" \n\t\u3000"), wantText: "empty compaction summary"},
		{name: "provider overflow", providerErr: overflow, wantErr: overflow},
		{name: "late canceled result", result: summaryResponse("too late"), wantErr: context.Canceled},
		{name: "stale token", result: summaryResponse("not the owner"), wantErr: session.ErrBusy},
		{name: "store write failed", result: summaryResponse("unsaved"), wantErr: os.ErrNotExist, wantText: "save compaction summary"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var before, actual session.Session
			var engine *Engine
			var token string
			var replacement string
			calls := 0
			restoreLog := func() {}
			p := textCompactionProvider{summarize: func(context.Context, providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
				calls++
				switch test.name {
				case "late canceled result":
					cancel()
				case "stale token":
					if err := engine.store.Release(t.Context(), before.ID, token); err != nil {
						t.Fatal(err)
					}
					var err error
					replacement, err = engine.store.Acquire(t.Context(), before.ID)
					if err != nil {
						t.Fatal(err)
					}
				case "store write failed":
					restoreLog = moveCompactionLog(t, engine)
				}
				return test.result, test.providerErr
			}}
			engine, before = newTestEngine(t, compactionBinding(p))
			before = seedCompactionSummary(t, engine, before, "old full summary", oldCompactionReplay())
			addCompactionCandidates(t, engine, before.ID, "eligible")
			_, lease, records, release := lockCompactionHistory(t, engine, before.ID)
			token = lease
			defer release()
			actual = before
			changed, err := engine.compact(ctx, &actual, token, records, "focus", RunOptions{}, nil)
			restoreLog()
			if changed || calls != 1 || err == nil ||
				(test.wantErr != nil && !errors.Is(err, test.wantErr)) ||
				(test.wantText != "" && !strings.Contains(err.Error(), test.wantText)) {
				t.Fatalf("compact = %t, %v, calls = %d", changed, err, calls)
			}
			assertCompactionState(t, actual, before)
			assertCompactionState(t, readCompactionSession(t, engine, before.ID), before)
			if replacement != "" {
				release()
				if _, err := engine.store.Acquire(t.Context(), before.ID); !errors.Is(err, session.ErrBusy) {
					t.Fatalf("old release affected new owner: %v", err)
				}
				if err := engine.store.Release(t.Context(), before.ID, replacement); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestCompactionDeadlineRejectsLateResult(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%t", native), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				waitForDeadline := func(ctx context.Context) {
					calls++
					if deadline, ok := ctx.Deadline(); !ok || deadline.Sub(time.Now()) != 90*time.Second {
						t.Fatalf("request deadline = %v, present = %t", deadline, ok)
					}
					<-ctx.Done()
				}
				p := nativeCompactionProvider{
					Provider: textCompactionProvider{summarize: func(ctx context.Context, _ providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
						waitForDeadline(ctx)
						return summaryResponse("late text"), nil
					}},
					compact: func(ctx context.Context, _ providerapi.CompletionRequest, _ string) (*providerapi.Replay, error) {
						waitForDeadline(ctx)
						return oldCompactionReplay(), nil
					},
				}
				b := compactionBinding(p)
				b.config.NativeCompaction = native
				engine, s := newTestEngine(t, b)
				s = seedCompactionSummary(t, engine, s, "old summary", oldCompactionReplay())
				addCompactionCandidates(t, engine, s.ID, "eligible")
				before, token, records, release := lockCompactionHistory(t, engine, s.ID)
				defer release()
				actual := before
				changed, err := engine.compact(t.Context(), &actual, token, records, "", RunOptions{}, nil)
				if changed || !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
					t.Fatalf("compact = %t, %v, calls = %d", changed, err, calls)
				}
				assertCompactionState(t, actual, before)
				assertCompactionState(t, readCompactionSession(t, engine, s.ID), before)
			})
		})
	}
}

func TestRunAndManualCompactShareExclusiveLease(t *testing.T) {
	for _, owner := range []string{"run", "compact"} {
		t.Run(owner, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			entered, unblock := make(chan struct{}, 1), make(chan struct{})
			wait := func(ctx context.Context) error {
				entered <- struct{}{}
				select {
				case <-unblock:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			p := textCompactionProvider{
				runTestProvider: runTestProvider{stream: func(ctx context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
					if err := wait(ctx); err != nil {
						return err
					}
					return respond(h, "done")
				}},
				summarize: func(ctx context.Context, _ providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
					return summaryResponse("done"), wait(ctx)
				},
			}
			engine, s := newTestEngine(t, compactionBinding(p))
			addCompactionCandidates(t, engine, s.ID, "earlier history")
			run := func() error {
				_, err := engine.Run(ctx, s.ID, "new input", RunOptions{})
				return err
			}
			compact := func() error { return engine.Compact(ctx, s.ID, "focus") }
			first, second := run, compact
			if owner == "compact" {
				first, second = compact, run
			}
			result := make(chan error, 1)
			go func() { result <- first() }()
			select {
			case <-entered:
			case err := <-result:
				t.Fatalf("owner exited before its request: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			err := second()
			close(unblock)
			if !errors.Is(err, session.ErrBusy) {
				t.Fatalf("concurrent operation = %v, want ErrBusy", err)
			}
			if err := <-result; err != nil {
				t.Fatalf("owner failed: %v", err)
			}
			_, release, err := engine.acquireSession(ctx, s.ID)
			if err != nil {
				t.Fatalf("lease was not released: %v", err)
			}
			release()
		})
	}
}

func TestRunOverflowRetriesOnlyAfterCompactionProgress(t *testing.T) {
	overflow := errors.New("context_length_exceeded")
	for _, test := range []struct {
		name                   string
		native                 bool
		partial                providerapi.StreamEvent
		wantStream, wantNative int
	}{
		{name: "no eligible summary prefix", wantStream: 1},
		{name: "text already emitted", native: true, partial: providerapi.StreamEvent{Type: providerapi.StreamDelta, ContentDelta: "partial"}, wantStream: 1},
		{name: "thinking already emitted", native: true, partial: providerapi.StreamEvent{Type: providerapi.StreamThinking, ThinkingDelta: "partial"}, wantStream: 1},
		{name: "second overflow is final", native: true, wantStream: 2, wantNative: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			streamCalls, nativeCalls, textCalls := 0, 0, 0
			var mainWindow int64
			p := nativeCompactionProvider{
				usage: providerapi.Usage{InputTokens: 50_000},
				Provider: textCompactionProvider{
					runTestProvider: runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
						streamCalls++
						mainWindow = contextpack.UsableWindow(8192, 1024, 0).Tokens - contextpack.EstimateTools(req.Tools)
						if streamCalls == 2 {
							estimate := contextpack.EstimateMessages(req.Messages)
							if estimate <= mainWindow*3/4 || estimate > mainWindow || len(req.Messages) < 3 || req.Messages[2].Replay == nil {
								t.Fatalf("retry did not use the committed native window: estimated input = %d, budget = %d", estimate, mainWindow)
							}
						}
						if test.partial.Type != "" {
							if err := h(test.partial); err != nil {
								return err
							}
						}
						return overflow
					}},
					summarize: func(context.Context, providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
						textCalls++
						return summaryResponse("fallback"), nil
					},
				},
				compact: func(context.Context, providerapi.CompletionRequest, string) (*providerapi.Replay, error) {
					nativeCalls++
					replay := oldCompactionReplay()
					replay.Data = json.RawMessage(`[{"type":"compaction","encrypted_content":"` + strings.Repeat("x", int(mainWindow*7/8*4)) + `"}]`)
					return replay, nil
				},
			}
			b := nativeCompactionBinding(p)
			b.config.NativeCompaction = test.native
			engine, s := newMemoryTestEngine(t, b)
			engine.Config.Compaction, engine.Config.MaxIterations = nil, 5
			var nativeUsage providerapi.Usage
			_, err := engine.Run(t.Context(), s.ID, "start", RunOptions{Emit: func(event Event) {
				if event.Type == "usage" && event.Purpose == "compact" {
					nativeUsage = *event.Usage
				}
			}})
			if !errors.Is(err, overflow) || streamCalls != test.wantStream || nativeCalls != test.wantNative || textCalls != 0 {
				t.Fatalf("Run = %v, %d inference calls, %d native calls, %d text calls", err, streamCalls, nativeCalls, textCalls)
			}
			saved := readCompactionSession(t, engine, s.ID)
			if test.wantNative == 1 {
				if saved.SummaryThrough != 1 || saved.SummaryReplay == nil {
					t.Fatalf("retry failure lost the committed summary: %+v", saved)
				}
				if nativeUsage != p.usage || len(engine.promptRatios) != 0 {
					t.Fatalf("native usage = %+v, calibration entries = %d", nativeUsage, len(engine.promptRatios))
				}
			} else {
				assertCompactionState(t, saved, s)
			}
		})
	}
}

func TestUnknownWindowCompactionUsesEstimatedTail(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual=%t", manual), func(t *testing.T) {
			const continued = "continue"
			oldAnswer := strings.Repeat("retained answer ", 100)
			calls := 0
			b := runBinding(runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				calls++
				if calls == 1 {
					return errors.New("context_length_exceeded")
				}
				if len(req.Messages) < 3 || req.Messages[len(req.Messages)-2].Content != oldAnswer {
					t.Fatal("the retry lost the retained assistant message")
				}
				return respond(h, "done")
			}})
			b.config.ContextWindow = 0
			engine, s := newMemoryTestEngine(t, b)
			engine.Config.Compaction, engine.Config.MaxIterations = nil, 3
			var request providerapi.CompletionRequest
			setCompactModel(engine, capturedSummary(&request), 8192, 2048)
			through := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "start"})
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: oldAnswer})
			if manual {
				appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: continued})
				if err := engine.Compact(t.Context(), s.ID, ""); err != nil || calls != 0 {
					t.Fatalf("Compact = %v, inference calls = %d", err, calls)
				}
			} else if answer, err := engine.Run(t.Context(), s.ID, continued, RunOptions{}); err != nil || answer != "done" || calls != 2 {
				t.Fatalf("Run = %q, %v, inference calls = %d", answer, err, calls)
			}
			if got := summaryPromptRecords(t, request, "", ""); len(got) != 1 || got[0].Content != "start" {
				t.Fatalf("summarized records = %d, want just the oldest user message", len(got))
			}
			assertCompactionState(t, readCompactionSession(t, engine, s.ID), session.Session{Summary: "new summary", SummaryThrough: through})
		})
	}
}

func TestRunUnknownWindowOverflowEstimatesOnlyUnarchivedHistory(t *testing.T) {
	const previous = "prior summary"
	head := []providerapi.Message{
		{Role: providerapi.RoleUser, Content: strings.Repeat("q", 192)},
		{Role: providerapi.RoleAssistant, Content: strings.Repeat("a", 192)},
	}
	current := providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("n", 192)}
	var request providerapi.CompletionRequest
	calls := 0
	b := runBinding(runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		calls++
		if calls == 1 {
			if len(request.Messages) != 0 || len(req.Messages) != 6 ||
				contextpack.EstimateMessages(req.Messages[:2]) < 324 || contextpack.EstimateMessages(req.Messages[3:]) != 162 {
				t.Fatal("expected the long system prefix, previous summary and all three unarchived messages before overflow")
			}
			return errors.New("context_length_exceeded")
		}
		if len(req.Messages) != 4 || !reflect.DeepEqual(req.Messages[2:], []providerapi.Message{
			{Role: providerapi.RoleSystem, Content: "Earlier conversation summary:\nnew summary"},
			current,
		}) {
			t.Fatal("retry did not use the updated summary and the retained current turn")
		}
		return respond(h, "done")
	}})
	b.config.ContextWindow = 0
	engine, s := newTestEngine(t, b)
	engine.Config.Compaction, engine.Config.MaxIterations = nil, 3
	setCompactModel(engine, capturedSummary(&request), 8192, 2048)
	rules := strings.Repeat("Test guidance for a long system prefix.\n", 40)
	if err := os.WriteFile(filepath.Join(engine.ConfigDir, providerconfig.AgentsFilename), []byte(rules), 0o600); err != nil {
		t.Fatal(err)
	}
	s = seedCompactionSummary(t, engine, s, previous, nil)
	var through int64
	for _, msg := range head {
		through = appendTestMessage(t, engine, s.ID, msg)
	}
	if answer, err := engine.Run(t.Context(), s.ID, current.Content, RunOptions{}); err != nil || answer != "done" || calls != 2 {
		t.Fatalf("Run = %q, %v, inference calls = %d", answer, err, calls)
	}
	if got := summaryPromptRecords(t, request, previous, ""); !reflect.DeepEqual(got, head) {
		t.Fatalf("summarized %d records, want the two earlier records", len(got))
	}
	assertCompactionState(t, readCompactionSession(t, engine, s.ID), session.Session{Summary: "new summary", SummaryThrough: through})
}

func TestRunAutomaticCompactionUsesStrictCalibratedThresholdAndTail(t *testing.T) {
	for _, extra := range []int64{0, 1} {
		t.Run(fmt.Sprintf("tokens past threshold=%d", extra), func(t *testing.T) {
			const oldAnswer = "old answer"
			var system []providerapi.Message
			b := compactionBinding(runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				if req.MaxOutputTokens != 1024 {
					t.Fatalf("main output limit = %d, want 1024", req.MaxOutputTokens)
				}
				if len(req.Messages) < 2 || !reflect.DeepEqual(req.Messages[:2], system) {
					t.Fatalf("inference did not reuse the original system messages: %+v", req.Messages)
				}
				return respond(h, "done")
			}})
			engine, s := newMemoryTestEngine(t, b)
			engine.Config.Compaction = nil
			var request providerapi.CompletionRequest
			setCompactModel(engine, textCompactionProvider{summarize: func(_ context.Context, req providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
				request = req
				writePromptFixture(t, filepath.Join(engine.ConfigDir, providerconfig.AgentsFilename), "Rule saved after compaction started.")
				return summaryResponse("new summary"), nil
			}}, 8192, 2048)
			engine.recordPromptUsage(calibrationKey{b.config.ProviderID, b.config.ModelID, requestMain}, 100, providerapi.Usage{InputTokens: 150})
			messageBudget := 4096 - compactionTestToolTokens(engine, s) // 6144 / 1.5 minus tools.
			current := strings.Repeat("x", int(4*(messageBudget/3+1-contextpack.PerMessageOverhead)))
			catalog, _ := engine.Skills(s.Workspace)
			system = systemMessages(s, catalog, 0, "", providerconfig.EffectPermissions(engine.Config, engine.mcp))
			fixed := contextpack.EstimateMessages(system) + contextpack.EstimateMessages([]providerapi.Message{
				{Role: providerapi.RoleUser},
				{Role: providerapi.RoleAssistant, Content: oldAnswer},
				{Role: providerapi.RoleUser, Content: current},
			})
			oldQuestion := strings.Repeat("o", int(4*(messageBudget*3/4+extra-fixed)))
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: oldQuestion})
			through := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: oldAnswer})
			if answer, err := engine.Run(t.Context(), s.ID, current, RunOptions{}); err != nil || answer != "done" {
				t.Fatalf("Run = %q, %v", answer, err)
			}
			want := s
			if extra == 0 {
				if len(request.Messages) != 0 {
					t.Fatal("automatically compacted at exactly 75 percent")
				}
			} else {
				if got := summaryPromptRecords(t, request, "", ""); len(got) != 2 || got[1].Content != oldAnswer {
					t.Fatalf("summarized records = %d, want the old question and answer", len(got))
				}
				want.Summary, want.SummaryThrough = "new summary", through
			}
			assertCompactionState(t, readCompactionSession(t, engine, s.ID), want)
		})
	}
}

func TestRunRejectsOversizedContextAfterCompaction(t *testing.T) {
	for _, reactive := range []bool{false, true} {
		t.Run(fmt.Sprintf("after provider overflow=%t", reactive), func(t *testing.T) {
			streamCalls, compactCalls := 0, 0
			b := compactionBinding(runTestProvider{stream: func(context.Context, providerapi.CompletionRequest, providerapi.StreamHandler) error {
				streamCalls++
				return errors.New("context_length_exceeded")
			}})
			engine, s := newMemoryTestEngine(t, b)
			engine.Config.Compaction, engine.Config.MaxIterations = nil, 3
			budget := 6144 - compactionTestToolTokens(engine, s)
			inputTokens, wantStreams := budget, 0
			summary := "short summary"
			if reactive {
				inputTokens, wantStreams = budget*2/3, 1
				summary = strings.Repeat("S", 8000)
			}
			setCompactModel(engine, textCompactionProvider{summarize: func(context.Context, providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
				compactCalls++
				return summaryResponse(summary), nil
			}}, 8192, 2048)
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "old question"})
			through := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "old answer"})
			_, err := engine.Run(t.Context(), s.ID, strings.Repeat("x", int(4*inputTokens)), RunOptions{})
			if err == nil || !strings.Contains(err.Error(), "current turn exceeds") || streamCalls != wantStreams || compactCalls != 1 {
				t.Fatalf("Run = %v, calls = %d inference and %d summary", err, streamCalls, compactCalls)
			}
			assertCompactionState(t, readCompactionSession(t, engine, s.ID), session.Session{Summary: summary, SummaryThrough: through})
		})
	}
}

func TestRunPacksOldContextAfterPreventiveCompactionFails(t *testing.T) {
	for _, test := range []struct {
		name       string
		overBudget bool
		wantCalls  int
	}{
		{"can still pack", false, 1},
		{"current turn exceeds window", true, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			streamCalls := 0
			p := runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				streamCalls++
				if len(req.Messages) < 4 || req.Messages[2].Content != "Earlier conversation summary:\nold summary" {
					t.Fatal("packed request lost the old summary")
				}
				return respond(h, "done")
			}}
			b := compactionBinding(p)
			engine, s := newMemoryTestEngine(t, b)
			engine.Config.Compaction, engine.Config.MaxIterations = nil, 1
			setCompactModel(engine, textCompactionProvider{summarize: func(context.Context, providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
				t.Fatal("unsendable prompt reached Complete")
				return providerapi.CompletionResponse{}, nil
			}}, 2560, 2048)
			s = seedCompactionSummary(t, engine, s, "old summary", oldCompactionReplay())
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("old ", 650)})
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "earlier reply"})
			window := contextpack.UsableWindow(b.config.ContextWindow, b.config.MaxTokens, 0).Tokens - compactionTestToolTokens(engine, s)
			input := strings.Repeat("now ", int(window*3/4))
			if test.overBudget {
				input = strings.Repeat("now ", int(window+1))
			}
			var informed bool
			answer, err := engine.Run(t.Context(), s.ID, input, RunOptions{Emit: func(event Event) {
				informed = informed || (event.Type == "info" && strings.Contains(event.Text, "first compaction record"))
			}})
			if !informed || streamCalls != test.wantCalls {
				t.Fatalf("Run = %v, inference calls = %d, compaction failure reported = %t", err, streamCalls, informed)
			}
			if test.overBudget {
				if err == nil || !strings.Contains(err.Error(), "current turn exceeds the model context window") {
					t.Fatalf("over-budget Run returned %v", err)
				}
			} else if err != nil || answer != "done" {
				t.Fatalf("Run = %q, %v", answer, err)
			}
			assertCompactionState(t, readCompactionSession(t, engine, s.ID), s)
		})
	}
}

func compactionTestToolTokens(engine *Engine, s session.Session) int64 {
	catalog, _ := engine.Skills(s.Workspace)
	defs := engine.registry(s, RunOptions{}, catalog, nil).Definitions(tools.Env{Workspace: s.Workspace, SessionID: s.ID})
	return contextpack.EstimateTools(defs)
}

func oldCompactionReplay() *providerapi.Replay {
	return &providerapi.Replay{
		Provider: "test/openai-responses", Model: "model", Canonical: true,
		Data: json.RawMessage(`[{"type":"compaction","encrypted_content":"old-ciphertext"}]`),
	}
}

func seedCompactionSummary(t *testing.T, engine *Engine, s session.Session, summary string, replay *providerapi.Replay) session.Session {
	t.Helper()
	id := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "already summarized"})
	token, release, err := engine.acquireSession(t.Context(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := engine.store.SetSummaryWithLease(t.Context(), s.ID, token, summary, id, replay); err != nil {
		t.Fatal(err)
	}
	return readCompactionSession(t, engine, s.ID)
}

func addCompactionCandidates(t *testing.T, engine *Engine, id, first string) {
	t.Helper()
	appendTestMessage(t, engine, id, providerapi.Message{Role: providerapi.RoleUser, Content: first})
	appendTestMessage(t, engine, id, providerapi.Message{Role: providerapi.RoleAssistant, Content: "prior answer"})
	appendTestMessage(t, engine, id, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("tail", 2500)})
}

func lockCompactionHistory(t *testing.T, engine *Engine, id string) (session.Session, string, []session.Record, func()) {
	t.Helper()
	s, token, release, err := engine.acquireAndRecover(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	unlock := func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(unlock)
	records, err := engine.store.Records(t.Context(), id, s.SummaryThrough)
	if err != nil {
		t.Fatal(err)
	}
	return s, token, records, unlock
}

func readCompactionSession(t *testing.T, engine *Engine, id string) session.Session {
	t.Helper()
	s, err := engine.store.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func snapshotCompactionState(s session.Session) session.Session {
	replay := *s.SummaryReplay
	replay.Data = slices.Clone(replay.Data)
	s.SummaryReplay = &replay
	return s
}

func assertSkippedCompaction(t *testing.T, engine *Engine, seeded session.Session, focus string) {
	t.Helper()
	want := snapshotCompactionState(seeded)
	s, token, records, release := lockCompactionHistory(t, engine, seeded.ID)
	changed, err := engine.compact(t.Context(), &s, token, records, focus, RunOptions{}, nil)
	release()
	if changed || err != nil {
		t.Fatalf("compact = %t, %v, want an unchanged session", changed, err)
	}
	assertCompactionState(t, s, want)
	assertCompactionState(t, readCompactionSession(t, engine, s.ID), want)
	if err := engine.Compact(t.Context(), s.ID, focus); err != nil {
		t.Fatal(err)
	}
	assertCompactionState(t, readCompactionSession(t, engine, s.ID), want)
}

func assertCompactionState(t *testing.T, got, want session.Session) {
	t.Helper()
	if got.Summary != want.Summary {
		t.Errorf("summary text differs: got %d bytes, want %d", len(got.Summary), len(want.Summary))
	}
	if got.SummaryThrough != want.SummaryThrough {
		t.Errorf("summary anchor = %d, want %d", got.SummaryThrough, want.SummaryThrough)
	}
	if !reflect.DeepEqual(got.SummaryReplay, want.SummaryReplay) {
		t.Errorf("summary replay = %+v, want %+v", got.SummaryReplay, want.SummaryReplay)
	}
}

func moveCompactionLog(t *testing.T, engine *Engine) func() {
	t.Helper()
	logs, err := filepath.Glob(filepath.Join(engine.ConfigDir, "sessions", "*", "events.jsonl"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("find test session log: %v, %v", logs, err)
	}
	path, moved := logs[0], logs[0]+".unavailable"
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Rename(moved, path); err != nil {
			t.Fatal(err)
		}
	}
}
