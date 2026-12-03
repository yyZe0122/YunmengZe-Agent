package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/session"
	"github.com/yyZe0122/yunmengze-agent/internal/tools"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func TestIndependentTaskDispatchAndOrderedSaves(t *testing.T) {
	for _, test := range []struct {
		name       string
		failSave   bool
		cancel     bool
		dispatched int32
	}{
		{name: "two workers and serial boundary", dispatched: 4},
		{name: "failed save retains completed siblings", failSave: true, dispatched: 3},
		{name: "cancel drains running calls and stops dispatch", cancel: true, dispatched: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine, s := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{}))
			taskCall := func(name string) providerapi.ToolCall {
				return providerapi.ToolCall{ID: name, Name: "task", Arguments: fmt.Sprintf(`{"name":%q,"independent":true}`, name)}
			}
			calls := []providerapi.ToolCall{
				taskCall("first"), taskCall("second"), taskCall("third"),
				{ID: "serial", Name: "serial", Arguments: `{}`}, taskCall("last"),
			}
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, ToolCalls: calls})
			token, release, err := engine.acquireSession(t.Context(), s.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx, finish, err := engine.beginRun(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer finish()
			if test.failSave {
				defer failToolResultSave(engine, calls[0].ID)()
			}

			registry := tools.New()
			started := make(chan string, len(calls))
			resumeFirst, resumeSecond := make(chan struct{}), make(chan struct{})
			var active, tasks atomic.Int32
			registry.Register(tools.Tool{Name: "task", Schema: tools.Schema(`{"name":{"type":"string"},"independent":{"type":"boolean"}}`, "name"), Handler: func(ctx context.Context, _ tools.Env, raw json.RawMessage) (any, error) {
				var args struct{ Name string }
				if err := json.Unmarshal(raw, &args); err != nil {
					return nil, err
				}
				tasks.Add(1)
				if active.Add(1) > 2 {
					t.Error("more than two independent tasks ran together")
				}
				defer active.Add(-1)
				started <- args.Name
				switch args.Name {
				case "first":
					select {
					case <-resumeFirst:
					case <-ctx.Done():
					}
				case "second":
					select {
					case <-resumeSecond:
					case <-ctx.Done():
					}
				}
				if args.Name == "last" {
					records, err := engine.store.Records(ctx, s.ID, 0)
					if err != nil || len(records) != 5 || records[4].Message.ToolCallID != "serial" {
						t.Errorf("last task started before serial tool was saved: %+v, %v", records, err)
					}
				}
				return map[string]string{"result": "ran " + args.Name}, nil
			}})
			registry.Register(tools.Tool{Name: "serial", Schema: tools.Schema(`{}`), Handler: func(ctx context.Context, _ tools.Env, _ json.RawMessage) (any, error) {
				records, err := engine.store.Records(ctx, s.ID, 0)
				if err != nil || active.Load() != 0 || len(records) != 4 {
					t.Errorf("serial tool started before independent group was saved: %+v, %v", records, err)
				}
				return map[string]string{"result": "ran serial"}, nil
			}})
			done := make(chan error, 1)
			go func() {
				_, err := engine.executeTools(ctx, s.ID, token, registry, tools.Env{}, calls, RunOptions{})
				done <- err
				close(done)
			}()
			defer func() {
				cancel()
				for range done {
				}
			}()
			seen := map[string]bool{}
			for range 2 {
				select {
				case name := <-started:
					seen[name] = true
				case <-ctx.Done():
					t.Fatal("two tasks did not start together")
				}
			}
			if !seen["first"] || !seen["second"] || active.Load() != 2 {
				t.Fatalf("first dispatched tasks = %v, active = %d", seen, active.Load())
			}
			if test.cancel {
				cancel()
			}
			close(resumeSecond)
			if test.failSave {
				// The second result can finish before the first but cannot
				// yet be saved. Dispatch the third before failing the first.
				select {
				case name := <-started:
					if name != "third" {
						t.Fatalf("third dispatch = %q", name)
					}
				case <-ctx.Done():
					t.Fatal("the free slot did not start the third task")
				}
			}
			close(resumeFirst)
			err = <-done
			if tasks.Load() != test.dispatched || (err != nil) != test.failSave || (test.failSave && !strings.Contains(err.Error(), "test result save failure")) {
				t.Fatalf("dispatched %d tasks, executeTools = %v", tasks.Load(), err)
			}
			var order []string
			for _, record := range sessionRecords(t, engine, s.ID)[1:] {
				msg := record.Message
				order = append(order, msg.ToolCallID)
				body := toolResultBody(t, msg)
				switch {
				case test.failSave && (msg.ToolCallID == "serial" || msg.ToolCallID == "last"),
					test.cancel && (msg.ToolCallID == "third" || msg.ToolCallID == "serial" || msg.ToolCallID == "last"):
					if body["status"] != "not_executed" {
						t.Errorf("undispatched tool %q = %+v", msg.ToolCallID, body)
					}
				default:
					if body["result"] != "ran "+msg.ToolCallID {
						t.Errorf("executed tool %q = %+v", msg.ToolCallID, body)
					}
				}
			}
			want := []string{"first", "second", "third", "serial", "last"}
			if test.failSave {
				want = want[1:]
			}
			if test.cancel && len(order) >= 2 && order[0] == "second" {
				want[0], want[1] = want[1], want[0]
			}
			if !reflect.DeepEqual(order, want) {
				t.Fatalf("saved results = %v, want %v", order, want)
			}
		})
	}
}

