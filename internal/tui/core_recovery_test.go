package tui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

type tuiHost struct {
	localipc.Host
	root    localipc.RootViewSnapshot
	query   func() (localipc.RootViewResult, error)
	starts  atomic.Int32
	cancels atomic.Int32
}

func (h *tuiHost) LatestRootID(context.Context, localipc.LatestRootParams) (localipc.LatestRootResult, error) {
	return localipc.LatestRootResult{RootID: h.root.TreeID}, nil
}

func (h *tuiHost) RootView(localipc.RootViewParams) (localipc.RootViewResult, error) {
	if h.query != nil {
		return h.query()
	}
	return localipc.RootViewResult{RootView: h.root}, nil
}

func (h *tuiHost) Status(params localipc.RunParams) (localipc.StatusResult, error) {
	if params.TreeID != h.root.TreeID || params.RunID != h.root.RunID {
		return localipc.StatusResult{}, localipc.CommandError("not_found")
	}
	return localipc.StatusResult{State: h.root.State}, nil
}

func (h *tuiHost) StartTurn(localipc.StartTurnParams) (localipc.StartTurnResult, error) {
	h.starts.Add(1)
	return localipc.StartTurnResult{TreeID: h.root.TreeID, RunID: h.root.RunID}, nil
}

func (h *tuiHost) CancelRun(localipc.RunParams) error {
	h.cancels.Add(1)
	return nil
}

type tuiWire struct {
	net.Conn
	write func(localipc.Frame) bool
}

func (w tuiWire) Write(p []byte) (int, error) {
	if f, err := localipc.ReadFrame(bytes.NewReader(p)); err == nil && !w.write(f) {
		_ = w.Conn.Close()
		return 0, io.ErrClosedPipe
	}
	return w.Conn.Write(p)
}

func tuiServer(t *testing.T, instance string, h *tuiHost) *localipc.Server {
	t.Helper()
	s, err := localipc.NewServer(instance, tuiHandshake.Capabilities, h)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func tuiServePipe(t *testing.T, ctx context.Context, server *localipc.Server, reqs chan<- localipc.Request, dropMethod string) net.Conn {
	t.Helper()
	c, p := tuiPipe(t, ctx)
	var dropID atomic.Pointer[string]
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(tuiWire{Conn: p, write: func(frame localipc.Frame) bool {
			reply, ok := frame.(localipc.Result)
			id := dropID.Load()
			return !ok || id == nil || reply.RequestID != *id
		}})
	}()
	t.Cleanup(func() {
		_ = c.Close()
		<-done
	})
	return tuiWire{Conn: c, write: func(frame localipc.Frame) bool {
		if req, ok := frame.(localipc.Request); ok {
			if req.Method == dropMethod {
				dropID.Store(new(req.RequestID))
			}
			if reqs != nil {
				reqs <- req
			}
		}
		return true
	}}
}

