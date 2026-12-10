package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

const (
	tuiTreeA     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tuiTreeB     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	tuiChild     = "cccccccccccccccccccccccccccccccc"
	tuiRun1      = "11111111111111111111111111111111"
	tuiRun2      = "22222222222222222222222222222222"
	tuiInstance  = "33333333333333333333333333333333"
	tuiRestarted = "44444444444444444444444444444444"
)

var tuiHandshake = coreclient.Handshake{
	MinMinor: 7, MaxMinor: 7, Capabilities: []string{localipc.LatestRoot, localipc.RootView, "tree"},
}

func tuiTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func tuiConfig(t *testing.T, c *coreclient.Client, target CoreTarget, redial coreclient.Redial) CoreConfig {
	t.Helper()
	workspace, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return CoreConfig{Client: c, Workspace: workspace, Persistent: true, Target: target, Redial: redial}
}

func tuiTestModel(t *testing.T, ctx context.Context, cfg CoreConfig) *coreModel {
	t.Helper()
	m := newCoreModel(ctx, cfg)
	t.Cleanup(func() { _ = m.close() })
	return m
}

func tuiPipe(t *testing.T, ctx context.Context) (net.Conn, net.Conn) {
	t.Helper()
	c, p := net.Pipe()
	deadline, _ := ctx.Deadline()
	for _, conn := range []net.Conn{c, p} {
		if err := conn.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
	}
	return c, p
}

func tuiScriptClient(t *testing.T, ctx context.Context, redial coreclient.Redial) (*coreclient.Client, net.Conn) {
	t.Helper()
	c, p := tuiPipe(t, ctx)
	type opened struct {
		client *coreclient.Client
		err    error
	}
	ready := make(chan opened, 1)
	go func() {
		client, err := coreclient.Open(ctx, c, tuiHandshake, redial)
		ready <- opened{client, err}
	}()
	tuiReplyHello(t, p, tuiInstance)
	result := <-ready
	if result.err != nil {
		t.Fatal(result.err)
	}
	t.Cleanup(func() { _ = result.client.Close() })
	return result.client, p
}

func tuiReplyHello(t *testing.T, peer net.Conn, instance string) {
	t.Helper()
	hello := localipc.Hello{Major: 1, Minor: 7, Capabilities: tuiHandshake.Capabilities}
	if got := tuiRead(t, peer); !reflect.DeepEqual(got, hello) {
		t.Fatalf("hello = %+v, want %+v", got, hello)
	}
	tuiSend(t, peer, localipc.HelloAck{Major: 1, Minor: 7, Capabilities: hello.Capabilities, InstanceID: instance})
}

func tuiRead(t *testing.T, peer net.Conn) localipc.Frame {
	t.Helper()
	f, err := localipc.ReadFrame(peer)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func tuiSend(t *testing.T, peer net.Conn, frame localipc.Frame) {
	t.Helper()
	if err := localipc.WriteFrame(peer, frame); err != nil {
		t.Fatal(err)
	}
}

func tuiRequest(t *testing.T, peer net.Conn, method string) localipc.Request {
	t.Helper()
	for {
		frame := tuiRead(t, peer)
		req, ok := frame.(localipc.Request)
		if !ok {
			t.Fatalf("expected %s request, got %+v", method, frame)
		}
		if req.Method == method {
			return req
		}
		if req.Method != "unsubscribe" {
			t.Fatalf("method = %q, want %q", req.Method, method)
		}
		tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.Empty{}})
	}
}

func tuiStep(t *testing.T, m *coreModel, cmd tea.Cmd) tea.Cmd {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected a Bubble Tea command")
	}
	msg := cmd()
	if msg == nil {
		t.Fatal("command produced no message")
	}
	_, next := m.Update(msg)
	// The wire tests step frames synchronously. Deliver the pending draw
	// before assertions instead of waiting 50 ms between fixture frames.
	if _, ok := msg.(coreStreamMsg); ok && m.output.tick != nil {
		m.applyPaint(corePaintTick{stream: m.stream, timer: m.output.tick})
	}
	return next
}

func tuiPress(m *coreModel, code rune) tea.Cmd {
	_, cmd := m.Update(tea.KeyPressMsg{Code: code})
	return cmd
}

