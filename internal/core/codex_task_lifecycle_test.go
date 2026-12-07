package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/core/testdata/codexfixture"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/codex"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestCodexHostAbortCascadesWithOneCutoff(t *testing.T) {
	for _, trigger := range []string{"withdraw", "item-completed", "turn-completed", "eof", "cancel", "timeout", "duration", "close"} {
		t.Run(trigger, func(t *testing.T) {
			behavior, want := trigger, failed
			switch trigger {
			case "cancel", "timeout", "close":
				behavior, want = "", cancelled
			case "duration":
				behavior = ""
			}
			callArgs, kind := `{"prompt":"ask"}`, localipc.QuestionKind
			if trigger == "eof" {
				callArgs, kind = `{"prompt":"official child","model":"work/vendor/other"}`, localipc.ApprovalKind
			}
			f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{
				"run":            {Calls: []codexfixture.HostCall{fixtureTask(`"pending"`, callArgs)}, Behavior: behavior},
				"official child": {Behavior: "approval"},
			})
			provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, _ string, _ providerapi.Message) {
				writeSelectionReply(w, "", worktreeTool("ask_user", "ask", `{"question":"waiting child"}`))
			})
			chat := schedulerChat(1, 2, 8, 0)
			if trigger == "duration" {
				chat = strings.Replace(chat, `"2m"`, `"2s"`, 1)
			}
			f.configFor(t, provider.URL, chat, "test/vendor/native", true)
			c, _ := f.open(t, f.log, worktreeTestHooks{})
			params := localipc.StartTurnParams{Workspace: f.work, Input: "run", Driver: new("codex"), Model: new("work/vendor/model")}
			if trigger == "timeout" {
				params.TimeoutMS = new(1700)
			}
			run := f.start(t, c, params)
			p := awaitTaskInteraction(t, c, run, kind)
			root := codexRootCall(t, c, run)
			c.mu.Lock()
			child := root.run.calls[p.TaskID]
			if child == nil || child.wait == nil || !child.effectiveDeadline.IsZero() || root.effectiveDeadline.IsZero() {
				c.mu.Unlock()
				t.Fatal("human wait did not pause only the child while the Codex parent was waiting")
			}
			c.mu.Unlock()
			switch trigger {
			case "cancel":
				if err := c.CancelRun(localipc.RunParams(run)); err != nil {
					t.Fatal(err)
				}
			case "close":
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
			case "timeout", "duration":
			default:
				f.awaitMethod(t, "task-trigger-ready")
				f.write(t, ".allow-task-trigger", "go")
			}
			finish := f.finish(t, run, want)
			rootDeadline, rootBounded := root.cleanup.Deadline()
			childDeadline, childBounded := child.cleanup.Deadline()
			var signal driver.Cancellation
			if !errors.As(context.Cause(root.ctx), &signal) || !rootBounded || !childBounded ||
				!rootDeadline.Equal(signal.At.Add(closeGrace)) || !childDeadline.Equal(rootDeadline) {
				t.Fatalf("cleanup deadlines diverged: root %v, child %v, trigger %+v", rootDeadline, childDeadline, signal)
			}
			if trigger == "duration" && !strings.Contains(finish.Error, string(driver.TaskBudgetExceeded)) {
				t.Fatalf("waiting for the Native child did not consume effective duration: %+v", finish)
			}
			admissions, out := codexTaskRecords(t, f, run)
			ends := taskOutput(out, "task_end")
			if len(admissions) != 1 || len(ends) != 1 || ends[0].Event.TaskID != p.TaskID || ends[0].Event.State != driver.TaskCancelled ||
				len(codexReplies(t, f.codexCase)) != 0 || countMethod(f.methods(t), "unexpected-task-reply") != 0 {
				t.Fatalf("abort left a live child or returned a late success: %+v / %+v / %+v", admissions, ends, f.trace(t))
			}
			if trigger == "close" {
				c, _ = f.open(t, f.log, worktreeTestHooks{})
			}
			if view := taskTreeView(t, c, run.TreeID); len(view.Pending) != 0 || liveTaskState(view.TreeState[1].State) {
				t.Fatalf("abort left active task or pending interaction: %+v", view)
			}
		})
	}
}