func tuiOpenServer(t *testing.T, ctx context.Context, conn net.Conn, redial coreclient.Redial) *coreclient.Client {
	t.Helper()
	c, err := coreclient.Open(ctx, conn, tuiHandshake, redial)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func tuiSeed(t *testing.T, server *localipc.Server, tree string, seq int64) {
	t.Helper()
	if err := server.Seed(tree, seq, localipc.TreeView{TreeID: tree, Seq: seq}); err != nil {
		t.Fatal(err)
	}
}

func tuiPublish(t *testing.T, server *localipc.Server, event localipc.TreeEvent) {
	t.Helper()
	if err := server.Publish(event.TreeID, event, localipc.TreeView{TreeID: event.TreeID, Seq: event.Seq}); err != nil {
		t.Fatal(err)
	}
}

func tuiRecorded(t *testing.T, ctx context.Context, reqs <-chan localipc.Request, method string) localipc.Request {
	t.Helper()
	for {
		select {
		case req := <-reqs:
			if req.Method == method {
				return req
			}
			if req.Method != "unsubscribe" {
				t.Fatalf("recorded %q, want %q", req.Method, method)
			}
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", method, ctx.Err())
		}
	}
}

func TestCoreTUIRebuildsEvictedHistory(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "newer run and head"
		if fail {
			name = "lookup failed"
		}
		t.Run(name, func(t *testing.T) {
			ctx := tuiTestContext(t)
			r1 := tuiRoot(tuiTreeA, tuiRun1, "running", "R1 excerpt", 1, 1)
			r2 := tuiRoot(tuiTreeA, tuiRun2, "running", "R2 excerpt", 72, 73)
			duringRebuild := []localipc.TreeEvent{
				tuiEvent(t, tuiTreeA, 71, "run.finished", map[string]string{"run_id": tuiRun1, "state": "completed"}),
				tuiEvent(t, tuiTreeA, 72, "run.started", map[string]any{"run_id": tuiRun2, "selection": r2.Selection}),
				tuiDriverEvent(t, tuiTreeA, tuiRun2, 73, driver.Event{Type: "delta", Text: r2.RootReply.Text}),
			}
			var lookups atomic.Int32
			host := &tuiHost{root: r1}
			server := tuiServer(t, tuiInstance, host)
			host.query = func() (localipc.RootViewResult, error) {
				if lookups.Add(1) == 1 {
					return localipc.RootViewResult{RootView: r1}, nil
				}
				if fail {
					return localipc.RootViewResult{}, localipc.CommandError("storage_error")
				}
				for _, event := range duringRebuild {
					if err := server.Publish(tuiTreeA, event, localipc.TreeView{TreeID: tuiTreeA, Seq: event.Seq}); err != nil {
						return localipc.RootViewResult{}, err
					}
				}
				return localipc.RootViewResult{RootView: r2}, nil
			}
			tuiSeed(t, server, tuiTreeA, 1)
			for seq := int64(2); seq <= 70; seq++ {
				tuiPublish(t, server, tuiDriverEvent(t, tuiTreeA, tuiRun1, seq, driver.Event{Type: "delta", Text: "evicted"}))
			}
			reqs := make(chan localipc.Request, 16)
			c := tuiOpenServer(t, ctx, tuiServePipe(t, ctx, server, reqs, ""), nil)
			m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, nil))
			cmd := tuiStep(t, m, m.Init())
			tuiRecorded(t, ctx, reqs, localipc.RootView)
			old := tuiRecorded(t, ctx, reqs, "subscribe")
			msg := cmd().(coreStreamMsg)
			snap, ok := msg.frame.(localipc.Snapshot)
			if !ok || snap.View.Seq != 70 || m.root.HeadSeq != 1 {
				t.Fatalf("expected eviction at 70 from cursor 1: %+v, cursor %d", msg, m.root.HeadSeq)
			}
			_, cmd = m.Update(msg)
			if m.root.HeadSeq != 1 {
				t.Fatal("ambiguous snapshot advanced the cursor")
			}
			cmd = tuiStep(t, m, cmd)
			tuiRecorded(t, ctx, reqs, localipc.RootView)
			tuiViewContains(t, m, "事件历史已截断")
			if fail {
				if cmd != nil || m.root.HeadSeq != 1 || m.root.RootReply.Text != "R1 excerpt" {
					t.Fatalf("failed recheck changed the prior projection: %+v", m.root)
				}
				tuiViewContains(t, m, "storage_error")
				return
			}
			next := tuiRecorded(t, ctx, reqs, "subscribe")
			if next.RequestID == old.RequestID || next.Params != (localipc.SubscribeParams{TreeID: tuiTreeA, AfterSeq: 73}) {
				t.Fatalf("rebuild subscribed with %+v", next)
			}
			tuiPublish(t, server, tuiDriverEvent(t, tuiTreeA, tuiRun2, 74, driver.Event{Type: "delta", Text: " tail"}))
			_ = tuiStep(t, m, cmd)
			if m.root.RunID != tuiRun2 || m.root.HeadSeq != 74 || m.root.StartSeq != 72 || m.root.Selection != r2.Selection || m.root.RootReply.Text != "R2 excerpt tail" {
				t.Fatalf("rebuilt projection = %+v", m.root)
			}
		})
	}
}

