package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/tools"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

type runTestProvider struct {
	stream   func(context.Context, providerapi.CompletionRequest, providerapi.StreamHandler) error
	complete func(context.Context) (providerapi.CompletionResponse, error)
}

func (p runTestProvider) Stream(ctx context.Context, req providerapi.CompletionRequest, handle providerapi.StreamHandler) error {
	return p.stream(ctx, req, handle)
}

func (p runTestProvider) Complete(ctx context.Context, _ providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
	if p.complete == nil {
		return providerapi.CompletionResponse{}, errors.New("unexpected summary request")
	}
	return p.complete(ctx)
}

type nativeRunTestProvider struct {
	runTestProvider
	compact func(context.Context) error
}

func (p nativeRunTestProvider) Compact(ctx context.Context, _ providerapi.CompletionRequest, _ string) (*providerapi.Replay, providerapi.Usage, error) {
	return nil, providerapi.Usage{}, p.compact(ctx)
}

func runBinding(p providerapi.Provider) binding {
	b := testBinding(providerapi.CompletionResponse{})
	b.provider = p
	return b
}

func newMemoryTestEngine(t *testing.T, b binding) (*Engine, session.Session) {
	t.Helper()
	return newTestEngineWithStore(t, b, t.TempDir(), session.NewMemory())
}

func respond(handle providerapi.StreamHandler, content string, calls ...providerapi.ToolCall) error {
	return providerapi.EmitResponse(providerapi.CompletionResponse{
		Content: content, ToolCalls: calls, Outcome: providerapi.CompletionComplete, FinishReason: "stop",
	}, handle)
}

func enableChildModel(engine *Engine, p runTestProvider) {
	engine.Config.Task = nil
	engine.Roles = map[string]string{providerconfig.RoleSubagent: "test/child"}
	b := runBinding(p)
	b.config.ProviderID, b.config.SelectionRef = "test", "test/child"
	engine.providers["test/child"] = b
}

func TestRunSharesLastStepBetweenIndependentChildren(t *testing.T) {
	parent := runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		return respond(h, "", providerapi.ToolCall{ID: "a", Name: "task", Arguments: `{"prompt":"one","independent":true}`},
			providerapi.ToolCall{ID: "b", Name: "task", Arguments: `{"prompt":"two","independent":true}`})
	}}
	engine, s := newMemoryTestEngine(t, runBinding(parent))
	engine.Config.MaxIterations = 2
	denied := make(chan struct{}, 2)
	var childRequests atomic.Int32
	enableChildModel(engine, runTestProvider{stream: func(ctx context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		childRequests.Add(1)
		select {
		case <-denied:
			return respond(h, "admitted response")
		case <-ctx.Done():
			return ctx.Err()
		}
	}})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := engine.Run(ctx, s.ID, "start", RunOptions{Emit: func(event Event) {
		if event.Type == "task_end" && strings.Contains(event.Text, "max_iterations") {
			denied <- struct{}{}
		}
	}})
	if !errors.Is(err, errMaxIterations) || childRequests.Load() != 1 {
		t.Fatalf("Run = %v, child requests = %d", err, childRequests.Load())
	}
	records := sessionRecords(t, engine, s.ID)
	admitted, exhausted := 0, 0
	for _, record := range records[2:] {
		body := toolResultBody(t, record.Message)
		switch {
		case body["result"] == "admitted response" && body["error"] == "":
			child := sessionRecords(t, engine, body["task_id"])
			if len(child) != 2 || child[1].Message.Content != "admitted response" {
				t.Fatalf("admitted child's response was not saved: %+v", child)
			}
			admitted++
		case strings.Contains(body["error"], "max_iterations=2"):
			exhausted++
		}
	}
	if len(records) != 4 || admitted != 1 || exhausted != 1 {
		t.Fatalf("parent tool results = %+v", records)
	}
}