func tuiRoot(tree, run, state, reply string, start, head int64) localipc.RootViewSnapshot {
	root := localipc.RootViewSnapshot{
		TreeID: tree, RunID: run, StartSeq: start, HeadSeq: head, State: state,
		Selection: localipc.HandoffSelection{
			Driver: "native", Provider: "fixture", Model: "fixture/one", Role: "general",
			RequestedMode: "plan", Mode: "plan", BackendRef: tree,
		},
		TreeState: []localipc.TreeNode{{TaskID: tree, State: state}},
		RootReply: localipc.RootReply{Text: reply},
	}
	if run == tuiRun2 {
		root.Selection.Model, root.Selection.RequestedMode, root.Selection.Mode = "fixture/two", "agent", "agent"
	}
	return root
}

func tuiReplyRoot(t *testing.T, m *coreModel, peer net.Conn, cmd tea.Cmd, root localipc.RootViewSnapshot) tea.Cmd {
	t.Helper()
	req := tuiRequest(t, peer, localipc.RootView)
	if req.Params != (localipc.RootViewParams{Workspace: m.cfg.Workspace, TreeID: root.TreeID}) {
		t.Fatalf("root_view params = %+v", req.Params)
	}
	tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.RootViewResult{RootView: root}})
	return tuiStep(t, m, cmd)
}

func tuiSubscribe(t *testing.T, peer net.Conn, tree string, after, head int64) string {
	t.Helper()
	req := tuiRequest(t, peer, "subscribe")
	if req.Params != (localipc.SubscribeParams{TreeID: tree, AfterSeq: after}) {
		t.Fatalf("subscribe params = %+v, want %s after %d", req.Params, tree, after)
	}
	tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.SubscribeResult{Mode: "replay", HeadSeq: head}})
	return req.RequestID
}

func tuiEvent(t *testing.T, tree string, seq int64, kind string, payload any) localipc.TreeEvent {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return localipc.TreeEvent{TreeID: tree, Seq: seq, At: "2026-12-09T00:00:00Z", Type: kind, Payload: data}
}

func tuiDriverEvent(t *testing.T, tree, run string, seq int64, event driver.Event) localipc.TreeEvent {
	t.Helper()
	return tuiEvent(t, tree, seq, "driver.event", map[string]any{"run_id": run, "event": event})
}

func tuiViewContains(t *testing.T, m *coreModel, want ...string) {
	t.Helper()
	view := ansi.Strip(m.View().Content)
	for _, word := range want {
		if !strings.Contains(view, word) {
			t.Fatalf("view is missing %q:\n%s", word, view)
		}
	}
}