func TestCodexHostWithdrawsQueuedAndAdmittedWork(t *testing.T) {
	for _, stage := range []string{"queued", "admitted"} {
		t.Run(stage, func(t *testing.T) {
			behavior := "withdraw"
			if stage == "queued" {
				behavior = "queued-withdraw"
			}
			f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{"run": {
				Calls: []codexfixture.HostCall{fixtureTask(`"withdrawn"`, `{"prompt":"must not start"}`)}, Behavior: behavior,
			}})
			provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, _ string, _ providerapi.Message) {
				t.Error("a withdrawn child reached the Native provider")
				writeSelectionReply(w, "unexpected")
			})
			f.configFor(t, provider.URL, schedulerChat(1, 2, 8, 0), "test/vendor/native", true)
			waitingAppend := make(chan struct{})
			hook := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, seq int64, kind string, raw json.RawMessage) (session.TreeEvent, error) {
				if stage == "admitted" && kind == taskState && strings.Contains(string(raw), `"state":"waiting"`) {
					close(waitingAppend)
					<-ctx.Done()
					return session.TreeEvent{}, ctx.Err()
				}
				return f.log.AppendEvent(ctx, id, seq, kind, raw)
			}}
			c, _ := f.open(t, hook, worktreeTestHooks{})
			run := f.startOfficial(t, c, "run", nil)
			if stage == "queued" {
				_ = awaitTaskInteraction(t, c, run, localipc.ApprovalKind)
			} else {
				select {
				case <-waitingAppend:
				case <-time.After(5 * time.Second):
					t.Fatal("child admission did not reach slot handoff")
				}
			}
			f.awaitMethod(t, "task-trigger-ready")
			f.write(t, ".allow-task-trigger", "go")
			finish := f.finish(t, run, failed)
			admissions, out := codexTaskRecords(t, f, run)
			want := 0
			if stage == "admitted" {
				want = 1
			}
			if !strings.Contains(finish.Error, "withdrew") || len(admissions) != want || len(taskOutput(out, "task_start")) != 0 ||
				len(codexReplies(t, f.codexCase)) != 0 {
				t.Fatalf("withdrawal crossed the %s boundary: %+v / %+v / %+v", stage, finish, admissions, f.trace(t))
			}
			view := taskTreeView(t, c, run.TreeID)
			if len(view.Pending) != 0 || (want == 1 && view.TreeState[1].State != cancelled) {
				t.Fatalf("withdrawal did not retire the %s invocation: %+v", stage, view)
			}
		})
	}
}

func TestCodexHostWithdrawAfterChildSettledBeforeSlotGrant(t *testing.T) {
	testCodexHostSettledChildAwaitingSlot(t, false)
}

func TestCodexHostToolDeadlineAfterChildSettledBeforeSlotGrant(t *testing.T) {
	testCodexHostSettledChildAwaitingSlot(t, true)
}

func testCodexHostSettledChildAwaitingSlot(t *testing.T, expireTool bool) {
	t.Helper()
	call := fixtureTask(`"waiting"`, `{"prompt":"child"}`)
	turn := codexfixture.HostTurn{Calls: []codexfixture.HostCall{call}, Behavior: "withdraw"}
	if expireTool {
		turn.Calls[0].Expect = "failure"
		turn.Behavior = ""
	}
	f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{"run": turn})
	childEntered, otherEntered := make(chan struct{}), make(chan struct{})
	childFinish, otherFinish := make(chan struct{}), make(chan struct{})
	endChild := sync.OnceFunc(func() { close(childFinish) })
	endOther := sync.OnceFunc(func() { close(otherFinish) })
	provider := worktreeProvider(t, func(w http.ResponseWriter, r *http.Request, _ selectionWireRequest, input string, _ providerapi.Message) {
		entered, finish := childEntered, childFinish
		if input == "other root" {
			entered, finish = otherEntered, otherFinish
		}
		close(entered)
		select {
		case <-r.Context().Done():
		case <-finish:
			writeSelectionReply(w, input+" result")
		}
	})
	t.Cleanup(endChild)
	t.Cleanup(endOther)
	f.configFor(t, provider.URL, schedulerChat(1, 2, 8, 0), "test/vendor/native", true)
	c, l := f.open(t, f.log, worktreeTestHooks{})
	deadlines := make(chan time.Time, 1)
	if expireTool {
		bind := c.bindInteractions
		c.bindInteractions = func(call *scheduledCall, opts *driver.TurnOptions) {
			bind(call, opts)
			dispatch := opts.Tasks.Dispatch
			opts.Tasks.ToolTimeout = time.Second
			opts.Tasks.Dispatch = func(ctx context.Context, work []driver.TaskWork) ([]driver.TaskResult, error) {
				deadlines <- work[0].Deadline
				return dispatch(ctx, work)
			}
		}
	}
	run := f.startOfficial(t, c, "run", nil)
	awaitProviderGate(t, childEntered)
	other := worktreeStart(t, c, f.work, "other root", nil)
	endChild()
	awaitProviderGate(t, otherEntered)
	view := taskTreeView(t, c, run.TreeID)
	if len(view.TreeState) != 2 || view.TreeState[0].State != queued || view.TreeState[1].State != completed ||
		len(codexReplies(t, f.codexCase)) != 0 {
		t.Fatalf("settled task returned before its parent got a slot: %+v", view)
	}
	if expireTool {
		deadline := <-deadlines
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("child did not settle before the tool deadline")
		}
		<-time.After(remaining)
		if len(codexReplies(t, f.codexCase)) != 0 {
			t.Fatal("tool replied at the deadline while another tree still held the slot")
		}
		endOther()
		awaitTurn(t, l, other, completed)
		f.finish(t, run, completed)
		replies := codexReplies(t, f.codexCase)
		if len(replies) != 1 {
			t.Fatalf("expected one expired tool reply: %+v", replies)
		}
		childID := view.TreeState[1].TaskID
		body := taskReply(t, replies[0])
		_, out := codexTaskRecords(t, f, run)
		ends := taskOutput(out, "task_end")
		if body["task_id"] != childID || body["error"] != "deadline_exceeded" ||
			len(ends) != 1 || ends[0].Event.TaskID != childID || ends[0].Event.State != driver.TaskCompleted {
			t.Fatalf("tool expiry changed the completed child or lost its ID: %+v / %+v", body, ends)
		}
		return
	}
	f.awaitMethod(t, "task-trigger-ready")
	f.write(t, ".allow-task-trigger", "go")
	f.finish(t, run, failed)
	if len(codexReplies(t, f.codexCase)) != 0 || countMethod(f.methods(t), "unexpected-task-reply") != 0 {
		t.Fatalf("withdrawn result arrived late: %+v", f.trace(t))
	}
	endOther()
	awaitTurn(t, l, other, completed)
}

