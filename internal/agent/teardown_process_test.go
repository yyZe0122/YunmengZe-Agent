package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/mcp"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/tools"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestShellDrainStopsAtTightenedRunDeadline(t *testing.T) {
	t.Parallel()
	ready := filepath.Join(t.TempDir(), "holding-stdout")
	const helper = "-test.run=^TestAgentTeardownProcessHelper$"
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	command := "STARSCODE_TEARDOWN_HELPER=shell-launch STARSCODE_TEARDOWN_PATH=" + quote(ready) +
		" exec " + quote(os.Args[0]) + " " + quote(helper)
	if runtime.GOOS == "windows" {
		quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
		command = "$env:STARSCODE_TEARDOWN_HELPER='shell-launch'; $env:STARSCODE_TEARDOWN_PATH=" + quote(ready) +
			"; & " + quote(os.Args[0]) + " " + quote(helper) + "; exit $LASTEXITCODE"
	}
	args, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		t.Fatal(err)
	}
	ctx, run := newRunLifetime(t.Context())
	defer run.finish()
	type shellOutcome struct {
		tools.Result
		err error
		at  time.Time
	}
	done := make(chan shellOutcome, 1)
	go func() {
		result, err := tools.New().Execute(ctx, tools.Env{Workspace: filepath.Dir(ready)}, "shell", args)
		done <- shellOutcome{result, err, time.Now()}
	}()
	waitForAgentHelperFile(t, ready)
	address, err := os.ReadFile(ready + ".addr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if conn, err := net.DialTimeout("tcp4", string(address), 200*time.Millisecond); err == nil {
			_ = conn.Close()
		}
	})
	run.stop(time.Now(), context.Canceled)
	old := proctree.TeardownDeadline(ctx)
	// Allow the initial tree termination attempt, including taskkill's
	// 1.5-second budget, to finish while the detached grandchild holds stdout.
	select {
	case result := <-done:
		t.Fatalf("shell exited before the drain deadline could tighten: %s (%v)", result.Text, result.err)
	case <-time.After(1700 * time.Millisecond):
	}
	tightened := time.Now().Add(150 * time.Millisecond)
	run.stop(tightened.Add(-teardownGrace), context.Canceled)

	outcome := teardownValue(t, done)
	if outcome.err != nil || !outcome.Failed || !strings.Contains(outcome.Text, "shell output drain exceeded") ||
		strings.Contains(outcome.Text, "process sentinel") {
		t.Fatalf("shell = %s, %v", outcome.Text, outcome.err)
	}
	if late := outcome.at.Sub(tightened); late < 0 || late > 500*time.Millisecond || !outcome.at.Before(old) {
		t.Fatalf("shell ended at %v, tightened deadline=%v, initial deadline=%v", outcome.at, tightened, old)
	}
	t.Logf("shell returned %s after the tightened deadline", outcome.at.Sub(tightened))
}