func TestCoreTUIRootViewAndRunIsolation(t *testing.T) {
	ctx := tuiTestContext(t)
	c, peer := tuiScriptClient(t, ctx, nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, nil))
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "cold", 1, 5)
	root.TreeState = append(root.TreeState, localipc.TreeNode{TaskID: tuiChild, ParentTaskID: tuiTreeA, State: "waiting"})
	root.Pending = []localipc.Pending{{TaskID: tuiChild, Kind: localipc.QuestionKind, ID: "q-one"}}
	root.RootReply.Truncated = true
	cmd := tuiReplyRoot(t, m, peer, m.Init(), root)
	if !reflect.DeepEqual(m.root, root) {
		t.Fatalf("first screen = %+v, want %+v", m.root, root)
	}
	tuiViewContains(t, m, "cold", "根回复节选已截断", "待项 1", "fixture/one", "plan")
	// H+1 was committed after the root reply, before the subscription boundary.
	id := tuiSubscribe(t, peer, tuiTreeA, 5, 6)
	apply := func(event localipc.TreeEvent) {
		t.Helper()
		tuiSend(t, peer, localipc.Event{SubscriptionID: id, Event: event})
		cmd = tuiStep(t, m, cmd)
		if m.root.HeadSeq != event.Seq {
			t.Fatalf("cursor = %d after seq %d", m.root.HeadSeq, event.Seq)
		}
	}
	apply(tuiDriverEvent(t, tuiTreeA, tuiRun1, 6, driver.Event{Type: "delta", Text: " prefix"}))
	apply(tuiDriverEvent(t, tuiTreeA, tuiRun1, 7, driver.Event{Type: "delta", TaskID: tuiChild, Text: "child"}))
	apply(tuiDriverEvent(t, tuiTreeA, tuiRun1, 8, driver.Event{Type: "assistant_end"}))
	if m.root.State != "running" || m.root.RootReply.Text != "cold prefix" {
		t.Fatalf("assistant_end ended the run or mixed child output: %+v", m.root)
	}
	apply(tuiDriverEvent(t, tuiTreeA, tuiRun1, 9, driver.Event{Type: "delta", TaskID: tuiTreeA, Text: "second reply"}))
	if m.root.RootReply.Text != "cold prefix\n\nsecond reply" {
		t.Fatalf("distinct assistant replies = %q", m.root.RootReply.Text)
	}
	apply(tuiEvent(t, tuiTreeA, 10, "run.finished", map[string]string{"run_id": tuiRun1, "state": "completed"}))
	if m.root.State != "completed" || len(m.root.Pending) != 0 {
		t.Fatalf("R1 finish = %+v", m.root)
	}
	r2 := tuiRoot(tuiTreeA, tuiRun2, "running", "new reply", 11, 14)
	apply(tuiEvent(t, tuiTreeA, 11, "run.started", map[string]any{"run_id": tuiRun2, "selection": r2.Selection}))
	apply(tuiDriverEvent(t, tuiTreeA, tuiRun2, 12, driver.Event{Type: "delta", Text: r2.RootReply.Text}))
	apply(tuiDriverEvent(t, tuiTreeA, tuiRun2, 13, driver.Event{Type: "delta", TaskID: tuiChild, Text: "child R2"}))
	p := localipc.Pending{TaskID: tuiTreeA, Kind: localipc.ApprovalKind, ID: "approval-r2"}
	apply(tuiEvent(t, tuiTreeA, 14, "interaction.requested", map[string]string{"run_id": tuiRun2, "task_id": p.TaskID, "kind": p.Kind, "id": p.ID}))
	if m.root.RunID != tuiRun2 || m.root.StartSeq != 11 || m.root.RootReply != r2.RootReply || m.root.State != "running" ||
		m.root.Selection != r2.Selection || !reflect.DeepEqual(m.root.Pending, []localipc.Pending{p}) {
		t.Fatalf("R2 projection = %+v", m.root)
	}
	tuiViewContains(t, m, "new reply", "fixture/two", "agent", "待项 1")
	if strings.Contains(ansi.Strip(m.View().Content), "cold prefix") {
		t.Fatal("R1 reply remained in R2")
	}

	r2.Pending = []localipc.Pending{p}
	cmd = m.enterView(CoreTarget{TreeID: tuiTreeA, RunID: tuiRun1})
	rootReq := tuiRequest(t, peer, localipc.RootView)
	tuiSend(t, peer, localipc.Result{RequestID: rootReq.RequestID, Value: localipc.RootViewResult{RootView: r2}})
	status := tuiRequest(t, peer, "status")
	if status.Params != (localipc.RunParams{TreeID: tuiTreeA, RunID: tuiRun1}) {
		t.Fatalf("asked status of %+v", status.Params)
	}
	tuiSend(t, peer, localipc.Result{RequestID: status.RequestID, Value: localipc.StatusResult{State: "completed"}})
	cmd = tuiStep(t, m, cmd)
	id = tuiSubscribe(t, peer, tuiTreeA, 14, 14)
	apply(tuiDriverEvent(t, tuiTreeA, tuiRun2, 15, driver.Event{Type: "delta", Text: "R2 still live"}))
	if m.root.RunID != tuiRun1 || m.root.State != "completed" || m.root.RootReply.Text != "" || len(m.root.Pending) != 0 || m.root.Selection.Driver != "" {
		t.Fatalf("view of older R1 = %+v", m.root)
	}
	tuiViewContains(t, m, tuiRun1, "completed")
}

func TestCoreTUIContinue(t *testing.T) {
	for _, name := range []string{"empty", "partial", "error"} {
		t.Run(name, func(t *testing.T) {
			ctx := tuiTestContext(t)
			c, peer := tuiScriptClient(t, ctx, nil)
			m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{Continue: true}, nil))
			cmd := m.Init()
			req := tuiRequest(t, peer, localipc.LatestRoot)
			if req.Params != (localipc.LatestRootParams{Workspace: m.cfg.Workspace}) {
				t.Fatalf("latest_root params = %+v", req.Params)
			}
			switch name {
			case "empty":
				tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.LatestRootResult{}})
				if tuiStep(t, m, cmd) != nil || m.root.TreeID != "" || m.phase != coreReady {
					t.Fatalf("empty workspace opened %+v", m.root)
				}
			case "partial":
				tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.LatestRootResult{RootID: tuiTreeA, Partial: true}})
				tuiReplyRoot(t, m, peer, cmd, tuiRoot(tuiTreeA, tuiRun1, "completed", "healthy", 1, 5))
				tuiSubscribe(t, peer, tuiTreeA, 5, 5)
				tuiViewContains(t, m, "部分会话无法读取", "healthy")
			case "error":
				err := localipc.Error{RequestID: req.RequestID, Code: "storage_error", Detail: "fixture failure"}
				tuiSend(t, peer, err)
				if tuiStep(t, m, cmd) != nil || m.notice != err.Error() {
					t.Fatalf("latest_root error changed to %q", m.notice)
				}
			}
		})
	}
}

