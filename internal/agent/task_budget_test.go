package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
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
	left, cancelLeft := budget.taskContext(ctx, ctx, driver.ParentRef{TaskID: "left"}, grant)
	defer cancelLeft()
	right, cancelRight := budget.taskContext(ctx, ctx, driver.ParentRef{TaskID: "right"}, grant)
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

func TestHostedTaskRejectsInferenceAndCompactionAfterRootDuration(t *testing.T) {
	for _, name := range []string{"inference", "compaction"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				binding := runBinding(runTestProvider{
					stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
						calls++
						return respond(h, "inference")
					},
					complete: func(context.Context) (providerapi.CompletionResponse, error) {
						calls++
						return providerapi.CompletionResponse{Content: "summary", Outcome: providerapi.CompletionComplete}, nil
					},
				})
				engine, item := newMemoryTestEngine(t, binding)
				root, budget := newRunBudget(t.Context(), providerconfig.ChatConfig{MaxIterations: 4, MaxDuration: time.Second})
				defer budget.finish(root, nil)
				budget.timer.Stop() // The new claim must detect expiry before the callback runs.
				middleRef, childRef := driver.ParentRef{TaskID: "middle"}, driver.ParentRef{TaskID: "child"}
				limit := driver.TaskBudget{Steps: 2, LimitedSteps: true, Duration: time.Minute}
				middle, closeMiddle := budget.taskContext(t.Context(), root, middleRef, limit)
				defer closeMiddle()
				child, closeChild := budget.taskContext(t.Context(), middle, childRef, limit)
				defer closeChild()

				time.Sleep(time.Second)
				if root.Err() != nil || middle.Err() != nil || child.Err() != nil {
					t.Fatal("cancellation reached an executor before its claim")
				}
				var err error
				if name == "inference" {
					_, err = engine.run(child, item.ID, "child request", RunOptions{}, budget)
				} else {
					appendTestMessage(t, engine, item.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "older turn"})
					appendTestMessage(t, engine, item.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "older answer"})
					records := sessionRecords(t, engine, item.ID)
					token, release, acquireErr := engine.acquireSession(child, item.ID)
					if acquireErr != nil {
						t.Fatal(acquireErr)
					}
					defer release()
					_, err = engine.compactWithTail(child, &item, token, records, binding, 0, "", RunOptions{}, budget)
				}
				if !errors.Is(err, errMaxDuration) || !errors.Is(err, context.DeadlineExceeded) || calls != 0 || child.Err() != nil {
					t.Fatalf("expired root admitted %s: err=%v, provider calls=%d, child cancellation=%v", name, err, calls, child.Err())
				}
				if err := budget.pause(child); !errors.Is(err, errMaxDuration) {
					t.Fatalf("expired root accepted pause: %v", err)
				}
				for _, ref := range []driver.ParentRef{middleRef, childRef} {
					if sample, ok := budget.sample(driver.ParentRef{}, ref); !ok || sample.Remaining.Steps != limit.Steps || sample.Remaining.Duration <= 0 {
						t.Fatalf("hosted quota %v changed: %+v", ref, sample)
					}
				}
				if got := budget.remaining().Remaining.Steps; got != 4 {
					t.Fatalf("root steps after rejected claim = %d, want 4", got)
				}
			})
		})
	}
}

func TestNativeRootDurationPublishesOriginalDeadlineToHost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runCtx, lifetime := newRunLifetime(t.Context())
		defer lifetime.finish()
		ctx, budget := newRunBudget(runCtx, providerconfig.ChatConfig{MaxDuration: time.Second})
		defer budget.finish(ctx, nil)
		if _, ok := ctx.Deadline(); ok {
			t.Fatal("unexpected explicit wall-clock timeout")
		}
		budget.timer.Stop()
		deadline := budget.deadline
		cutoff := make(chan time.Time, 1)
		defer observeTaskCancellation(ctx, driver.TaskHooks{Cancel: func(signal driver.Cancellation) {
			cutoff <- signal.At.Add(teardownGrace)
		}})()
		time.Sleep(time.Second + 250*time.Millisecond)
		budget.expire()
		want := deadline.Add(teardownGrace)
		if got := <-cutoff; !got.Equal(want) {
			t.Fatalf("host observed cleanup cutoff %v, want %v", got, want)
		}
		cleanupDeadline, _ := lifetime.resultContext().Deadline()
		if cause := context.Cause(ctx); !errors.Is(cause, errMaxDuration) || !errors.Is(cause, context.DeadlineExceeded) || !cleanupDeadline.Equal(want) {
			t.Fatalf("native cancellation cause=%v, cleanup deadline=%v, want %v", cause, cleanupDeadline, want)
		}
	})
}