func TestRunTeardownWithContendedFileIOLock(t *testing.T) {
	for _, test := range []struct {
		name  string
		limit time.Duration
		cause error
	}{
		{name: "caller cancellation", cause: context.Canceled},
		{name: "active duration expires", limit: 2 * time.Second, cause: errMaxDuration},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			calls := teardownToolCalls(12)
			runContexts := make(chan context.Context, 1)
			requests := 0
			p := runTestProvider{stream: func(ctx context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				requests++
				if requests == 1 {
					runContexts <- ctx
					return respond(h, "", calls...)
				}
				return respond(h, "resumed")
			}}
			engine, item := newTestEngine(t, runBinding(p))
			engine.Config.MaxDuration = test.limit
			dir := agentTestSessionDir(engine, item.ID)
			logPath := filepath.Join(dir, "events.jsonl")
			saveContexts := make(chan context.Context, len(calls)+1)
			engine.appendResult = func(ctx context.Context, id, token string, msg providerapi.Message, usage providerapi.Usage) (int64, error) {
				if msg.Role == providerapi.RoleTool {
					saveContexts <- ctx
				}
				return engine.store.AppendWithLease(ctx, id, token, msg, usage)
			}
			toolEnded := make(chan struct{}, 1)
			resume := make(chan struct{})
			allowSave := sync.OnceFunc(func() { close(resume) })
			defer allowSave()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			dispatched := 0
			go func() {
				_, err := engine.Run(ctx, item.ID, "start", RunOptions{Emit: func(event Event) {
					switch event.Type {
					case "tool_start":
						dispatched++
					case "tool_end":
						toolEnded <- struct{}{}
						<-resume
					}
				}})
				done <- err
			}()
			runCtx := teardownValue(t, runContexts)
			teardownValue(t, toolEnded)
			releaseIO := startAgentIOLockProcess(t, filepath.Join(dir, "io.lock"))
			before, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			allowSave()
			if first := teardownValue(t, saveContexts); first != runCtx {
				t.Fatal("first append did not start in the uncanceled run")
			}
			if test.limit == 0 {
				cancel()
			}
			teardownValue(t, runCtx.Done())
			deadline := proctree.TeardownDeadline(runCtx)
			saveCtx := teardownValue(t, saveContexts)
			if saveDeadline, ok := saveCtx.Deadline(); !ok || saveDeadline != deadline {
				t.Fatalf("file append retried using %v, want %v", saveDeadline, deadline)
			}
			err = teardownValue(t, done)
			if !errors.Is(err, test.cause) || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "save tool result") {
				t.Fatalf("Run with held io.lock = %v", err)
			}
			if elapsed := time.Since(deadline); elapsed < 0 || elapsed > time.Second {
				t.Fatalf("Run finished %v relative to the teardown deadline", elapsed)
			}
			if dispatched != 1 || requests != 1 || len(saveContexts) != 0 {
				t.Fatalf("dispatched %d tools, made %d requests, and attempted %d extra saves", dispatched, requests, len(saveContexts))
			}
			releaseIO()
			after, err := os.ReadFile(logPath)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("canceled writes changed the log: %v", err)
			}
			engine.appendResult = engine.store.AppendWithLease
			engine.Config.MaxDuration = 0
			if text, err := engine.Run(t.Context(), item.ID, "recover", RunOptions{Emit: func(event Event) {
				if event.Type == "tool_start" {
					t.Errorf("recovery replayed %s", event.Tool)
				}
			}}); err != nil || text != "resumed" {
				t.Fatalf("next Run = %q, %v", text, err)
			}
			records := sessionRecords(t, engine, item.ID)
			if len(records) != len(calls)+4 {
				t.Fatalf("recovered history = %+v", records)
			}
			for i, call := range calls {
				assertUnknownToolResult(t, records[i+2].Message, call)
			}
		})
	}
}

