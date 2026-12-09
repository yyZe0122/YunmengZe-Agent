package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/core"
	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

var tuiSessionsHandshake = coreclient.Handshake{
	MinMinor: 7, MaxMinor: 7, Capabilities: []string{localipc.ListRoots, localipc.RootView, "tree"},
}

type tuiSessionsHost struct {
	*tuiHost
	roots      map[string]localipc.RootViewSnapshot
	list       localipc.ListRootsResult
	older      localipc.RunParams
	rejectList atomic.Bool
	rejectRoot atomic.Bool
}

func (h *tuiSessionsHost) ListRoots(context.Context, localipc.ListRootsParams) (localipc.ListRootsResult, error) {
	if h.rejectList.Load() {
		return localipc.ListRootsResult{}, localipc.CommandError("storage_error")
	}
	return h.list, nil
}

func (h *tuiSessionsHost) RootView(p localipc.RootViewParams) (localipc.RootViewResult, error) {
	if h.rejectRoot.Load() {
		return localipc.RootViewResult{}, localipc.CommandError("storage_error")
	}
	root, ok := h.roots[p.TreeID]
	if !ok {
		return localipc.RootViewResult{}, localipc.CommandError("not_found")
	}
	return localipc.RootViewResult{RootView: root}, nil
}

func (h *tuiSessionsHost) Status(p localipc.RunParams) (localipc.StatusResult, error) {
	if p == h.older {
		return localipc.StatusResult{State: "completed"}, nil
	}
	return h.tuiHost.Status(p)
}

func tuiSessionServer(t *testing.T, instance string, host *tuiSessionsHost) *localipc.Server {
	t.Helper()
	s, err := localipc.NewServer(instance, tuiSessionsHandshake.Capabilities, host)
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range host.roots {
		tuiSeed(t, s, root.TreeID, root.HeadSeq)
	}
	return s
}

