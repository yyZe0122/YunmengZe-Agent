package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestInteractionFreezesOnlyCallingBudgetThroughQueue(t *testing.T) {
	for _, kind := range []string{localipc.ApprovalKind, localipc.QuestionKind} {
		t.Run(kind, func(t *testing.T) {
			config, dir := t.TempDir(), t.TempDir()
			writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(1, 3, 16, 32))
			synctest.Test(t, func(t *testing.T) {
				log := session.NewMemoryTreeLog()
				c, _, d := startInteractionFixture(t, config, log)
				start, a := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
				task := func(duration time.Duration, run func(context.Context, AdmittedNode, driver.TurnOptions) (string, error)) driver.TaskWork {
					spec := taskSpec("ledger", driver.Agent)
					spec.Budget.Duration = &duration
					return driver.TaskWork{Spec: spec, Run: run}
				}
				enteredB := make(chan ParentRef, 1)
				enteredC := make(chan ParentRef, 1)
				gotB := make(chan interactionOutcome, 1)
				batch := make(chan []driver.TaskResult, 1)
				go func() {
					batch <- dispatchTaskResults(a.opts.Tasks, a.ctx, []driver.TaskWork{
						task(2*time.Second, func(ctx context.Context, node AdmittedNode, opts driver.TurnOptions) (string, error) {
							enteredB <- node.ParentRef
							time.Sleep(250 * time.Millisecond)
							out := makeInteraction(ctx, opts, kind)
							gotB <- out
							<-ctx.Done()
							return out.value, context.Cause(ctx)
						}),
						task(6*time.Second, func(ctx context.Context, node AdmittedNode, _ driver.TurnOptions) (string, error) {
							enteredC <- node.ParentRef
							<-ctx.Done()
							return "", context.Cause(ctx)
						}),
					})
				}()
				b, sibling := <-enteredB, <-enteredC
				p := wantPending(t, c, b, kind)
				read := func(ref ParentRef) budgetRecord {
					t.Helper()
					tree := c.tree(ref.TreeID)
					defer c.releaseTree(tree)
					tree.mu.Lock()
					defer tree.mu.Unlock()
					r := tree.lease.Load()
					path := []string{ref.TreeID}
					if ref.TaskID != ref.TreeID {
						path = append(path, ref.TaskID)
					}
					_, got := c.sampleBudget(r, tree.state, path)
					return got
				}
				beforeB, beforeC, beforeA := read(b).Duration, read(sibling).Duration, read(a.opts.Tasks.Parent).Duration
				if beforeB != 1750*time.Millisecond {
					t.Fatalf("B after yielding = %v", beforeB)
				}
				time.Sleep(3 * time.Second)
				if got := read(b).Duration; got != beforeB {
					t.Fatalf("B consumed effective time while waiting: %v", got)
				}
				if got := read(sibling).Duration; got != beforeC-3*time.Second {
					t.Fatalf("C stopped ticking: got %v, started at %v", got, beforeC)
				}
				if got := read(a.opts.Tasks.Parent).Duration; got != beforeA-3*time.Second {
					t.Fatalf("waiting ancestor stopped ticking: got %v, started at %v", got, beforeA)
				}
				if err := answerFixture(c, p, "allow"); err != nil {
					t.Fatal(err)
				}
				time.Sleep(2 * time.Second)
				if len(gotB) != 0 || read(b).Duration != beforeB {
					t.Fatal("B resumed or consumed duration while queued behind C")
				}
				if out := <-gotB; out.err != nil || out.value != "allow" {
					t.Fatalf("B lost its answer at C expiry: %+v", out)
				}
				if got := read(b).Duration; got != beforeB {
					t.Fatalf("B reacquired with %v, want %v", got, beforeB)
				}
				time.Sleep(500 * time.Millisecond)
				if got := read(b).Duration; got != beforeB-500*time.Millisecond {
					t.Fatalf("B did not resume its clock: %v", got)
				}
				out := <-batch
				if !errors.Is(out[0].Err, driver.TaskBudgetExceeded) || !errors.Is(out[1].Err, driver.TaskBudgetExceeded) {
					t.Fatalf("independent effective deadlines did not expire: %+v", out)
				}
				a.finish <- struct{}{}
				synctest.Wait()
				requireStatus(t, c, localipc.RunParams(start), completed)
			})
		})
	}
}