func TestConfigureSessionPreservesCauseWhileWaitingForIOLock(t *testing.T) {
	t.Parallel()
	engine, item := newTestEngine(t, testBinding(providerapi.CompletionResponse{}))
	releaseIO := startAgentIOLockProcess(t, filepath.Join(agentTestSessionDir(engine, item.ID), "io.lock"))
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("configuration was superseded")
	entered := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(entered)
		done <- engine.ConfigureSession(ctx, item.ID, session.Plan, item.Model)
	}()
	teardownValue(t, entered)
	select {
	case err := <-done:
		t.Fatalf("ConfigureSession returned with io.lock held: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	cancel(cause)
	if err := teardownValue(t, done); err != cause {
		t.Fatalf("ConfigureSession = %v, want original cause %v", err, cause)
	}
	releaseIO()
	got, err := engine.GetSession(t.Context(), item.ID)
	if err != nil || got.Mode != session.Agent || got.Model != item.Model {
		t.Fatalf("session after canceled configure = %+v, %v", got, err)
	}
}

func TestRunSavesCompletedResponseWithContendedIOLock(t *testing.T) {
	for _, cancelOnTerminalFrame := range []bool{false, true} {
		name := "cancel while append waits"
		if cancelOnTerminalFrame {
			name = "cancel during terminal emission"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want := providerapi.Message{
				Role: providerapi.RoleAssistant, Content: "displayed answer", Thinking: "displayed thought",
				ToolCalls: teardownToolCalls(1),
				Replay:    &providerapi.Replay{Provider: "test", Model: "model", Data: json.RawMessage(`["replay"]`)},
			}
			usage := providerapi.Usage{InputTokens: 11, OutputTokens: 5, TotalTokens: 16}
			p := runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				return providerapi.EmitResponse(providerapi.CompletionResponse{
					Content: want.Content, Thinking: want.Thinking, ToolCalls: want.ToolCalls, Replay: want.Replay,
					Usage: usage, Outcome: providerapi.CompletionComplete, FinishReason: "stop",
				}, h)
			}}
			engine, item := newTestEngine(t, runBinding(p))
			attempts := make(chan context.Context, 2)
			engine.appendResult = func(ctx context.Context, id, token string, msg providerapi.Message, usage providerapi.Usage) (int64, error) {
				if msg.Role == providerapi.RoleAssistant {
					attempts <- ctx
				}
				return engine.store.AppendWithLease(ctx, id, token, msg, usage)
			}

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			cause := errors.New("stop after showing assistant output")
			terminal := make(chan struct{})
			resume := make(chan struct{})
			resumeStream := sync.OnceFunc(func() { close(resume) })
			defer resumeStream()
			done := make(chan error, 1)
			var text string
			go func() {
				var err error
				text, err = engine.Run(ctx, item.ID, "start", RunOptions{Emit: func(event Event) {
					switch event.Type {
					case "usage":
						close(terminal)
						<-resume
					case "tool_start":
						t.Error("a tool was dispatched after cancellation")
					}
				}})
				done <- err
			}()
			teardownValue(t, terminal)
			releaseIO := startAgentIOLockProcess(t, filepath.Join(agentTestSessionDir(engine, item.ID), "io.lock"))
			if cancelOnTerminalFrame {
				cancel(cause)
				resumeStream()
			} else {
				resumeStream()
				first := teardownValue(t, attempts)
				select {
				case err := <-done:
					t.Fatalf("Run returned while the first append was waiting: %v", err)
				case <-time.After(50 * time.Millisecond):
				}
				cancel(cause)
				teardownValue(t, first.Done())
			}
			cleanup := teardownValue(t, attempts)
			deadline, ok := cleanup.Deadline()
			if !ok || !deadline.After(time.Now()) || deadline != proctree.TeardownDeadline(cleanup) {
				t.Fatalf("assistant append did not use the shared teardown deadline: %v", deadline)
			}
			releaseIO()
			if err := teardownValue(t, done); !errors.Is(err, cause) || text != want.Content {
				t.Fatalf("Run = %q, %v", text, err)
			}
			records := sessionRecords(t, engine, item.ID)
			if len(records) != 3 || !reflect.DeepEqual(records[1].Message, want) || records[1].Usage != usage {
				t.Fatalf("saved records = %+v", records)
			}
			result := records[2].Message
			if result.ToolCallID != want.ToolCalls[0].ID || toolResultBody(t, result)["status"] != "not_executed" {
				t.Fatalf("tool result after cancellation = %+v", result)
			}
		})
	}
}

func TestRunKeepsCommittedTerminalWithoutDispatchAfterDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deadline := time.Now().Add(time.Second)
		const answer = "committed terminal response"
		calls := []providerapi.ToolCall{
			{ID: "first", Name: "task", Arguments: `{"prompt":"first","independent":true}`},
			{ID: "second", Name: "task", Arguments: `{"prompt":"second","independent":true}`},
			{ID: "write", Name: "write", Arguments: `{"path":"unexpected.txt","content":"ran"}`},
		}
		p := runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
			return respond(h, answer, calls...)
		}}
		engine, item := newTestEngine(t, runBinding(p))
		enableChildModel(engine, runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, _ providerapi.StreamHandler) error {
			return errors.New("unexpected child request")
		}})
		caller := deadlineBeforeErr{Context: t.Context(), deadline: deadline}
		commits := 0
		engine.appendResult = func(ctx context.Context, id, token string, msg providerapi.Message, usage providerapi.Usage) (int64, error) {
			record, err := engine.store.AppendWithLease(ctx, id, token, msg, usage)
			if err == nil && msg.Role == providerapi.RoleAssistant {
				commits++
				// Hold the successful append at its return boundary until the deadline passes.
				time.Sleep(time.Until(deadline) + time.Millisecond)
				if deadline.After(time.Now()) || ctx.Err() != nil {
					t.Errorf("deadline did not elapse with cancellation unpublished: %v", ctx.Err())
				}
			}
			return record, err
		}
		toolStarts, taskStarts := 0, 0
		text, err := engine.Run(caller, item.ID, "finish at deadline", RunOptions{Emit: func(event Event) {
			switch event.Type {
			case "tool_start":
				toolStarts++
			case "task_start":
				taskStarts++
			}
		}})
		if text != answer || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Run = %q, %v", text, err)
		}
		if commits != 1 || toolStarts != 0 || taskStarts != 0 {
			t.Fatalf("assistant commits=%d, tool starts=%d, task starts=%d", commits, toolStarts, taskStarts)
		}
		if _, err := os.Stat(filepath.Join(item.Workspace, "unexpected.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected write tool effect: %v", err)
		}
		records := sessionRecords(t, engine, item.ID)
		if len(records) != 2+len(calls) || records[1].Message.Role != providerapi.RoleAssistant ||
			records[1].Message.Content != answer || !reflect.DeepEqual(records[1].Message.ToolCalls, calls) {
			t.Fatalf("records = %+v", records)
		}
		assertCanceledToolBatch(t, records[2:], calls, 0)
	})
}