func TestCoreTUIExplicitRunChecksWorkspaceAndConcurrentStart(t *testing.T) {
	for _, name := range []string{"wrong workspace", "unknown run", "concurrent start"} {
		t.Run(name, func(t *testing.T) {
			ctx := tuiTestContext(t)
			c, peer := tuiScriptClient(t, ctx, nil)
			m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA, RunID: tuiRun2}, nil))
			cmd := m.Init()
			rootReq := tuiRequest(t, peer, localipc.RootView)
			if name == "wrong workspace" {
				tuiSend(t, peer, localipc.Error{RequestID: rootReq.RequestID, Code: "not_found", Detail: "workspace mismatch"})
				if tuiStep(t, m, cmd) != nil || m.root.RunID != "" {
					t.Fatalf("workspace rejection continued to %+v", m.root)
				}
				tuiViewContains(t, m, "not_found", "workspace mismatch")
				return
			}
			r1 := tuiRoot(tuiTreeA, tuiRun1, "completed", "old", 1, 4)
			tuiSend(t, peer, localipc.Result{RequestID: rootReq.RequestID, Value: localipc.RootViewResult{RootView: r1}})
			status := tuiRequest(t, peer, "status")
			if status.Params != (localipc.RunParams{TreeID: tuiTreeA, RunID: tuiRun2}) {
				t.Fatalf("status = %+v", status.Params)
			}
			if name == "unknown run" {
				tuiSend(t, peer, localipc.Error{RequestID: status.RequestID, Code: "not_found"})
				if tuiStep(t, m, cmd) != nil || m.root.RunID != "" {
					t.Fatalf("unknown run opened %+v", m.root)
				}
				tuiViewContains(t, m, "not_found")
				return
			}
			tuiSend(t, peer, localipc.Result{RequestID: status.RequestID, Value: localipc.StatusResult{State: "running"}})
			tuiReplyRoot(t, m, peer, cmd, tuiRoot(tuiTreeA, tuiRun2, "running", "new", 5, 6))
			tuiSubscribe(t, peer, tuiTreeA, 6, 6)
			if m.root.RunID != tuiRun2 || m.root.StartSeq != 5 || m.root.RootReply.Text != "new" {
				t.Fatalf("concurrent run = %+v", m.root)
			}
		})
	}
}

func TestCoreTUIExplicitTerminalRunStaysTerminalDuringReplay(t *testing.T) {
	ctx := tuiTestContext(t)
	c, peer := tuiScriptClient(t, ctx, nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA, RunID: tuiRun2}, nil))
	cmd := m.Init()
	prior := tuiRoot(tuiTreeA, tuiRun1, "completed", "prior reply", 1, 4)
	rootReq := tuiRequest(t, peer, localipc.RootView)
	tuiSend(t, peer, localipc.Result{RequestID: rootReq.RequestID, Value: localipc.RootViewResult{RootView: prior}})
	status := tuiRequest(t, peer, "status")
	if status.Params != (localipc.RunParams{TreeID: tuiTreeA, RunID: tuiRun2}) {
		t.Fatalf("status = %+v", status.Params)
	}
	tuiSend(t, peer, localipc.Result{RequestID: status.RequestID, Value: localipc.StatusResult{State: "completed"}})
	cmd = tuiStep(t, m, cmd)
	if m.root.State != "completed" {
		t.Fatalf("exact status left %q", m.root.State)
	}
	id := tuiSubscribe(t, peer, tuiTreeA, 4, 8)
	selection := tuiRoot(tuiTreeA, tuiRun2, "completed", "", 5, 8).Selection
	for _, event := range []localipc.TreeEvent{
		tuiEvent(t, tuiTreeA, 5, "run.started", map[string]any{"run_id": tuiRun2, "selection": selection}),
		tuiEvent(t, tuiTreeA, 6, "task.state", map[string]string{"run_id": tuiRun2, "task_id": tuiTreeA, "state": "running"}),
		tuiDriverEvent(t, tuiTreeA, tuiRun2, 7, driver.Event{Type: "delta", Text: "replayed reply"}),
		tuiEvent(t, tuiTreeA, 8, "run.finished", map[string]string{"run_id": tuiRun2, "state": "completed"}),
	} {
		tuiSend(t, peer, localipc.Event{SubscriptionID: id, Event: event})
		cmd = tuiStep(t, m, cmd)
		if m.root.RunID != tuiRun2 || m.root.State != "completed" || len(m.root.TreeState) != 1 || m.root.TreeState[0].State != "completed" {
			t.Fatalf("%s changed the confirmed outcome: %+v", event.Type, m.root)
		}
		if tuiPress(m, tea.KeyEscape) != nil || tuiPress(m, tea.KeyEscape) != nil || m.confirm.gen != 0 || m.work != nil {
			t.Fatalf("%s reopened cancellation", event.Type)
		}
	}
	if m.root.RootReply.Text != "replayed reply" || m.root.Selection != selection || m.root.HeadSeq != 8 {
		t.Fatalf("terminal replay lost the target projection: %+v", m.root)
	}
}

