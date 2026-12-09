package tui

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

const (
	tuiGrandA = "dddddddddddddddddddddddddddddddd"
	tuiGrandB = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	tuiHuman  = "ffffffffffffffffffffffffffffffff"
)

type tuiFeatureWire struct {
	t    *testing.T
	m    *coreModel
	peer net.Conn
	next tea.Cmd
	sub  string
}

func tuiOpenFeatureView(t *testing.T, root localipc.RootViewSnapshot, width, height int) *tuiFeatureWire {
	t.Helper()
	ctx := tuiTestContext(t)
	c, peer := tuiScriptClient(t, ctx, nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: root.TreeID}, nil))
	m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	next := tuiReplyRoot(t, m, peer, m.Init(), root)
	sub := tuiSubscribe(t, peer, root.TreeID, root.HeadSeq, root.HeadSeq)
	return &tuiFeatureWire{t, m, peer, next, sub}
}

func (w *tuiFeatureWire) event(event localipc.TreeEvent) {
	w.t.Helper()
	tuiSend(w.t, w.peer, localipc.Event{SubscriptionID: w.sub, Event: event})
	w.next = tuiStep(w.t, w.m, w.next)
	if w.m.root.HeadSeq != event.Seq {
		w.t.Fatalf("cursor = %d after %s at %d", w.m.root.HeadSeq, event.Type, event.Seq)
	}
}

func (w *tuiFeatureWire) splitCheck() tea.Cmd {
	w.t.Helper()
	batch, ok := w.next().(tea.BatchMsg)
	if !ok || len(batch) != 2 {
		w.t.Fatal("expected the stream and a single calibration command")
	}
	w.next = batch[0]
	return batch[1]
}

func tuiStartTreeCheck(t *testing.T, peer net.Conn, check tea.Cmd) (localipc.Request, <-chan tea.Msg) {
	t.Helper()
	if check == nil {
		t.Fatal("expected a calibration command")
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- check() }()
	return tuiRequest(t, peer, localipc.RootView), done
}

func tuiFinishTreeCheck(t *testing.T, peer net.Conn, req localipc.Request, done <-chan tea.Msg, root localipc.RootViewSnapshot) tea.Msg {
	t.Helper()
	tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.RootViewResult{RootView: root}})
	msg := <-done
	if r, ok := msg.(coreTreeReply); !ok || r.err != nil {
		t.Fatalf("calibration reply = %+v", msg)
	}
	return msg
}

func tuiTaskEvent(t *testing.T, seq int64, kind string, row coreEventData) localipc.TreeEvent {
	t.Helper()
	row.RunID = tuiRun1
	return tuiEvent(t, tuiTreeA, seq, kind, row)
}

func tuiOutputKey(m *coreModel) tea.Cmd {
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	return cmd
}