func tuiSessionClient(t *testing.T, ctx context.Context, conn net.Conn, redial coreclient.Redial) *coreclient.Client {
	t.Helper()
	c, err := coreclient.Open(ctx, conn, tuiSessionsHandshake, redial)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func tuiToggleSessions(m *coreModel) tea.Cmd {
	_, cmd := m.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	return cmd
}

func TestCoreTUISessionPickerKeepsBusyStreamAndUsesFullID(t *testing.T) {
	ctx := tuiTestContext(t)
	other := tuiTreeA[:8] + strings.Repeat("c", 24)
	a := tuiRoot(tuiTreeA, tuiRun1, "running", "active A", 1, 3)
	b := tuiRoot(other, tuiRun2, "completed", "selected B", 1, 5)
	at := time.Now().UTC().Add(-130 * time.Minute)
	roots := []localipc.RootSummary{{RootID: a.TreeID, UpdatedAt: at.Format(time.RFC3339Nano)},
		{RootID: other, UpdatedAt: at.Add(-time.Hour).Format(time.RFC3339Nano)}}
	for i := 0; i < 48; i++ {
		roots = append(roots, localipc.RootSummary{RootID: fmt.Sprintf("%032x", i), UpdatedAt: at.Add(-2 * time.Hour).Format(time.RFC3339Nano)})
	}
	host := &tuiSessionsHost{tuiHost: &tuiHost{root: a}, roots: map[string]localipc.RootViewSnapshot{a.TreeID: a, b.TreeID: b},
		list: localipc.ListRootsResult{Roots: roots, Truncated: true, Partial: true}}
	s := tuiSessionServer(t, tuiInstance, host)
	reqs := make(chan localipc.Request, 24)
	c := tuiSessionClient(t, ctx, tuiServePipe(t, ctx, s, reqs, ""), nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: a.TreeID}, nil))
	stream := tuiStep(t, m, m.Init())
	tuiRecorded(t, ctx, reqs, localipc.RootView)
	oldSub := tuiRecorded(t, ctx, reqs, "subscribe").RequestID
	oldStream := m.stream
	m.input.SetValue("draft A")
	if tuiPress(m, tea.KeyEscape) != nil || m.confirm.gen == 0 {
		t.Fatal("running turn did not enter cancel confirmation")
	}
	list := tuiToggleSessions(m)
	if list == nil || m.confirm.gen != 0 || m.stream != oldStream {
		t.Fatal("opening the picker changed the stream or retained cancellation")
	}
	late := list()
	if req := tuiRecorded(t, ctx, reqs, localipc.ListRoots); req.Params != (localipc.ListRootsParams{Workspace: m.cfg.Workspace}) {
		t.Fatalf("list request = %+v", req)
	}
	m.Update(tea.PasteMsg{Content: " stray paste"})
	tuiPublish(t, s, tuiDriverEvent(t, a.TreeID, a.RunID, 4, driver.Event{Type: "delta", Text: " still streaming"}))
	tuiStep(t, m, stream)
	if m.root.RootReply.Text != "active A still streaming" || m.root.HeadSeq != 4 {
		t.Fatalf("picker interrupted live output: %+v", m.root)
	}
	if tuiPress(m, tea.KeyEscape) != nil || m.sessions != nil || m.input.Value() != "draft A" || m.confirm.gen != 0 {
		t.Fatal("Esc did not close just the picker and keep the draft")
	}
	m.Update(late)
	if m.sessions != nil || m.stream != oldStream {
		t.Fatal("closed picker accepted a delayed list")
	}

	host.rejectList.Store(true)
	tuiStep(t, m, tuiToggleSessions(m))
	tuiRecorded(t, ctx, reqs, localipc.ListRoots)
	tuiViewContains(t, m, "storage_error")
	if tuiPress(m, tea.KeyEnter) != nil || m.stream != oldStream || m.root.TreeID != a.TreeID {
		t.Fatal("failed list changed the open session")
	}
	tuiToggleSessions(m)
	host.rejectList.Store(false)
	tuiStep(t, m, tuiToggleSessions(m))
	tuiRecorded(t, ctx, reqs, localipc.ListRoots)
	tuiViewContains(t, m, a.TreeID, roots[0].UpdatedAt, "2 小时前", "仅显示最近 50 棵", "部分会话因损坏无法列出")
	tuiPress(m, tea.KeyDown)
	tuiViewContains(t, m, b.TreeID, roots[1].UpdatedAt, "3 小时前")
	tuiPress(m, tea.KeyUp)
	tuiViewContains(t, m, a.TreeID, roots[0].UpdatedAt)
	tuiPress(m, tea.KeyDown)

	chooseB := func() tea.Cmd {
		t.Helper()
		work := tuiPress(m, tea.KeyEnter)
		if work == nil || m.root.TreeID != a.TreeID || m.stream != oldStream || m.input.Value() != "draft A" {
			t.Fatal("Enter switched sessions before the target was verified")
		}
		req := tuiRecorded(t, ctx, reqs, localipc.RootView)
		if req.Params != (localipc.RootViewParams{Workspace: m.cfg.Workspace, TreeID: b.TreeID}) {
			t.Fatalf("picker requested %+v, want full ID %s", req.Params, b.TreeID)
		}
		return work
	}
	host.rejectRoot.Store(true)
	tuiStep(t, m, chooseB())
	tuiViewContains(t, m, "storage_error")
	if m.root.TreeID != a.TreeID || m.sessions == nil || m.stream != oldStream {
		t.Fatal("failed target lookup retired the current view")
	}
	host.rejectRoot.Store(false)
	lateOpen := chooseB()()
	tuiPress(m, tea.KeyEscape)
	m.Update(lateOpen)
	if m.root.TreeID != a.TreeID || m.sessions != nil || m.stream != oldStream {
		t.Fatal("closed picker allowed an already received result to switch the view")
	}
	tuiStep(t, m, tuiToggleSessions(m))
	tuiRecorded(t, ctx, reqs, localipc.ListRoots)
	tuiPress(m, tea.KeyDown)
	tuiStep(t, m, chooseB())
	if m.root.TreeID != b.TreeID || m.root.RunID != b.RunID || m.client != c || m.sessions != nil ||
		m.stream == oldStream || m.input.Value() != "" || m.drafts[a.TreeID] != "draft A" || host.cancels.Load() != 0 {
		t.Fatalf("selection = %+v draft=%q drafts=%+v cancels=%d", m.root, m.input.Value(), m.drafts, host.cancels.Load())
	}
	for unsubscribed, subscribed := false, false; !unsubscribed || !subscribed; {
		select {
		case req := <-reqs:
			switch req.Method {
			case "unsubscribe":
				unsubscribed = req.Params == (localipc.UnsubscribeParams{SubscriptionID: oldSub})
			case "subscribe":
				subscribed = req.Params == (localipc.SubscribeParams{TreeID: b.TreeID, AfterSeq: b.HeadSeq})
			default:
				t.Fatalf("unexpected request while switching: %+v", req)
			}
		case <-ctx.Done():
			t.Fatal("switch did not retire A and follow B")
		}
	}
}