func TestInteractionWaitingStillExpiresOnAncestorBudgetAndWallDeadline(t *testing.T) {
	for _, kind := range []string{localipc.ApprovalKind, localipc.QuestionKind} {
		for _, wall := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/wall=%t", kind, wall), func(t *testing.T) {
				config, dir := t.TempDir(), t.TempDir()
				chat := schedulerChat(1, 3, 16, 32)
				if !wall {
					chat = strings.Replace(chat, `"2m"`, `"2s"`, 1)
				}
				writeTaskTreeConfig(t, config, "http://127.0.0.1", chat)
				synctest.Test(t, func(t *testing.T) {
					c, _, d := startInteractionFixture(t, config, session.NewMemoryTreeLog())
					params := localipc.StartTurnParams{Workspace: dir}
					if wall {
						params.TimeoutMS = new(2000)
					}
					start, root := openInteractionRoot(t, c, d, params)
					ref := make(chan ParentRef, 1)
					finished := make(chan []driver.TaskResult, 1)
					delivered := make(chan interactionOutcome, 1)
					go func() {
						finished <- dispatchTaskResults(root.opts.Tasks, root.ctx, []driver.TaskWork{{
							Spec: taskSpec("ledger", driver.Agent),
							Run: func(ctx context.Context, node AdmittedNode, opts driver.TurnOptions) (string, error) {
								ref <- node.ParentRef
								out := makeInteraction(ctx, opts, kind)
								delivered <- out
								return out.value, out.err
							},
						}})
					}()
					child := <-ref
					synctest.Wait()
					p := wantPending(t, c, child, kind)
					time.Sleep(2 * time.Second)
					synctest.Wait()
					wantErr, state := error(driver.TaskBudgetExceeded), failed
					if wall {
						wantErr, state = context.DeadlineExceeded, cancelled
					}
					if out := <-delivered; out.value != "" || !errors.Is(out.err, wantErr) {
						t.Fatalf("callback after expiry = %+v, want %v", out, wantErr)
					}
					<-finished
					requireCode(t, answerFixture(c, p, "allow"), errInteractionNotPending)
					requireStatus(t, c, localipc.RunParams(start), state)
					if view := taskTreeView(t, c, start.TreeID); len(view.Pending) != 0 {
						t.Fatalf("pending after expiry = %v", view.Pending)
					}
				})
			})
		}
	}
}