func TestRunSharesStepsWithTaskResumeAndResetsNextSubmission(t *testing.T) {
	var parentRequests, childRequests int
	var taskID string
	parent := runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		parentRequests++
		switch parentRequests {
		case 1:
			return respond(h, "", providerapi.ToolCall{ID: "new", Name: "task", Arguments: `{"prompt":"start child"}`})
		case 2:
			body := toolResultBody(t, req.Messages[len(req.Messages)-1])
			taskID = body["task_id"]
			args, _ := json.Marshal(map[string]string{"task_id": taskID, "prompt": "resume child"})
			return respond(h, "", providerapi.ToolCall{ID: "resume", Name: "task", Arguments: string(args)})
		default:
			return respond(h, "fresh submission")
		}
	}}
	engine, s := newMemoryTestEngine(t, runBinding(parent))
	engine.Config.MaxIterations = 4
	enableChildModel(engine, runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		childRequests++
		return respond(h, "child answer")
	}})
	if _, err := engine.Run(t.Context(), s.ID, "first", RunOptions{}); !errors.Is(err, errMaxIterations) {
		t.Fatalf("first Run = %v", err)
	}
	if parentRequests != 2 || childRequests != 2 || taskID == "" {
		t.Fatalf("requests = %d parent, %d child, task_id = %q", parentRequests, childRequests, taskID)
	}
	child := sessionRecords(t, engine, taskID)
	if len(child) != 4 || child[2].Message.Content != "resume child" || child[3].Message.Content != "child answer" {
		t.Fatalf("resumed child = %+v", child)
	}
	if text, err := engine.Run(t.Context(), s.ID, "second", RunOptions{}); err != nil || text != "fresh submission" || parentRequests != 3 {
		t.Fatalf("second Run = %q, %v; parent requests = %d", text, err, parentRequests)
	}
}

func TestRunAppliesConfiguredIterationLimit(t *testing.T) {
	const finalText = "request 33 completed"
	for _, test := range []struct {
		name            string
		iterationsField string
		requests        int
		wantText        string
		wantErr         error
	}{
		{name: "explicit zero", iterationsField: `,"max_iterations":0`, requests: 33, wantText: finalText},
		{name: "omitted", requests: 33, wantText: finalText},
		{name: "explicit limit", iterationsField: `,"max_iterations":32`, requests: 32, wantErr: errMaxIterations},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			config := fmt.Sprintf(`{
				"model":"test/model",
				"provider":{"test":{
					"protocol":"openai-chat",
					"options":{"baseURL":"http://127.0.0.1"},
					"models":{"model":{}}
				}},
				"chat":{"compaction":{"enabled":false}%s}
			}`, test.iterationsField)
			if err := os.WriteFile(filepath.Join(dir, providerconfig.Filename), []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			engine, err := Open(ctx, dir, dir, OpenOptions{Ephemeral: true})
			if err != nil {
				t.Fatal(err)
			}
			defer engine.Close()
			requests := 0
			engine.providers[engine.Main] = runBinding(runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				requests++
				if requests == 33 {
					return respond(h, finalText)
				}
				return respond(h, "", providerapi.ToolCall{
					ID:        fmt.Sprintf("glob-%d", requests),
					Name:      "glob",
					Arguments: fmt.Sprintf(`{"pattern":"request-%d.txt"}`, requests),
				})
			}})
			s, err := engine.NewSession(ctx, session.Agent, "")
			if err != nil {
				t.Fatal(err)
			}
			text, err := engine.Run(ctx, s.ID, "start", RunOptions{})
			if !errors.Is(err, test.wantErr) || text != test.wantText || requests != test.requests {
				t.Fatalf("Run = %q, %v; requests = %d, want %d", text, err, requests, test.requests)
			}
		})
	}
}

func TestRunRetrySharesOneStepAndUsesActiveTime(t *testing.T) {
	for _, test := range []struct {
		name     string
		duration time.Duration
		attempts int
		wantErr  error
	}{
		{"retry succeeds with one step", 0, 2, nil},
		{"deadline interrupts backoff", 500 * time.Millisecond, 1, errMaxDuration},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempts := 0
			p := runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				attempts++
				if attempts == 1 {
					return io.ErrUnexpectedEOF
				}
				return respond(h, "retry succeeded")
			}}
			engine, s := newMemoryTestEngine(t, runBinding(p))
			engine.Config.MaxIterations, engine.Config.MaxDuration = 1, test.duration
			text, err := engine.Run(t.Context(), s.ID, "start", RunOptions{})
			if !errors.Is(err, test.wantErr) || attempts != test.attempts || (err == nil && text != "retry succeeded") {
				t.Fatalf("Run = %q, %v; requests = %d", text, err, attempts)
			}
		})
	}
}

