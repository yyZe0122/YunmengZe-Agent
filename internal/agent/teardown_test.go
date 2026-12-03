package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/mcp"
	"github.com/yyZe0122/yunmengze-agent/internal/platform/proctree"
	"github.com/yyZe0122/yunmengze-agent/internal/providerconfig"
	"github.com/yyZe0122/yunmengze-agent/internal/session"
	"github.com/yyZe0122/yunmengze-agent/internal/tools"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func TestRunSharesTeardownDeadlineAcrossParentAndChildren(t *testing.T) {
	for _, test := range []struct {
		name           string
		limit          time.Duration
		callerDeadline bool
		cause          error
	}{
		{name: "caller cancellation", cause: context.Canceled},
		{name: "caller deadline", callerDeadline: true, cause: context.DeadlineExceeded},
		{name: "active duration expires", limit: time.Second, cause: errMaxDuration},
	} {
		t.Run(test.name, func(t *testing.T) {
			parentCalls := []providerapi.ToolCall{
				{ID: "child-tools", Name: "task", Arguments: `{"prompt":"tools","independent":true}`},
				{ID: "child-partial", Name: "task", Arguments: `{"prompt":"partial","independent":true}`},
			}
			parentCalls = append(parentCalls, teardownToolCalls(10)...)
			parentRequests := 0
			parent := runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				parentRequests++
				return respond(h, "", parentCalls...)
			}}
			engine, root := newMemoryTestEngine(t, runBinding(parent))
			engine.Config.MaxDuration = test.limit
			engine.Config.MaxIterations = 10
			engine.mcp.Servers = map[string]providerconfig.MCPServer{"test": {}}

			mcpEntered, partialEntered := make(chan struct{}, 1), make(chan struct{}, 1)
			processDeadlines := make(chan time.Time, 2)
			client := teardownTestMCP{mcpEntered, processDeadlines}
			childCalls := append([]providerapi.ToolCall{{ID: "mcp-result", Name: "mcp_test", Arguments: `{"tool":"work"}`}}, teardownToolCalls(3)...)
			enableChildModel(engine, runTestProvider{stream: func(ctx context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				switch req.Messages[len(req.Messages)-1].Content {
				case "tools":
					return respond(h, "", childCalls...)
				case "partial":
					if err := h(providerapi.StreamEvent{Type: providerapi.StreamThinking, ThinkingDelta: "partial thought"}); err != nil {
						return err
					}
					if err := h(providerapi.StreamEvent{Type: providerapi.StreamDelta, ContentDelta: "partial body"}); err != nil {
						return err
					}
					partialEntered <- struct{}{}
					<-ctx.Done()
					processDeadlines <- proctree.TeardownDeadline(ctx)
					return errors.New("stream interrupted")
				default:
					t.Error("child requested new inference after the trigger")
					return respond(h, "unexpected response")
				}
			}})

			type write struct {
				session  string
				deadline time.Time
				message  providerapi.Message
			}
			var writes []write
			var savesMu sync.Mutex
			engine.appendResult = func(ctx context.Context, id, token string, msg providerapi.Message, usage providerapi.Usage) (int64, error) {
				if msg.Role != providerapi.RoleTool && msg.Content != "partial body" {
					return engine.store.AppendWithLease(ctx, id, token, msg, usage)
				}
				deadline, ok := ctx.Deadline()
				if !ok || ctx.Err() != nil || proctree.TeardownDeadline(ctx) != deadline {
					t.Errorf("save context for %s/%s has deadline %v and error %v", id, msg.ToolCallID, deadline, ctx.Err())
				}
				savesMu.Lock()
				writes = append(writes, write{id, deadline, msg})
				savesMu.Unlock()
				return engine.store.AppendWithLease(ctx, id, token, msg, usage)
			}

			var callerDeadline time.Time
			var ctx context.Context
			var cancel context.CancelFunc
			if test.callerDeadline {
				callerDeadline = time.Now().Add(time.Second)
				ctx, cancel = context.WithDeadline(t.Context(), callerDeadline)
			} else {
				ctx, cancel = context.WithCancel(t.Context())
			}
			defer cancel()
			done := make(chan error, 1)
			var tasks, tools int
			go func() {
				_, err := engine.Run(ctx, root.ID, "start children", RunOptions{Emit: func(event Event) {
					switch event.Type {
					case "task_start":
						tasks++
						engine.mu.Lock()
						engine.mcpClients[event.TaskID+"/test"] = &mcpConnection{session: client, cancel: func() {}}
						engine.mu.Unlock()
					case "tool_start":
						tools++
					}
				}})
				done <- err
			}()
			teardownValue(t, mcpEntered)
			teardownValue(t, partialEntered)
			if test.limit == 0 && !test.callerDeadline {
				cancel()
			}
			if err := teardownValue(t, done); !errors.Is(err, test.cause) || test.limit > 0 && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Run = %v", err)
			}
			if parentRequests != 1 || tasks != 2 || tools != 3 {
				t.Fatalf("dispatched %d model requests, %d children and %d tools", parentRequests, tasks, tools)
			}
			deadline := teardownValue(t, processDeadlines)
			if test.callerDeadline && deadline != callerDeadline.Add(teardownGrace) {
				t.Fatalf("teardown deadline = %v; caller deadline = %v", deadline, callerDeadline)
			}
			if other := teardownValue(t, processDeadlines); other != deadline {
				t.Fatalf("process/stream deadlines differ: %v and %v", deadline, other)
			}
			if remaining := time.Until(deadline); remaining <= 2*time.Second || remaining > teardownGrace {
				t.Fatalf("teardown deadline has %v remaining", remaining)
			}
			if len(writes) != len(parentCalls)+len(childCalls)+1 {
				t.Fatalf("saw %d teardown writes", len(writes))
			}
			for _, save := range writes {
				if save.deadline != deadline {
					t.Errorf("save %s/%s deadline = %v; want %v", save.session, save.message.ToolCallID, save.deadline, deadline)
				}
			}

			parentRecords := sessionRecords(t, engine, root.ID)
			parentResults := parentRecords[2:]
			if len(parentResults) != len(parentCalls) {
				t.Fatalf("saved %d/%d parent results", len(parentResults), len(parentCalls))
			}
			if parentResults[0].Message.ToolCallID == parentCalls[1].ID {
				parentCalls[0], parentCalls[1] = parentCalls[1], parentCalls[0]
			}
			assertCanceledToolBatch(t, parentResults, parentCalls, 2)
			childIDs := map[string]string{
				parentResults[0].Message.ToolCallID: toolResultBody(t, parentResults[0].Message)["task_id"],
				parentResults[1].Message.ToolCallID: toolResultBody(t, parentResults[1].Message)["task_id"],
			}
			toolsID, partialID := childIDs["child-tools"], childIDs["child-partial"]
			if toolsID == "" || partialID == "" || toolsID == partialID {
				t.Fatalf("parent lost the two child results: %+v", parentRecords)
			}
			childRecords := sessionRecords(t, engine, toolsID)
			assertCanceledToolBatch(t, childRecords[2:], childCalls, 1)
			if body := toolResultBody(t, childRecords[2].Message); body["value"] != "finished" {
				t.Fatalf("executed MCP result = %+v", body)
			}
			partialRecords := sessionRecords(t, engine, partialID)
			if len(partialRecords) != 2 || partialRecords[1].Message.Content != "partial body" || partialRecords[1].Message.Thinking != "partial thought" {
				t.Fatalf("partial child output = %+v", partialRecords)
			}
		})
	}
}