func TestCoreTUIRichRootOutput(t *testing.T) {
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 1)
	root.TreeState = append(root.TreeState,
		localipc.TreeNode{TaskID: tuiChild, ParentTaskID: tuiTreeA, State: "running"},
		localipc.TreeNode{TaskID: tuiGrandA, ParentTaskID: tuiChild, State: "running"})
	w := tuiOpenFeatureView(t, root, 88, 60)
	m := w.m
	tool := "same\x1b[31m"
	for i, event := range []driver.Event{
		{Type: "thinking", Text: "first thought\n"},
		{Type: "thinking", Text: "thought detail\u0085\x07"},
		{Type: "delta", Text: "```go\n"},
		{Type: "tool_start", TaskID: tuiGrandA, Tool: tool, Text: "grandchild arguments"},
		{Type: "delta", TaskID: tuiTreeA, Text: "firstReply()\n```"},
		{Type: "assistant_end"},
		{Type: "tool_start", Tool: tool, Text: "arguments one"},
		{Type: "tool_start", Tool: tool, Text: "arguments two"},
		{Type: "tool_progress", Tool: tool, Text: "old progress"},
		{Type: "tool_progress", Tool: tool, Text: "detail before newline\nnew progress"},
		{Type: "tool_end", TaskID: tuiGrandA, Tool: tool, Text: "grandchild result"},
		{Type: "tool_end", Tool: tool, Text: "second result\x1b]52;c;hidden\x07"},
		{Type: "tool_end", Tool: tool, Text: "first result"},
		{Type: "tool_end", Tool: tool, Text: "result without a start"},
		{Type: "task_end", TaskID: tuiGrandA, State: driver.TaskFailed},
		{Type: "delta", Text: "```text\nsecondReply\n```"},
		{Type: "assistant_end"},
		{Type: "delta", Text: "third reply"},
	} {
		seq := int64(i + 2)
		w.event(tuiDriverEvent(t, root.TreeID, root.RunID, seq, event))
		switch seq {
		case 6:
			tuiViewContains(t, m, "```go", "firstReply()")
		case 7:
			if view := ansi.Strip(m.View().Content); strings.Contains(view, "```") || !strings.Contains(view, "firstReply()") {
				t.Fatalf("assistant_end did not render the first fenced block:\n%s", view)
			}
		case 16:
			if m.root.State != "running" || m.root.TreeState[2].State != "failed" {
				t.Fatalf("child terminal event changed the root outcome: %+v", m.root)
			}
		}
	}
	var seqs []int64
	for _, block := range m.output.blocks {
		if block.id.RunParams != (localipc.RunParams{TreeID: root.TreeID, RunID: root.RunID}) {
			t.Fatalf("block identity = %+v", block.id)
		}
		seqs = append(seqs, block.id.seq)
	}
	if want := []int64{2, 4, 8, 9, 10, 13, 14, 15, 17, 19}; !reflect.DeepEqual(seqs, want) {
		t.Fatalf("block order = %v, want %v", seqs, want)
	}
	tuiViewContains(t, m, "first thought", "firstReply()", "调用 · same", "进度 · same · new progress", "结果 · same", "secondReply", "third reply", "running")
	view := ansi.Strip(m.View().Content)
	for _, hidden := range []string{"arguments", "grandchild", "second result", "first result", "thought detail", "old progress", "```", "failed"} {
		if strings.Contains(view, hidden) {
			t.Fatalf("unexpected %q in folded live output:\n%s", hidden, view)
		}
	}
	if strings.Count(view, "调用 · same") != 2 || strings.Count(view, "结果 · same") != 3 || strings.Count(view, "进度 · same") != 1 {
		t.Fatalf("tool phases were paired or the progress row was duplicated:\n%s", view)
	}
	m.input.SetValue("next draft")
	if tuiOutputKey(m) != nil || m.output.focus.seq != 15 {
		t.Fatal("Ctrl+O did not focus the newest foldable output")
	}
	for i, text := range []string{"result without a start", "first result", "second result", "arguments two", "arguments one", "thought detail"} {
		if i != 0 {
			tuiPress(m, tea.KeyUp)
		}
		tuiPress(m, tea.KeyEnter)
		tuiViewContains(t, m, text)
	}
	if raw := m.View().Content; strings.ContainsAny(raw, "\u0085\x07") || strings.Contains(raw, "\x1b]52;") {
		t.Fatalf("output contains terminal control characters: %q", raw)
	}
	identity := m.output.focus
	m.Update(tea.WindowSizeMsg{Width: 44, Height: 54})
	if m.output.focus != identity || m.View().Cursor != nil {
		t.Fatal("resize changed output focus or returned to text input")
	}
	tuiViewContains(t, m, "› ▾ 思考", "thought detail")
	tuiPress(m, tea.KeyDown)
	if m.output.focus.seq != 8 || !m.output.blocks[2].expanded {
		t.Fatal("down did not navigate to the original expanded tool start")
	}
	tuiPress(m, tea.KeyEnter)
	if m.output.blocks[2].expanded || strings.Contains(ansi.Strip(m.View().Content), "arguments one") {
		t.Fatal("Enter did not fold the focused tool start")
	}
	if tuiPress(m, tea.KeyEscape) != nil || m.hasPanel() || m.confirm.gen != 0 || m.input.Value() != "next draft" {
		t.Fatal("output browse Escape altered the draft or requested cancellation")
	}
	w.event(tuiTaskEvent(t, 20, "run.finished", coreEventData{State: "failed", Error: "root failure detail"}))
	if m.root.State != "failed" || !m.output.blocks[9].sealed {
		t.Fatalf("root finish failed to seal the final segment: %+v", m.root)
	}
	tuiViewContains(t, m, "failed", "root failure detail", "third reply")
}