func TestRunDurationCancelsBlockedStreamWithoutAsk(t *testing.T) {
	p := runTestProvider{stream: func(ctx context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		if err := h(providerapi.StreamEvent{Type: providerapi.StreamDelta, ContentDelta: "partial"}); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}}
	engine, s := newMemoryTestEngine(t, runBinding(p))
	engine.Config.MaxDuration = time.Second
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if text, err := engine.Run(ctx, s.ID, "start", RunOptions{}); text != "partial" || !errors.Is(err, errMaxDuration) {
		t.Fatalf("Run = %q, %v", text, err)
	}
	if records := sessionRecords(t, engine, s.ID); len(records) != 2 || records[1].Message.Content != "partial" {
		t.Fatalf("interrupted response = %+v", records)
	}
}

func TestRunBudgetPausesForUnionOfQuestions(t *testing.T) {
	engine, s := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{}))
	engine.Config.MaxIterations, engine.Config.MaxDuration = 1, time.Hour
	ctx, budget := newRunBudget(t.Context(), engine.Config)
	defer budget.finish(ctx, nil)
	oldDeadline := budget.deadline
	catalog, _ := engine.Skills(s.Workspace)
	entered := make(chan string, 2)
	answers := map[string]chan struct{}{"first": make(chan struct{}), "second": make(chan struct{})}
	registry := engine.registry(s, RunOptions{Ask: func(ctx context.Context, q Question) (string, error) {
		entered <- q.Question
		select {
		case <-answers[q.Question]:
			return "answer", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}}, catalog, budget)
	ask := func(question string) <-chan error {
		done := make(chan error, 1)
		go func() {
			args, _ := json.Marshal(map[string]string{"question": question})
			_, err := registry.Execute(ctx, tools.Env{}, "ask_user", args)
			done <- err
		}()
		select {
		case got := <-entered:
			if got != question {
				t.Fatalf("entered question %q, want %q", got, question)
			}
		case err := <-done:
			t.Fatalf("question failed before waiting: %v", err)
		}
		return done
	}
	first := ask("first")
	budget.mu.Lock()
	timeLeft := budget.timeLeft
	budget.mu.Unlock()
	second := ask("second")
	if err := budget.claim(ctx); err != nil {
		t.Fatal(err)
	}
	if err := budget.claim(ctx); !errors.Is(err, errMaxIterations) {
		t.Fatalf("second claim during questions = %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	close(answers["first"])
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	budget.mu.Lock()
	waiters, deadline, left := budget.waiters, budget.deadline, budget.timeLeft
	budget.expireIfDue(oldDeadline)
	budget.mu.Unlock()
	if waiters != 1 || deadline != oldDeadline || left != timeLeft || ctx.Err() != nil {
		t.Fatalf("overlapping wait changed the clock: %d waiters, deadline %v, time left %v, %v", waiters, deadline, left, ctx.Err())
	}
	close(answers["second"])
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	budget.mu.Lock()
	waiters, deadline = budget.waiters, budget.deadline
	budget.expireIfDue(oldDeadline)
	budget.mu.Unlock()
	if waiters != 0 || !deadline.After(oldDeadline) || ctx.Err() != nil {
		t.Fatalf("stale callback after final answer: %d waiters, deadline %v, %v", waiters, deadline, ctx.Err())
	}
}

func TestRunBudgetRejectsPauseWhenDeadlineIsDue(t *testing.T) {
	ctx, budget := newRunBudget(t.Context(), providerconfig.ChatConfig{MaxDuration: time.Hour})
	defer budget.finish(ctx, nil)
	// Make the deadline due before a timer callback can settle it.
	budget.mu.Lock()
	pending := budget.timer.Stop()
	budget.deadline = time.Now().Add(-time.Second)
	budget.mu.Unlock()
	if !pending || ctx.Err() != nil {
		t.Fatalf("timer pending = %t, context error = %v before pause", pending, ctx.Err())
	}
	if err := budget.pause(ctx); !errors.Is(err, errMaxDuration) {
		t.Fatalf("pause after the deadline = %v, want max_duration", err)
	}
	if budget.waiters != 0 || !errors.Is(context.Cause(ctx), errMaxDuration) {
		t.Fatalf("waiters = %d, cancellation cause = %v", budget.waiters, context.Cause(ctx))
	}
}

func TestAskUserValidatesOptionsBeforeWaiting(t *testing.T) {
	engine, s := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{}))
	ctx, budget := newRunBudget(t.Context(), engine.Config)
	defer budget.finish(ctx, nil)
	deadline := budget.deadline
	catalog, _ := engine.Skills(s.Workspace)
	var questions []Question
	registry := engine.registry(s, RunOptions{Ask: func(_ context.Context, q Question) (string, error) {
		questions = append(questions, q)
		budget.mu.Lock()
		paused := budget.waiters == 1 && budget.timeLeft > 0
		budget.mu.Unlock()
		if !paused {
			t.Error("question reached Ask without pausing the budget")
		}
		return "answer", nil
	}}, catalog, budget)
	for _, args := range []string{
		`{"question":"choose","options":["first",null]}`,
		`{"question":"choose","options":[2]}`,
		`{"question":"choose","options":[false]}`,
		`{"question":"choose","options":[{}]}`,
		`{"question":"choose","options":[[]]}`,
	} {
		_, err := registry.Execute(ctx, tools.Env{}, "ask_user", json.RawMessage(args))
		budget.mu.Lock()
		unchanged := budget.deadline == deadline && budget.waiters == 0 && budget.timeLeft == 0 &&
			budget.stepsLeft == engine.Config.MaxIterations
		budget.mu.Unlock()
		if err == nil || len(questions) != 0 || !unchanged || ctx.Err() != nil {
			t.Fatalf("invalid options %s returned %v; Ask calls = %d, budget unchanged = %t, context error = %v", args, err, len(questions), unchanged, ctx.Err())
		}
	}
	const validArgs = `{"question":"choose","options":["first","","  ","null"],"multiple":true}`
	result, err := registry.Execute(ctx, tools.Env{}, "ask_user", json.RawMessage(validArgs))
	if err != nil || result.Text != "answer" || len(questions) != 1 {
		t.Fatalf("valid options returned %q, %v; questions = %+v", result.Text, err, questions)
	}
	q := questions[0]
	if q.Question != "choose" || !q.Multiple || !slices.Equal(q.Options, []string{"first", "", "  ", "null"}) {
		t.Fatalf("Ask received %+v", q)
	}
}