func TestRunTaskRejectsForeignTaskID(t *testing.T) {
	call := providerapi.ToolCall{ID: "child", Name: "task", Arguments: `{"prompt":"start child"}`}
	parent := runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		if req.Messages[len(req.Messages)-1].Role == providerapi.RoleTool {
			return respond(h, "parent finished")
		}
		return respond(h, "", call)
	}}
	engine, owner := newMemoryTestEngine(t, runBinding(parent))
	engine.Config.MaxIterations = 8
	childRequests := 0
	enableChildModel(engine, runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		childRequests++
		return respond(h, "child finished")
	}})
	ctx := t.Context()
	if _, err := engine.Run(ctx, owner.ID, "start owned child", RunOptions{}); err != nil {
		t.Fatal(err)
	}
	ownerRecords := sessionRecords(t, engine, owner.ID)
	if len(ownerRecords) != 4 || ownerRecords[2].Message.ToolCallID != call.ID {
		t.Fatalf("owning parent records = %+v", ownerRecords)
	}
	body := toolResultBody(t, ownerRecords[2].Message)
	childID := body["task_id"]
	if childID == "" || body["result"] != "child finished" || childRequests != 1 {
		t.Fatalf("owning parent's task result = %+v, child requests = %d", body, childRequests)
	}
	before, err := engine.GetSession(ctx, childID)
	if err != nil || before.ParentID != owner.ID || before.Mode != session.Agent {
		t.Fatalf("original child = %+v, %v", before, err)
	}
	beforeRecords := sessionRecords(t, engine, childID)
	foreign, err := engine.NewSession(ctx, session.Plan, "")
	if err != nil {
		t.Fatal(err)
	}
	call.Arguments = fmt.Sprintf(`{"prompt":"resume child","task_id":%q}`, childID)
	taskStarts := 0
	if _, err := engine.Run(ctx, foreign.ID, "resume another parent's child", RunOptions{Emit: func(event Event) {
		if event.Type == "task_start" {
			taskStarts++
		}
	}}); err != nil {
		t.Fatal(err)
	}
	foreignRecords := sessionRecords(t, engine, foreign.ID)
	if len(foreignRecords) != 4 || foreignRecords[2].Message.ToolCallID != call.ID {
		t.Fatalf("foreign parent records = %+v", foreignRecords)
	}
	if body := toolResultBody(t, foreignRecords[2].Message); body["error"] != "task_id does not belong to this parent session" || body["task_id"] != "" {
		t.Fatalf("foreign task result = %+v", body)
	}
	after, err := engine.GetSession(ctx, childID)
	if err != nil || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(beforeRecords, sessionRecords(t, engine, childID)) || childRequests != 1 || taskStarts != 0 {
		t.Fatalf("child changed after foreign task call: before = %+v, after = %+v, err = %v, child requests = %d, foreign task starts = %d", before, after, err, childRequests, taskStarts)
	}
}

