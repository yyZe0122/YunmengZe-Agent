package core

import (
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

const rootViewRequestID = "root-view"

func rootViewWire(t *testing.T, peer *localipc.Client, p localipc.RootViewParams) localipc.RootViewSnapshot {
	t.Helper()
	return resultWire[localipc.RootViewResult](t, callWire(t, peer, rootViewRequestID, localipc.RootView, p), rootViewRequestID).RootView
}

func requireRootViewWireError(t *testing.T, peer *localipc.Client, p localipc.RootViewParams, code string) {
	t.Helper()
	if got := callWire(t, peer, rootViewRequestID, localipc.RootView, p); got != (localipc.Error{RequestID: rootViewRequestID, Code: code}) {
		t.Fatalf("root_view error = %#v, want %s", got, code)
	}
}

func TestRootViewCommittedTurnProjectionAndSubscription(t *testing.T) {
	config, dir, other := t.TempDir(), t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(4, 16, 0))
	synctest.Test(t, func(t *testing.T) {
		log := session.NewMemoryTreeLog()
		c, l, d := startInteractionFixture(t, config, log)
		peer := versionedPeer(t, l, 7, "tree", localipc.RootView, localipc.HumanInteractions)
		start, root := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
		p := localipc.RootViewParams{Workspace: dir, TreeID: start.TreeID}
		const opening = "根"
		root.opts.Emit(driver.Event{Type: "delta", Text: opening})
		branch, stopBranch := startHostedCall(t, root.ctx, root.opts.Tasks, taskSpec("ledger", driver.Agent))
		leaf, stopLeaf := startHostedCall(t, branch.ctx, branch.opts.Tasks, taskSpec("ledger", driver.Agent))
		leaf.opts.Emit(driver.Event{Type: "delta", Text: "grandchild-only"})
		answer := make(chan interactionOutcome, 1)
		go func() { answer <- makeInteraction(leaf.ctx, leaf.opts, localipc.QuestionKind) }()
		synctest.Wait()
		pending := wantPending(t, c, leaf.node.ParentRef, localipc.QuestionKind)
		head, err := strconv.ParseInt(pending.ID, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		got := rootViewWire(t, peer, p)
		wantNodes := []localipc.TreeNode{
			{TaskID: start.TreeID, State: waiting},
			{TaskID: branch.node.TaskID, ParentTaskID: start.TreeID, State: waiting},
			{TaskID: leaf.node.TaskID, ParentTaskID: branch.node.TaskID, State: waiting},
		}
		wantPendingItems := []localipc.Pending{{Kind: pending.Kind, TaskID: pending.TaskID, ID: pending.ID}}
		if got.TreeID != start.TreeID || got.RunID != start.RunID || got.StartSeq != root.opts.Tasks.Parent.Seq ||
			got.HeadSeq != head || got.State != running || got.HandoffState != "" ||
			!slices.Equal(got.TreeState, wantNodes) || !slices.Equal(got.Pending, wantPendingItems) ||
			got.RootReply != (localipc.RootReply{Text: opening}) {
			t.Fatalf("first view at %d has wrong run, nodes, pending, or reply: run=%s start=%d head=%d state=%s nodes=%v pending=%v reply_bytes=%d truncated=%t",
				head, got.RunID, got.StartSeq, got.HeadSeq, got.State, got.TreeState, got.Pending, len(got.RootReply.Text), got.RootReply.Truncated)
		}
		requireRootViewWireError(t, peer, localipc.RootViewParams{Workspace: other, TreeID: start.TreeID}, "not_found")

		_, oldListener, oldDriver := startInteractionFixture(t, config, log)
		oldPeer := versionedPeer(t, oldListener, 7, localipc.RootView)
		requireRootViewWireError(t, oldPeer, p, "run_unresolved")
		if oldDriver.opened.Load() != 0 || oldDriver.resumed.Load() != 0 {
			t.Fatal("a successor started a backend for the abandoned run")
		}

		method, params := answerParams(pending, "one")
		resultWire[localipc.Empty](t, callWire(t, peer, "answer", method, params), "answer")
		if out := <-answer; out.err != nil || out.value != "one" {
			t.Fatalf("question answer = %+v", out)
		}
		watcher := connectTest(t, l)
		if sub := subscribeWire(t, watcher, "answer-replay", p.TreeID, got.HeadSeq); sub.Mode != "replay" || sub.HeadSeq <= got.HeadSeq {
			t.Fatalf("subscribe after question answer = %+v", sub)
		}
		if first := readWire(t, watcher).(localipc.Event); first.Event.Seq != head+1 || first.Event.Type != interactionAnswered {
			t.Fatalf("first event after root_view = %+v", first.Event)
		}
		_ = watcher.Close()
		if next := rootViewWire(t, peer, p); next.HeadSeq <= head || next.RunID != start.RunID || len(next.Pending) != 0 || next.RootReply != got.RootReply {
			t.Fatal("same ID requery lost the committed question answer or changed the root excerpt")
		}

		stopLeaf()
		stopBranch()
		tail := strings.Repeat("\x01", partialTextLimit-1-len(opening))
		root.opts.Emit(driver.Event{Type: "delta", Text: tail + "界续"})
		root.finish <- struct{}{}
		synctest.Wait()
		terminal := rootViewWire(t, peer, p)
		if terminal.State != completed || terminal.RunID != start.RunID ||
			terminal.RootReply != (localipc.RootReply{Text: opening + tail, Truncated: true}) {
			t.Fatal("terminal view lost the finished root")
		}

		tree := c.tree(p.TreeID)
		defer c.releaseTree(tree)
		path, info, id, err := resolveWorkspace(dir)
		if err != nil {
			t.Fatal(err)
		}
		candidate, err := c.claim(tree, false, path, info, id)
		if err != nil {
			t.Fatal(err)
		}
		if view := rootViewWire(t, peer, p); view.RunID == candidate.id || !reflect.DeepEqual(view, terminal) {
			t.Fatal("an uncommitted lease changed the root view")
		}
		tree.mu.Lock()
		tree.lease.Store(nil)
		tree.mu.Unlock()

		second, nextRoot := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir, SessionID: &p.TreeID})
		if view := rootViewWire(t, peer, p); view.RunID != second.RunID || view.StartSeq != terminal.HeadSeq+1 ||
			view.State != running || view.Selection != terminal.Selection || len(view.TreeState) != 1 ||
			len(view.Pending) != 0 || view.RootReply != (localipc.RootReply{}) {
			t.Fatalf("new run inherited old view fields: %+v", view)
		}
		watcher = connectTest(t, l)
		if sub := subscribeWire(t, watcher, "next-run", p.TreeID, terminal.HeadSeq); sub.Mode != "replay" {
			t.Fatalf("subscribe across run change = %+v", sub)
		}
		first := readWire(t, watcher).(localipc.Event)
		if first.Event.Type != runStarted || first.Event.Seq != terminal.HeadSeq+1 {
			t.Fatalf("turn change first event = %+v", first.Event)
		}
		_ = watcher.Close()

		for range 65 {
			nextRoot.opts.Emit(driver.Event{Type: "delta", Text: "新"})
		}
		late := connectTest(t, l)
		sub := subscribeWire(t, late, "window", p.TreeID, terminal.HeadSeq)
		if sub.Mode != "snapshot" {
			t.Fatalf("expired cursor did not get a snapshot: %+v", sub)
		}
		snap := readWire(t, late).(localipc.Snapshot).View
		if view := rootViewWire(t, peer, p); view.HeadSeq != sub.HeadSeq || view.HeadSeq != snap.Seq ||
			view.RunID != second.RunID || !slices.Equal(view.TreeState, snap.TreeState) ||
			view.RootReply != (localipc.RootReply{Text: strings.Repeat("新", 65)}) {
			t.Fatalf("requery after snapshot did not locate the new run: %+v", view)
		}
		nextRoot.finish <- struct{}{}
		synctest.Wait()
	})
}

