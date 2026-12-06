package core

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

type interactionDriver struct {
	calls           chan interactionInvocation
	opened, resumed atomic.Int32
}

type interactionInvocation struct {
	ctx    context.Context
	opts   driver.TurnOptions
	finish chan struct{}
}

type interactionHandle struct {
	ref string
	d   *interactionDriver
}

func (*interactionDriver) Describe() driver.Capabilities {
	return driver.Capabilities{
		Modes: []driver.Mode{driver.Agent, driver.Plan}, Effects: driver.AllEffects,
		StrictPlan: true, HostTasks: true, NativeResume: true, NeedsApprovalBridge: true,
	}
}

func (d *interactionDriver) Open(context.Context, driver.TurnSpec) (driver.Handle, error) {
	d.opened.Add(1)
	return interactionHandle{session.NewID(), d}, nil
}

func (d *interactionDriver) Resume(_ context.Context, ref string, _ driver.TurnSpec) (driver.Handle, error) {
	d.resumed.Add(1)
	return interactionHandle{ref, d}, nil
}

func (h interactionHandle) Ref() string               { return h.ref }
func (interactionHandle) Close(context.Context) error { return nil }
func (h interactionHandle) RunTurn(ctx context.Context, _ string, opts driver.TurnOptions) (string, error) {
	call := interactionInvocation{ctx, opts, make(chan struct{}, 1)}
	h.d.calls <- call
	select {
	case <-call.finish:
		return "", nil
	case <-ctx.Done():
		return "", context.Cause(ctx)
	}
}