func TestTeardownPrioritizesExecutedResultsAndRecoversUnsavedTail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine, s := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{
			Content: "recovered", Outcome: providerapi.CompletionComplete,
		}))
		calls := []providerapi.ToolCall{
			{ID: "first", Name: "task", Arguments: `{"name":"first","independent":true}`},
			{ID: "second", Name: "task", Arguments: `{"name":"second","independent":true}`},
		}
		calls = append(calls, teardownToolCalls(10)...)
		appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, ToolCalls: calls})
		caller, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx, finish, err := engine.beginRun(caller)
		if err != nil {
			t.Fatal(err)
		}
		defer finish()
		token, release, err := engine.acquireSession(ctx, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		firstStarting := make(chan struct{})
		registry := tools.New()
		registry.Register(tools.Tool{Name: "task", Schema: tools.Schema(`{"name":{"type":"string"},"independent":{"type":"boolean"}}`, "name"), Handler: func(_ context.Context, _ tools.Env, raw json.RawMessage) (any, error) {
			if string(raw) != calls[1].Arguments {
				t.Error("task with canceled dispatch reached its handler")
				return nil, errors.New("unexpected dispatch")
			}
			<-firstStarting
			cancel()
			return map[string]string{"result": "executed second"}, nil
		}})
		var saved []string
		engine.appendResult = func(ctx context.Context, id, token string, msg providerapi.Message, usage providerapi.Usage) (int64, error) {
			saved = append(saved, msg.ToolCallID)
			if len(saved) == 4 {
				<-ctx.Done()
				return 0, ctx.Err()
			}
			return engine.store.AppendWithLease(ctx, id, token, msg, usage)
		}
		_, err = engine.executeTools(ctx, s.ID, token, registry, tools.Env{}, calls, RunOptions{Emit: func(event Event) {
			if event.Type == "tool_start" && event.Text == calls[0].Arguments {
				close(firstStarting)
				<-ctx.Done()
			}
		}})
		if releaseErr := release(); releaseErr != nil {
			t.Fatal(releaseErr)
		}
		if !errors.Is(err, context.DeadlineExceeded) || strings.Join(saved, ",") != "second,first,glob-0,glob-1" {
			t.Fatalf("save attempts = %v, executeTools = %v", saved, err)
		}
		before := sessionRecords(t, engine, s.ID)
		if len(before) != 4 || toolResultBody(t, before[1].Message)["result"] != "executed second" ||
			toolResultBody(t, before[2].Message)["status"] != "not_executed" ||
			toolResultBody(t, before[3].Message)["status"] != "not_executed" {
			t.Fatalf("teardown records = %+v", before)
		}
		engine.appendResult = engine.store.AppendWithLease
		if text, err := engine.Run(t.Context(), s.ID, "resume", RunOptions{}); err != nil || text != "recovered" {
			t.Fatalf("next Run = %q, %v", text, err)
		}
		records := sessionRecords(t, engine, s.ID)
		if len(records) != len(calls)+3 {
			t.Fatalf("recovered history = %+v", records)
		}
		for i, call := range calls[3:] {
			assertUnknownToolResult(t, records[i+4].Message, call)
		}
	})
}

func TestEngineCloseKeepsFirstTeardownDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine, _ := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{}))
		caller, cancel := context.WithCancel(t.Context())
		defer cancel()
		alreadyCanceled, finishFirst, err := engine.beginRun(caller)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		firstDeadline := proctree.TeardownDeadline(alreadyCanceled)
		time.Sleep(time.Second)
		active, finishSecond, err := engine.beginRun(t.Context())
		if err != nil {
			finishFirst()
			t.Fatal(err)
		}
		closeDone := make(chan error, 1)
		go func() { closeDone <- engine.Close() }()
		<-active.Done()
		firstAgain, closeDeadline := proctree.TeardownDeadline(alreadyCanceled), proctree.TeardownDeadline(active)
		finishFirst()
		finishSecond()
		if err := <-closeDone; err != nil {
			t.Fatal(err)
		}
		if firstAgain != firstDeadline || closeDeadline.Sub(firstDeadline) != time.Second {
			t.Fatalf("first deadline=%v, after Close=%v, second run=%v", firstDeadline, firstAgain, closeDeadline)
		}
	})
}

func TestEngineCloseUsesEarlierTriggerThanCallerDeadline(t *testing.T) {
	t.Parallel()
	engine, item := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{}))
	closeDeadlines := make(chan time.Time, 1)
	engine.mcpClients[item.ID+"/test"] = &mcpConnection{
		session: deadlineRecordingMCP{deadlines: closeDeadlines}, cancel: func() {},
	}
	callerDeadline := time.Now().Add(400 * time.Millisecond)
	caller, cancel := context.WithDeadline(t.Context(), callerDeadline)
	defer cancel()
	ctx, finishRun, err := engine.beginRun(caller)
	if err != nil {
		t.Fatal(err)
	}
	finish := sync.OnceFunc(finishRun)
	defer finish()
	run := lifetimeOf(ctx)
	run.mu.Lock()
	unlock := sync.OnceFunc(run.mu.Unlock)
	defer unlock()

	closed := make(chan error, 1)
	go func() { closed <- engine.Close() }()
	for engine.mu.TryLock() {
		engine.mu.Unlock()
		if caller.Err() != nil {
			t.Fatal("engine did not start closing before the caller deadline")
		}
		time.Sleep(time.Millisecond)
	}
	if caller.Err() != nil {
		t.Fatal("caller deadline expired before the engine started closing")
	}
	<-ctx.Done()
	unlock()
	closeDeadline := teardownValue(t, closeDeadlines)
	if got := proctree.TeardownDeadline(ctx); got != closeDeadline || !closeDeadline.Before(callerDeadline.Add(teardownGrace)) {
		t.Fatalf("run deadline = %v, engine close = %v, caller + grace = %v", got, closeDeadline, callerDeadline.Add(teardownGrace))
	}
	finish()
	if err := teardownValue(t, closed); err != nil {
		t.Fatal(err)
	}
}