func TestParallelTaskSavesReadySiblingWithContendedChildIOLock(t *testing.T) {
	for fastIndex, name := range []string{"first sibling completes", "second sibling completes"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const fastText = "ready child result"
			const heldText = "partial held child"
			calls := []providerapi.ToolCall{
				{ID: "a", Name: "task", Arguments: `{"prompt":"held","independent":true}`},
				{ID: "b", Name: "task", Arguments: `{"prompt":"held","independent":true}`},
			}
			fastCall := &calls[fastIndex]
			fastCall.Arguments = `{"prompt":"fast","independent":true}`
			p := runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				return respond(h, "", calls...)
			}}
			engine, item := newTestEngine(t, runBinding(p))
			engine.Config.MaxIterations = 10
			ready := make(chan struct{})
			enableChildModel(engine, runTestProvider{stream: func(ctx context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				if req.Messages[len(req.Messages)-1].Content == "fast" {
					select {
					case <-ready:
						return respond(h, fastText)
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				if err := h(providerapi.StreamEvent{Type: providerapi.StreamDelta, ContentDelta: heldText}); err != nil {
					return err
				}
				<-ctx.Done()
				return ctx.Err()
			}})

			heldSaving := make(chan context.Context, 1)
			fastSaved := make(chan struct{}, 1)
			engine.appendResult = func(ctx context.Context, id, token string, msg providerapi.Message, usage providerapi.Usage) (int64, error) {
				if msg.Role == providerapi.RoleAssistant && msg.Content == heldText {
					heldSaving <- ctx
				}
				record, err := engine.store.AppendWithLease(ctx, id, token, msg, usage)
				if err == nil && id == item.ID && msg.ToolCallID == fastCall.ID {
					fastSaved <- struct{}{}
				}
				return record, err
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			heldTask, readyTool := make(chan string, 1), make(chan string, 1)
			heldEnded := make(chan string, 1)
			done := make(chan error, 1)
			go func() {
				_, err := engine.Run(ctx, item.ID, "run two siblings", RunOptions{Emit: func(event Event) {
					switch {
					case event.Type == "delta" && event.Text == heldText:
						heldTask <- event.TaskID
					case event.Type == "tool_end" && strings.Contains(event.Text, fastText):
						readyTool <- event.Text
					case event.Type == "task_end" && event.Text != "completed":
						heldEnded <- event.TaskID
					}
				}})
				done <- err
			}()
			heldID := teardownValue(t, heldTask)
			releaseIO := startAgentIOLockProcess(t, filepath.Join(agentTestSessionDir(engine, heldID), "io.lock"))
			close(ready)
			fastResult := toolResultBody(t, providerapi.Message{Content: teardownValue(t, readyTool)})
			if fastResult["result"] != fastText || fastResult["task_id"] == "" || fastResult["error"] != "" {
				t.Fatalf("completed task result = %+v", fastResult)
			}
			if fastIndex == 0 {
				// This result should commit while its sibling is still running.
				teardownValue(t, fastSaved)
			} else {
				select {
				case <-fastSaved:
					t.Fatal("the second result overtook the first before cancellation")
				case <-time.After(50 * time.Millisecond):
				}
			}
			cancel()
			cleanup := teardownValue(t, heldSaving)
			deadline, ok := cleanup.Deadline()
			if !ok {
				t.Fatal("the blocked child did not use the shared teardown deadline")
			}
			if fastIndex == 1 {
				select {
				case <-fastSaved:
					if !time.Now().Before(deadline) {
						t.Fatal("the ready sibling was saved after teardown expired")
					}
				case <-cleanup.Done():
					t.Fatal("the blocked sibling prevented the completed result from being saved")
				}
			}
			if err := teardownValue(t, done); !errors.Is(err, context.Canceled) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Run = %v", err)
			}
			select {
			case endedID := <-heldEnded:
				if endedID != heldID {
					t.Fatalf("finished child = %q, want %q", endedID, heldID)
				}
			default:
				t.Fatal("Run returned before the blocked child exited")
			}
			if time.Now().Before(deadline) {
				t.Fatal("the root returned before the child's lock wait expired")
			}
			releaseIO()
			records := sessionRecords(t, engine, item.ID)
			if len(records) != 3 || records[2].Message.ToolCallID != fastCall.ID ||
				!reflect.DeepEqual(toolResultBody(t, records[2].Message), fastResult) {
				t.Fatalf("parent did not retain the completed task and its ID: %+v", records)
			}
		})
	}
}