func TestCoreTUITaskBatchesAndHumanBadge(t *testing.T) {
	t.Run("live admissions and final child", func(t *testing.T) {
		root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 8)
		root.TreeState[0].State = "waiting"
		root.TreeState = append(root.TreeState,
			localipc.TreeNode{TaskID: tuiChild, ParentTaskID: tuiTreeA, State: "running"},
			localipc.TreeNode{TaskID: tuiHuman, ParentTaskID: tuiTreeA, State: "running"})
		w := tuiOpenFeatureView(t, root, 80, 32)
		m := w.m
		apply := func(seq int64, kind string, data coreEventData) { w.event(tuiTaskEvent(t, seq, kind, data)) }
		apply(9, "task.admitted", coreEventData{TaskID: tuiGrandA, ParentTaskID: tuiChild})
		apply(10, "task.admitted", coreEventData{TaskID: tuiGrandB, ParentTaskID: tuiChild})
		apply(11, "task.state", coreEventData{TaskID: tuiChild, State: "waiting", Children: []int64{9, 10}})
		apply(12, "interaction.requested", coreEventData{TaskID: tuiHuman, Kind: localipc.QuestionKind, ID: "12"})
		tuiPress(m, tea.KeyF5)
		tuiPress(m, tea.KeyRight)
		tuiPress(m, tea.KeyRight)
		tuiViewContains(t, m, "cccccccc · waiting", "dddddddd · queued", "eeeeeeee · queued", "ffffffff · waiting · 人工待项", tuiChild)
		if view := ansi.Strip(m.View().Content); strings.Count(view, "人工待项") != 1 {
			t.Fatalf("a scheduler wait gained a human badge:\n%s", view)
		}
		apply(13, "driver.event", coreEventData{AdmissionSeq: 9, Event: driver.Event{Type: "task_start", TaskID: tuiGrandA}})
		tuiViewContains(t, m, "dddddddd · running")
		apply(14, "driver.event", coreEventData{AdmissionSeq: 9, Event: driver.Event{Type: "task_end", TaskID: tuiGrandA, State: driver.TaskCompleted}})
		tuiViewContains(t, m, "cccccccc · waiting", "dddddddd · completed")
		apply(15, "task.state", coreEventData{TaskID: tuiGrandB, State: "failed", AdmissionSeq: 10})
		tuiViewContains(t, m, "cccccccc · queued", "eeeeeeee · failed")
		apply(16, "task.state", coreEventData{TaskID: tuiChild, State: "running"})
		tuiPress(m, tea.KeyRight)
		apply(17, "task.admitted", coreEventData{TaskID: tuiGrandA, ParentTaskID: tuiChild})
		if m.tasks.focus != tuiGrandA || len(m.root.TreeState) != 5 || m.root.TreeState[3].TaskID != tuiGrandA {
			t.Fatalf("readmission shifted the node or focus: %+v, %s", m.root.TreeState, m.tasks.focus)
		}
		tuiViewContains(t, m, "dddddddd · admitted", tuiGrandA)
		apply(18, "interaction.answered", coreEventData{TaskID: tuiHuman, Kind: localipc.QuestionKind, ID: "12"})
		tuiViewContains(t, m, "ffffffff · queued")
		if m.treeSync.query != nil || len(m.root.Pending) != 0 || strings.Contains(ansi.Strip(m.View().Content), "人工待项") {
			t.Fatal("known task transitions required calibration or left a pending badge")
		}
		apply(19, "task.state", coreEventData{TaskID: tuiChild, State: "waiting", Children: []int64{17}})
		apply(20, "task.state", coreEventData{TaskID: tuiHuman, State: "running"})
		apply(21, "interaction.requested", coreEventData{TaskID: tuiHuman, Kind: localipc.ApprovalKind, ID: "21"})
		apply(22, "task.cancel_requested", coreEventData{TaskID: tuiTreeA, AdmissionSeq: 1})
		apply(23, "task.state", coreEventData{TaskID: tuiGrandA, State: "cancelled", AdmissionSeq: 17})
		tuiViewContains(t, m, "cccccccc · waiting", "dddddddd · cancelled", "ffffffff · waiting")
		if m.treeSync.query != nil || len(m.root.Pending) != 0 || strings.Contains(ansi.Strip(m.View().Content), "人工待项") {
			t.Fatal("cancellation left a descendant pending or woke the waiting parent")
		}
	})

	t.Run("admission sequences missing from the first screen", func(t *testing.T) {
		root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 10)
		root.TreeState = append(root.TreeState, localipc.TreeNode{TaskID: tuiChild, ParentTaskID: tuiTreeA, State: "admitted"})
		w := tuiOpenFeatureView(t, root, 80, 26)
		tuiPress(w.m, tea.KeyF5)
		w.event(tuiTaskEvent(t, 11, "task.state", coreEventData{TaskID: tuiTreeA, State: "waiting", Children: []int64{10}}))
		tuiViewContains(t, w.m, "aaaaaaaa · waiting", "cccccccc · admitted")
		req, done := tuiStartTreeCheck(t, w.peer, w.splitCheck())
		root.HeadSeq = 11
		root.TreeState[0].State, root.TreeState[1].State = "waiting", "queued"
		if _, cmd := w.m.Update(tuiFinishTreeCheck(t, w.peer, req, done, root)); cmd != nil {
			t.Fatal("same-head calibration requested another query")
		}
		tuiViewContains(t, w.m, "aaaaaaaa · waiting", "cccccccc · queued")
		w.event(tuiTaskEvent(t, 12, "task.state", coreEventData{TaskID: tuiChild, State: "cancelled", AdmissionSeq: 10}))
		tuiViewContains(t, w.m, "aaaaaaaa · queued", "cccccccc · cancelled")
		if w.m.treeSync.query != nil {
			t.Fatal("the known batch membership was lost during calibration")
		}
	})

	t.Run("coalesced, stale and ahead calibration", func(t *testing.T) {
		root := tuiRoot(tuiTreeA, tuiRun1, "running", "cold excerpt", 1, 20)
		root.TreeState[0].State = "waiting"
		root.TreeState = append(root.TreeState,
			localipc.TreeNode{TaskID: tuiGrandA, ParentTaskID: tuiTreeA, State: "running"},
			localipc.TreeNode{TaskID: tuiGrandB, ParentTaskID: tuiTreeA, State: "running"})
		w := tuiOpenFeatureView(t, root, 80, 30)
		m := w.m
		tuiPress(m, tea.KeyF5)
		w.event(tuiTaskEvent(t, 21, "driver.event", coreEventData{AdmissionSeq: 14, Event: driver.Event{Type: "task_end", TaskID: tuiGrandA, State: driver.TaskCompleted}}))
		q1 := m.treeSync.query
		req, done := tuiStartTreeCheck(t, w.peer, w.splitCheck())
		if req.Params != (localipc.RootViewParams{Workspace: m.cfg.Workspace, TreeID: tuiTreeA}) {
			t.Fatalf("calibration params = %+v", req.Params)
		}
		w.event(tuiTaskEvent(t, 22, "driver.event", coreEventData{AdmissionSeq: 15, Event: driver.Event{Type: "task_end", TaskID: tuiGrandB, State: driver.TaskCompleted}}))
		if m.treeSync.query != q1 {
			t.Fatal("ambiguous child finishes requested concurrent calibration")
		}
		root.HeadSeq = 21
		root.TreeState[1].State = "completed"
		_, retry := m.Update(tuiFinishTreeCheck(t, w.peer, req, done, root))
		tuiViewContains(t, m, "eeeeeeee · completed", "aaaaaaaa · waiting")
		if m.root.HeadSeq != 22 {
			t.Fatal("an old head moved the stream cursor")
		}
		req, done = tuiStartTreeCheck(t, w.peer, retry)
		root.HeadSeq, root.RootReply.Text = 24, "calibration must not replace the reply"
		root.TreeState[0].State, root.TreeState[2].State = "queued", "completed"
		if _, cmd := m.Update(tuiFinishTreeCheck(t, w.peer, req, done, root)); cmd != nil || m.root.HeadSeq != 22 {
			t.Fatal("an ahead calibration interrupted the subscription")
		}
		tuiViewContains(t, m, "aaaaaaaa · waiting")
		w.event(tuiDriverEvent(t, tuiTreeA, tuiRun1, 23, driver.Event{Type: "delta", Text: "live"}))
		tuiViewContains(t, m, "aaaaaaaa · waiting", "live")
		w.event(tuiDriverEvent(t, tuiTreeA, tuiRun1, 24, driver.Event{Type: "delta", Text: " suffix"}))
		tuiViewContains(t, m, "aaaaaaaa · queued", "cold excerpt", "live suffix")
		if !reflect.DeepEqual(m.root.TreeState, root.TreeState) || m.treeSync.query != nil || m.treeSync.ahead != nil ||
			strings.Contains(ansi.Strip(m.View().Content), root.RootReply.Text) {
			t.Fatalf("same-head tree merge changed the reply or left stale state: %+v", m.root)
		}
	})
}