func TestInteractionBoundClockExpiresWhileRunningAppendIsBlocked(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(1, 3, 16, 32))
	synctest.Test(t, func(t *testing.T) {
		log := session.NewMemoryTreeLog()
		appending := make(chan time.Time, 1)
		resumeAppend := make(chan struct{})
		releaseAppend := sync.OnceFunc(func() { close(resumeAppend) })
		defer releaseAppend()
		hook := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, typ string, payload json.RawMessage) (session.TreeEvent, error) {
			// The only root task.state after its initial running event is its
			// return from the human wait. Hold it before the log sees the row.
			if typ == taskState && seq > 1 {
				appending <- time.Now()
				<-resumeAppend
			}
			return log.AppendEvent(ctx, id, seq, typ, payload)
		}}
		c, _, d := startInteractionFixture(t, config, hook)
		start, root := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
		const remaining = 150 * time.Millisecond
		deadline := time.Now().Add(remaining)
		var frozen time.Duration
		sample := func(at time.Time) time.Duration {
			if deadline.IsZero() {
				return frozen
			}
			return max(0, deadline.Sub(at))
		}
		ref := root.opts.Tasks.Parent
		root.opts.Tasks.BindMeter(func(call ParentRef) (driver.BudgetSample, bool) {
			at := time.Now()
			return driver.BudgetSample{At: at, Remaining: driver.TaskBudget{Duration: sample(at)}}, call == ref
		})
		root.opts.Tasks.BindInteractionClock(func(call ParentRef, at time.Time, pause bool) error {
			if call != ref {
				return driver.TaskParentMismatch
			}
			if pause {
				frozen = sample(at)
				deadline = time.Time{}
			} else {
				deadline = at.Add(frozen)
				if !time.Now().Before(deadline) {
					return driver.Cancellation{At: deadline, Cause: driver.TaskBudgetExceeded}
				}
			}
			return nil
		})
		result := make(chan interactionOutcome, 1)
		go func() { result <- makeInteraction(root.ctx, root.opts, localipc.QuestionKind) }()
		synctest.Wait()
		p := wantPending(t, c, ref, localipc.QuestionKind)
		time.Sleep(2 * time.Second)
		if err := answerFixture(c, p, "answer"); err != nil {
			t.Fatal(err)
		}
		granted := <-appending
		tree := c.tree(start.TreeID)
		defer c.releaseTree(tree)
		call := tree.lease.Load().root
		time.Sleep(remaining - time.Millisecond)
		if root.ctx.Err() != nil || len(result) != 0 {
			t.Errorf("call ended before its restored duration: %v", context.Cause(root.ctx))
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		want := granted.Add(remaining)
		var signal driver.Cancellation
		if cause := context.Cause(root.ctx); !errors.As(cause, &signal) ||
			!errors.Is(cause, driver.TaskBudgetExceeded) || !signal.At.Equal(want) {
			t.Errorf("resumed budget cause = %v at %v, want budget expiry at %v", cause, signal.At, want)
		}
		if got, _ := call.cleanup.Deadline(); !got.Equal(want.Add(closeGrace)) || len(result) != 0 {
			t.Errorf("cleanup cutoff = %v with %d deliveries while running append blocked", got, len(result))
		}
		releaseAppend()
		if got := <-result; got.value != "" || !errors.Is(got.err, driver.TaskBudgetExceeded) || errors.Is(got.err, errStorage) {
			t.Errorf("resumed callback = %+v", got)
		}
		synctest.Wait()
		requireStatus(t, c, localipc.RunParams(start), failed)
		kinds := eventKinds(readTree(t, log, start.TreeID))
		if !slices.Equal(kinds, []string{runStarted, taskState, interactionRequested, interactionAnswered, taskCancel, runFinished}) {
			t.Fatalf("expired slot reacquisition wrote events %v", kinds)
		}
	})
}

func TestInteractionLegacyMeterUsesFrozenDurationForAdmission(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(1, 3, 16, 32))
	synctest.Test(t, func(t *testing.T) {
		c, _, d := startInteractionFixture(t, config, session.NewMemoryTreeLog())
		start, root := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
		ref := root.opts.Tasks.Parent
		meterExpiry, wall := time.Now().Add(2*time.Second), time.Now().Add(10*time.Second).UTC()
		root.opts.Tasks.BindMeter(func(call ParentRef) (driver.BudgetSample, bool) {
			at := time.Now()
			return driver.BudgetSample{At: at, Remaining: driver.TaskBudget{
				Duration: max(0, meterExpiry.Sub(at)), Steps: 2, LimitedSteps: true, Deadline: wall,
			}}, call == ref
		})
		time.Sleep(250 * time.Millisecond)
		result := make(chan interactionOutcome, 1)
		go func() { result <- makeInteraction(root.ctx, root.opts, localipc.QuestionKind) }()
		synctest.Wait()
		p := wantPending(t, c, ref, localipc.QuestionKind)
		time.Sleep(3 * time.Second)
		if !time.Now().After(meterExpiry) {
			t.Fatal("the unpaused meter still has effective time")
		}
		if err := answerFixture(c, p, "continue"); err != nil {
			t.Fatal(err)
		}
		if got := <-result; got.value != "continue" || got.err != nil {
			t.Fatalf("callback = %+v", got)
		}
		spec := taskSpec("ledger", driver.Agent)
		tooMany := spec
		tooMany.Budget.Steps = new(3)
		_, err := root.opts.Tasks.Admit(root.ctx, tooMany)
		taskFailure(t, err, driver.TaskBudgetExceeded)
		out := dispatchTaskResults(root.opts.Tasks, root.ctx, []driver.TaskWork{{Spec: spec, Run: func(context.Context, AdmittedNode, driver.TurnOptions) (string, error) {
			return "child completed", nil
		}}})[0]
		budget := out.Node.Budget
		if !out.Executed || out.Text != "child completed" || out.Err != nil ||
			budget.Duration != 1750*time.Millisecond || !budget.LimitedSteps || budget.Steps != 2 || !budget.Deadline.Equal(wall) {
			t.Fatalf("child after recovering the same clock = %+v", out)
		}
		root.finish <- struct{}{}
		synctest.Wait()
		requireStatus(t, c, localipc.RunParams(start), completed)
	})
}