func awaitProviderGate(t *testing.T, gate <-chan struct{}) {
	t.Helper()
	select {
	case <-gate:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture did not enter Native provider")
	}
}

func TestCodexHostWriteWithdrawalDoesNotRetry(t *testing.T) {
	for _, test := range []struct{ behavior, reason string }{
		{"write-withdraw", "withdrew"},
		{"duplicate-rpc-writing", "repeated a server request ID"},
	} {
		t.Run(test.behavior, func(t *testing.T) {
			f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{"run": {
				Calls: []codexfixture.HostCall{fixtureTask("31", `{"prompt":"large result"}`)}, Behavior: test.behavior,
			}})
			provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, _ string, _ providerapi.Message) {
				writeSelectionReply(w, strings.Repeat("\x01", 12000))
			})
			f.configFor(t, provider.URL, schedulerChat(1, 2, 8, 0), "test/vendor/native", true)
			c, _ := f.open(t, f.log, worktreeTestHooks{})
			run := f.startOfficial(t, c, "run", nil)
			f.awaitMethod(t, "task-response-prefix")
			f.write(t, ".allow-task-trigger", "go")
			finish := f.finish(t, run, failed)
			if !strings.Contains(finish.Error, test.reason) || !strings.Contains(finish.Error, "write outcome is unknown") ||
				countMethod(f.methods(t), "task-response-prefix") != 1 || len(codexReplies(t, f.codexCase)) != 0 {
				t.Fatalf("uncertain task reply was not kept terminal: %+v / %v", finish, f.methods(t))
			}
			admissions, out := codexTaskRecords(t, f, run)
			if ends := taskOutput(out, "task_end"); len(admissions) != 1 || len(ends) != 1 || ends[0].Event.State != driver.TaskCompleted {
				t.Fatalf("late protocol failure changed the settled task: %+v / %+v", admissions, ends)
			}
		})
	}
}