func TestRunTaskEnforcesLeafAndReadOnly(t *testing.T) {
	for _, test := range []struct {
		name       string
		parentMode session.Mode
		kind       string
		childMode  session.Mode
	}{
		{"agent general", session.Agent, "general", session.Agent},
		{"plan general", session.Plan, "general", session.Plan},
		{"agent explore", session.Agent, "explore", session.Plan},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				if req.Messages[len(req.Messages)-1].Role == providerapi.RoleTool {
					return respond(h, "parent finished")
				}
				return respond(h, "", providerapi.ToolCall{ID: "child", Name: "task", Arguments: fmt.Sprintf(`{"prompt":"try child tools","kind":%q}`, test.kind)})
			}}
			engine, s := newMemoryTestEngine(t, runBinding(parent))
			engine.Config.MaxIterations = 8
			ctx := t.Context()
			if err := engine.ConfigureSession(ctx, s.ID, test.parentMode, s.Model); err != nil {
				t.Fatal(err)
			}
			childRequests := 0
			enableChildModel(engine, runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				childRequests++
				if childRequests > 1 {
					return respond(h, "child finished")
				}
				return respond(h, "",
					providerapi.ToolCall{ID: "nested", Name: "task", Arguments: `{"prompt":"start a grandchild"}`},
					providerapi.ToolCall{ID: "file", Name: "write", Arguments: `{"path":"child.txt","content":"written by child"}`},
				)
			}})
			taskStarts := 0
			if _, err := engine.Run(ctx, s.ID, "start child", RunOptions{Emit: func(event Event) {
				if event.Type == "task_start" {
					taskStarts++
				}
			}}); err != nil {
				t.Fatal(err)
			}
			records := sessionRecords(t, engine, s.ID)
			if len(records) != 4 || records[2].Message.ToolCallID != "child" {
				t.Fatalf("parent records = %+v", records)
			}
			body := toolResultBody(t, records[2].Message)
			if body["task_id"] == "" || body["result"] != "child finished" || body["error"] != "" {
				t.Fatalf("parent task result = %+v", body)
			}
			child, err := engine.GetSession(ctx, body["task_id"])
			if err != nil || child.ParentID != s.ID || child.Kind != test.kind || child.Mode != test.childMode {
				t.Fatalf("child = %+v, %v; want mode %s", child, err, test.childMode)
			}
			childRecords := sessionRecords(t, engine, child.ID)
			if len(childRecords) != 5 || childRecords[2].Message.ToolCallID != "nested" || childRecords[3].Message.ToolCallID != "file" {
				t.Fatalf("child records = %+v", childRecords)
			}
			nested := toolResultBody(t, childRecords[2].Message)
			if nested["error"] != "task is unavailable in child sessions" || nested["task_id"] != "" || childRequests != 2 || taskStarts != 1 {
				t.Fatalf("nested task result = %+v, child requests = %d, task starts = %d", nested, childRequests, taskStarts)
			}
			content, err := os.ReadFile(filepath.Join(s.Workspace, "child.txt"))
			if test.childMode == session.Agent {
				if err != nil || string(content) != "written by child" {
					t.Fatalf("agent child file = %q, %v", content, err)
				}
			} else {
				if body := toolResultBody(t, childRecords[3].Message); body["error"] != "write is unavailable in plan mode" {
					t.Fatalf("read-only child write result = %+v", body)
				}
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("read-only child file = %q, %v", content, err)
				}
			}
		})
	}
}

type cancelOnSessionRead struct {
	context.Context
	cancel context.CancelFunc
	checks int
}

func (c *cancelOnSessionRead) Err() error {
	c.checks++
	// Memory Acquire checks the context twice. Cancel at the first Get check.
	if c.checks == 3 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestAcquireAndRecoverReleasesLeaseWhenGetFails(t *testing.T) {
	engine, s := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{Content: "done", Outcome: providerapi.CompletionComplete}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	interrupted := &cancelOnSessionRead{Context: ctx, cancel: cancel}
	if _, _, _, err := engine.acquireAndRecover(interrupted, s.ID); !errors.Is(err, context.Canceled) || interrupted.checks != 3 {
		t.Fatalf("acquireAndRecover = %v after %d context checks", err, interrupted.checks)
	}
	if err := engine.Compact(t.Context(), s.ID, ""); err != nil {
		t.Fatalf("Compact could not reacquire after failed Get: %v", err)
	}
	if text, err := engine.Run(t.Context(), s.ID, "start", RunOptions{}); err != nil || text != "done" {
		t.Fatalf("Run could not reacquire after Compact: %q, %v", text, err)
	}
}

func TestCompactResumesPartialRecoveryFromRun(t *testing.T) {
	engine, s := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{}))
	first, second := questionCall("first"), questionCall("second")
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{first, second}})
	restore := failToolResultSave(engine, second.ID)
	_, err := engine.Run(t.Context(), s.ID, "blocked by recovery", RunOptions{})
	restore()
	if err == nil || !strings.Contains(err.Error(), `recover tool result "second"`) {
		t.Fatalf("Run = %v", err)
	}
	if err := engine.Compact(t.Context(), s.ID, ""); err != nil {
		t.Fatalf("Compact could not finish recovery: %v", err)
	}
	records := sessionRecords(t, engine, s.ID)
	if len(records) != 3 {
		t.Fatalf("recovery duplicated results or saved new input: %+v", records)
	}
	assertUnknownToolResult(t, records[1].Message, first)
	assertUnknownToolResult(t, records[2].Message, second)
}