func TestCoreTUITaskTreeFullIDsAndDeltaTraffic(t *testing.T) {
	ctx := tuiTestContext(t)
	first, chosen := "cafebabe000000000000000000000001", "cafebabe000000000000000000000002"
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 255)
	root.TreeState = append(root.TreeState,
		localipc.TreeNode{TaskID: first, ParentTaskID: tuiTreeA, State: "waiting"},
		localipc.TreeNode{TaskID: chosen, ParentTaskID: tuiTreeA, State: "waiting"},
		localipc.TreeNode{TaskID: tuiGrandA, ParentTaskID: first, State: "completed"})
	for i := 4; i < 255; i++ {
		root.TreeState = append(root.TreeState, localipc.TreeNode{TaskID: fmt.Sprintf("%032x", i), ParentTaskID: chosen, State: "queued"})
	}
	last := root.TreeState[len(root.TreeState)-1].TaskID
	var lookups atomic.Int32
	host := &tuiHost{root: root, query: func() (localipc.RootViewResult, error) {
		lookups.Add(1)
		return localipc.RootViewResult{RootView: root}, nil
	}}
	server := tuiServer(t, tuiInstance, host)
	tuiSeed(t, server, tuiTreeA, root.HeadSeq)
	reqs := make(chan localipc.Request, 16)
	c := tuiOpenServer(t, ctx, tuiServePipe(t, ctx, server, reqs, ""), nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, nil))
	cmd := tuiStep(t, m, m.Init())
	tuiRecorded(t, ctx, reqs, localipc.RootView)
	tuiRecorded(t, ctx, reqs, "subscribe")

	m.input.SetValue("preserved draft")
	tuiPress(m, tea.KeyF5)
	tuiPress(m, tea.KeyRight) // first root child
	tuiPress(m, tea.KeyRight) // expand it
	tuiPress(m, tea.KeyDown)  // first child of the expanded branch
	tuiPress(m, tea.KeyDown)  // colliding sibling
	tuiViewContains(t, m, chosen)
	pos := m.tasks.position[chosen]
	tuiPublish(t, server, tuiTaskEvent(t, 256, "task.admitted", coreEventData{TaskID: tuiGrandB, ParentTaskID: first}))
	cmd = tuiStep(t, m, cmd)
	if m.tasks.focus != chosen || m.tasks.position[chosen] != pos+1 || len(m.root.TreeState) != 256 {
		t.Fatalf("inserting a visible row before the focus changed selection: %s at %d", m.tasks.focus, m.tasks.position[chosen])
	}
	tuiViewContains(t, m, chosen, "eeeeeeee · admitted")
	tuiPress(m, tea.KeyRight) // expand the second branch
	if len(m.tasks.visible) != 256 {
		t.Fatalf("visible tasks = %d, want all 256", len(m.tasks.visible))
	}
	tuiPress(m, tea.KeyRight) // enter the first child
	for i := 1; i < 251; i++ {
		tuiPress(m, tea.KeyDown)
	}
	if m.tasks.focus != last {
		t.Fatalf("last child was inaccessible: %s, want %s", m.tasks.focus, last)
	}
	tuiViewContains(t, m, last)
	tuiPress(m, tea.KeyLeft) // parent
	tuiPress(m, tea.KeyLeft) // collapse it
	if m.tasks.focus != chosen || len(m.tasks.visible) != 5 {
		t.Fatal("collapsing the branch failed to keep its nearest visible ancestor")
	}
	m.Update(tea.WindowSizeMsg{Width: 24, Height: 28})
	if view := ansi.Strip(m.View().Content); !strings.Contains(strings.ReplaceAll(view, "\n", ""), chosen) {
		t.Fatalf("narrow viewport lost the focused full ID:\n%s", view)
	}
	for seq := int64(257); seq <= 288; seq++ {
		tuiPublish(t, server, tuiDriverEvent(t, tuiTreeA, tuiRun1, seq, driver.Event{Type: "delta", Text: "字"}))
		cmd = tuiStep(t, m, cmd)
		if m.root.HeadSeq != seq || m.tasks.focus != chosen || m.treeSync.query != nil {
			t.Fatalf("body delta changed task navigation or scheduled IPC at %d", seq)
		}
		_ = m.View()
	}
	if lookups.Load() != 1 {
		t.Fatalf("root_view calls including initial load = %d", lookups.Load())
	}
	if tuiPress(m, 'x') != nil || tuiPress(m, tea.KeyEnter) != nil || tuiPress(m, tea.KeyEscape) != nil ||
		m.hasPanel() || m.input.Value() != "preserved draft" || m.confirm.gen != 0 || host.cancels.Load() != 0 {
		t.Fatal("the task panel leaked input or cancellation to the active turn")
	}
}

