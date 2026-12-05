package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/tools"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestAdmittedTaskBudgetsShareTheLastLogicalRequest(t *testing.T) {
	ctx, budget := newRunBudget(t.Context(), providerconfig.ChatConfig{MaxIterations: 2, MaxDuration: time.Minute})
	defer budget.finish(ctx, nil)
	if err := budget.claim(ctx); err != nil {
		t.Fatal(err)
	}
	grant := driver.TaskBudget{Steps: 1, LimitedSteps: true, Duration: time.Minute}
	left, cancelLeft := budget.taskContext(ctx, driver.ParentRef{TaskID: "left"}, grant)
	defer cancelLeft()
	right, cancelRight := budget.taskContext(ctx, driver.ParentRef{TaskID: "right"}, grant)
	defer cancelRight()
	if sample := budget.remaining().Remaining; !sample.LimitedSteps || sample.Steps != 1 {
		t.Fatalf("admission reserved the shared step: %+v", sample)
	}
	goAhead := make(chan struct{})
	result := make(chan error, 2)
	for _, child := range []context.Context{left, right} {
		go func() {
			<-goAhead
			result <- budget.claim(child)
		}()
	}
	close(goAhead)
	var used int
	for range 2 {
		if err := <-result; err == nil {
			used++
		} else if !errors.Is(err, errMaxIterations) {
			t.Fatal(err)
		}
	}
	if sample := budget.remaining().Remaining; used != 1 || !sample.LimitedSteps || sample.Steps != 0 {
		t.Fatalf("last step was used %d times, sample %+v", used, sample)
	}
}

func TestAdmittedTaskBudgetPausesEffectiveTimeButNotAbsoluteDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine, parent := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{}))
		ctx, budget := newRunBudget(t.Context(), providerconfig.ChatConfig{MaxDuration: 10 * time.Second})
		defer budget.finish(ctx, nil)
		grant := driver.TaskBudget{Duration: 3 * time.Second, Deadline: time.Now().Add(2 * time.Second)}
		root := driver.ParentRef{TaskID: parent.ID}
		child, cancel := budget.taskContext(ctx, driver.ParentRef{TaskID: "ask"}, grant)
		defer cancel()
		siblingRef := driver.ParentRef{TaskID: "sibling"}
		sibling, cancelSibling := budget.taskContext(ctx, siblingRef, driver.TaskBudget{Duration: 1500 * time.Millisecond})
		defer cancelSibling()
		entered := make(chan struct{})
		registry := engine.registry(parent, RunOptions{Ask: func(ctx context.Context, _ Question) (string, error) {
			close(entered)
			<-ctx.Done()
			return "", ctx.Err()
		}}, nil, budget)
		done := make(chan error, 1)
		go func() {
			_, err := registry.Execute(child, tools.Env{}, "ask_user", json.RawMessage(questionArgs))
			done <- err
		}()
		<-entered
		before := budget.remaining()
		time.Sleep(3 * time.Second)
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("question did not observe the absolute deadline: %v", err)
		}
		after := budget.remaining()
		if !after.At.After(grant.Deadline) || before.Remaining.Duration-after.Remaining.Duration != time.Second || ctx.Err() != nil {
			t.Fatalf("only time after the question should count: before %+v, after %+v, ctx %v", before, after, ctx.Err())
		}
		if sample, ok := budget.sample(root, siblingRef); !ok || sample.Remaining.Duration != 500*time.Millisecond || sibling.Err() != nil {
			t.Fatalf("sibling budget after shared pause = %+v, %t, %v", sample, ok, sibling.Err())
		}
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if cause := context.Cause(sibling); !errors.Is(cause, driver.TaskBudgetExceeded) || !errors.Is(cause, errMaxDuration) {
			t.Fatalf("sibling expiry after resume = %v", cause)
		}
		cancelSibling()
		if _, ok := budget.sample(root, siblingRef); ok {
			t.Fatal("finished sibling still has an active budget")
		}
		if err := budget.claim(ctx); err != nil {
			t.Fatalf("child deadline stopped its root: %v", err)
		}
	})
}