func TestCoreTUIResumeCommandsLocateRootAndExactOlderTurn(t *testing.T) {
	ctx := tuiTestContext(t)
	a := tuiRoot(tuiTreeA, tuiRun1, "running", "active A", 1, 3)
	b := tuiRoot(tuiTreeB, tuiRun2, "completed", "latest B", 5, 8)
	host := &tuiSessionsHost{tuiHost: &tuiHost{root: a}, roots: map[string]localipc.RootViewSnapshot{a.TreeID: a, b.TreeID: b},
		older: localipc.RunParams{TreeID: b.TreeID, RunID: tuiRun1}}
	s := tuiSessionServer(t, tuiInstance, host)
	reqs := make(chan localipc.Request, 20)
	c := tuiSessionClient(t, ctx, tuiServePipe(t, ctx, s, reqs, ""), nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: a.TreeID}, nil))
	tuiStep(t, m, m.Init())
	tuiRecorded(t, ctx, reqs, localipc.RootView)
	tuiRecorded(t, ctx, reqs, "subscribe")
	command := func(text string) tea.Cmd {
		m.input.SetValue(text)
		return tuiPress(m, tea.KeyEnter)
	}
	for _, text := range []string{"/sessions", "/resume"} {
		tuiStep(t, m, command(text))
		tuiRecorded(t, ctx, reqs, localipc.ListRoots)
		tuiViewContains(t, m, "此工作区暂无会话")
		tuiPress(m, tea.KeyEscape)
	}
	for _, text := range []string{"/resume short", "/resume " + strings.ToUpper(b.TreeID),
		"/resume " + b.TreeID + " " + strings.ToUpper(a.TreeID), "/resume " + b.TreeID + " " + tuiRun1 + " extra"} {
		if command(text) != nil || m.work != nil || m.root.TreeID != a.TreeID {
			t.Fatalf("invalid command routed as Core work: %s", text)
		}
		tuiViewContains(t, m, "32 位小写十六进制")
	}
	older := func(run string) tea.Cmd {
		t.Helper()
		cmd := command("/resume " + b.TreeID + " " + run)
		if req := tuiRecorded(t, ctx, reqs, localipc.RootView); req.Params != (localipc.RootViewParams{Workspace: m.cfg.Workspace, TreeID: b.TreeID}) {
			t.Fatalf("target root_view = %+v", req.Params)
		}
		if req := tuiRecorded(t, ctx, reqs, "status"); req.Params != (localipc.RunParams{TreeID: b.TreeID, RunID: run}) {
			t.Fatalf("exact turn status = %+v", req.Params)
		}
		return cmd
	}
	stream := m.stream
	tuiStep(t, m, older(tuiChild))
	if m.root.TreeID != a.TreeID || m.root.RunID != a.RunID || m.stream != stream {
		t.Fatal("lookup of a missing run changed the active view")
	}
	tuiViewContains(t, m, "not_found")
	tuiStep(t, m, older(tuiRun1))
	tuiRecorded(t, ctx, reqs, "subscribe")
	if m.root.TreeID != b.TreeID || m.root.RunID != tuiRun1 || m.target.RunID != tuiRun1 || m.root.State != "completed" || m.root.RootReply.Text != "" {
		t.Fatalf("older run opened as %+v", m.root)
	}
	tuiStep(t, m, command("/resume\t"+b.TreeID))
	tuiRecorded(t, ctx, reqs, localipc.RootView)
	tuiRecorded(t, ctx, reqs, "subscribe")
	if m.root.TreeID != b.TreeID || m.root.RunID != b.RunID || m.target.RunID != "" || m.root.RootReply.Text != "latest B" ||
		host.cancels.Load() != 0 || host.starts.Load() != 0 {
		t.Fatalf("workspace root opened as %+v, starts=%d, cancels=%d", m.root, host.starts.Load(), host.cancels.Load())
	}
}