func TestCoreTUIExcerptEvictionAndLateTreeReplies(t *testing.T) {
	ctx := tuiTestContext(t)
	c, peer := tuiScriptClient(t, ctx, nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, nil))
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 120})

	prefix := "新轮中文节选\n"
	prefix += strings.Repeat("x", 8190-len(prefix)-len("中")) + "中"
	if !utf8.ValidString(prefix) || len(prefix) >= 8<<10 || len(prefix+"文") <= 8<<10 {
		t.Fatal("fixture must end below 8 KiB and leave the next rune outside the prefix")
	}
	original := tuiRoot(tuiTreeA, tuiRun1, "running", "旧轮中文节选", 1, 5)
	original.TreeState = append(original.TreeState, localipc.TreeNode{TaskID: tuiChild, ParentTaskID: tuiTreeA, State: "waiting"})
	original.Pending = []localipc.Pending{{TaskID: tuiChild, Kind: localipc.QuestionKind, ID: "original"}}
	cmd := tuiReplyRoot(t, m, peer, m.Init(), original)
	sub := tuiRequest(t, peer, "subscribe")
	if sub.Params != (localipc.SubscribeParams{TreeID: tuiTreeA, AfterSeq: original.HeadSeq}) {
		t.Fatalf("first subscribe = %+v", sub.Params)
	}
	tuiSend(t, peer, localipc.Result{RequestID: sub.RequestID, Value: localipc.SubscribeResult{Mode: "snapshot", HeadSeq: 80}})
	tuiSend(t, peer, localipc.Snapshot{
		SubscriptionID: sub.RequestID,
		View: localipc.TreeView{TreeID: tuiTreeA, Seq: 80, PartialText: []localipc.PartialText{
			{TaskID: tuiTreeA, Text: "unattributed snapshot text"},
		}},
	})
	cmd = tuiStep(t, m, cmd)
	if m.root.HeadSeq != original.HeadSeq || m.root.RunID != tuiRun1 {
		t.Fatal("ambiguous eviction snapshot replaced the previous run")
	}
	tuiViewContains(t, m, "旧轮中文节选", "事件历史已截断")
	recovered := tuiRoot(tuiTreeA, tuiRun2, "running", prefix, 74, 81)
	recovered.RootReply.Truncated = true
	recovered.TreeState[0].State = "waiting"
	recovered.TreeState = append(recovered.TreeState,
		localipc.TreeNode{TaskID: tuiGrandA, ParentTaskID: tuiTreeA, State: "running"},
		localipc.TreeNode{TaskID: tuiHuman, ParentTaskID: tuiTreeA, State: "waiting"})
	recovered.Pending = []localipc.Pending{{TaskID: tuiHuman, Kind: localipc.ApprovalKind, ID: "recovered"}}
	cmd = tuiReplyRoot(t, m, peer, cmd, recovered)
	w := &tuiFeatureWire{t, m, peer, cmd, tuiSubscribe(t, peer, tuiTreeA, 81, 81)}
	const tail = "后续中文仅一次"
	w.event(tuiDriverEvent(t, tuiTreeA, tuiRun2, 82, driver.Event{Type: "delta", Text: tail}))
	view := ansi.Strip(m.View().Content)
	start, gap, suffix := strings.Index(view, "新轮中文节选"), strings.Index(view, "根回复节选已截断"), strings.Index(view, tail)
	if start < 0 || gap <= start || suffix <= gap || strings.Count(view, tail) != 1 || !utf8.ValidString(view) ||
		strings.Contains(view, "旧轮中文节选") || strings.Contains(view, "unattributed snapshot text") ||
		len(m.output.blocks) != 2 || m.output.blocks[0].text != prefix || m.output.blocks[1].id.seq != 82 {
		t.Fatalf("recovery mixed or duplicated output: start=%d, gap=%d, suffix=%d, blocks=%d", start, gap, suffix, len(m.output.blocks))
	}
	if !reflect.DeepEqual(m.root.TreeState, recovered.TreeState) || !reflect.DeepEqual(m.root.Pending, recovered.Pending) {
		t.Fatalf("recovery did not replace tree and pending at the same head: %+v", m.root)
	}
	m.input.SetValue("chat draft")
	if tuiToggleSessions(m) == nil || m.sessions == nil {
		t.Fatal("Ctrl+S did not open the shared session panel")
	}
	if tuiPress(m, tea.KeyF5) != nil || m.sessions != nil || m.panelMode != coreTasksPanel {
		t.Fatal("F5 did not replace the session panel")
	}
	tuiViewContains(t, m, "ffffffff · waiting · 人工待项")
	if tuiPress(m, tea.KeyEscape) != nil || tuiOutputKey(m) != nil || tuiPress(m, tea.KeyEscape) != nil ||
		m.hasPanel() || m.confirm.gen != 0 || m.work != nil || m.input.Value() != "chat draft" {
		t.Fatal("dismissing the panels touched the draft or armed cancellation")
	}
	w.event(tuiEvent(t, tuiTreeA, 83, "driver.event", coreEventData{
		RunID: tuiRun2, AdmissionSeq: 76, Event: driver.Event{Type: "task_end", TaskID: tuiGrandA, State: driver.TaskCompleted},
	}))
	req, done := tuiStartTreeCheck(t, peer, w.splitCheck())
	recovered.HeadSeq = 83
	recovered.TreeState[1].State = "completed"
	oldCheck := tuiFinishTreeCheck(t, peer, req, done, recovered)
	tuiSend(t, peer, localipc.Event{SubscriptionID: w.sub, Event: tuiDriverEvent(t, tuiTreeA, tuiRun2, 84, driver.Event{Type: "delta", Text: "stale A delta"})})
	oldFrame := w.next()

	resume := func(tree, run string) tea.Cmd {
		text := "/resume " + tree
		if run != "" {
			text += " " + run
		}
		m.input.SetValue(text)
		return tuiPress(m, tea.KeyEnter)
	}
	b := tuiRoot(tuiTreeB, tuiRun1, "completed", "B only", 1, 9)
	tuiReplyRoot(t, m, peer, resume(tuiTreeB, ""), b)
	tuiSubscribe(t, peer, tuiTreeB, 9, 9)
	tuiViewContains(t, m, "B only")
	currentPrefix := strings.Replace(prefix, "新轮中文节选", "current A only", 1)
	current := tuiRoot(tuiTreeA, tuiRun2, "running", currentPrefix, 74, 90)
	current.RootReply.Truncated = true
	current.TreeState = append(current.TreeState, localipc.TreeNode{TaskID: tuiGrandB, ParentTaskID: tuiTreeA, State: "queued"})
	current.Pending = []localipc.Pending{}
	w.next = tuiReplyRoot(t, m, peer, resume(tuiTreeA, ""), current)
	w.sub = tuiSubscribe(t, peer, tuiTreeA, 90, 90)
	for _, stale := range []tea.Msg{oldFrame, oldCheck} {
		if _, cmd := m.Update(stale); cmd != nil {
			t.Fatal("a reply from the old A generation scheduled work")
		}
	}
	if !reflect.DeepEqual(m.root, current) {
		t.Fatalf("A → B → A adopted an obsolete tree, pending item or reply: %+v", m.root)
	}
	w.event(tuiDriverEvent(t, tuiTreeA, tuiRun2, 91, driver.Event{Type: "delta", Text: " live"}))
	tuiViewContains(t, m, "current A only", "live")

	run3 := strings.Repeat("9", 32)
	latest := tuiRoot(tuiTreeA, run3, "running", "newest only", 95, 96)
	openOlder := func(run string) {
		cmd := resume(tuiTreeA, run)
		rootReq := tuiRequest(t, peer, localipc.RootView)
		tuiSend(t, peer, localipc.Result{RequestID: rootReq.RequestID, Value: localipc.RootViewResult{RootView: latest}})
		status := tuiRequest(t, peer, "status")
		if status.Params != (localipc.RunParams{TreeID: tuiTreeA, RunID: run}) {
			t.Fatalf("exact old run checked %+v", status.Params)
		}
		tuiSend(t, peer, localipc.Result{RequestID: status.RequestID, Value: localipc.StatusResult{State: "completed"}})
		w.next = tuiStep(t, m, cmd)
		w.sub = tuiSubscribe(t, peer, tuiTreeA, latest.HeadSeq, latest.HeadSeq)
	}
	openOlder(tuiRun2)
	view = ansi.Strip(m.View().Content)
	gap, suffix = strings.Index(view, "根回复节选已截断"), strings.Index(view, "live")
	if m.root.RunID != tuiRun2 || m.root.State != "completed" || gap < 0 || suffix <= gap || strings.Contains(view, "newest only") {
		t.Fatal("locating the known older run moved its gap or took content from the new run")
	}
	openOlder(tuiRun1)
	w.event(tuiDriverEvent(t, tuiTreeA, run3, 97, driver.Event{Type: "delta", Text: "newer generation payload"}))
	if m.root.RunID != tuiRun1 || len(m.root.Pending) != 0 || len(m.output.blocks) != 0 || len(m.root.TreeState) != 0 {
		t.Fatalf("the explicit old run adopted newer-run state: %+v", m.root)
	}
	tuiViewContains(t, m, tuiRun1, "completed")
}