func TestCoreTUIKeepsDraftsAndSendsOnlyOnEnter(t *testing.T) {
	ctx := tuiTestContext(t)
	c, peer := tuiScriptClient(t, ctx, nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{}, nil))
	if m.Init() != nil {
		t.Fatal("blank view issued a Core command")
	}
	m.input.SetValue("first\nline")
	cmd := tuiPress(m, tea.KeyEnter)
	start := tuiRequest(t, peer, "start_turn")
	if want := (localipc.StartTurnParams{Workspace: m.cfg.Workspace, Input: "first\nline"}); start.Params != want {
		t.Fatalf("first send = %+v, want %+v", start.Params, want)
	}
	m.input.SetValue("next draft")
	if tuiPress(m, tea.KeyEnter) != nil || m.input.Value() != "next draft" {
		t.Fatal("Enter during start changed the draft")
	}
	tuiViewContains(t, m, "本轮运行中，输入保留为下一轮草稿")
	tuiSend(t, peer, localipc.Result{RequestID: start.RequestID, Value: localipc.StartTurnResult{TreeID: tuiTreeA, RunID: tuiRun1}})
	cmd = tuiStep(t, m, cmd)
	cmd = tuiReplyRoot(t, m, peer, cmd, tuiRoot(tuiTreeA, tuiRun1, "running", "reply", 1, 3))
	id := tuiSubscribe(t, peer, tuiTreeA, 3, 3)
	if m.draftKey != tuiTreeA || m.input.Value() != "next draft" || tuiPress(m, tea.KeyEnter) != nil {
		t.Fatal("running tree did not retain the migrated draft")
	}
	finish := tuiEvent(t, tuiTreeA, 4, "run.finished", map[string]string{"run_id": tuiRun1, "state": "completed"})
	tuiSend(t, peer, localipc.Event{SubscriptionID: id, Event: finish})
	_ = tuiStep(t, m, cmd)
	if m.work != nil || m.input.Value() != "next draft" {
		t.Fatal("terminal event submitted or replaced the draft")
	}
	cmd = tuiPress(m, tea.KeyEnter)
	start = tuiRequest(t, peer, "start_turn")
	if params := start.Params.(localipc.StartTurnParams); !reflect.DeepEqual(params, localipc.StartTurnParams{
		Workspace: m.cfg.Workspace, SessionID: new(tuiTreeA), Input: "next draft",
	}) {
		t.Fatalf("continued send = %+v", params)
	}
	m.input.SetValue("typed while waiting")
	tuiSend(t, peer, localipc.Error{RequestID: start.RequestID, Code: "run_busy"})
	if tuiStep(t, m, cmd) != nil || m.input.Value() != "next draft\ntyped while waiting" {
		t.Fatalf("rejected send left draft %q", m.input.Value())
	}
	m.input.SetValue("/compact")
	if tuiPress(m, tea.KeyEnter) != nil || m.input.Value() != "" || m.work != nil {
		t.Fatal("/compact issued business work or retained the command")
	}
	tuiViewContains(t, m, "仅使用自动压缩")
	m.input.SetValue("/new")
	if tuiPress(m, tea.KeyEnter) != nil || m.root.TreeID != "" || m.input.Value() != "" {
		t.Fatal("/new failed to open a blank draft")
	}
	unsub := tuiRequest(t, peer, "unsubscribe")
	if unsub.Params != (localipc.UnsubscribeParams{SubscriptionID: id}) {
		t.Fatalf("/new retired %+v", unsub.Params)
	}
	tuiSend(t, peer, localipc.Result{RequestID: unsub.RequestID, Value: localipc.Empty{}})
}