func TestRunLifetimeLatchesManualCancellationBeforeFirstRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		caller, cancel := context.WithCancel(t.Context())
		ctx, run := newRunLifetime(caller)
		defer run.finish()
		trigger := time.Now()
		cancel()
		time.Sleep(200 * time.Millisecond)
		if got, want := proctree.TeardownDeadline(ctx), trigger.Add(teardownGrace); got != want {
			t.Fatalf("teardown deadline = %v, want %v", got, want)
		}
	})
}

func TestRunLifetimeTightensContextAlreadyWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		trigger := time.Now()
		caller, cancel := context.WithDeadline(t.Context(), trigger.Add(time.Second))
		defer cancel()
		_, run := newRunLifetime(caller)
		defer run.finish()
		<-caller.Done()
		cleanup := run.resultContext()
		if got, _ := cleanup.Deadline(); got != trigger.Add(time.Second+teardownGrace) {
			t.Fatalf("initial deadline = %v", got)
		}
		run.stop(trigger, context.Canceled)
		if got := run.resultContext(); got != cleanup {
			t.Fatal("tightening replaced the context already used by writers")
		}
		if got, _ := cleanup.Deadline(); got != trigger.Add(teardownGrace) {
			t.Fatalf("tightened deadline = %v", got)
		}
		<-cleanup.Done()
		if cleanup.Err() != context.DeadlineExceeded || time.Now() != trigger.Add(teardownGrace) {
			t.Fatalf("cleanup expired at %v with %v", time.Now(), cleanup.Err())
		}
	})
}

func TestRunBudgetFinishReturnsMaxDurationAfterSuccessfulLoop(t *testing.T) {
	engine, item := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{
		Content: "saved answer", Outcome: providerapi.CompletionComplete,
	}))
	runCtx, finish, err := engine.beginRun(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	ctx, budget := newRunBudget(runCtx, engine.Config)
	defer budget.finish(ctx, nil)
	text, err := engine.run(ctx, item.ID, "finish just at the deadline", RunOptions{}, budget)
	if err != nil || text != "saved answer" {
		t.Fatalf("run loop = %q, %v", text, err)
	}
	// The duration has elapsed at finalization, but the timer has not run.
	budget.mu.Lock()
	budget.deadline = time.Now()
	budget.mu.Unlock()
	if got := budget.finish(ctx, err); !errors.Is(got, errMaxDuration) || !errors.Is(got, context.DeadlineExceeded) {
		t.Fatalf("run finalized with %v", got)
	}
}