func TestCoreTUIResumeKeepsOlderRunOutputReceivedDuringLookup(t *testing.T) {
	for _, tc := range []struct {
		name       string
		switchRun  bool
		sameRunAck bool
	}{
		{name: "still viewing the requested run"},
		{name: "subscription already switched runs", switchRun: true},
		{name: "root_view still returns the requested run", sameRunAck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tuiOpenFeatureView(t, tuiRoot(tuiTreeA, tuiRun1, "running", "older excerpt", 1, 5), 80, 32)
			m := w.m
			m.input.SetValue("/resume " + tuiTreeA + " " + tuiRun1)
			resume := tuiPress(m, tea.KeyEnter)
			lookup := tuiRequest(t, w.peer, localipc.RootView)

			const resultText = "tool result received during the lookup"
			w.event(tuiDriverEvent(t, tuiTreeA, tuiRun1, 6, driver.Event{Type: "tool_end", Tool: "read", Text: resultText}))
			if !tc.sameRunAck {
				w.event(tuiTaskEvent(t, 7, "run.finished", coreEventData{State: "completed"}))
			}
			var subAfter int64
			if tc.sameRunAck {
				doneR1 := tuiRoot(tuiTreeA, tuiRun1, "completed", "older excerpt", 1, 7)
				tuiSend(t, w.peer, localipc.Result{RequestID: lookup.RequestID, Value: localipc.RootViewResult{RootView: doneR1}})
				w.next = tuiStep(t, m, resume)
				subAfter = 7
				w.sub = tuiSubscribe(t, w.peer, tuiTreeA, subAfter, 7)
			} else {
				latest := tuiRoot(tuiTreeA, tuiRun2, "running", "newer excerpt", 8, 9)
				if tc.switchRun {
					w.event(tuiEvent(t, tuiTreeA, 8, "run.started", coreEventData{RunID: tuiRun2, Selection: latest.Selection}))
					w.event(tuiDriverEvent(t, tuiTreeA, tuiRun2, 9, driver.Event{Type: "delta", Text: "newer live text"}))
					tuiViewContains(t, m, "newer live text")
				}
				tuiSend(t, w.peer, localipc.Result{RequestID: lookup.RequestID, Value: localipc.RootViewResult{RootView: latest}})
				status := tuiRequest(t, w.peer, "status")
				if status.Params != (localipc.RunParams{TreeID: tuiTreeA, RunID: tuiRun1}) {
					t.Fatalf("exact run status params = %+v", status.Params)
				}
				tuiSend(t, w.peer, localipc.Result{RequestID: status.RequestID, Value: localipc.StatusResult{State: "completed"}})
				w.next = tuiStep(t, m, resume)
				subAfter = 9
				w.sub = tuiSubscribe(t, w.peer, tuiTreeA, subAfter, 9)
				w.event(tuiDriverEvent(t, tuiTreeA, tuiRun2, 10, driver.Event{Type: "delta", Text: "newer after resume"}))
			}
			if m.root.RunID != tuiRun1 || m.root.State != "completed" {
				t.Fatalf("resumed run = %s (%s)", m.root.RunID, m.root.State)
			}
			tuiViewContains(t, m, "older excerpt")
			tuiOutputKey(m)
			tuiPress(m, tea.KeyEnter)
			if view := ansi.Strip(m.View().Content); strings.Count(view, resultText) != 1 || strings.Contains(view, "newer") {
				t.Fatalf("resumed output lost or mixed tool results:\n%s", view)
			}
		})
	}
}