func TestCoreTUIRejectedStartRestoresOriginDraft(t *testing.T) {
	for _, code := range []string{"run_busy", "run_unresolved"} {
		t.Run(code, func(t *testing.T) {
			ctx := tuiTestContext(t)
			c, peer := tuiScriptClient(t, ctx, nil)
			origin := CoreTarget{TreeID: tuiTreeA}
			m := tuiTestModel(t, ctx, tuiConfig(t, c, origin, nil))
			root := tuiRoot(tuiTreeA, tuiRun1, "completed", "prior reply", 1, 3)
			tuiReplyRoot(t, m, peer, m.Init(), root)
			tuiSubscribe(t, peer, tuiTreeA, 3, 3)

			m.input.SetValue("submitted\nfrom A")
			write := tuiPress(m, tea.KeyEnter)
			start := tuiRequest(t, peer, "start_turn")
			m.input.SetValue("/new")
			if tuiPress(m, tea.KeyEnter) != nil {
				t.Fatal("/new issued work while A's receipt was pending")
			}
			m.input.SetValue("blank page draft")
			wantOrigin := "submitted\nfrom A"
			if code == "run_unresolved" {
				m.enterView(origin)
				wantOrigin = "newer A draft"
				m.input.SetValue(wantOrigin)
				m.enterView(CoreTarget{})
			}
			tuiSend(t, peer, localipc.Error{RequestID: start.RequestID, Code: code})
			if tuiStep(t, m, write) != nil || m.input.Value() != "blank page draft" || m.draftKey != "" || m.notice != "" {
				t.Fatalf("old receipt affected the blank view: draft %q, key %q, notice %q", m.input.Value(), m.draftKey, m.notice)
			}
			if got := m.drafts[tuiTreeA]; got != wantOrigin {
				t.Fatalf("stored draft A = %q, want %q", got, wantOrigin)
			}
			cmd := m.enterView(origin)
			if m.input.Value() != wantOrigin || m.drafts[""] != "blank page draft" {
				t.Fatalf("returning to A lost a draft: editor %q, stored %+v", m.input.Value(), m.drafts)
			}
			tuiReplyRoot(t, m, peer, cmd, root)
			tuiSubscribe(t, peer, tuiTreeA, 3, 3)
		})
	}
}

func TestCoreTUIUnresolvedBlankStartKeepsItsDraft(t *testing.T) {
	ctx := tuiTestContext(t)
	c, peer := tuiScriptClient(t, ctx, nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{}, nil))
	m.Init()
	m.input.SetValue("submitted from blank")
	write := tuiPress(m, tea.KeyEnter)
	start := tuiRequest(t, peer, "start_turn")
	m.enterView(CoreTarget{TreeID: tuiTreeA})
	m.input.SetValue("tree A draft")
	tuiSend(t, peer, localipc.Error{RequestID: start.RequestID, Code: "run_unresolved"})
	cmd := tuiStep(t, m, write)
	root := tuiRoot(tuiTreeA, tuiRun1, "completed", "prior reply", 1, 3)
	tuiReplyRoot(t, m, peer, cmd, root)
	tuiSubscribe(t, peer, tuiTreeA, 3, 3)
	if m.input.Value() != "tree A draft" || m.notice != "" || m.drafts[""] != "submitted from blank" {
		t.Fatalf("unresolved blank send affected A: draft %q, notice %q, stored %+v", m.input.Value(), m.notice, m.drafts)
	}
	m.enterView(CoreTarget{})
	if m.input.Value() != "submitted from blank" || !strings.Contains(m.notice, "run_unresolved") {
		t.Fatalf("returning to blank restored draft %q, notice %q", m.input.Value(), m.notice)
	}
	if got := m.exitResult(); got != (CoreExit{}) {
		t.Fatalf("unknown receipt produced an exit identity: %+v", got)
	}
}

func TestCoreTUIFollowsNewerRunAfterConfirmingStartReceipt(t *testing.T) {
	ctx := tuiTestContext(t)
	c, peer := tuiScriptClient(t, ctx, nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{}, nil))
	m.Init()
	m.input.SetValue("first")
	cmd := tuiPress(m, tea.KeyEnter)
	start := tuiRequest(t, peer, "start_turn")
	tuiSend(t, peer, localipc.Result{RequestID: start.RequestID, Value: localipc.StartTurnResult{TreeID: tuiTreeA, RunID: tuiRun1}})
	cmd = tuiStep(t, m, cmd)
	if result := m.exitResult(); result != (CoreExit{TreeID: tuiTreeA, RunID: tuiRun1}) {
		t.Fatalf("accepted receipt did not establish the initial activity: %+v", result)
	}
	rootReq := tuiRequest(t, peer, localipc.RootView)
	latest := tuiRoot(tuiTreeA, tuiRun2, "running", "second run", 4, 5)
	tuiSend(t, peer, localipc.Result{RequestID: rootReq.RequestID, Value: localipc.RootViewResult{RootView: latest}})
	status := tuiRequest(t, peer, "status")
	if status.Params != (localipc.RunParams{TreeID: tuiTreeA, RunID: tuiRun1}) {
		t.Fatalf("confirmed %+v instead of the accepted run", status.Params)
	}
	tuiSend(t, peer, localipc.Result{RequestID: status.RequestID, Value: localipc.StatusResult{State: "completed"}})
	_ = tuiStep(t, m, cmd)
	tuiSubscribe(t, peer, tuiTreeA, 5, 5)
	if result := m.exitResult(); result != (CoreExit{TreeID: tuiTreeA, RunID: tuiRun2}) {
		t.Fatalf("tree view did not move to the newer active run: %+v", result)
	}
	tuiViewContains(t, m, "second run", "fixture/two")
}