func TestRunBudgetFinishKeepsEarlierMaxDuration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		caller, cancel := context.WithCancel(t.Context())
		defer cancel()
		const duration = time.Second
		cleanupErr := errors.New("cannot save partial response")
		p := runTestProvider{stream: func(ctx context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
			if err := h(providerapi.StreamEvent{Type: providerapi.StreamDelta, ContentDelta: "partial response"}); err != nil {
				return err
			}
			time.Sleep(duration + time.Millisecond)
			cancel()
			return &providerapi.ProviderError{Provider: "test", Kind: providerapi.ErrorUnavailable, Err: ctx.Err()}
		}}
		engine, item := newMemoryTestEngine(t, runBinding(p))
		engine.Config.MaxDuration = duration
		engine.appendResult = func(context.Context, string, string, providerapi.Message, providerapi.Usage) (int64, error) {
			return 0, cleanupErr
		}
		runCtx, finish, err := engine.beginRun(caller)
		if err != nil {
			t.Fatal(err)
		}
		defer finish()
		ctx, budget := newRunBudget(runCtx, engine.Config)
		budget.timer.Stop() // Withhold the timer callback until finalization checks the clock.

		_, err = engine.run(ctx, item.ID, "cancel after max_duration", RunOptions{}, budget)
		if !errors.Is(err, context.Canceled) || context.Cause(ctx) != context.Canceled {
			t.Fatalf("the caller did not publish cancellation first: %v, %v", err, context.Cause(ctx))
		}
		if err = budget.finish(ctx, err); !errors.Is(err, errMaxDuration) ||
			!errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, cleanupErr) || errors.Is(err, context.Canceled) {
			t.Fatalf("run finalized with %v", err)
		}
		if got, want := proctree.TeardownDeadline(ctx), budget.deadline.Add(teardownGrace); got != want {
			t.Fatalf("teardown deadline = %v, want %v", got, want)
		}
	})
}

func TestRunPreservesCallerDeadlineCausePublishedDuringSave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deadline := time.Now().Add(time.Second)
		cause := errors.New("caller reached its deadline")
		parent, cancel := context.WithDeadlineCause(t.Context(), deadline, cause)
		defer cancel()
		publish := make(chan struct{})
		caller := gatedDeadlineCause{Context: parent, done: publish}
		const answer = "already displayed"
		var runCtx context.Context
		p := runTestProvider{stream: func(ctx context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
			runCtx = ctx
			if err := respond(h, answer); err != nil {
				return err
			}
			<-parent.Done()
			return nil
		}}
		engine, item := newMemoryTestEngine(t, runBinding(p))
		engine.appendResult = func(ctx context.Context, id, token string, msg providerapi.Message, usage providerapi.Usage) (int64, error) {
			if got, _ := ctx.Deadline(); got != deadline.Add(teardownGrace) || runCtx.Err() != nil {
				t.Errorf("save deadline = %v, run cancellation before publication = %v", got, runCtx.Err())
			}
			close(publish)
			<-runCtx.Done()
			return engine.store.AppendWithLease(ctx, id, token, msg, usage)
		}
		text, err := engine.Run(caller, item.ID, "answer before cancellation is published", RunOptions{})
		if text != answer || !errors.Is(err, cause) {
			t.Fatalf("Run = %q, %v, want %q and %v", text, err, answer, cause)
		}
	})
}