func TestCoreTUISubscriptionReconnect(t *testing.T) {
	for _, name := range []string{"same instance", "changed instance", "missing run", "unconfirmed run"} {
		t.Run(name, func(t *testing.T) {
			ctx := tuiTestContext(t)
			nextConn, nextPeer := tuiPipe(t, ctx)
			var dials atomic.Int32
			redial := func(context.Context) (net.Conn, error) {
				if dials.Add(1) != 1 {
					return nil, errors.New("unexpected second redial")
				}
				return nextConn, nil
			}
			c, peer := tuiScriptClient(t, ctx, redial)
			m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, redial))
			cmd := tuiReplyRoot(t, m, peer, m.Init(), tuiRoot(tuiTreeA, tuiRun1, "running", "seed", 1, 3))
			id := tuiSubscribe(t, peer, tuiTreeA, 3, 3)
			event := tuiDriverEvent(t, tuiTreeA, tuiRun1, 4, driver.Event{Type: "delta", Text: " live"})
			tuiSend(t, peer, localipc.Event{SubscriptionID: id, Event: event})
			cmd = tuiStep(t, m, cmd)
			_ = peer.Close()
			cmd = tuiStep(t, m, cmd)
			if name == "same instance" {
				tuiReplyHello(t, nextPeer, tuiInstance)
				cmd = tuiStep(t, m, cmd)
				nextID := tuiSubscribe(t, nextPeer, tuiTreeA, 4, 5)
				if id == nextID || m.client == c {
					t.Fatal("reconnect reused an old connection or subscription")
				}
				event = tuiDriverEvent(t, tuiTreeA, tuiRun1, 5, driver.Event{Type: "delta", Text: " replayed"})
				tuiSend(t, nextPeer, localipc.Event{SubscriptionID: nextID, Event: event})
				_ = tuiStep(t, m, cmd)
				if m.root.HeadSeq != 5 || m.root.RootReply.Text != "seed live replayed" {
					t.Fatalf("reconnected projection = %+v", m.root)
				}
				return
			}
			tuiReplyHello(t, nextPeer, tuiRestarted)
			if name == "changed instance" {
				_ = tuiReplyRoot(t, m, nextPeer, cmd, tuiRoot(tuiTreeA, tuiRun1, "running", "verified excerpt", 1, 6))
				tuiSubscribe(t, nextPeer, tuiTreeA, 6, 6)
				tuiViewContains(t, m, "verified excerpt")
				return
			}
			rootReq := tuiRequest(t, nextPeer, localipc.RootView)
			r2 := tuiRoot(tuiTreeA, tuiRun2, "running", "unrelated reply", 5, 6)
			tuiSend(t, nextPeer, localipc.Result{RequestID: rootReq.RequestID, Value: localipc.RootViewResult{RootView: r2}})
			status := tuiRequest(t, nextPeer, "status")
			if status.Params != (localipc.RunParams{TreeID: tuiTreeA, RunID: tuiRun1}) {
				t.Fatalf("reconnect verified %+v", status.Params)
			}
			code := "run_unresolved"
			if name == "missing run" {
				code = "not_found"
			}
			tuiSend(t, nextPeer, localipc.Error{RequestID: status.RequestID, Code: code})
			if tuiStep(t, m, cmd) != nil || m.root.State != code || m.root.RunID != tuiRun1 || m.root.HeadSeq != 4 || m.root.RootReply.Text != "seed live" {
				t.Fatalf("unverified Core replaced the last accepted view: %+v", m.root)
			}
			tuiViewContains(t, m, "run_unresolved", code)
			m.close()
			if exit := m.exitResult(); exit != (CoreExit{}) {
				t.Fatalf("%s left a false exit identity: %+v", code, exit)
			}
		})
	}
}

