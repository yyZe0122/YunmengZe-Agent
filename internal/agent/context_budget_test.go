package agent

import (
	"context"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/contextpack"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/tools"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestPromptUsageCalibration(t *testing.T) {
	var e Engine
	key := calibrationKey{"provider", "actual-model", requestMain}
	if got := e.promptRatio(key); got != (promptRatio{1, 1}) {
		t.Fatalf("cold ratio = %+v, want 1/1", got)
	}
	e.recordPromptUsage(key, 100+20, providerapi.Usage{
		InputTokens: 100, CacheReadTokens: 50, CacheWriteTokens: 30, TotalTokens: 900,
	})
	if got := e.promptRatio(key); got != (promptRatio{120, 180}) {
		t.Fatalf("ratio = %+v, want 180/120", got)
	}
	window := contextpack.UsableWindow(1024, 768, 0)
	if got := e.messageBudget(window, key, 80); got != (contextpack.Budget{Known: true, Tokens: 48}) {
		t.Fatalf("calibrated budget = %+v, want 48", got)
	}
	if got := e.messageBudget(window, key, 128); got != (contextpack.Budget{Known: true}) {
		t.Fatalf("tools use the entire budget: %+v", got)
	}
	for _, other := range []calibrationKey{
		{"other-provider", key.modelID, key.kind},
		{key.providerID, "other-model", key.kind},
		{key.providerID, key.modelID, requestChild},
		{key.providerID, key.modelID, requestCompactText},
	} {
		if got := e.promptRatio(other); got != (promptRatio{1, 1}) {
			t.Fatalf("another key %+v inherited %+v", other, got)
		}
	}
	for _, tc := range []struct {
		name     string
		estimate int64
		usage    providerapi.Usage
		want     promptRatio
	}{
		{"lower bound replaces previous", 120, providerapi.Usage{InputTokens: 60}, promptRatio{1, 1}},
		{"upper bound replaces previous", 120, providerapi.Usage{InputTokens: 600}, promptRatio{1, 2}},
		{"zero estimate", 0, providerapi.Usage{InputTokens: 60}, promptRatio{1, 2}},
		{"negative prompt", 120, providerapi.Usage{InputTokens: -60}, promptRatio{1, 2}},
		{"missing usage", 120, providerapi.Usage{}, promptRatio{1, 2}},
		{"total only", 120, providerapi.Usage{TotalTokens: 150}, promptRatio{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e.recordPromptUsage(key, tc.estimate, tc.usage)
			if got := e.promptRatio(key); got != tc.want {
				t.Fatalf("ratio = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestPromptUsageCalibrationLargeWindow(t *testing.T) {
	const usable int64 = math.MaxInt64
	var e Engine
	key := calibrationKey{"provider", "model", requestMain}
	e.recordPromptUsage(key, usable-1, providerapi.Usage{InputTokens: math.MaxInt64})
	window := contextpack.Budget{Known: true, Tokens: usable}
	if got := e.messageBudget(window, key, 0); got.Tokens != usable-1 {
		t.Fatalf("calibrated budget = %+v, want %d tokens", got, usable-1)
	}
}

func TestPromptUsageCalibrationConcurrent(t *testing.T) {
	var e Engine
	key := calibrationKey{"provider", "model", requestChild}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			<-start
			want := providerapi.TokenCount(150 + 50*(i%2))
			for range 50 {
				e.recordPromptUsage(key, 100, providerapi.Usage{InputTokens: want})
				if got := e.promptRatio(key); got != (promptRatio{100, 150}) && got != (promptRatio{1, 2}) {
					t.Errorf("concurrent ratio = %+v", got)
				}
			}
		})
	}
	close(start)
	wg.Wait()
}

func TestRunChecksKnownWindowAndAllowsUnknownWindowWithTools(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window int64
		calls  int
	}{
		{"unknown", 0, 1},
		{"hard zero", 768, 0},
		{"tools exhaust available input", 1024, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			input := strings.Repeat("x", 280_000)
			b := runBinding(runTestProvider{
				stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
					calls++
					if len(req.Tools) == 0 || req.MaxOutputTokens != 768 {
						t.Fatalf("tools = %d, output = %d", len(req.Tools), req.MaxOutputTokens)
					}
					if len(req.Messages) != 5 || req.Messages[4].Content != input {
						t.Fatal("unknown window must send the full user turns")
					}
					return respond(h, "done")
				},
				complete: func(context.Context) (providerapi.CompletionResponse, error) {
					t.Fatal("preventive summary request reached the provider")
					return providerapi.CompletionResponse{}, nil
				},
			})
			b.config.ContextWindow, b.config.MaxTokens = tc.window, 768
			engine, s := newMemoryTestEngine(t, b)
			engine.Config.Compaction = nil
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "old question"})
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "old answer"})
			answer, err := engine.Run(t.Context(), s.ID, input, RunOptions{})
			if calls != tc.calls || (tc.calls == 1 && (answer != "done" || err != nil)) ||
				(tc.calls == 0 && (err == nil || !strings.Contains(err.Error(), "no input budget"))) {
				t.Fatalf("Run = %q, %v, calls = %d, want calls %d", answer, err, calls, tc.calls)
			}
		})
	}
}