func TestCoreTUITreeCalibrationSurvivesBodyDeltas(t *testing.T) {
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 10)
	root.TreeState = append(root.TreeState, localipc.TreeNode{TaskID: tuiChild, ParentTaskID: tuiTreeA, State: "admitted"})
	w := tuiOpenFeatureView(t, root, 80, 26)
	m := w.m
	w.event(tuiTaskEvent(t, 11, "task.state", coreEventData{TaskID: tuiTreeA, State: "waiting", Children: []int64{10}}))
	req, done := tuiStartTreeCheck(t, w.peer, w.splitCheck())
	for i, part := range []string{"live", " body", " suffix"} {
		w.event(tuiDriverEvent(t, tuiTreeA, tuiRun1, 12+int64(i), driver.Event{Type: "delta", Text: part}))
	}
	root.HeadSeq = 11
	root.TreeState[0].State, root.TreeState[1].State = "waiting", "queued"
	if _, cmd := m.Update(tuiFinishTreeCheck(t, w.peer, req, done, root)); cmd != nil || m.treeSync.query != nil || m.treeSync.needed {
		t.Fatal("body deltas caused a second calibration")
	}
	if m.root.HeadSeq != 14 || m.root.RootReply.Text != "live body suffix" || !reflect.DeepEqual(m.root.TreeState, root.TreeState) {
		t.Fatalf("calibration lost body deltas or the authoritative task states: %+v", m.root)
	}
	tuiViewContains(t, m, "live body suffix")
}