func TestCoreTUIFailedRedialFinalizesOutputWithoutFinishingTheRun(t *testing.T) {
	ctx := tuiTestContext(t)
	var dials atomic.Int32
	redial := func(context.Context) (net.Conn, error) {
		dials.Add(1)
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}
	c, peer := tuiScriptClient(t, ctx, redial)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, redial))
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 3)
	cmd := tuiReplyRoot(t, m, peer, m.Init(), root)
	sub := tuiSubscribe(t, peer, root.TreeID, root.HeadSeq, root.HeadSeq)
	output := driver.Event{Type: "delta", Text: "```go\nbeforeDisconnect()\n```"}
	tuiSend(t, peer, localipc.Event{SubscriptionID: sub, Event: tuiDriverEvent(t, root.TreeID, root.RunID, 4, output)})
	cmd = tuiStep(t, m, cmd)
	if m.output.tail().sealed || !strings.Contains(tuiAllOutput(m), "```go") {
		t.Fatal("the fixture did not leave a live code fence on screen")
	}
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	cmd = tuiStep(t, m, cmd)
	if m.phase != coreReconnecting || m.output.tail().sealed {
		t.Fatal("the disconnect finalized output before attempting reconnection")
	}
	tuiStep(t, m, cmd)
	if got := tuiAllOutput(m); dials.Load() != 1 || m.phase != coreBlocked || !m.output.tail().sealed ||
		m.paintStats.markdown != 1 || strings.Contains(got, "```") || !strings.Contains(got, "beforeDisconnect()") ||
		!strings.Contains(got, "connection refused") {
		t.Fatalf("failed redial did not finalize the visible code block: %q", got)
	}
	if m.root.RunID != root.RunID || m.root.HeadSeq != 4 || m.root.State != "running" || !m.binding.running {
		t.Fatalf("failed redial changed the last confirmed run state: %+v", m.root)
	}
}

func TestCoreTUISubscriptionReconnectRefreshesOptionalCapabilities(t *testing.T) {
	ctx := tuiTestContext(t)
	conn, peer := tuiPipe(t, ctx)
	nextConn, nextPeer := tuiPipe(t, ctx)
	redial := func(context.Context) (net.Conn, error) { return nextConn, nil }
	opened := make(chan *coreclient.Client, 1)
	go func() {
		client, err := coreclient.Open(ctx, conn, coreclient.Handshake{
			MaxMinor: 7, MinMinor: 7,
			Capabilities: []string{localipc.RootView, "tree"}, OptionalCapabilities: []string{localipc.HumanInteractions},
		}, redial)
		if err != nil {
			t.Error(err)
		}
		opened <- client
	}()
	hello := localipc.Hello{Major: 1, Minor: 7, Capabilities: []string{localipc.HumanInteractions, localipc.RootView, "tree"}}
	if got := tuiRead(t, peer); !reflect.DeepEqual(got, hello) {
		t.Fatalf("first hello = %+v, want %+v", got, hello)
	}
	tuiSend(t, peer, localipc.HelloAck{Major: 1, Minor: 7, InstanceID: tuiInstance, Capabilities: hello.Capabilities})
	client := <-opened
	if client == nil {
		t.Fatal("first handshake failed")
	}
	m := tuiTestModel(t, ctx, tuiConfig(t, client, CoreTarget{TreeID: tuiTreeA}, redial))
	pending := localipc.Pending{TaskID: tuiTreeA, Kind: localipc.QuestionKind, ID: "9"}
	root := tuiInteractionRoot(pending)
	stream, detail := tuiSplitInteraction(t, tuiReplyRoot(t, m, peer, m.Init(), root))
	tuiSubscribe(t, peer, tuiTreeA, root.HeadSeq, root.HeadSeq)
	answer := tuiInteractionDetail(pending)
	m.Update(tuiInteractionReply(t, peer, detail, answer.InteractionParams, answer))
	tuiViewContains(t, m, answer.Question)
	_ = peer.Close()
	recover := tuiStep(t, m, stream)
	if got := tuiRead(t, nextPeer); !reflect.DeepEqual(got, hello) {
		t.Fatalf("second hello = %+v, want the original offer %+v", got, hello)
	}
	tuiSend(t, nextPeer, localipc.HelloAck{Major: 1, Minor: 7, InstanceID: tuiInstance, Capabilities: []string{localipc.RootView, "tree"}})
	stream = tuiStep(t, m, recover)
	sub := tuiSubscribe(t, nextPeer, tuiTreeA, root.HeadSeq, root.HeadSeq+1)
	if m.client == client || m.supportsInteractions() || m.currentInteraction() != nil || tuiPress(m, tea.KeyF6) != nil {
		t.Fatal("reconnected view kept the unavailable interaction action")
	}
	tuiViewContains(t, m, "unsupported_command", "human_interactions")
	tuiSend(t, nextPeer, localipc.Event{SubscriptionID: sub, Event: tuiDriverEvent(t, tuiTreeA, tuiRun1, root.HeadSeq+1,
		driver.Event{Type: "delta", Text: " after reconnect"})})
	tuiStep(t, m, stream)
	tuiViewContains(t, m, "after reconnect")
}