func TestRunUsesExactCalibratedBudget(t *testing.T) {
	const contextWindow, output = 128_000, 8_000
	const estimate, actual, wantBudget = 2_500, 2_800, 99_920
	calls := 0
	b := runBinding(runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		calls++
		messageTokens := contextpack.EstimateMessages(req.Messages)
		switch calls {
		case 1:
			if got := messageTokens + contextpack.EstimateTools(req.Tools); got != estimate {
				t.Fatalf("calibration request estimate = %d, want %d", got, estimate)
			}
			return providerapi.EmitResponse(providerapi.CompletionResponse{
				Content: "calibrated", Outcome: providerapi.CompletionComplete, Usage: providerapi.Usage{InputTokens: actual},
			}, h)
		case 2:
			if messageTokens != wantBudget || len(req.Messages) != 3 || req.Messages[2].Role != providerapi.RoleUser {
				t.Fatalf("exact-fit request = %d messages, %d tokens, want one user turn at %d tokens", len(req.Messages), messageTokens, wantBudget)
			}
		default:
			t.Fatal("oversized current turn reached the provider")
		}
		return respond(h, "done")
	}})
	b.config.ContextWindow, b.config.MaxTokens = contextWindow, output
	engine, s := newMemoryTestEngine(t, b)
	catalog, _ := engine.Skills(s.Workspace)
	system := systemMessages(s, catalog, 0, "", providerconfig.EffectPermissions(engine.Config, engine.mcp))
	fixed := contextpack.EstimateMessages(system) + contextpack.PerMessageOverhead
	toolTokens := compactionTestToolTokens(engine, s)
	input := strings.Repeat("x", int(4*(estimate-toolTokens-fixed)))
	if answer, err := engine.Run(t.Context(), s.ID, input, RunOptions{}); err != nil || answer != "calibrated" {
		t.Fatalf("calibration Run = %q, %v", answer, err)
	}
	key := calibrationKey{b.config.ProviderID, b.config.ModelID, requestMain}
	window := contextpack.UsableWindow(contextWindow, output, 0)
	if got := engine.messageBudget(window, key, 80); got != (contextpack.Budget{Known: true, Tokens: wantBudget}) {
		t.Fatalf("calibrated budget with 80 tool tokens = %+v, want %d", got, wantBudget)
	}

	// Allow for the built-in tools while testing the same message budget through Run.
	usable := ((wantBudget+toolTokens)*actual + estimate - 1) / estimate
	b.config.ContextWindow = 2*output + usable
	engine.providers[s.Model] = b
	for _, tokens := range []int64{wantBudget, wantBudget + 1} {
		next, err := engine.NewSession(t.Context(), s.Mode, s.Model)
		if err != nil {
			t.Fatal(err)
		}
		input := strings.Repeat("x", int(4*(tokens-fixed)))
		answer, err := engine.Run(t.Context(), next.ID, input, RunOptions{})
		if tokens == wantBudget {
			if err != nil || answer != "done" {
				t.Fatalf("exact-fit Run = %q, %v", answer, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "current turn exceeds") {
			t.Fatalf("one-token oversized Run = %q, %v", answer, err)
		}
		if calls != 2 {
			t.Fatalf("after Run with %d tokens, provider calls = %d, want 2", tokens, calls)
		}
	}
}

func TestPackContextCountsOnlyStoredUserTurns(t *testing.T) {
	const summary = "prior summary"
	system := []providerapi.Message{
		{Role: providerapi.RoleSystem, Content: "stable system prompt"},
		{Role: providerapi.RoleSystem, Content: "runtime system prompt"},
	}
	s := session.Session{Summary: summary, SummaryThrough: 1}
	b := runBinding(runTestProvider{})
	oldReply := providerapi.Message{Role: providerapi.RoleAssistant, Content: "reply to an older question"}
	current := []providerapi.Message{
		{Role: providerapi.RoleUser, Content: "current question"},
		{Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{{ID: "read", Name: "read_file"}}},
		{Role: providerapi.RoleTool, ToolCallID: "read", Content: "current result"},
	}
	want := append([]providerapi.Message{
		system[0], system[1],
		{Role: providerapi.RoleSystem, Content: "Earlier conversation summary:\n" + summary},
	}, current...)
	budget := contextpack.Budget{Known: true, Tokens: contextpack.EstimateMessages(want)}
	for _, tc := range []struct {
		name    string
		old     []providerapi.Message
		dropped int
	}{
		{"assistant left after compaction", []providerapi.Message{oldReply}, 0},
		{"stored turn after orphan tool result", []providerapi.Message{
			{Role: providerapi.RoleTool, ToolCallID: "orphan", Content: "unmatched result"},
			{Role: providerapi.RoleUser, Content: "older question"},
			oldReply,
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var records []session.Record
			for i, msg := range slices.Concat(tc.old, current) {
				records = append(records, session.Record{ID: s.SummaryThrough + int64(i) + 1, Message: msg})
			}
			messages, historyStart := appendHistory(system, s, records, b.config)
			if historyStart != 4 || messages[historyStart-1].Role != providerapi.RoleUser {
				t.Fatalf("expected a synthetic continuation before history at index %d", historyStart)
			}
			packed := contextpack.Pack(messages, contextpack.PackOptions{Budget: budget, HistoryStart: historyStart})
			if packed.OverBudget || packed.EstimateTokens != budget.Tokens || packed.DroppedTurns != tc.dropped || !reflect.DeepEqual(packed.Messages, want) {
				t.Fatalf("packed = %+v, want the current turn at %d tokens and %d dropped turns", packed, budget.Tokens, tc.dropped)
			}
		})
	}
}

func TestRunCalibratesFromPackedPromptAndReusesItAcrossStepsAndSubmissions(t *testing.T) {
	const usable = 6144
	calls := 0
	inbox := make(chan string, 1)
	var steer string
	var wantRatio promptRatio
	b := compactionBinding(runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		calls++
		if calls != 1 || len(req.Messages) != 3 || req.Messages[2].Content != "current" || len(req.Tools) == 0 {
			t.Fatal("expected a single request with the packed current turn and tool definitions")
		}
		toolTokens := contextpack.EstimateTools(req.Tools)
		estimate := contextpack.EstimateMessages(req.Messages) + toolTokens
		actual := estimate + estimate/2
		wantRatio = promptRatio{estimate, actual}
		maxUser := usable*estimate/actual - toolTokens - contextpack.EstimateMessages(req.Messages[:2]) - contextpack.PerMessageOverhead
		steer = strings.Repeat("x", int(4*(maxUser+1)))
		inbox <- steer
		return providerapi.EmitResponse(providerapi.CompletionResponse{
			Content: "first answer", Outcome: providerapi.CompletionComplete,
			Usage: providerapi.Usage{
				InputTokens: providerapi.TokenCount(actual / 2), CacheReadTokens: providerapi.TokenCount(actual / 4),
				CacheWriteTokens: providerapi.TokenCount(actual - actual/2 - actual/4), TotalTokens: providerapi.TokenCount(actual * 3),
			},
		}, h)
	}})
	b.config.ProviderID, b.config.ModelID = "upstream", "actual-model"
	engine, s := newMemoryTestEngine(t, b)
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("old ", 10_000)})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "old answer"})
	answer, err := engine.Run(t.Context(), s.ID, "current", RunOptions{Inbox: inbox})
	if err == nil || !strings.Contains(err.Error(), "current turn exceeds") || answer != "first answer" {
		t.Fatalf("steered Run = %q, %v", answer, err)
	}
	key := calibrationKey{b.config.ProviderID, b.config.ModelID, requestMain}
	if got := engine.promptRatio(key); got != wantRatio {
		t.Fatalf("actual-model ratio = %+v, want %+v", got, wantRatio)
	}
	next, err := engine.NewSession(t.Context(), s.Mode, s.Model)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Run(t.Context(), next.ID, steer, RunOptions{}); err == nil || !strings.Contains(err.Error(), "current turn exceeds") || calls != 1 {
		t.Fatalf("next Run = %v, total requests = %d", err, calls)
	}
}