func TestEngineCloseSharesResultAndClosesFourMCPProcessesInParallel(t *testing.T) {
	const count = 4
	runEntered := make(chan struct{}, 2)
	runDeadlines := make(chan time.Time, 2)
	p := runTestProvider{stream: func(ctx context.Context, _ providerapi.CompletionRequest, _ providerapi.StreamHandler) error {
		runEntered <- struct{}{}
		<-ctx.Done()
		runDeadlines <- proctree.TeardownDeadline(ctx)
		return ctx.Err()
	}}
	engine := makeTestEngine(t, runBinding(p), t.TempDir(), session.NewMemory())
	t.Cleanup(func() { _ = engine.Close() })
	item, err := engine.NewSession(t.Context(), session.Agent, "")
	if err != nil {
		t.Fatal(err)
	}
	closeStarted := make(chan time.Time, count)
	resumeClose := make(chan struct{})
	resume := sync.OnceFunc(func() { close(resumeClose) })
	defer resume()
	closeDiagnostic := errors.New("test MCP close error")
	activeCalls := make(chan error, count)
	for i := range count {
		name := fmt.Sprintf("stall%d", i)
		ready := filepath.Join(t.TempDir(), "calling")
		client, err := engine.mcpClient(t.Context(), item.ID, name, teardownMCPConfig(ready), item.Workspace)
		if err != nil {
			t.Fatal(err)
		}
		active := client.session
		go func() {
			_, err := active.CallTool(t.Context(), "stall", nil)
			activeCalls <- err
		}()
		waitForAgentHelperFile(t, ready)
		engine.mu.Lock()
		key := item.ID + "/" + name
		engine.mcpClients[key] = &mcpConnection{
			session: observedMCPShutdown{active, closeStarted, resumeClose, closeDiagnostic},
			cancel:  client.cancel,
		}
		engine.mu.Unlock()
	}

	runDone := make(chan error, 2)
	for range cap(runDone) {
		s, err := engine.NewSession(t.Context(), session.Agent, "")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			_, err := engine.Run(t.Context(), s.ID, "outstanding run", RunOptions{})
			runDone <- err
		}()
	}
	for range cap(runEntered) {
		teardownValue(t, runEntered)
	}

	closeDone := make(chan error, count)
	start := time.Now()
	go func() { closeDone <- engine.Close() }()
	deadline := teardownValue(t, closeStarted)
	for range count - 1 {
		go func() { closeDone <- engine.Close() }()
	}
	for range count - 1 {
		if other := teardownValue(t, closeStarted); other != deadline {
			t.Fatalf("MCP got deadline %v, want %v", other, deadline)
		}
	}
	for range cap(runDeadlines) {
		if other := teardownValue(t, runDeadlines); other != deadline {
			t.Fatalf("active run got deadline %v, want %v", other, deadline)
		}
	}
	if _, err := engine.mcpClient(t.Context(), item.ID, "new", teardownMCPConfig(""), item.Workspace); !errors.Is(err, errEngineClosed) {
		t.Fatalf("MCP connection during Close = %v", err)
	}
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned while MCP teardown was paused: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	resume()
	first := teardownValue(t, closeDone)
	want := strings.TrimSuffix(strings.Repeat(closeDiagnostic.Error()+"\n", count), "\n")
	if !errors.Is(first, closeDiagnostic) || first.Error() != want {
		t.Fatalf("first Close = %q, want exactly %q", first, want)
	}
	for range count - 1 {
		if err := teardownValue(t, closeDone); err != first {
			t.Fatalf("concurrent Close = %v, want the same result as %v", err, first)
		}
	}
	if elapsed := time.Since(start); elapsed > teardownGrace+time.Second {
		t.Fatalf("four concurrent closes took %v", elapsed)
	}
	for range count {
		if err := teardownValue(t, activeCalls); err == nil {
			t.Error("unresponsive MCP unexpectedly completed its call")
		}
	}
	for range cap(runDone) {
		if err := teardownValue(t, runDone); !errors.Is(err, context.Canceled) {
			t.Errorf("active Run = %v", err)
		}
	}
	if _, err := engine.store.Get(t.Context(), item.ID); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Store after all runs exited = %v", err)
	}
}