func TestCoreTUIRetriesCancelAfterConfirmedFailure(t *testing.T) {
	for _, name := range []string{"closed before send", "business rejection"} {
		t.Run(name, func(t *testing.T) {
			ctx := tuiTestContext(t)
			nextConn, nextPeer := tuiPipe(t, ctx)
			redial := func(context.Context) (net.Conn, error) { return nextConn, nil }
			c, peer := tuiScriptClient(t, ctx, redial)
			m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, redial))
			root := tuiRoot(tuiTreeA, tuiRun1, "running", "seed", 1, 3)
			stream := tuiReplyRoot(t, m, peer, m.Init(), root)
			tuiSubscribe(t, peer, tuiTreeA, 3, 3)
			turn := m.turnView()

			if name == "closed before send" {
				_ = c.Close() // The model has yet to receive the stream error.
			}
			if tuiPress(m, tea.KeyEscape) != nil || m.confirm != turn {
				t.Fatal("first Esc did not wait for confirmation")
			}
			write := tuiPress(m, tea.KeyEscape)
			if write == nil || !m.cancelSent {
				t.Fatal("second Esc did not start the cancel command")
			}
			if name == "business rejection" {
				req := tuiRequest(t, peer, "cancel_run")
				tuiSend(t, peer, localipc.Error{RequestID: req.RequestID, Code: "storage_error"})
			}
			if tuiStep(t, m, write) != nil || m.cancelSent || m.confirm.gen != 0 {
				t.Fatal("confirmed failure left the cancellation latched")
			}

			if name == "closed before send" {
				reconnect := tuiStep(t, m, stream)
				tuiReplyHello(t, nextPeer, tuiInstance)
				tuiStep(t, m, reconnect)
				tuiSubscribe(t, nextPeer, tuiTreeA, 3, 3)
				peer = nextPeer
			}
			if m.turnView() != turn || tuiPress(m, tea.KeyEscape) != nil || m.confirm != turn {
				t.Fatal("the same running turn could not be selected for another confirmation")
			}
			write = tuiPress(m, tea.KeyEscape)
			if write == nil {
				t.Fatal("confirmed retry did not start a cancel command")
			}
			req := tuiRequest(t, peer, "cancel_run")
			if req.Params != turn.RunParams {
				t.Fatalf("cancel retry targeted %+v", req.Params)
			}
			tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.Empty{}})
			if tuiStep(t, m, write) != nil || !m.cancelSent || tuiPress(m, tea.KeyEscape) != nil || m.confirm.gen != 0 {
				t.Fatal("successful retry allowed another cancellation")
			}
			tuiViewContains(t, m, "已请求取消", "running")
		})
	}
}