func TestInteractionLegacyMeterEnforcesExpiryBeforePublishAndWallDeadline(t *testing.T) {
	t.Run("expires before publish when effective budget ends", func(t *testing.T) {
		config, dir := t.TempDir(), t.TempDir()
		writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(1, 3, 16, 32))
		synctest.Test(t, func(t *testing.T) {
			log := session.NewMemoryTreeLog()
			inAppend := make(chan struct{}, 1)
			hook := logHook{
				TreeLog: log,
				append: func(ctx context.Context, id string, seq int64, typ string, data json.RawMessage) (session.TreeEvent, error) {
					if typ == interactionRequested {
						inAppend <- struct{}{}
						<-ctx.Done()
						return session.TreeEvent{}, context.Cause(ctx)
					}
					return log.AppendEvent(ctx, id, seq, typ, data)
				},
			}
			c, _, d := startInteractionFixture(t, config, hook)
			start, root := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
			ref := root.opts.Tasks.Parent
			meterExpiry := time.Now().Add(2 * time.Second)
			root.opts.Tasks.BindMeter(func(call ParentRef) (driver.BudgetSample, bool) {
				at := time.Now()
				return driver.BudgetSample{At: at, Remaining: driver.TaskBudget{Duration: max(0, meterExpiry.Sub(at))}}, call == ref
			})
			result := make(chan interactionOutcome, 1)
			go func() { result <- makeInteraction(root.ctx, root.opts, localipc.QuestionKind) }()
			<-inAppend
			time.Sleep(2 * time.Second)
			synctest.Wait()
			got := <-result
			var signal driver.Cancellation
			if !errors.As(got.err, &signal) || !errors.Is(got.err, driver.TaskBudgetExceeded) || !signal.At.Equal(meterExpiry) {
				t.Fatalf("expired request before publish = %+v, want budget cancellation at %v", got, meterExpiry)
			}
			if pending := taskTreeView(t, c, start.TreeID).Pending; len(pending) != 0 {
				t.Fatalf("expired request published pending item: %+v", pending)
			}
			root.finish <- struct{}{}
			synctest.Wait()
			requireStatus(t, c, localipc.RunParams(start), failed)
		})
	})

	t.Run("enforces meter wall deadline while waiting for human", func(t *testing.T) {
		config, dir := t.TempDir(), t.TempDir()
		writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(1, 3, 16, 32))
		synctest.Test(t, func(t *testing.T) {
			c, _, d := startInteractionFixture(t, config, session.NewMemoryTreeLog())
			start, root := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
			ref := root.opts.Tasks.Parent
			meterExpiry, wall := time.Now().Add(2*time.Second), time.Now().Add(10*time.Second).UTC()
			root.opts.Tasks.BindMeter(func(call ParentRef) (driver.BudgetSample, bool) {
				at := time.Now()
				return driver.BudgetSample{At: at, Remaining: driver.TaskBudget{
					Duration: max(0, meterExpiry.Sub(at)), Deadline: wall,
				}}, call == ref
			})
			result := make(chan interactionOutcome, 1)
			go func() { result <- makeInteraction(root.ctx, root.opts, localipc.QuestionKind) }()
			synctest.Wait()
			p := wantPending(t, c, ref, localipc.QuestionKind)
			time.Sleep(10 * time.Second)
			synctest.Wait()
			got := <-result
			var signal driver.Cancellation
			if !errors.As(got.err, &signal) || !errors.Is(got.err, context.DeadlineExceeded) || !signal.At.Equal(wall) {
				t.Fatalf("waiting call after meter wall deadline = %+v, want deadline cancellation at %v", got, wall)
			}
			requireCode(t, answerFixture(c, p, "late"), errInteractionNotPending)
			root.finish <- struct{}{}
			synctest.Wait()
			requireStatus(t, c, localipc.RunParams(start), cancelled)
		})
	})
}