func TestCoreTUISessionPickerDiscardsPreviousCoreGeneration(t *testing.T) {
	ctx := tuiTestContext(t)
	a := tuiRoot(tuiTreeA, tuiRun1, "running", "before reconnect", 1, 3)
	host := &tuiSessionsHost{tuiHost: &tuiHost{root: a}, roots: map[string]localipc.RootViewSnapshot{a.TreeID: a},
		list: localipc.ListRootsResult{Roots: []localipc.RootSummary{{RootID: a.TreeID, UpdatedAt: "2026-01-01T00:00:00Z"}}}}
	oldConn := tuiServePipe(t, ctx, tuiSessionServer(t, tuiInstance, host), nil, "")
	newConn := tuiServePipe(t, ctx, tuiSessionServer(t, tuiRestarted, host), nil, "")
	redial := func(context.Context) (net.Conn, error) { return newConn, nil }
	c := tuiSessionClient(t, ctx, oldConn, redial)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: a.TreeID}, redial))
	stream := tuiStep(t, m, m.Init())
	m.input.SetValue("draft across restart")
	old := tuiToggleSessions(m)()
	if err := oldConn.Close(); err != nil {
		t.Fatal(err)
	}
	reconnect := tuiStep(t, m, stream)
	tuiStep(t, m, reconnect)
	if m.client.Negotiated().InstanceID != tuiRestarted || m.sessions != nil {
		t.Fatal("the new Core generation kept the old picker")
	}
	list := tuiToggleSessions(m)
	m.Update(old)
	if !m.sessions.loading || m.input.Value() != "draft across restart" || len(m.sessions.Roots) != 0 || m.root.TreeID != a.TreeID {
		t.Fatal("old list response affected the new generation")
	}
	tuiStep(t, m, list)
	if len(m.sessions.Roots) != 1 || host.cancels.Load() != 0 {
		t.Fatal("new Core list did not load on the replacement connection")
	}
}