type rootViewHandoffDriver struct{ *interactionDriver }

func (d rootViewHandoffDriver) Describe() driver.Capabilities {
	caps := d.interactionDriver.Describe()
	caps.SupportsHandoff = true
	return caps
}

func TestRootViewHandoffFollowsCommittedDelivery(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(4, 16, 0))
	synctest.Test(t, func(t *testing.T) {
		sourceDriver := &interactionDriver{calls: make(chan interactionInvocation, 1)}
		targetDriver := &interactionDriver{calls: make(chan interactionInvocation, 1)}
		l := newTestListener()
		c, err := start(t.Context(), config, startOptions{
			listen: l.listen, log: session.NewMemoryTreeLog(),
			drivers: []driverRegistration{{"ledger", rootViewHandoffDriver{sourceDriver}}, {"target", rootViewHandoffDriver{targetDriver}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		peer := versionedPeer(t, l, 7, localipc.RootView, localipc.TurnSelection, localipc.TurnHandoff)
		source, first := openInteractionRoot(t, c, sourceDriver, localipc.StartTurnParams{Workspace: dir})
		first.finish <- struct{}{}
		synctest.Wait()
		p := localipc.RootViewParams{Workspace: dir, TreeID: source.TreeID}
		before := rootViewWire(t, peer, p)
		to := localipc.PrepareHandoffParams{Workspace: dir, TreeID: source.TreeID, Driver: "target", Model: "test/model", Body: new("fixture handoff")}
		prepare := handoffPrepare(t, peer, to)
		if got := rootViewWire(t, peer, p); !reflect.DeepEqual(got, before) || got.State != completed ||
			prepare.Source.Selection != got.Selection || got.HandoffState != "" || targetDriver.opened.Load() != 0 {
			t.Fatalf("abandoned prepare affected the committed root: %+v", got)
		}

		check := func(run localipc.StartTurnResult, state, delivery string, selection localipc.HandoffSelection) {
			t.Helper()
			got := rootViewWire(t, peer, p)
			h := handoffQueryRun(t, peer, run)
			if got.RunID != run.RunID || got.State != state || got.Selection != selection ||
				got.HandoffState != delivery || h == nil || h.State != delivery || h.Effective.Selection != selection {
				t.Fatalf("handoff run %s has root_view %+v and delivery %+v", run.RunID, got, h)
			}
		}
		begin := func(id string) (localipc.StartTurnResult, interactionInvocation) {
			t.Helper()
			prepared := handoffPrepare(t, peer, to)
			run := handoffStart(t, peer, id, confirmedHandoff(to, prepared, "start offline target"))
			call := <-targetDriver.calls
			check(run, running, localipc.HandoffPending, before.Selection)
			return run, call
		}

		failing, call := begin("before-receipt-failure")
		call.finish <- struct{}{}
		synctest.Wait()
		check(failing, failed, localipc.HandoffUnconfirmed, before.Selection)

		cancelledBefore, _ := begin("before-receipt-cancel")
		if err := c.CancelRun(localipc.RunParams(cancelledBefore)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		check(cancelledBefore, cancelled, localipc.HandoffUnconfirmed, before.Selection)

		switched, call := begin("applied-cancel")
		target := handoffQueryRun(t, peer, switched).Target
		if target.Driver != "target" || target.BackendRef == "" || target.BackendRef == before.Selection.BackendRef {
			t.Fatalf("target attempt = %+v", target)
		}
		if err := call.opts.HandoffApplied(call.opts.Handoff.SHA256()); err != nil {
			t.Fatal(err)
		}
		check(switched, running, localipc.HandoffApplied, target)
		if err := c.CancelRun(localipc.RunParams(switched)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		check(switched, cancelled, localipc.HandoffApplied, target)

		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := c.RootView(p); !errors.Is(err, errClosing) {
			t.Fatalf("closed Core root_view = %v", err)
		}
	})
}