func TestAdmittedTaskDurationStopsLateModelCompletion(t *testing.T) {
	for _, name := range []string{"tool call", "final answer"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var rootRequests int
				rootProvider := runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
					rootRequests++
					if rootRequests == 1 {
						return respond(h, "",
							providerapi.ToolCall{ID: "short", Name: "task", Arguments: `{"prompt":"short","independent":true}`},
							providerapi.ToolCall{ID: "sibling", Name: "task", Arguments: `{"prompt":"sibling","kind":"explore","independent":true}`})
					}
					return respond(h, "root done")
				}}
				engine, parent := newMemoryTestEngine(t, runBinding(rootProvider))
				engine.Config.MaxDuration, engine.Config.MaxIterations = 30*time.Minute, 10
				enableChildModel(engine, runTestProvider{stream: func(ctx context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
					if req.Messages[len(req.Messages)-1].Content == "sibling" {
						time.Sleep(100 * time.Millisecond)
						return respond(h, "sibling done")
					}
					time.Sleep(60 * time.Millisecond)
					if cause := context.Cause(ctx); !errors.Is(cause, driver.TaskBudgetExceeded) || !errors.Is(cause, errMaxDuration) {
						t.Errorf("short leaf cancellation cause = %v", cause)
					}
					// Model the provider finishing despite the canceled request.
					late := func(event providerapi.StreamEvent) error { _ = h(event); return nil }
					if name == "tool call" {
						return respond(late, "", questionCall("late"))
					}
					return respond(late, "late answer")
				}})
				root := driver.ParentRef{TreeID: parent.ID, RunID: session.NewID(), TaskID: parent.ID, Seq: 1}
				shortID, siblingID := session.NewID(), session.NewID()
				var asks atomic.Int32
				var lateToolStarts int
				statuses := make(map[string]string)
				options := RunOptions{
					Ask: func(context.Context, Question) (string, error) { asks.Add(1); return "unexpected", nil },
					Emit: func(event Event) {
						if event.Type == "task_end" {
							statuses[event.TaskID] = event.Text
						}
						if event.Type == "tool_start" && event.Tool == "ask_user" {
							lateToolStarts++
						}
					},
					Tasks: driver.TaskHooks{Parent: root, Admit: func(_ context.Context, req driver.NodeSpec) (driver.AdmittedNode, error) {
						call := driver.ParentRef{TreeID: root.TreeID, RunID: root.RunID, TaskID: shortID, Seq: 2}
						duration := 30 * time.Millisecond
						if req.Selection.Role == driver.RoleExplore {
							call.TaskID, call.Seq, duration = siblingID, 3, time.Second
						}
						req.Selection.BackendRef = call.TaskID
						return driver.AdmittedNode{ParentRef: call, Selection: req.Selection, Budget: driver.TaskBudget{Duration: duration}}, nil
					}},
				}
				if text, err := engine.Run(t.Context(), parent.ID, "start", options); text != "root done" || err != nil {
					t.Fatalf("root Run = %q, %v", text, err)
				}
				if count := asks.Load(); lateToolStarts != 0 || count != 0 || !strings.Contains(statuses[shortID], string(driver.TaskBudgetExceeded)) || statuses[siblingID] != "completed" {
					t.Fatalf("late tool starts=%d, executions=%d, leaf statuses=%+v", lateToolStarts, count, statuses)
				}
				records := sessionRecords(t, engine, parent.ID)
				if len(records) != 5 {
					t.Fatalf("root records = %+v", records)
				}
				short, sibling := toolResultBody(t, records[2].Message), toolResultBody(t, records[3].Message)
				if !strings.Contains(short["error"], string(driver.TaskBudgetExceeded)) || sibling["result"] != "sibling done" || sibling["error"] != "" {
					t.Fatalf("child results = %+v, %+v", short, sibling)
				}
			})
		})
	}
}