func TestCodexHostSettledBackendInterruptSurvivesAncestorCancellation(t *testing.T) {
	for _, test := range []struct {
		name string
		root bool
	}{{"child", false}, {"root", true}} {
		t.Run(test.name, func(t *testing.T) {
			f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{
				"interrupt": {Behavior: "interrupted-hold-exit", UsageGate: ".send-interrupted"},
			})
			provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, _ string, _ providerapi.Message) {
				writeSelectionReply(w, "", worktreeTask("child", `{"prompt":"interrupt","model":"work/vendor/model"}`))
			})
			f.configFor(t, provider.URL, schedulerChat(1, 2, 8, 0), "test/vendor/native", true)

			isTerminal := func(typ string, raw json.RawMessage) bool {
				if test.root {
					return typ == runFinished
				}
				var output outputRecord
				return typ == driverOutput && json.Unmarshal(raw, &output) == nil && output.Event.Type == "task_end"
			}
			confirmed := make(chan time.Time, 1)
			hook := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
				row, err := f.log.AppendEvent(ctx, id, seq, typ, raw)
				if err == nil && isTerminal(typ, raw) {
					err = session.ErrTreeCommitUnknown
				}
				return row, err
			}, confirm: func(ctx context.Context, id string, candidate session.TreeEvent) (session.TreeEvent, error) {
				if isTerminal(candidate.Type, candidate.Payload) {
					deadline, _ := ctx.Deadline()
					confirmed <- deadline
				}
				return f.log.ConfirmEvent(ctx, id, candidate)
			}}
			c, l := f.open(t, hook, worktreeTestHooks{})
			sealed := make(chan *scheduledCall, 1)
			release := make(chan struct{})
			continueClose := sync.OnceFunc(func() { close(release) })
			defer continueClose()
			bind := c.bindInteractions
			c.bindInteractions = func(call *scheduledCall, opts *driver.TurnOptions) {
				bind(call, opts)
				cancel := opts.Tasks.Cancel
				opts.Tasks.Cancel = func(signal driver.Cancellation) {
					cancel(signal)
					if errors.Is(signal.Cause, codex.ErrInterrupted) {
						sealed <- call
						<-release
					}
				}
			}
			var run localipc.StartTurnResult
			if test.root {
				run = f.startOfficial(t, c, "interrupt", nil)
			} else {
				run = worktreeStart(t, c, f.work, "root", nil)
			}
			f.awaitMethod(t, "turn/start")
			sendAt := time.Now()
			f.write(t, ".send-interrupted", "go")
			var interrupted *scheduledCall
			select {
			case interrupted = <-sealed:
			case <-time.After(5 * time.Second):
				t.Fatal("Codex did not seal the interruption before reclaiming its process")
			}
			var first driver.Cancellation
			if !errors.As(context.Cause(interrupted.ctx), &first) || !errors.Is(first.Cause, codex.ErrInterrupted) || first.At.Before(sendAt) ||
				countMethod(f.methods(t), "eof") != 0 {
				t.Fatalf("invalid first interruption before process exit: %+v / %v", first, f.methods(t))
			}
			want := first.At.Add(3 * time.Second)
			if cutoff := proctree.TeardownDeadline(interrupted.ctx); !cutoff.Equal(want) {
				t.Fatalf("initial process cleanup cutoff = %v, want %v", cutoff, want)
			}
			if err := c.CancelRun(localipc.RunParams(run)); err != nil {
				t.Fatal(err)
			}
			if cutoff := proctree.TeardownDeadline(interrupted.ctx); !cutoff.Equal(want) || context.Cause(interrupted.ctx) != first {
				t.Fatalf("root cancellation changed the interrupt cutoff or cause: %v / %v", cutoff, context.Cause(interrupted.ctx))
			}
			f.write(t, ".allow-interrupted-exit", "go")
			continueClose()
			if test.root {
				if finish := f.finish(t, run, cancelled); !finish.BackendInterrupted {
					t.Fatalf("root cancellation changed the backend interruption: %+v", finish)
				}
			} else {
				awaitTurn(t, l, run, cancelled)
				waitTaskLease(t, c, run)
				_, out := codexTaskRecords(t, f, run)
				ends := taskOutput(out, "task_end")
				if len(ends) != 1 || ends[0].Event.State != driver.TaskCancelled || !ends[0].BackendInterrupted ||
					ends[0].ReclaimScope != proctree.Tree || ends[0].ReclaimError != "" {
					t.Fatalf("ancestor cancellation changed the backend interruption: %+v", ends)
				}
			}
			select {
			case deadline := <-confirmed:
				if !deadline.Equal(want) {
					t.Fatalf("terminal confirmation deadline = %v, want %v", deadline, want)
				}
			default:
				t.Fatal("terminal event confirmation did not run")
			}
			if countMethod(f.methods(t), "eof") != 1 {
				t.Fatalf("fixture did not exit through managed shutdown: %v", f.methods(t))
			}
			cold, _ := f.open(t, f.log, worktreeTestHooks{})
			requireStatus(t, cold, localipc.RunParams(run), cancelled)
		})
	}
}

func TestCodexBackendInterruptCutoffCapsGrandchildCleanup(t *testing.T) {
	past := time.Now().Add(-time.Second)
	future := time.Now().Add(time.Minute)
	expiredDone := make(chan struct{})
	close(expiredDone)

	c := &Core{}
	root := &scheduledCall{cleanup: &callCleanup{core: c, done: make(chan struct{}), deadline: future}, reason: cancelRun}
	mid := &scheduledCall{parent: root, cleanup: &callCleanup{core: c, done: expiredDone, deadline: past, expired: true}, reason: cancelBackendInterrupted}
	leaf := &scheduledCall{parent: mid, run: &turn{tree: &turnTree{}}, cleanup: &callCleanup{core: c, done: expiredDone, deadline: past, expired: true}, reason: cancelSubtree}

	expired, err := c.commitCleanup(leaf, taskState, taskStateRecord{})
	if !expired || err != errAppendDeadline {
		t.Fatalf("grandchild cleanup escaped backend-interrupted parent cutoff: expired=%t err=%v", expired, err)
	}
}