func TestSaveResultUsesGraceBeforeCallerDeadlineIsPublished(t *testing.T) {
	engine, item := newTestEngine(t, testBinding(providerapi.CompletionResponse{}))
	token, release, err := engine.acquireSession(t.Context(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	deadline := time.Now().Add(-time.Millisecond)
	ctx, finish, err := engine.beginRun(deadlineBeforeErr{Context: t.Context(), deadline: deadline})
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	if ctx.Err() != nil {
		t.Fatalf("caller context published cancellation early: %v", ctx.Err())
	}
	message := providerapi.Message{Role: providerapi.RoleAssistant, Content: "already displayed"}
	if err := engine.saveResult(ctx, item.ID, token, message, providerapi.Usage{}); err != nil {
		t.Fatal(err)
	}
	if got, want := proctree.TeardownDeadline(ctx), deadline.Add(teardownGrace); got != want {
		t.Fatalf("teardown deadline = %v, want %v", got, want)
	}
	if records := sessionRecords(t, engine, item.ID); len(records) != 1 || records[0].Message.Content != message.Content {
		t.Fatalf("records = %+v", records)
	}
}

func TestRunExceedsTeardownGraceNormally(t *testing.T) {
	t.Parallel()
	p := runTestProvider{stream: func(ctx context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		time.Sleep(teardownGrace + 200*time.Millisecond)
		if err := ctx.Err(); err != nil {
			return err
		}
		return respond(h, "long answer")
	}}
	engine, item := newTestEngine(t, runBinding(p))
	if text, err := engine.Run(t.Context(), item.ID, "long request", RunOptions{}); text != "long answer" || err != nil {
		t.Fatalf("Run = %q, %v", text, err)
	}
	if records := sessionRecords(t, engine, item.ID); len(records) != 2 || records[1].Message.Content != "long answer" {
		t.Fatalf("records = %+v", records)
	}
}

func TestEngineCloseLeavesStoreOpenWhileRunStillWriting(t *testing.T) {
	entered := make(chan struct{}, 1)
	deadlines := make(chan time.Time, 1)
	resume := make(chan struct{})
	finish := sync.OnceFunc(func() { close(resume) })
	defer finish()
	p := runTestProvider{stream: func(ctx context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		if err := h(providerapi.StreamEvent{Type: providerapi.StreamDelta, ContentDelta: "unfinished"}); err != nil {
			return err
		}
		entered <- struct{}{}
		<-ctx.Done()
		deadlines <- proctree.TeardownDeadline(ctx)
		<-resume
		return ctx.Err()
	}}
	engine := makeTestEngine(t, runBinding(p), t.TempDir(), session.NewMemory())
	t.Cleanup(func() { _ = engine.store.Close() })
	item, err := engine.NewSession(t.Context(), session.Agent, "")
	if err != nil {
		t.Fatal(err)
	}
	runDone, closeDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := engine.Run(t.Context(), item.ID, "active writer", RunOptions{})
		runDone <- err
	}()
	teardownValue(t, entered)
	go func() { closeDone <- engine.Close() }()
	deadline := teardownValue(t, deadlines)
	if _, err := engine.NewSession(t.Context(), session.Agent, ""); !errors.Is(err, errEngineClosed) {
		t.Fatalf("NewSession during Close = %v", err)
	}
	if err := engine.Compact(t.Context(), item.ID, ""); !errors.Is(err, errEngineClosed) {
		t.Fatalf("Compact during Close = %v", err)
	}
	if err := engine.ConfigureSession(t.Context(), item.ID, session.Plan, item.Model); !errors.Is(err, errEngineClosed) {
		t.Fatalf("ConfigureSession during Close = %v", err)
	}
	if _, err := engine.Run(t.Context(), item.ID, "new run", RunOptions{}); !errors.Is(err, errEngineClosed) {
		t.Fatalf("Run during Close = %v", err)
	}
	err = teardownValue(t, closeDone)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "active runs") {
		t.Fatalf("Close with an active writer = %v", err)
	}
	if elapsed := time.Since(deadline); elapsed < 0 || elapsed > time.Second {
		t.Fatalf("Close finished %v relative to the run's deadline", elapsed)
	}
	if _, err := engine.store.Get(t.Context(), item.ID); err != nil {
		t.Fatalf("Close closed the Store while the writer was active: %v", err)
	}
	if _, err := engine.store.Acquire(t.Context(), item.ID); !errors.Is(err, session.ErrBusy) {
		t.Fatalf("active writer's lease = %v", err)
	}
	finish()
	if err := teardownValue(t, runDone); !errors.Is(err, context.Canceled) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run canceled by Engine.Close = %v", err)
	}
	if records := sessionRecords(t, engine, item.ID); len(records) != 1 {
		t.Fatalf("late partial response reached the Store: %+v", records)
	}
	if again := engine.Close(); again != err {
		t.Fatalf("repeated Close = %v; first Close = %v", again, err)
	}
}