func TestCoreTUIStatusConsumesFramesBeforeTerminalReceipt(t *testing.T) {
	ctx := tuiTestContext(t)
	c, peer := tuiScriptClient(t, ctx, nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, nil))
	cmd := tuiReplyRoot(t, m, peer, m.Init(), tuiRoot(tuiTreeA, tuiRun1, "running", "prefix", 1, 2))
	id := tuiSubscribe(t, peer, tuiTreeA, 2, 2)
	status := tuiRequest(t, peer, "status")
	event := tuiDriverEvent(t, tuiTreeA, tuiRun1, 3, driver.Event{Type: "delta", Text: " before status"})
	tuiSend(t, peer, localipc.Event{SubscriptionID: id, Event: event})
	tuiSend(t, peer, localipc.Result{RequestID: status.RequestID, Value: localipc.StatusResult{State: "completed"}})
	cmd = tuiStep(t, m, cmd)
	if m.root.State != "running" || m.root.RootReply.Text != "prefix before status" || m.root.HeadSeq != 3 {
		t.Fatalf("status overtook frames: %+v", m.root)
	}
	_ = tuiStep(t, m, cmd)
	if m.root.State != "completed" {
		t.Fatalf("status fallback left %+v", m.root)
	}
}

func TestRunCorePersistentExit(t *testing.T) {
	for _, name := range []string{"Ctrl+C", "/quit", "QuitMsg", "hangup notification"} {
		t.Run(name, func(t *testing.T) {
			ctx := tuiTestContext(t)
			host := &tuiHost{root: tuiRoot(tuiTreeA, tuiRun1, "running", "attached", 1, 1)}
			server := tuiServer(t, tuiInstance, host)
			tuiSeed(t, server, tuiTreeA, 1)
			tuiPublish(t, server, tuiDriverEvent(t, tuiTreeA, tuiRun1, 2, driver.Event{Type: "delta", Text: "live"}))
			c := tuiOpenServer(t, ctx, tuiServePipe(t, ctx, server, nil, ""), nil)
			hangup := make(chan struct{})
			var terminal bytes.Buffer
			result, err := runCore(ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, nil), hangup,
				tea.WithInput(nil), tea.WithOutput(&terminal), tea.WithWindowSize(80, 24), tea.WithoutSignalHandler(),
				tea.WithFilter(func(model tea.Model, msg tea.Msg) tea.Msg {
					if msg, ok := msg.(coreStreamMsg); ok && msg.frame != nil {
						switch name {
						case "Ctrl+C":
							return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
						case "/quit":
							model.(*coreModel).input.SetValue(name)
							return tea.KeyPressMsg{Code: tea.KeyEnter}
						case "QuitMsg":
							return tea.QuitMsg{}
						case "hangup notification":
							close(hangup)
						}
					}
					return msg
				}))
			if err != nil || result != (CoreExit{TreeID: tuiTreeA, RunID: tuiRun1}) || host.cancels.Load() != 0 {
				t.Fatalf("exit = %+v, err = %v, cancel_run = %d", result, err, host.cancels.Load())
			}
			if _, _, err := c.Status(ctx, localipc.RunParams{TreeID: tuiTreeA, RunID: tuiRun1}); err == nil {
				t.Fatal("exit left its client open")
			}
			if !strings.Contains(terminal.String(), ansi.ResetModeAltScreenSaveCursor) {
				t.Fatalf("exit did not restore the alternate screen: %q", &terminal)
			}
			other := tuiOpenServer(t, ctx, tuiServePipe(t, ctx, server, nil, ""), nil)
			status, _, err := other.Status(ctx, localipc.RunParams{TreeID: tuiTreeA, RunID: tuiRun1})
			if err != nil || status.State != "running" {
				t.Fatalf("another client could not attach to the active run: %+v, %v", status, err)
			}
			sub, err := other.Subscribe(ctx, localipc.SubscribeParams{TreeID: tuiTreeA, AfterSeq: 1})
			if err != nil {
				t.Fatal(err)
			}
			applied, err := sub.Next(ctx, nil, func(frame localipc.Frame) error {
				if event, ok := frame.(localipc.Event); !ok || event.Event.Seq != 2 {
					t.Errorf("takeover frame = %+v, want live output at seq 2", frame)
				}
				return nil
			})
			if err != nil || !applied {
				t.Fatalf("takeover replay = %t, %v", applied, err)
			}
		})
	}
}