func TestRootQuestionOutlivesRegistryTimeoutAndCancels(t *testing.T) {
	engine, s := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{}))
	caller, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx, budget := newRunBudget(caller, engine.Config)
	defer budget.finish(ctx, nil)
	catalog, _ := engine.Skills(s.Workspace)
	entered := make(chan context.Context, 1)
	registry := engine.registry(s, RunOptions{Ask: func(ctx context.Context, _ Question) (string, error) {
		entered <- ctx
		<-ctx.Done()
		return "", ctx.Err()
	}}, catalog, budget)
	registry.Timeout = 20 * time.Millisecond
	for _, args := range []string{`{"question":" "}`, `{"question":null}`, `{"question":12}`} {
		if _, err := registry.Execute(ctx, tools.Env{}, "ask_user", json.RawMessage(args)); err == nil {
			t.Fatalf("invalid question accepted: %s", args)
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := registry.Execute(ctx, tools.Env{}, "ask_user", json.RawMessage(questionArgs))
		done <- err
	}()
	select {
	case askCtx := <-entered:
		if askCtx != ctx {
			t.Fatal("root question did not inherit its context directly")
		}
	case err := <-done:
		t.Fatalf("question failed before callback: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("registry cut off question: %v", err)
	case <-time.After(3 * registry.Timeout):
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || budget.waiters != 0 {
		t.Fatalf("question returned %v; remaining waiters %d", err, budget.waiters)
	}
}

func TestChildQuestionInheritsTaskDeadline(t *testing.T) {
	engine, s := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{
		ToolCalls: []providerapi.ToolCall{questionCall("child-question")}, Outcome: providerapi.CompletionComplete, FinishReason: "tool_calls",
	}))
	engine.Config.Task = nil
	engine.Config.MaxIterations = 0
	ctx, budget := newRunBudget(t.Context(), engine.Config)
	defer budget.finish(ctx, nil)
	catalog, _ := engine.Skills(s.Workspace)
	var question Question
	var deadline time.Time
	registry := engine.registry(s, RunOptions{Ask: func(ctx context.Context, q Question) (string, error) {
		question = q
		deadline, _ = ctx.Deadline()
		<-ctx.Done()
		return "", ctx.Err()
	}}, catalog, budget)
	registry.Timeout = 300 * time.Millisecond
	outer, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	start := time.Now()
	result, err := registry.Execute(outer, tools.Env{}, "task", json.RawMessage(`{"prompt":"ask"}`))
	if err != nil {
		t.Fatal(err)
	}
	body := toolResultBody(t, providerapi.Message{Content: result.Text})
	if !result.Failed || question.TaskID == "" || question.TaskID != body["task_id"] ||
		deadline.Before(start.Add(registry.Timeout)) || deadline.After(start.Add(time.Second)) ||
		!strings.Contains(body["error"], context.DeadlineExceeded.Error()) || ctx.Err() != nil {
		t.Fatalf("task result = %+v, question = %+v, deadline = %v", body, question, deadline)
	}
}