func TestCoreTUITreeCalibrationRetriesAfterSameInstanceReconnect(t *testing.T) {
	ctx := tuiTestContext(t)
	nextConn, nextPeer := tuiPipe(t, ctx)
	redial := func(context.Context) (net.Conn, error) { return nextConn, nil }
	c, peer := tuiScriptClient(t, ctx, redial)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, redial))
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 10)
	root.TreeState = append(root.TreeState, localipc.TreeNode{TaskID: tuiChild, ParentTaskID: tuiTreeA, State: "admitted"})
	next := tuiReplyRoot(t, m, peer, m.Init(), root)
	w := &tuiFeatureWire{t, m, peer, next, tuiSubscribe(t, peer, tuiTreeA, 10, 10)}
	tuiPress(m, tea.KeyF5)
	w.event(tuiTaskEvent(t, 11, "task.state", coreEventData{TaskID: tuiTreeA, State: "waiting", Children: []int64{10}}))
	tuiViewContains(t, m, "cccccccc · admitted")
	_, failed := tuiStartTreeCheck(t, peer, w.splitCheck())
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	// Dispatch the query's transport error before the stream's disconnect.
	failure := <-failed
	if reply, ok := failure.(coreTreeReply); !ok || !coreTransportLost(reply.err) {
		t.Fatalf("expected a calibration transport error, got %+v", failure)
	}
	if _, cmd := m.Update(failure); cmd != nil || !m.treeSync.needed {
		t.Fatal("transport failure cleared calibration or retried before reconnecting")
	}
	reconnect := tuiStep(t, m, w.next)
	tuiReplyHello(t, nextPeer, tuiInstance)
	w.next, w.peer = tuiStep(t, m, reconnect), nextPeer
	check := w.splitCheck()
	done := make(chan tea.Msg, 1)
	go func() { done <- check() }()
	w.sub = tuiSubscribe(t, nextPeer, tuiTreeA, 11, 11)
	req := tuiRequest(t, nextPeer, localipc.RootView)
	root.HeadSeq = 11
	root.TreeState[0].State, root.TreeState[1].State = "waiting", "queued"
	if _, cmd := m.Update(tuiFinishTreeCheck(t, nextPeer, req, done, root)); cmd != nil || m.treeSync.query != nil || m.treeSync.needed {
		t.Fatal("reconnect required more than one calibration")
	}
	tuiViewContains(t, m, "cccccccc · queued")
	w.event(tuiDriverEvent(t, tuiTreeA, tuiRun1, 12, driver.Event{Type: "delta", Text: "reconnected"}))
}

func TestCoreTUITaskTreeFitsNarrowScreenWithWaitingBadges(t *testing.T) {
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 15)
	for i := 1; i <= 8; i++ {
		id := fmt.Sprintf("cafebabe%024x", i)
		root.TreeState = append(root.TreeState, localipc.TreeNode{TaskID: id, ParentTaskID: tuiTreeA, State: "waiting"})
		root.Pending = append(root.Pending, localipc.Pending{TaskID: id, Kind: localipc.QuestionKind, ID: fmt.Sprint(i)})
	}
	w := tuiOpenFeatureView(t, root, 16, 24)
	m := w.m
	tuiPress(m, tea.KeyF5)
	for range root.TreeState[1:] {
		tuiPress(m, tea.KeyDown)
	}
	want := root.TreeState[len(root.TreeState)-1].TaskID
	view := ansi.Strip(m.View().Content)
	lines := strings.Split(view, "\n")
	if m.tasks.focus != want || len(lines) > m.height || !strings.Contains(strings.Join(lines, ""), want) {
		t.Fatalf("focused ID %s must be visible in %d rows, got %d rows:\n%s", want, m.height, len(lines), view)
	}
}