func TestCanceledRemoteMCPCallTightensConcurrentEngineClose(t *testing.T) {
	t.Parallel()
	const remoteID = "test-session"
	entered := make(chan struct{})
	deleting, deleted := make(chan time.Time, 1), make(chan time.Time, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			if got := r.Header.Get("Mcp-Session-Id"); got != remoteID {
				t.Errorf("DELETE session ID = %q", got)
			}
			deleting <- time.Now()
			select {
			case <-r.Context().Done():
				deleted <- time.Now()
			case <-t.Context().Done():
			}
			return
		}
		var request struct {
			ID     json.RawMessage
			Method string
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("MCP request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch request.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", remoteID)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05"}}`, request.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			close(entered)
			select {
			case <-r.Context().Done():
			case <-t.Context().Done():
			}
		default:
			t.Errorf("unexpected MCP method %q", request.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)

	runContexts := make(chan context.Context, 1)
	p := runTestProvider{stream: func(ctx context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		runContexts <- ctx
		return respond(h, "", providerapi.ToolCall{ID: "call", Name: "mcp_test", Arguments: `{"tool":"work"}`})
	}}
	engine := makeTestEngine(t, runBinding(p), t.TempDir(), session.NewMemory())
	t.Cleanup(func() { _ = engine.Close() })
	item, err := engine.NewSession(t.Context(), session.Agent, "")
	if err != nil {
		t.Fatal(err)
	}
	config := providerconfig.MCPServer{Type: providerconfig.MCPTypeHTTP, URL: server.URL}
	engine.mcp.Servers = map[string]providerconfig.MCPServer{"test": config}
	client, err := engine.mcpClient(t.Context(), item.ID, "test", config, item.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	failed, resume := make(chan struct{}), make(chan struct{})
	allowDrop := sync.OnceFunc(func() { close(resume) })
	defer allowDrop()
	client.session = pausedRemoteMCP{client.session.(*mcp.RemoteClient), failed, resume}

	caller, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		_, err := engine.Run(caller, item.ID, "call remote MCP", RunOptions{})
		runDone <- err
	}()
	ctx := teardownValue(t, runContexts)
	teardownValue(t, entered)
	cancel()
	teardownValue(t, failed)
	runDeadline := proctree.TeardownDeadline(ctx)
	time.Sleep(800 * time.Millisecond)
	closed := make(chan error, 1)
	closeStart := time.Now()
	go func() { closed <- engine.Close() }()
	teardownValue(t, deleting) // Engine.Close has taken the cache and started DELETE.
	allowDrop()
	deletedAt := teardownValue(t, deleted)
	if late := deletedAt.Sub(runDeadline); late < 0 || late > 500*time.Millisecond ||
		!deletedAt.Before(closeStart.Add(teardownGrace)) {
		t.Fatalf("DELETE stopped at %v, run deadline %v, engine deadline at or after %v",
			deletedAt, runDeadline, closeStart.Add(teardownGrace))
	}
	if err := teardownValue(t, runDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
	if err := teardownValue(t, closed); !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "engine teardown waiting") {
		t.Fatalf("Close = %v", err)
	}
}

func TestRemoteMCPDeleteStopsAtTightenedRunDeadline(t *testing.T) {
	t.Parallel()
	deleting, deleted := make(chan struct{}, 1), make(chan time.Time, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleting <- struct{}{}
			select {
			case <-r.Context().Done():
				deleted <- time.Now()
			case <-t.Context().Done():
			}
			return
		}
		var request struct {
			ID     json.RawMessage
			Method string
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode remote request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch request.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "tightened-run")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05"}}`, request.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected remote method: %q", request.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	client, err := mcp.Dial(t.Context(), mcp.RemoteConfig{Name: "test", URL: server.URL, Mode: "http"})
	if err != nil {
		t.Fatal(err)
	}
	_, run := newRunLifetime(t.Context())
	defer run.finish()
	run.stop(time.Now(), context.Canceled)
	ctx := run.cancellationContext()
	old, _ := ctx.Deadline()
	closed := make(chan error, 1)
	go func() { closed <- client.CloseContext(ctx) }()
	teardownValue(t, deleting)
	tightened := time.Now().Add(150 * time.Millisecond)
	run.stop(tightened.Add(-teardownGrace), context.Canceled)

	stopped := teardownValue(t, deleted)
	if late := stopped.Sub(tightened); late < 0 || late > 500*time.Millisecond || !stopped.Before(old) {
		t.Fatalf("DELETE disconnected at %v, tightened deadline=%v, initial deadline=%v", stopped, tightened, old)
	}
	if err := teardownValue(t, closed); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CloseContext = %v", err)
	}
	t.Logf("DELETE disconnected %s after the tightened deadline", stopped.Sub(tightened))
}