func startInteractionFixture(t *testing.T, config string, log treeLog) (*Core, *testListener, *interactionDriver) {
	t.Helper()
	l := newTestListener()
	d := &interactionDriver{calls: make(chan interactionInvocation, 4)}
	c, err := start(t.Context(), config, startOptions{
		listen: l.listen, log: log, drivers: []driverRegistration{{"ledger", d}}, idleFor: 48 * time.Hour,
		worktreeTests: worktreeTestHooks{systemDirectories: worktreeTestDirectories},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, l, d
}

func openInteractionRoot(t *testing.T, c *Core, d *interactionDriver, params localipc.StartTurnParams) (localipc.StartTurnResult, interactionInvocation) {
	t.Helper()
	params.Driver, params.Input = new("ledger"), "root"
	start, err := c.StartTurn(params)
	if err != nil {
		t.Fatal(err)
	}
	return start, <-d.calls
}

type interactionOutcome struct {
	value string
	err   error
}

func makeInteraction(ctx context.Context, opts driver.TurnOptions, kind string) interactionOutcome {
	if kind == localipc.ApprovalKind {
		decision, err := opts.Approve(ctx, driver.ApprovalRequest{Effects: driver.FileWrite, Summary: "write private-approval-summary"})
		return interactionOutcome{string(decision), err}
	}
	value, err := opts.Ask(ctx, driver.Question{Question: "private-question-text", Options: []string{"one", "two"}, Multiple: true})
	return interactionOutcome{value, err}
}

func wantPending(t *testing.T, c *Core, ref driver.ParentRef, kind string) localipc.InteractionParams {
	t.Helper()
	view := taskTreeView(t, c, ref.TreeID)
	for _, item := range view.Pending {
		if item.TaskID == ref.TaskID && item.Kind == kind {
			return localipc.InteractionParams{TreeID: ref.TreeID, TaskID: ref.TaskID, Kind: kind, ID: item.ID}
		}
	}
	t.Fatalf("missing %s for %v at tree head %d, pending %v", kind, ref, view.Seq, view.Pending)
	return localipc.InteractionParams{}
}

func answerParams(p localipc.InteractionParams, answer string) (string, any) {
	if p.Kind == localipc.ApprovalKind {
		return "answer_approval", localipc.ApprovalParams{TreeID: p.TreeID, TaskID: p.TaskID, ApprovalID: p.ID, Decision: answer}
	}
	return "answer_question", localipc.QuestionParams{TreeID: p.TreeID, TaskID: p.TaskID, QuestionID: p.ID, Answer: answer}
}

func answerFixture(c *Core, p localipc.InteractionParams, answer string) error {
	_, value := answerParams(p, answer)
	switch p := value.(type) {
	case localipc.ApprovalParams:
		return c.AnswerApproval(p)
	case localipc.QuestionParams:
		return c.AnswerQuestion(p)
	}
	panic("invalid interaction kind")
}

func TestInteractionApprovalUsesCommittedLineageAndPermission(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(2, 3, 16, 32))
	synctest.Test(t, func(t *testing.T) {
		log := session.NewMemoryTreeLog()
		c, l, d := startInteractionFixture(t, config, log)
		start, a := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
		peer := versionedPeer(t, l, 4, localipc.HumanInteractions)
		var effects atomic.Int32
		check := func(ctx context.Context, opts driver.TurnOptions, decision string, refs ...driver.ParentRef) {
			t.Helper()
			done := make(chan interactionOutcome, 1)
			go func() {
				out := makeInteraction(ctx, opts, localipc.ApprovalKind)
				if out.err == nil && out.value == string(driver.Allow) {
					effects.Add(1)
				}
				done <- out
			}()
			synctest.Wait()
			ref := refs[len(refs)-1]
			p := wantPending(t, c, ref, localipc.ApprovalKind)
			request := resultWire[localipc.InteractionResult](t, callWire(t, peer, "detail", localipc.GetInteraction, p), "detail").Interaction
			wantLineage := make([]localipc.LineageEntry, len(refs))
			for i, r := range refs {
				wantLineage[i] = localipc.LineageEntry{TaskID: r.TaskID, AdmissionSeq: r.Seq}
			}
			if request.RunID != start.RunID || !reflect.DeepEqual(request.Lineage, wantLineage) || *request.Effects != uint8(driver.FileWrite) {
				t.Fatalf("detail = %+v, want lineage %v", request, wantLineage)
			}
			if _, err := opts.Approve(ctx, driver.ApprovalRequest{Summary: "second concurrent question"}); !errors.Is(err, errInteractionNotPending) {
				t.Fatalf("same call accepted a second outstanding request: %v", err)
			}
			wrong := p
			wrong.TaskID = session.NewID()
			requireCode(t, answerFixture(c, wrong, decision), errInteractionNotPending)
			wrong = p
			wrong.Kind = localipc.QuestionKind
			requireCode(t, answerFixture(c, wrong, decision), errInteractionNotPending)
			requireCode(t, answerFixture(c, p, "approve"), "invalid_decision")
			method, payload := answerParams(p, decision)
			receipt := "approve-" + p.ID
			resultWire[localipc.Empty](t, callWire(t, peer, receipt, method, payload), receipt)
			if out := <-done; out.value != decision || out.err != nil {
				t.Fatalf("approval delivered %+v", out)
			}
			requireCode(t, answerFixture(c, p, decision), errInteractionNotPending)
		}
		check(a.ctx, a.opts, "allow", a.opts.Tasks.Parent)
		b, stopB := startHostedCall(t, a.ctx, a.opts.Tasks, taskSpec("ledger", driver.Agent))
		leaf, stopLeaf := startHostedCall(t, b.ctx, b.opts.Tasks, taskSpec("ledger", driver.Agent))
		leaf.node.Lineage = []string{"client-declared-path"}
		check(leaf.ctx, leaf.opts, "deny", a.opts.Tasks.Parent, b.node.ParentRef, leaf.node.ParentRef)
		check(leaf.ctx, leaf.opts, "allow", a.opts.Tasks.Parent, b.node.ParentRef, leaf.node.ParentRef)
		stopLeaf()
		stopB()
		if effects.Load() != 2 || len(d.calls) != 0 {
			t.Fatalf("allowed effects = %d, extra parent runs = %d", effects.Load(), len(d.calls))
		}
		for _, row := range readTree(t, log, start.TreeID) {
			if strings.Contains(string(row.Payload), "private-approval-summary") {
				t.Fatalf("private summary in event %d", row.Seq)
			}
			if row.Type == interactionRequested {
				record, err := decodeTreeRecord(row)
				if err != nil || record.(interactionRequestRecord).ID != fmt.Sprint(row.Seq) {
					t.Fatalf("request ID is not the commit sequence: %v, %v", record, err)
				}
			}
		}
		a.finish <- struct{}{}
		synctest.Wait()
		requireStatus(t, c, localipc.RunParams{TreeID: start.TreeID, RunID: start.RunID}, completed)
	})
}

func TestInteractionApprovalRejectsUnavailableBridgeAndExcludedEffects(t *testing.T) {
	for _, mode := range []string{"missing", "plan", "explore", "ancestor", "worktree"} {
		t.Run(mode, func(t *testing.T) {
			config, dir := t.TempDir(), t.TempDir()
			writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(2, 3, 16, 32))
			log := session.NewMemoryTreeLog()
			if mode == "worktree" {
				worktreeFixtureRepo(t, dir, map[string]string{"seed": "fixture"})
				log = worktreeFixtureLog(t, config)
			}
			c, _, d := startInteractionFixture(t, config, log)
			p := localipc.StartTurnParams{Workspace: dir, Input: "root", Driver: new("ledger")}
			if mode == "missing" {
				c.bindInteractions = nil
				_, err := c.StartTurn(p)
				requireCode(t, err, "approval_unavailable")
				if d.opened.Load() != 0 {
					t.Fatal("missing bridge reached Driver.Open")
				}
				_, err = c.chooseChild(taskSpec("ledger", driver.Agent), driver.Selection{Mode: driver.Agent, Permission: driver.AllEffects}, taskNode{}, session.NewID(), false, false)
				if !errors.Is(err, driver.ApprovalUnavailable) {
					t.Fatalf("missing child bridge = %v", err)
				}
				return
			}
			if mode == "plan" {
				p.Mode = &mode
			}
			if mode == "explore" {
				p.Role = &mode
			}
			start, root := openInteractionRoot(t, c, d, p)
			ask := func(ctx context.Context, opts driver.TurnOptions) {
				t.Helper()
				_, err := opts.Approve(ctx, driver.ApprovalRequest{Effects: driver.Shell, Summary: "excluded effect"})
				requireCode(t, err, "permission_escalation")
			}
			switch mode {
			case "plan", "explore":
				ask(root.ctx, root.opts)
			case "ancestor", "worktree":
				spec := taskSpec("ledger", driver.Agent)
				if mode == "worktree" {
					spec = taskSpec(driver.NativeID, driver.Agent)
					spec.Worktree = new(true)
				} else {
					spec.Permission = new(driver.FileWrite | driver.Task)
				}
				b, stopB := startHostedCall(t, root.ctx, root.opts.Tasks, spec)
				if mode == "worktree" {
					ask(b.ctx, b.opts)
				} else {
					leaf, stopLeaf := startHostedCall(t, b.ctx, b.opts.Tasks, taskSpec("ledger", driver.Agent))
					ask(leaf.ctx, leaf.opts)
					stopLeaf()
				}
				stopB()
			}
			root.finish <- struct{}{}
			for _, row := range readTree(t, log, start.TreeID) {
				if row.Type == interactionRequested {
					t.Fatalf("excluded effect created a pending item at %d", row.Seq)
				}
			}
		})
	}
}