func TestRunKeepsCalibrationAfterUnusableResponse(t *testing.T) {
	streamErr := errors.New("stream failed after emitting usage")
	for _, tc := range []struct {
		name    string
		usage   providerapi.Usage
		outcome providerapi.CompletionOutcome
		fail    error
	}{
		{"missing usage", providerapi.Usage{}, providerapi.CompletionComplete, nil},
		{"total only", providerapi.Usage{TotalTokens: 50_000}, providerapi.CompletionComplete, nil},
		{"failed stream with usage", providerapi.Usage{InputTokens: 50_000}, providerapi.CompletionComplete, streamErr},
		{"truncated terminal", providerapi.Usage{InputTokens: 50_000}, providerapi.CompletionTruncated, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := runBinding(runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				if err := providerapi.EmitResponse(providerapi.CompletionResponse{
					Content: "answer", Outcome: tc.outcome, FinishReason: "stop", Usage: tc.usage,
				}, h); err != nil {
					return err
				}
				return tc.fail
			}})
			engine, s := newMemoryTestEngine(t, b)
			key := calibrationKey{b.config.ProviderID, b.config.ModelID, requestMain}
			engine.recordPromptUsage(key, 100, providerapi.Usage{InputTokens: 150})
			_, err := engine.Run(t.Context(), s.ID, "question", RunOptions{})
			if (err != nil) != (tc.fail != nil || tc.outcome != providerapi.CompletionComplete) || (tc.fail != nil && !errors.Is(err, tc.fail)) {
				t.Fatalf("Run = %v", err)
			}
			if got := engine.promptRatio(key); got != (promptRatio{100, 150}) {
				t.Fatalf("ratio = %+v, want 150/100", got)
			}
		})
	}
}