func TestRunChargesNativeCompactionAndActualSummaryFallback(t *testing.T) {
	for _, test := range []struct {
		name           string
		steps, summary int
		stream         int
		manual         bool
	}{
		{name: "fallback denied", steps: 1},
		{name: "summary saved before stream denied", steps: 2, summary: 1},
		{name: "all three requests admitted", steps: 3, summary: 1, stream: 1},
		{name: "manual compaction has its own request deadlines", steps: 1, summary: 1, manual: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			native, summary, stream := 0, 0, 0
			checkDeadline := func(ctx context.Context) {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > 90*time.Second || time.Until(deadline) < 85*time.Second {
					t.Errorf("compaction request deadline = %v, %t", deadline, ok)
				}
			}
			b := nativeCompactionBinding(nativeRunTestProvider{
				compact: func(ctx context.Context) error {
					native++
					checkDeadline(ctx)
					return &providerapi.ProviderError{Provider: "test", Kind: providerapi.ErrorProtocol, Err: errors.New("invalid compacted window")}
				},
				runTestProvider: runTestProvider{
					complete: func(ctx context.Context) (providerapi.CompletionResponse, error) {
						summary++
						checkDeadline(ctx)
						return providerapi.CompletionResponse{Content: "short summary", Outcome: providerapi.CompletionComplete}, nil
					},
					stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
						stream++
						return respond(h, "done")
					},
				},
			})
			engine, s := newTestEngine(t, b)
			engine.Config.Compaction, engine.Config.MaxIterations = nil, test.steps
			s = seedCompactionSummary(t, engine, s, "prior summary", oldCompactionReplay())
			want := snapshotCompactionState(s)
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("earlier words ", 1050)})
			through := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "old reply"})
			current := strings.Repeat("new details ", 900)
			var err error
			if test.manual {
				engine.Config.MaxDuration = time.Nanosecond
				appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: current})
				err = engine.Compact(t.Context(), s.ID, "focus")
			} else {
				_, err = engine.Run(t.Context(), s.ID, current, RunOptions{})
			}
			var wantErr error
			if !test.manual && test.stream == 0 {
				wantErr = errMaxIterations
			}
			if !errors.Is(err, wantErr) || native != 1 || summary != test.summary || stream != test.stream {
				t.Errorf("run = %v, model calls native=%d summary=%d stream=%d", err, native, summary, stream)
			}
			if test.summary > 0 {
				want.Summary, want.SummaryThrough, want.SummaryReplay = "short summary", through, nil
			}
			assertCompactionState(t, readCompactionSession(t, engine, s.ID), want)
			if test.summary == 0 {
				native, summary, stream = 0, 0, 0
				assertBudgetStopsCompaction(t, engine, want, wantErr)
				if native != 1 || summary != 0 || stream != 0 {
					t.Errorf("direct compaction calls: native=%d summary=%d stream=%d", native, summary, stream)
				}
			}
		})
	}
}