func TestCoreTUIRecoversLostWriteReceipts(t *testing.T) {
	for _, tc := range []struct {
		method  string
		changed bool
		queued  bool
	}{
		{method: "start_turn"},
		{method: "start_turn", changed: true},
		{method: "cancel_run"},
		{method: "cancel_run", queued: true},
		{method: "cancel_run", changed: true},
	} {
		name := tc.method + "/same instance"
		if tc.changed {
			name = tc.method + "/changed instance"
		} else if tc.queued {
			name = tc.method + "/queued frame"
		}
		t.Run(name, func(t *testing.T) {
			ctx := tuiTestContext(t)
			root := tuiRoot(tuiTreeA, tuiRun1, "running", "seed", 1, 3)
			host := &tuiHost{root: root}
			server := tuiServer(t, tuiInstance, host)
			tuiSeed(t, server, tuiTreeA, 3)
			oldReqs, newReqs := make(chan localipc.Request, 16), make(chan localipc.Request, 16)
			oldConn := tuiServePipe(t, ctx, server, oldReqs, tc.method)
			nextServer := server
			if tc.changed {
				nextServer = tuiServer(t, tuiRestarted, &tuiHost{root: root})
			}
			nextConn := tuiServePipe(t, ctx, nextServer, newReqs, "")
			dialStarted, releaseDial := make(chan struct{}), make(chan struct{})
			var dials atomic.Int32
			redial := func(ctx context.Context) (net.Conn, error) {
				if dials.Add(1) != 1 {
					return nil, errors.New("unexpected parallel redial")
				}
				close(dialStarted)
				select {
				case <-releaseDial:
					return nextConn, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			c := tuiOpenServer(t, ctx, oldConn, redial)
			target := CoreTarget{}
			if tc.method == "cancel_run" {
				target.TreeID = tuiTreeA
			}
			m := tuiTestModel(t, ctx, tuiConfig(t, c, target, redial))
			streamCmd := m.Init()
			var writeCmd tea.Cmd
			var oldSub string
			var queued tea.Msg
			if tc.method == "start_turn" {
				m.input.SetValue("submitted")
				writeCmd = tuiPress(m, tea.KeyEnter)
				m.input.SetValue("new draft")
			} else {
				streamCmd = tuiStep(t, m, streamCmd)
				tuiRecorded(t, ctx, oldReqs, localipc.RootView)
				oldSub = tuiRecorded(t, ctx, oldReqs, "subscribe").RequestID
				m.input.SetValue("new draft")
				m.openPanel("shared panel")
				if tuiPress(m, tea.KeyEscape) != nil || m.panel != "" || m.confirm.gen != 0 || host.cancels.Load() != 0 {
					t.Fatal("Esc on a panel requested cancellation")
				}
				if tuiPress(m, tea.KeyEscape) != nil || m.confirm != m.turnView() || host.cancels.Load() != 0 {
					t.Fatal("first Esc did not wait for confirmation")
				}
				tuiViewContains(t, m, "再按 Esc 或 Enter 确认")
				if tc.queued {
					tuiPublish(t, server, tuiDriverEvent(t, tuiTreeA, tuiRun1, 4, driver.Event{Type: "delta", Text: " exactly once"}))
					queued = streamCmd()
					if m.root.HeadSeq != 3 {
						t.Fatal("queued frame moved the applied cursor")
					}
				}
				writeCmd = tuiPress(m, tea.KeyEnter)
				if tuiPress(m, tea.KeyEscape) != nil {
					t.Fatal("confirmation sent another cancellation while the receipt was pending")
				}
			}
			original := tuiRecorded(t, ctx, oldReqs, tc.method)
			select {
			case <-dialStarted:
			case <-ctx.Done():
				t.Fatal("receipt loss did not start recovery")
			}
			if tc.method == "cancel_run" && !tc.queued {
				if tuiStep(t, m, streamCmd) != nil || m.phase != coreReconnecting || dials.Load() != 1 {
					t.Fatal("subscription did not defer to the pending cancel receipt")
				}
			}
			close(releaseDial)
			cmd := tuiStep(t, m, writeCmd)
			if host.starts.Load()+host.cancels.Load() != 1 || dials.Load() != 1 {
				t.Fatalf("host starts %d, cancels %d, dials %d", host.starts.Load(), host.cancels.Load(), dials.Load())
			}
			if tc.changed {
				if cmd != nil || !strings.Contains(m.notice, "run_unresolved") || !strings.Contains(m.input.Value(), "new draft") || m.client != c {
					t.Fatalf("uncertain write: phase %v, notice %q, draft %q", m.phase, m.notice, m.input.Value())
				}
				if tc.method == "start_turn" && (m.input.Value() != "submitted\nnew draft" || m.draftKey != "") {
					t.Fatalf("uncertain start lost or migrated the blank draft: %q, %q", m.input.Value(), m.draftKey)
				}
				if tc.method == "cancel_run" && (!m.cancelSent || m.exitResult() != (CoreExit{})) {
					t.Fatal("uncertain cancel lost its latch or reported confirmed activity")
				}
				select {
				case req := <-newReqs:
					t.Fatalf("replayed onto a replacement instance: %+v", req)
				default:
				}
				return
			}
			retried := tuiRecorded(t, ctx, newReqs, tc.method)
			if !reflect.DeepEqual(retried, original) || m.client == c || m.input.Value() != "new draft" {
				t.Fatalf("receipt recovery: first %+v retry %+v, draft %q", original, retried, m.input.Value())
			}
			if tc.method == "start_turn" {
				tuiRecorded(t, ctx, newReqs, localipc.RootView)
				cmd = tuiStep(t, m, cmd)
			} else {
				tuiViewContains(t, m, "已请求取消", "running")
				if tuiPress(m, tea.KeyEscape) != nil || m.confirm.gen != 0 {
					t.Fatal("cancel receipt enabled another cancellation")
				}
			}
			follow := tuiRecorded(t, ctx, newReqs, "subscribe")
			if follow.Params != (localipc.SubscribeParams{TreeID: tuiTreeA, AfterSeq: 3}) || follow.RequestID == oldSub {
				t.Fatalf("receipt recovery subscribed with %+v", follow)
			}
			if tc.queued {
				if _, stale := m.Update(queued); stale != nil || m.root.HeadSeq != 3 || m.root.RootReply.Text != "seed" {
					t.Fatalf("stale queued frame changed the replacement subscription: %+v", m.root)
				}
			} else {
				tuiPublish(t, server, tuiDriverEvent(t, tuiTreeA, tuiRun1, 4, driver.Event{Type: "delta", Text: " exactly once"}))
			}
			_ = tuiStep(t, m, cmd)
			if m.root.HeadSeq != 4 || m.root.State != "running" || m.root.RootReply.Text != "seed exactly once" {
				t.Fatalf("after resumed subscription: %+v", m.root)
			}
		})
	}
}

func TestCoreTUIDiscardedGenerationsKeepTreeDrafts(t *testing.T) {
	ctx := tuiTestContext(t)
	c, peer := tuiScriptClient(t, ctx, nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, nil))
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "original A", 1, 3)
	cmd := tuiReplyRoot(t, m, peer, m.Init(), root)
	id := tuiSubscribe(t, peer, tuiTreeA, 3, 3)
	tuiSend(t, peer, localipc.Event{SubscriptionID: id, Event: tuiDriverEvent(t, tuiTreeA, tuiRun1, 4, driver.Event{Type: "delta", Text: "stale"})})
	oldEvent := cmd()
	m.input.SetValue("draft A")
	if tuiPress(m, tea.KeyEscape) != nil {
		t.Fatal("first Esc sent a write")
	}
	oldConfirm := m.confirm
	write := tuiPress(m, tea.KeyEscape)
	req := tuiRequest(t, peer, "cancel_run")
	if req.Params != oldConfirm.RunParams {
		t.Fatalf("cancel target = %+v", req.Params)
	}
	if m.enterView(CoreTarget{TreeID: tuiTreeB}) != nil {
		t.Fatal("view change started a competing operation")
	}
	m.input.SetValue("draft B")
	if m.enterView(CoreTarget{TreeID: tuiTreeA}) != nil || m.input.Value() != "draft A" || m.confirm.gen != 0 {
		t.Fatal("returning to A lost its draft or retained the old confirmation")
	}
	tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.Empty{}})
	oldWrite := write()
	_, cmd = m.Update(oldWrite)
	root.HeadSeq, root.RootReply.Text = 5, "current A"
	cmd = tuiReplyRoot(t, m, peer, cmd, root)
	tuiSubscribe(t, peer, tuiTreeA, 5, 5)
	for _, old := range []tea.Msg{oldEvent, oldWrite} {
		if _, next := m.Update(old); next != nil {
			t.Fatal("stale generation scheduled more work")
		}
	}
	m.confirm = oldConfirm
	if tuiPress(m, tea.KeyEscape) != nil || m.confirm.gen == oldConfirm.gen || m.work != nil || m.notice != "" ||
		m.root.RootReply.Text != "current A" || m.input.Value() != "draft A" || m.drafts[tuiTreeB] != "draft B" {
		t.Fatalf("stale input changed A: %+v, notice %q, draft %q, drafts %+v", m.root, m.notice, m.input.Value(), m.drafts)
	}
	_ = cmd
}