func TestRunCalibratesChildSeparatelyFromMain(t *testing.T) {
	b := runBinding(runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		return providerapi.EmitResponse(providerapi.CompletionResponse{
			Content: "child answer", Outcome: providerapi.CompletionComplete, Usage: providerapi.Usage{InputTokens: 50_000},
		}, h)
	}})
	engine, parent := newMemoryTestEngine(t, b)
	child, err := engine.store.Create(t.Context(), session.Session{
		ParentID: parent.ID, Kind: "explore", Workspace: parent.Workspace, Mode: session.Plan, Model: parent.Model,
	})
	if err != nil {
		t.Fatal(err)
	}
	mainKey := calibrationKey{b.config.ProviderID, b.config.ModelID, requestMain}
	engine.recordPromptUsage(mainKey, 100, providerapi.Usage{InputTokens: 150})
	if _, err := engine.Run(t.Context(), child.ID, "child question", RunOptions{}); err != nil {
		t.Fatal(err)
	}
	childKey := mainKey
	childKey.kind = requestChild
	if main, child := engine.promptRatio(mainKey), engine.promptRatio(childKey); main != (promptRatio{100, 150}) || child != (promptRatio{1, 2}) {
		t.Fatalf("ratios: main = %+v, child = %+v", main, child)
	}
}

func TestRunEstimatesToolsOnceAcrossStepsAndSteering(t *testing.T) {
	const usable = 6144
	calls := 0
	inbox := make(chan string, 1)
	var original string
	var agentToolTokens int64
	// The test double temporarily changes a definition after the first request.
	// Estimating it again before the next request would exhaust the window.
	oversized := strings.Repeat("x", 4*usable)
	b := compactionBinding(runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		calls++
		switch calls {
		case 1:
			agentToolTokens = contextpack.EstimateTools(req.Tools)
			original = req.Tools[0].Description
			req.Tools[0].Description = oversized
			return respond(h, "", questionCall("ask"))
		case 2:
			req.Tools[0].Description = original
			inbox <- "steering correction"
			req.Tools[0].Description = oversized
		case 3:
			req.Tools[0].Description = original
			if got := req.Messages[len(req.Messages)-1].Content; got != "steering correction" {
				t.Fatalf("steering request ends with %q", got)
			}
		case 4:
			toolTokens := contextpack.EstimateTools(req.Tools)
			if toolTokens >= agentToolTokens || contextpack.EstimateMessages(req.Messages)+toolTokens != usable {
				t.Fatalf("plan request tools = %d and messages = %d, agent tools = %d", toolTokens, contextpack.EstimateMessages(req.Messages), agentToolTokens)
			}
		}
		return respond(h, "done")
	}})
	engine, s := newMemoryTestEngine(t, b)
	engine.Config.MaxIterations = 3
	options := RunOptions{Inbox: inbox, Ask: func(context.Context, Question) (string, error) { return "yes", nil }}
	if _, err := engine.Run(t.Context(), s.ID, "start", options); err != nil || calls != 3 {
		t.Fatalf("agent Run = %v, calls = %d", err, calls)
	}
	if err := engine.ConfigureSession(t.Context(), s.ID, session.Plan, s.Model); err != nil {
		t.Fatal(err)
	}
	s.Mode = session.Plan
	catalog, _ := engine.Skills(s.Workspace)
	planDefs := engine.registry(s, options, catalog, nil).Definitions(tools.Env{Workspace: s.Workspace, SessionID: s.ID, ReadOnly: true})
	system := systemMessages(s, catalog, 0, "", providerconfig.EffectPermissions(engine.Config, engine.mcp))
	fixed := contextpack.EstimateMessages(system) + contextpack.PerMessageOverhead
	input := strings.Repeat("x", int(4*(usable-contextpack.EstimateTools(planDefs)-fixed)))
	if _, err := engine.Run(t.Context(), s.ID, input, options); err != nil || calls != 4 {
		t.Fatalf("plan Run at the exact budget = %v, total calls = %d", err, calls)
	}
}