func TestRunChargesSummaryAndNewStreamAfterOverflow(t *testing.T) {
	for _, test := range []struct {
		steps, summary, stream int
		wantErr                error
	}{
		{1, 0, 1, errMaxIterations},
		{2, 1, 1, errMaxIterations},
		{3, 1, 2, nil},
	} {
		stream, summary := 0, 0
		b := runBinding(runTestProvider{
			complete: func(context.Context) (providerapi.CompletionResponse, error) {
				summary++
				return providerapi.CompletionResponse{Content: "reduced context", Outcome: providerapi.CompletionComplete}, nil
			},
			stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				stream++
				if stream == 1 {
					return errors.New("context_length_exceeded")
				}
				return respond(h, "done")
			},
		})
		b.config.ContextWindow, b.config.MaxTokens = 8192, 1024
		engine, s := newMemoryTestEngine(t, b)
		engine.Config.Compaction, engine.Config.MaxIterations = nil, test.steps
		appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "old context"})
		appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "old reply"})
		_, err := engine.Run(t.Context(), s.ID, strings.Repeat("current ", 1100), RunOptions{})
		if !errors.Is(err, test.wantErr) || summary != test.summary || stream != test.stream {
			t.Fatalf("steps = %d, Run = %v, summary = %d, streams = %d", test.steps, err, summary, stream)
		}
	}
}

func TestRunDurationInterruptsNativeCompactionWithoutSummaryFallback(t *testing.T) {
	native, fallback, stream := 0, 0, 0
	b := runBinding(nativeRunTestProvider{
		compact: func(ctx context.Context) error {
			native++
			<-ctx.Done()
			return ctx.Err()
		},
		runTestProvider: runTestProvider{
			complete: func(context.Context) (providerapi.CompletionResponse, error) {
				fallback++
				return providerapi.CompletionResponse{}, errors.New("unexpected summary")
			},
			stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				stream++
				return respond(h, "unexpected stream")
			},
		},
	})
	b.config.ContextWindow, b.config.MaxTokens, b.config.NativeCompaction = 8192, 1024, true
	engine, s := newTestEngine(t, b)
	engine.Config.Compaction, engine.Config.MaxDuration = nil, time.Second
	s = seedCompactionSummary(t, engine, s, "prior summary", oldCompactionReplay())
	want := snapshotCompactionState(s)
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("earlier words ", 1800)})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "old reply"})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := engine.Run(ctx, s.ID, strings.Repeat("new details ", 900), RunOptions{})
	if !errors.Is(err, errMaxDuration) || native != 1 || fallback != 0 || stream != 0 {
		t.Fatalf("Run = %v, model calls native=%d summary=%d stream=%d", err, native, fallback, stream)
	}
	assertCompactionState(t, readCompactionSession(t, engine, s.ID), want)
	native, fallback, stream = 0, 0, 0
	assertBudgetStopsCompaction(t, engine, want, errMaxDuration)
	if native != 1 || fallback != 0 || stream != 0 {
		t.Errorf("direct compaction calls: native=%d summary=%d stream=%d", native, fallback, stream)
	}
}

func assertBudgetStopsCompaction(t *testing.T, engine *Engine, want session.Session, wantErr error) {
	t.Helper()
	s, token, records, release := lockCompactionHistory(t, engine, want.ID)
	defer release()
	ctx, budget := newRunBudget(t.Context(), engine.Config)
	defer budget.finish(ctx, nil)
	if changed, err := engine.compact(ctx, &s, token, records, "", RunOptions{}, budget); changed || !errors.Is(err, wantErr) {
		t.Fatalf("compact = %t, %v, want no change and %v", changed, err, wantErr)
	}
	assertCompactionState(t, s, want)
	assertCompactionState(t, readCompactionSession(t, engine, s.ID), want)
}

func TestRunDoesNotChargeSkippedCompaction(t *testing.T) {
	requests := 0
	b := runBinding(runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		requests++
		return respond(h, "done")
	}})
	b.config.ContextWindow, b.config.MaxTokens = 8192, 1024
	engine, s := newMemoryTestEngine(t, b)
	engine.Config.Compaction, engine.Config.MaxIterations = nil, 1
	in := strings.Repeat("a", 18400)
	if text, err := engine.Run(t.Context(), s.ID, in, RunOptions{}); err != nil || text != "done" || requests != 1 {
		t.Fatalf("Run = %q, %v, streams = %d", text, err, requests)
	}
}