func TestRunCoreExitSettlesUndispatchedStartReceipt(t *testing.T) {
	for _, superseded := range []bool{false, true} {
		name := "current view"
		if superseded {
			name = "superseded view"
		}
		t.Run(name, func(t *testing.T) {
			ctx := tuiTestContext(t)
			host := &tuiHost{root: tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 1)}
			server := tuiServer(t, tuiInstance, host)
			c := tuiOpenServer(t, ctx, tuiServePipe(t, ctx, server, nil, ""), nil)
			result, err := runCore(ctx, tuiConfig(t, c, CoreTarget{}, nil), nil,
				tea.WithInput(nil), tea.WithOutput(io.Discard), tea.WithoutRenderer(), tea.WithoutSignalHandler(),
				tea.WithFilter(func(model tea.Model, msg tea.Msg) tea.Msg {
					m := model.(*coreModel)
					switch msg := msg.(type) {
					case tea.WindowSizeMsg:
						m.input.SetValue("start before quitting")
						return tea.KeyPressMsg{Code: tea.KeyEnter}
					case *coreWork:
						if msg.kind == coreStart {
							if superseded {
								m.enterView(CoreTarget{})
							}
							return tea.QuitMsg{} // Exit before Update applies the receipt.
						}
					}
					return msg
				}))
			want := CoreExit{TreeID: tuiTreeA, RunID: tuiRun1}
			if superseded {
				want = CoreExit{}
			}
			if err != nil || result != want || host.starts.Load() != 1 || host.cancels.Load() != 0 {
				t.Fatalf("exit = %+v, want %+v, err = %v, starts = %d, cancels = %d", result, want, err, host.starts.Load(), host.cancels.Load())
			}
		})
	}
}

func TestCoreTUILateStartReceiptPreservesNewerStreamRun(t *testing.T) {
	const priorRun = "00000000000000000000000000000000"
	ctx := tuiTestContext(t)
	c, peer := tuiScriptClient(t, ctx, nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, nil))
	prior := tuiRoot(tuiTreeA, priorRun, "completed", "prior", 1, 2)
	cmd := tuiReplyRoot(t, m, peer, m.Init(), prior)
	sub := tuiSubscribe(t, peer, tuiTreeA, 2, 2)

	m.input.SetValue("launch run 1")
	write := tuiPress(m, tea.KeyEnter)
	start := tuiRequest(t, peer, "start_turn")

	// Before start_turn(R1) returns, the live stream projects R1 finishing and R2 starting.
	apply := func(event localipc.TreeEvent) {
		t.Helper()
		tuiSend(t, peer, localipc.Event{SubscriptionID: sub, Event: event})
		cmd = tuiStep(t, m, cmd)
	}
	apply(tuiEvent(t, tuiTreeA, 3, "run.started", map[string]any{"run_id": tuiRun1, "selection": prior.Selection}))
	apply(tuiEvent(t, tuiTreeA, 4, "run.finished", map[string]any{"run_id": tuiRun1, "state": "completed"}))
	apply(tuiEvent(t, tuiTreeA, 5, "run.started", map[string]any{"run_id": tuiRun2, "selection": prior.Selection}))
	if m.root.RunID != tuiRun2 || m.root.State != "running" || m.root.HeadSeq != 5 {
		t.Fatalf("stream state before close = %+v", m.root)
	}

	// Close settles the late R1 receipt; it must keep R2 rather than reverting CoreExit to finished R1.
	tuiSend(t, peer, localipc.Result{RequestID: start.RequestID, Value: localipc.StartTurnResult{TreeID: tuiTreeA, RunID: tuiRun1}})
	<-m.work.done
	m.close()
	_ = write
	if got := m.exitResult(); got != (CoreExit{TreeID: tuiTreeA, RunID: tuiRun2}) {
		t.Fatalf("CoreExit after late R1 receipt = %+v, want R2", got)
	}
}