func TestEngineCloseReapsMCPProcessDuringHandshake(t *testing.T) {
	t.Parallel()
	p := runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		return respond(h, "", providerapi.ToolCall{ID: "connect", Name: "mcp_test", Arguments: `{}`})
	}}
	engine, item := newMemoryTestEngine(t, runBinding(p))
	ready := filepath.Join(t.TempDir(), "initializing")
	config := teardownMCPConfig(ready)
	config.Env["STARSCODE_TEARDOWN_HELPER"] = "mcp-initialize"
	engine.mcp.Servers = map[string]providerconfig.MCPServer{"test": config}
	done := make(chan error, 1)
	go func() {
		_, err := engine.Run(t.Context(), item.ID, "start MCP", RunOptions{})
		done <- err
	}()
	waitForAgentHelperFile(t, ready)
	addr, err := os.ReadFile(ready + ".addr")
	if err != nil {
		t.Fatal(err)
	}
	process, err := net.DialTimeout("tcp4", string(addr), time.Second)
	if err != nil {
		t.Fatalf("MCP helper did not listen during initialize: %v", err)
	}
	_ = process.Close()
	engine.mu.Lock()
	cached := len(engine.mcpClients)
	engine.mu.Unlock()
	if cached != 0 {
		t.Fatalf("cached %d connections before handshake completed", cached)
	}

	closed := make(chan error, 1)
	go func() { closed <- engine.Close() }()
	if err := teardownValue(t, closed); err != nil {
		t.Fatalf("Close during handshake = %v", err)
	}
	if err := teardownValue(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run during handshake = %v", err)
	}
	engine.mu.Lock()
	cached = len(engine.mcpClients)
	engine.mu.Unlock()
	if cached != 0 {
		t.Fatalf("cached %d connections after close", cached)
	}
	if process, err := net.DialTimeout("tcp4", string(addr), 200*time.Millisecond); err == nil {
		_ = process.Close()
		t.Fatal("MCP helper still listened after Close returned")
	}
}

type pausedRemoteMCP struct {
	*mcp.RemoteClient
	failed chan<- struct{}
	resume <-chan struct{}
}

func (c pausedRemoteMCP) CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	result, err := c.RemoteClient.CallTool(ctx, name, args)
	close(c.failed)
	<-c.resume
	return result, err
}

func TestTaskResumeReusesMCPProcessAndState(t *testing.T) {
	var taskID string
	var states []teardownMCPState
	parent := runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == providerapi.RoleTool {
			body := toolResultBody(t, last)
			if body["error"] != "" || body["task_id"] == "" || taskID != "" && body["task_id"] != taskID {
				return fmt.Errorf("task result = %+v", body)
			}
			taskID = body["task_id"]
			var state teardownMCPState
			if err := json.Unmarshal([]byte(body["result"]), &state); err != nil {
				return err
			}
			states = append(states, state)
			return respond(h, "done")
		}
		args, _ := json.Marshal(map[string]string{"prompt": "increment server state", "task_id": taskID})
		return respond(h, "", providerapi.ToolCall{ID: last.Content, Name: "task", Arguments: string(args)})
	}}
	engine, item := newMemoryTestEngine(t, runBinding(parent))
	engine.mcp.Servers = map[string]providerconfig.MCPServer{"test": teardownMCPConfig("")}
	engine.Config.MaxIterations = 10
	enableChildModel(engine, runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == providerapi.RoleTool {
			return respond(h, last.Content)
		}
		return respond(h, "", providerapi.ToolCall{ID: "state", Name: "mcp_test", Arguments: `{"tool":"next"}`})
	}})
	for _, input := range []string{"start", "resume"} {
		if text, err := engine.Run(t.Context(), item.ID, input, RunOptions{}); err != nil || text != "done" {
			t.Fatalf("Run %q = %q, %v", input, text, err)
		}
	}
	if len(states) != 2 || states[0].Count != 1 || states[1].Count != 2 ||
		states[0].PID == 0 || states[0].PID != states[1].PID {
		t.Fatalf("resumed MCP state = %+v", states)
	}
}