func TestCoreTUISessionPickerSwitchesTwoEphemeralRootsOnOneConnection(t *testing.T) {
	ctx := tuiTestContext(t)
	config, workspace := t.TempDir(), t.TempDir()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fixture reply\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(provider.Close)
	conf := fmt.Sprintf(`{"model":"fixture/chat","provider":{"fixture":{"options":{"baseURL":%q,"apiKey":"fixture"},"models":{"chat":{"id":"chat"}}}},"chat":{"compaction":{"enabled":false},"task":{"enabled":false}}}`, provider.URL)
	if err := os.WriteFile(filepath.Join(config, providerconfig.Filename), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	app, conn, err := core.StartEphemeral(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	var cancels, hellos atomic.Int32
	c := tuiSessionClient(t, ctx, tuiWire{Conn: conn, write: func(frame localipc.Frame) bool {
		switch f := frame.(type) {
		case localipc.Hello:
			hellos.Add(1)
		case localipc.Request:
			if f.Method == "cancel_run" {
				cancels.Add(1)
			}
		}
		return true
	}}, nil)
	m := tuiTestModel(t, ctx, CoreConfig{Client: c, Workspace: workspace})
	m.Init()
	create := func(input string) localipc.RunParams {
		t.Helper()
		m.input.SetValue(input)
		work := tuiStep(t, m, tuiPress(m, tea.KeyEnter))
		stream := tuiStep(t, m, work)
		for m.busy() {
			stream = tuiStep(t, m, stream)
		}
		if m.root.State != "completed" || !coreID.MatchString(m.root.TreeID) || !coreID.MatchString(m.root.RunID) {
			t.Fatalf("fixture run did not complete: %+v", m.root)
		}
		return m.turnView().RunParams
	}
	a := create("first root")
	m.input.SetValue("draft A")
	m.enterView(CoreTarget{})
	b := create("second root")
	if a.TreeID == b.TreeID {
		t.Fatal("ephemeral fixture did not create two trees")
	}
	m.input.SetValue("draft B")
	late := tuiToggleSessions(m)()
	tuiPress(m, tea.KeyEscape)
	choose := func(target localipc.RunParams, draft string) {
		t.Helper()
		list := tuiToggleSessions(m)
		m.Update(late)
		if !m.sessions.loading || len(m.sessions.Roots) != 0 {
			t.Fatal("superseded ephemeral list populated a new picker")
		}
		tuiStep(t, m, list)
		if len(m.sessions.Roots) != 2 {
			t.Fatalf("memory roots = %+v", m.sessions.Roots)
		}
		if m.sessions.Roots[0].RootID != target.TreeID {
			tuiPress(m, tea.KeyDown)
		}
		tuiStep(t, m, tuiPress(m, tea.KeyEnter))
		if m.turnView().RunParams != target || m.input.Value() != draft || m.client != c || c.Negotiated().InstanceID != app.InstanceID() {
			t.Fatalf("switch wanted %+v and %q, got %+v and %q", target, draft, m.turnView(), m.input.Value())
		}
	}
	choose(a, "draft A")
	choose(b, "draft B")
	choose(a, "draft A")
	if cancels.Load() != 0 || hellos.Load() != 1 {
		t.Fatalf("ephemeral picker used %d cancel frames and %d handshakes", cancels.Load(), hellos.Load())
	}
	if _, err := os.Stat(filepath.Join(config, "platform")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ephemeral queries touched persistent platform storage: %v", err)
	}
}

func TestCoreTUISessionPickerSurvivesInFlightStartReceipt(t *testing.T) {
	ctx := tuiTestContext(t)
	conn, peer := tuiPipe(t, ctx)
	opened := make(chan *coreclient.Client, 1)
	go func() { opened <- tuiSessionClient(t, ctx, conn, nil) }()
	if _, ok := tuiRead(t, peer).(localipc.Hello); !ok {
		t.Fatal("expected handshake hello")
	}
	tuiSend(t, peer, localipc.HelloAck{Major: 1, Minor: 7, InstanceID: tuiInstance, Capabilities: tuiSessionsHandshake.Capabilities})
	c := <-opened
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{}, nil))
	m.Init()
	m.input.SetValue("first prompt")
	startCmd := tuiPress(m, tea.KeyEnter)
	startReq := tuiRequest(t, peer, "start_turn")

	// Open the session picker while start_turn is still in flight on the same connection.
	listCmd := tuiToggleSessions(m)
	if m.sessions == nil || !m.sessions.loading {
		t.Fatal("picker did not open while start_turn was in flight")
	}
	listDone := make(chan tea.Msg, 1)
	go func() { listDone <- listCmd() }()
	listReq := tuiRequest(t, peer, localipc.ListRoots)

	// Start receipt arrives first; the picker must stay open and accept its in-flight list reply.
	tuiSend(t, peer, localipc.Result{RequestID: startReq.RequestID, Value: localipc.StartTurnResult{TreeID: tuiTreeA, RunID: tuiRun1}})
	loadCmd := tuiStep(t, m, startCmd)
	if m.sessions == nil || !m.sessions.loading {
		t.Fatal("start_turn receipt closed the open session picker")
	}
	tuiReplyRoot(t, m, peer, loadCmd, tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 1))
	tuiSubscribe(t, peer, tuiTreeA, 1, 1)

	tuiSend(t, peer, localipc.Result{RequestID: listReq.RequestID, Value: localipc.ListRootsResult{
		Roots: []localipc.RootSummary{{RootID: tuiTreeA, UpdatedAt: "2026-01-01T00:00:00Z"}},
	}})
	m.Update(<-listDone)
	if m.sessions == nil || m.sessions.loading || len(m.sessions.Roots) != 1 {
		t.Fatalf("picker did not receive list after start receipt: %+v", m.sessions)
	}
	// Esc closes the picker without triggering cancel confirmation on the now-running turn.
	if cmd := tuiPress(m, tea.KeyEscape); cmd != nil || m.sessions != nil || m.confirm.gen != 0 {
		t.Fatalf("Esc after start receipt: cmd=%v, sessions=%v, confirm=%+v", cmd, m.sessions, m.confirm)
	}
}

func TestCoreTUIMultilineSlashDraftSendsPromptInsteadOfCommand(t *testing.T) {
	for _, prompt := range []string{"/quit\n请解释这个命令", "/new\n请解释这个命令", "/compact\n请解释这个命令", "/resume\n请解释这个命令"} {
		t.Run(strings.Split(prompt, "\n")[0], func(t *testing.T) {
			ctx := tuiTestContext(t)
			c, peer := tuiScriptClient(t, ctx, nil)
			m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{}, nil))
			m.Init()
			m.input.SetValue(prompt)
			cmd := tuiPress(m, tea.KeyEnter)
			if cmd == nil {
				t.Fatalf("multiline %q did not start a turn", prompt)
			}
			req := tuiRequest(t, peer, "start_turn")
			params := req.Params.(localipc.StartTurnParams)
			if params.Input != prompt {
				t.Fatalf("start_turn input = %q, want %q", params.Input, prompt)
			}
		})
	}
}