func TestAdmittedTaskBudgetPausesEffectiveTimeButNotAbsoluteDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine, parent := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{}))
		ctx, budget := newRunBudget(t.Context(), providerconfig.ChatConfig{MaxDuration: 10 * time.Second})
		defer budget.finish(ctx, nil)
		grant := driver.TaskBudget{Duration: 3 * time.Second, Deadline: time.Now().Add(2 * time.Second)}
		root := driver.ParentRef{TaskID: parent.ID}
		child, cancel := budget.taskContext(ctx, ctx, driver.ParentRef{TaskID: "ask"}, grant)
		defer cancel()
		siblingRef := driver.ParentRef{TaskID: "sibling"}
		sibling, cancelSibling := budget.taskContext(ctx, ctx, siblingRef, driver.TaskBudget{Duration: 1500 * time.Millisecond})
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
				var results []driver.TaskResult
				options := RunOptions{
					Ask: func(context.Context, Question) (string, error) { asks.Add(1); return "unexpected", nil },
					Emit: func(event Event) {
						if event.Type == "tool_start" && event.Tool == "ask_user" {
							lateToolStarts++
						}
					},
					Tasks: driver.TaskHooks{Parent: root, Dispatch: func(ctx context.Context, batch []driver.TaskWork) ([]driver.TaskResult, error) {
						results = make([]driver.TaskResult, len(batch))
						var group sync.WaitGroup
						var emitMu sync.Mutex
						for i, work := range batch {
							group.Go(func() {
								call := driver.ParentRef{TreeID: root.TreeID, RunID: root.RunID, TaskID: shortID, Seq: 2}
								duration := 30 * time.Millisecond
								selection := selectHostedNativeFixture(t, engine, parent, work)
								if selection.Role == driver.RoleExplore {
									call.TaskID, call.Seq, duration = siblingID, 3, time.Second
								}
								selection.BackendRef = call.TaskID
								node := driver.AdmittedNode{ParentRef: call, ParentTaskID: root.TaskID, Selection: selection, Budget: driver.TaskBudget{Duration: duration}}
								text, err := work.Run(ctx, node, driver.TurnOptions{
									Emit: func(event driver.Event) {
										emitMu.Lock()
										defer emitMu.Unlock()
										if event.Type == "tool_start" && event.Tool == "ask_user" {
											lateToolStarts++
										}
									},
									TaskStarted: func(driver.RuleSummary) (driver.RuleReceipt, error) { return nil, nil },
								})
								results[i] = driver.TaskResult{Node: node, Text: text, Err: err, Executed: true}
							})
						}
						group.Wait()
						return results, nil
					}},
				}
				if text, err := engine.Run(t.Context(), parent.ID, "start", options); text != "root done" || err != nil {
					t.Fatalf("root Run = %q, %v", text, err)
				}
				if count := asks.Load(); lateToolStarts != 0 || count != 0 || len(results) != 2 ||
					!errors.Is(results[0].Err, driver.TaskBudgetExceeded) || results[1].Err != nil {
					t.Fatalf("late tool starts=%d, executions=%d, leaf results=%+v", lateToolStarts, count, results)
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

func TestTaskBudgetParallelGrandchildrenChargeIntermediateAncestor(t *testing.T) {
	var logicalCalls atomic.Int32
	binding := runBinding(runTestProvider{
		stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
			logicalCalls.Add(1)
			return respond(h, "inference")
		},
		complete: func(context.Context) (providerapi.CompletionResponse, error) {
			logicalCalls.Add(1)
			return providerapi.CompletionResponse{Content: "summary", Outcome: providerapi.CompletionComplete}, nil
		},
	})
	engine, compactSession := newMemoryTestEngine(t, binding)
	engine.Config.Compaction = &providerconfig.ChatCompactionConfig{Enabled: new(false)}
	inferSession, err := engine.NewSession(t.Context(), session.Agent, "")
	if err != nil {
		t.Fatal(err)
	}
	appendTestMessage(t, engine, compactSession.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "older turn"})
	appendTestMessage(t, engine, compactSession.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "keep the last record"})
	records := sessionRecords(t, engine, compactSession.ID)
	token, release, err := engine.acquireSession(t.Context(), compactSession.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	root, budget := newRunBudget(t.Context(), providerconfig.ChatConfig{MaxIterations: 8, MaxDuration: time.Minute})
	defer budget.finish(root, nil)
	ancestorRef := driver.ParentRef{TaskID: "middle"}
	middle, closeMiddle := budget.taskContext(root, root, ancestorRef, driver.TaskBudget{
		Steps: 1, LimitedSteps: true, Duration: time.Minute,
	})
	defer closeMiddle()
	results := make(chan error, 2)
	gate := make(chan struct{})
	for name, run := range map[string]func(context.Context) error{
		"inference": func(ctx context.Context) error {
			_, err := engine.run(ctx, inferSession.ID, "new turn", RunOptions{}, budget)
			return err
		},
		"compaction": func(ctx context.Context) error {
			_, err := engine.compactWithTail(ctx, &compactSession, token, records, binding, 0, "", RunOptions{}, budget)
			return err
		},
	} {
		child, closeChild := budget.taskContext(root, middle, driver.ParentRef{TaskID: name}, driver.TaskBudget{
			Steps: 1, LimitedSteps: true, Duration: time.Minute,
		})
		defer closeChild()
		go func() {
			<-gate
			results <- run(child)
		}()
	}
	close(gate)
	var charged int
	for range 2 {
		if err := <-results; err == nil {
			charged++
		} else if !errors.Is(err, driver.TaskBudgetExceeded) {
			t.Fatal(err)
		}
	}
	ancestor, _ := budget.sample(driver.ParentRef{}, ancestorRef)
	if charged != 1 || logicalCalls.Load() != 1 || ancestor.Remaining.Steps != 0 || budget.remaining().Remaining.Steps != 7 {
		t.Fatalf("grandchildren charged %d requests, middle remaining %+v, root remaining %+v",
			charged, ancestor.Remaining, budget.remaining().Remaining)
	}
}