type observedMCPShutdown struct {
	mcp.Session
	started chan<- time.Time
	resume  <-chan struct{}
	err     error
}

func (c observedMCPShutdown) CloseContext(ctx context.Context) error {
	deadline, _ := ctx.Deadline()
	c.started <- deadline
	closeErr := c.Session.(*mcp.Client).CloseContext(ctx)
	select {
	case <-c.resume:
		return errors.Join(c.err, closeErr)
	case <-ctx.Done():
		return errors.Join(ctx.Err(), closeErr)
	}
}

type teardownMCPState struct {
	PID   int `json:"pid"`
	Count int `json:"count"`
}

func teardownMCPConfig(path string) providerconfig.MCPServer {
	return providerconfig.MCPServer{
		Type: providerconfig.MCPTypeStdio, Command: os.Args[0],
		Args: []string{"-test.run=^TestAgentTeardownProcessHelper$"},
		Env:  map[string]string{"STARSCODE_TEARDOWN_HELPER": "mcp", "STARSCODE_TEARDOWN_PATH": path},
	}
}

func agentTestSessionDir(engine *Engine, id string) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(engine.ConfigDir, "sessions", hex.EncodeToString(sum[:]))
}

func waitForAgentHelperFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("MCP helper did not signal readiness")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func startAgentIOLockProcess(t *testing.T, path string) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAgentTeardownProcessHelper$")
	cmd.Env = append(os.Environ(), "STARSCODE_TEARDOWN_HELPER=io", "STARSCODE_TEARDOWN_PATH="+path)
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	if line, err := bufio.NewReader(output).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatalf("io.lock helper = %q, %v", line, err)
	}
	return func() {
		t.Helper()
		if err := errors.Join(input.Close(), cmd.Wait()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAgentTeardownProcessHelper(t *testing.T) {
	path := os.Getenv("STARSCODE_TEARDOWN_PATH")
	switch os.Getenv("STARSCODE_TEARDOWN_HELPER") {
	case "io":
		file, err := acquireAgentTestIOLock(path)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, "locked")
		if _, err := bufio.NewReader(os.Stdin).ReadByte(); err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	case "mcp":
		serveAgentTeardownMCP(t, path, false)
	case "mcp-initialize":
		serveAgentTeardownMCP(t, path, true)
	case "shell-launch":
		cmd := exec.Command(os.Args[0], "-test.run=^TestAgentTeardownProcessHelper$")
		cmd.Dir = os.TempDir()
		cmd.Env = append(os.Environ(), "STARSCODE_TEARDOWN_HELPER=shell-hold")
		cmd.Stdout = os.Stdout
		if runtime.GOOS != "windows" {
			// The holder keeps stdout, while the process sentinel closes with the launcher.
			cmd.ExtraFiles = []*os.File{nil}
		}
		proctree.Prepare(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Process.Release()
		os.Exit(7)
	case "shell-hold":
		holdAgentShellOutput(t, path)
	default:
		return
	}
	os.Exit(0)
}

func holdAgentShellOutput(t *testing.T, ready string) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ready+".addr", []byte(listener.Addr().String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if conn, err := listener.Accept(); err == nil {
		_ = conn.Close()
	}
}

func serveAgentTeardownMCP(t *testing.T, ready string, holdInitialize bool) {
	input := bufio.NewScanner(os.Stdin)
	output := json.NewEncoder(os.Stdout)
	state := teardownMCPState{PID: os.Getpid()}
	for input.Scan() {
		var request struct {
			ID     json.RawMessage
			Method string
			Params struct{ Name string }
		}
		if err := json.Unmarshal(input.Bytes(), &request); err != nil {
			t.Fatal(err)
		}
		var response any
		switch request.Method {
		case "initialize":
			if holdInitialize {
				listener, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				if err := os.WriteFile(ready+".addr", []byte(listener.Addr().String()), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(ready, []byte("initializing"), 0o600); err != nil {
					t.Fatal(err)
				}
				time.Sleep(15 * time.Second)
				return
			}
			response = map[string]string{"protocolVersion": "2024-11-05"}
		case "tools/call":
			if request.Params.Name == "stall" {
				if err := os.WriteFile(ready, []byte("calling"), 0o600); err != nil {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Second)
				return
			}
			state.Count++
			response = state
		default:
			continue
		}
		if err := output.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": response}); err != nil {
			t.Fatal(err)
		}
	}
}