func TestInteractionYieldsGlobalSlotAndDefersDelivery(t *testing.T) {
	for _, kind := range []string{localipc.ApprovalKind, localipc.QuestionKind} {
		for _, cancel := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cancel=%t", kind, cancel), func(t *testing.T) {
				config, dir := t.TempDir(), t.TempDir()
				writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(1, 3, 16, 32))
				synctest.Test(t, func(t *testing.T) {
					log := session.NewMemoryTreeLog()
					c, l, d := startInteractionFixture(t, config, log)
					a, first := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
					done := make(chan interactionOutcome, 1)
					go func() { done <- makeInteraction(first.ctx, first.opts, kind) }()
					synctest.Wait()
					p := wantPending(t, c, first.opts.Tasks.Parent, kind)
					b, second := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
					peer := versionedPeer(t, l, 4, localipc.HumanInteractions)
					method, params := answerParams(p, "allow")
					resultWire[localipc.Empty](t, callWire(t, peer, "answer", method, params), "answer")
					synctest.Wait()
					view := taskTreeView(t, c, a.TreeID)
					if len(done) != 0 || view.TreeState[0].State != queued || len(view.Pending) != 0 {
						t.Fatalf("reply was delivered before a slot was free: %+v", view)
					}
					if cancel {
						if err := c.CancelRun(localipc.RunParams(a)); err != nil {
							t.Fatal(err)
						}
						if out := <-done; !errors.Is(out.err, context.Canceled) || out.value != "" {
							t.Fatalf("cancelled queue entry delivered %+v", out)
						}
					}
					second.finish <- struct{}{}
					if !cancel {
						if out := <-done; out.err != nil || out.value != "allow" {
							t.Fatalf("slot recovery returned %+v", out)
						}
						first.finish <- struct{}{}
					}
					synctest.Wait()
					requireStatus(t, c, localipc.RunParams(b), completed)
					wantState := completed
					if cancel {
						wantState = cancelled
					}
					requireStatus(t, c, localipc.RunParams(a), wantState)
					rows := readTree(t, log, a.TreeID)
					if cancel {
						if tail := eventKinds(rows[len(rows)-3:]); !reflect.DeepEqual(tail, []string{interactionAnswered, taskCancel, runFinished}) {
							t.Fatalf("late resume or lost response fact: %v", tail)
						}
					} else if tail := eventKinds(rows[len(rows)-3:]); !reflect.DeepEqual(tail, []string{interactionAnswered, taskState, runFinished}) {
						t.Fatalf("did not confirm running before delivery: %v", tail)
					}
				})
			})
		}
	}
}