func TestShellToolTimeoutDoesNotCancelRunOrNextSubmission(t *testing.T) {
	command := "sleep 10"
	if runtime.GOOS == "windows" {
		command = "Start-Sleep -Seconds 10"
	}
	requests := 0
	p := runTestProvider{stream: func(ctx context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		if ctx.Err() != nil {
			t.Errorf("model request has canceled context: %v", ctx.Err())
		}
		requests++
		switch requests {
		case 1:
			return respond(h, "", providerapi.ToolCall{ID: "local-timeout", Name: "shell", Arguments: fmt.Sprintf(`{"command":%q,"timeout_seconds":1}`, command)})
		case 2:
			msg := req.Messages[len(req.Messages)-1]
			var result struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal([]byte(msg.Content), &result); err != nil || result.Status != "tool_timeout" {
				t.Errorf("shell result = %s, %v", msg.Content, err)
			}
			return respond(h, "continued")
		default:
			return respond(h, "new turn")
		}
	}}
	engine, item := newMemoryTestEngine(t, runBinding(p))
	engine.appendResult = func(ctx context.Context, id, token string, msg providerapi.Message, usage providerapi.Usage) (int64, error) {
		if deadline, ok := ctx.Deadline(); ok {
			t.Errorf("tool-local timeout set a root teardown deadline: %v", deadline)
		}
		return engine.store.AppendWithLease(ctx, id, token, msg, usage)
	}
	if text, err := engine.Run(t.Context(), item.ID, "first", RunOptions{}); text != "continued" || err != nil {
		t.Fatalf("first Run = %q, %v", text, err)
	}
	if text, err := engine.Run(t.Context(), item.ID, "second", RunOptions{}); text != "new turn" || err != nil {
		t.Fatalf("next Run = %q, %v", text, err)
	}
}

func teardownToolCalls(count int) []providerapi.ToolCall {
	calls := make([]providerapi.ToolCall, count)
	for i := range calls {
		calls[i] = providerapi.ToolCall{ID: fmt.Sprintf("glob-%d", i), Name: "glob", Arguments: `{"pattern":"unused.txt"}`}
	}
	return calls
}

func assertCanceledToolBatch(t *testing.T, records []session.Record, calls []providerapi.ToolCall, ran int) {
	t.Helper()
	if len(records) != len(calls) {
		t.Fatalf("saved %d/%d tool results", len(records), len(calls))
	}
	for i, record := range records {
		msg := record.Message
		body := toolResultBody(t, msg)
		if msg.ToolCallID != calls[i].ID || (body["status"] != "not_executed") != (i < ran) {
			t.Errorf("result %d = %s %+v", i, msg.ToolCallID, body)
		}
	}
}

type teardownTestMCP struct {
	entered   chan<- struct{}
	deadlines chan<- time.Time
}

func (c teardownTestMCP) ListTools(context.Context) ([]mcp.ToolDesc, error) { return nil, nil }

func (c teardownTestMCP) CallTool(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
	c.entered <- struct{}{}
	<-ctx.Done()
	c.deadlines <- proctree.TeardownDeadline(ctx)
	return json.RawMessage(`{"value":"finished"}`), nil
}

func (c teardownTestMCP) Close() error { return nil }

type deadlineRecordingMCP struct {
	teardownTestMCP
	deadlines chan<- time.Time
}

func (c deadlineRecordingMCP) CloseContext(ctx context.Context) error {
	deadline, _ := ctx.Deadline()
	c.deadlines <- deadline
	return nil
}

type deadlineBeforeErr struct {
	context.Context
	deadline time.Time
}

func (c deadlineBeforeErr) Deadline() (time.Time, bool) { return c.deadline, true }

type gatedDeadlineCause struct {
	context.Context
	done <-chan struct{}
}

func (c gatedDeadlineCause) Done() <-chan struct{} { return c.done }

func (c gatedDeadlineCause) Err() error {
	select {
	case <-c.done:
		return c.Context.Err()
	default:
		return nil
	}
}

func teardownValue[T any](t *testing.T, result <-chan T) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-time.After(6 * time.Second):
		t.Fatal("timed out waiting for teardown test")
	}
	var zero T
	return zero
}
