package tui

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

func TestCoreTUIIncrementalPaintAndPanels(t *testing.T) {
	ctx := tuiTestContext(t)
	client, peer := tuiHistoryClient(t, ctx, true, localipc.HumanInteractions, localipc.ListRoots)
	m := tuiTestModel(t, ctx, tuiConfig(t, client, CoreTarget{TreeID: tuiTreeA}, nil))
	m.Update(tea.WindowSizeMsg{Width: 48, Height: 30})
	m.resetView(m.cfg.Target)
	root := tuiInteractionRoot()
	m.replaceRoot(root)
	m.binding = coreRootBinding{runID: root.RunID, selection: root.Selection, running: true}
	m.stream = &coreStream{gen: m.gen, ctx: m.ctx, applied: make(chan string, 1)}
	// A completed history block stays resident during all of the live draws.
	p := localipc.RootHistoryParams{TreeID: root.TreeID, HeadSeq: root.HeadSeq}
	m.history = coreHistory{head: root.HeadSeq, initial: true, ready: true, pages: []localipc.RootHistoryPage{
		tuiHistoryPage(p, 1, 9, false,
			tuiHistoryRecord(1, tuiRun1, "run.started", "", ""),
			tuiHistoryRecord(2, tuiRun1, "delta", "", "historical fenced code\n\n```go\noldHistory()\n```"),
			tuiHistoryRecord(3, tuiRun1, "assistant_end", "", "")),
	}}
	m.projectHistory()
	m.refresh(true)
	oldRows := tuiHistoryBlock(t, m, 2).lines
	before := m.paintStats
	seq := root.HeadSeq
	push := func(kind string, row coreEventData) tea.Cmd {
		t.Helper()
		seq++
		_, next := m.Update(coreStreamMsg{gen: m.gen, stream: m.stream, frame: localipc.Event{
			Event: tuiTaskEvent(t, seq, kind, row),
		}})
		<-m.stream.applied
		return next
	}
	send := func(kind, text string) tea.Cmd {
		return push("driver.event", coreEventData{Event: driver.Event{Type: kind, Text: text}})
	}
	paint := func(next tea.Cmd) {
		t.Helper()
		if next == nil {
			t.Fatal("delta did not return a wait for its pending paint")
		}
		msg, ok := next().(corePaintTick)
		if !ok || msg.timer != m.output.tick {
			t.Fatalf("stream wait did not deliver the scheduled 50 ms tick: %+v", msg)
		}
		m.Update(msg)
		m.Update(msg)
		if m.output.tick != nil {
			t.Fatal("the draw tick scheduled another paint with no text")
		}
	}

	paint(send("thinking", "思考开头\n折叠中的细节\x1b]52;c;"))
	paint(send("thinking", "not-output\x1b\\"))
	if view := tuiAllOutput(m); !strings.Contains(view, "思考开头") || strings.Contains(view, "not-output") {
		t.Fatalf("cross-tick OSC or folded thinking leaked into the transcript: %q", view)
	}
	tuiOutputKey(m)
	tuiPress(m, tea.KeyEnter)
	tuiViewContains(t, m, "折叠中的细节")
	tuiPress(m, tea.KeyEscape)

	m.input.SetValue("draft")
	m.input.CursorEnd()
	pending := localipc.Pending{TaskID: tuiTreeA, Kind: localipc.ApprovalKind, ID: "42"}
	push("interaction.requested", coreEventData{TaskID: pending.TaskID, Kind: pending.Kind, ID: pending.ID,
		Lineage: []localipc.LineageEntry{{TaskID: tuiTreeA, AdmissionSeq: 1}}})
	paint(send("delta", "```text\n首行\n"))
	for batch := range 10 {
		_ = m.View()
		stats := m.paintStats
		var next tea.Cmd
		for range 1000 {
			next = send("delta", "字x")
			_ = m.View() // Bubble Tea renders after each Update.
		}
		if got := m.paintStats; got.scheduled-stats.scheduled != 1 || got.ticks != stats.ticks ||
			got.inputBytes != stats.inputBytes || got.markdown != before.markdown || got.joinedRows != stats.joinedRows {
			t.Fatalf("batch %d did more than queue one draw and append new input: %+v -> %+v", batch, stats, got)
		}
		if batch == 4 {
			timer := m.output.tick
			m.Update(tea.KeyPressMsg{Code: '!', Text: "!"})
			tuiPress(m, tea.KeyF5)
			tuiPress(m, tea.KeyRight)
			if m.tasks.focus != tuiChild {
				t.Fatal("F5 task selection stopped working while output was buffered")
			}
			tuiPress(m, tea.KeyEscape)
			approval := tuiPress(m, tea.KeyF6)
			detail := tuiInteractionDetail(pending)
			m.Update(tuiInteractionReply(t, peer, approval, detail.InteractionParams, detail))
			tuiViewContains(t, m, "Permit this operation?")
			tuiPress(m, tea.KeyEscape)
			m.Update(tea.KeyPressMsg{Code: 'l', Mod: tea.ModCtrl})
			tuiPress(m, tea.KeyEnter)
			if m.modelPicker == nil || m.modelPicker.editor == nil {
				t.Fatal("the model picker could not be edited with a draw pending")
			}
			tuiPress(m, tea.KeyEscape)
			sessions := tuiToggleSessions(m)
			loaded := make(chan tea.Msg, 1)
			go func() { loaded <- sessions() }()
			req := tuiRequest(t, peer, localipc.ListRoots)
			tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.ListRootsResult{}})
			m.Update(<-loaded)
			tuiViewContains(t, m, "此工作区暂无会话")
			tuiPress(m, tea.KeyEscape)
			if m.input.Value() != "draft!" || m.hasPanel() || m.output.tick != timer {
				t.Fatalf("panel operations changed the draft or the scheduled draw: %q", m.input.Value())
			}
		}
		paint(next)
		got := m.paintStats
		if got.ticks-stats.ticks != 1 || got.inputBytes-stats.inputBytes != 1000*len("字x") ||
			got.wrappedBytes-stats.wrappedBytes > 1000*len("字x")+m.width*utf8.UTFMax ||
			got.markdown != before.markdown || got.reflows != before.reflows {
			t.Fatalf("batch %d exceeded the incremental draw budget: %+v -> %+v", batch, stats, got)
		}
		_ = m.View()
		if m.paintStats.joinedRows-got.joinedRows != m.viewport.height {
			t.Fatal("View joined rows outside the visible range")
		}
		_ = m.View()
		if m.paintStats.joinedRows-got.joinedRows != m.viewport.height {
			t.Fatal("a second View rejoined the freshly painted rows")
		}
	}
	b := m.output.tail()
	if len(b.lines) <= m.viewport.height || strings.Count(strings.Join(b.lines, ""), "字x") != 10000 {
		t.Fatal("the long reply was clipped or did not wrap")
	}
	for _, row := range b.lines {
		if ansi.StringWidth(row) > m.width {
			t.Fatalf("Chinese row exceeds the viewport width: %q", row)
		}
	}
	paint(send("delta", "\n末行\x1b["))
	paint(send("delta", "31m正常\x1b[0m\n```"))
	if raw := tuiAllOutput(m); !strings.Contains(raw, "末行正常") || !strings.Contains(raw, "```text") ||
		strings.Contains(raw, "31m") || strings.ContainsRune(raw, '\x1b') {
		t.Fatal("raw streaming lost a newline or leaked a split control sequence")
	}
	send("assistant_end", "")
	if raw := tuiAllOutput(m); strings.Contains(raw, "```") || !strings.Contains(raw, "末行正常") ||
		m.paintStats.markdown != before.markdown+1 {
		t.Fatal("assistant_end did not render and cache exactly one final Markdown block")
	}

	send("thinking", "later thought")
	paint(send("delta", "```go\ncurrentTail()\n```"))
	paint(send("thinking", "another thought before the terminal event"))
	if m.paintStats.markdown != before.markdown+1 {
		t.Fatal("interleaved thinking finalized the buffered assistant text early")
	}
	if tuiPress(m, tea.KeyEscape) != nil || m.confirm != m.turnView() {
		t.Fatal("Escape did not arm cancellation while streaming")
	}
	cancel := tuiPress(m, tea.KeyEscape)
	req := tuiRequest(t, peer, "cancel_run")
	if req.Params != m.turnView().RunParams {
		t.Fatalf("cancel targeted %+v", req.Params)
	}
	tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.Empty{}})
	tuiStep(t, m, cancel)
	if m.output.tail().sealed || m.paintStats.markdown != before.markdown+1 {
		t.Fatal("the cancellation receipt finalized before the terminal event")
	}
	push("run.finished", coreEventData{State: "cancelled"})
	if view := tuiAllOutput(m); m.root.State != "cancelled" || strings.Contains(view, "```") ||
		!strings.Contains(view, "currentTail()") || !strings.Contains(view, "oldHistory()") ||
		m.paintStats.markdown != before.markdown+2 || m.input.Value() != "draft!" {
		t.Fatal("the terminal event did not finalize only the current segment and preserve the draft")
	}
	if keep := tuiHistoryBlock(t, m, 2).lines; &keep[0] != &oldRows[0] {
		t.Fatal("a finalized history cache was replaced by live output")
	}
}

func TestCoreTUIOrdinaryTickOnlyAppendsToTheLiveSideOfTheSeam(t *testing.T) {
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 64)
	w, cmd := tuiOpenHistoryFixture(t, root, 80, 20)
	m := w.m
	p := localipc.RootHistoryParams{Workspace: m.cfg.Workspace, TreeID: root.TreeID, HeadSeq: root.HeadSeq}
	req, done := tuiHistoryRead(t, w.peer, cmd, p)
	w.event(tuiDriverEvent(t, root.TreeID, root.RunID, 65, driver.Event{Type: "delta", Text: "a"}))
	body := strings.Repeat(strings.Repeat("h", 70)+"\n", 640) + "seam "
	history := tuiHistoryPage(p, 1, 64, false, tuiHistoryRecord(64, root.RunID, "delta", "", body))
	m.Update(tuiSendHistory(t, w.peer, req, done, history))
	b := m.output.tail()
	if b.prefix != m.history.output.tail() || b.prefixLines != 640 || string(b.stream.body) != "seam a" {
		t.Fatal("live segment did not borrow the complete history rows and seed only its tail")
	}
	before := m.paintStats
	w.event(tuiDriverEvent(t, root.TreeID, root.RunID, 66, driver.Event{Type: "delta", Text: "b"}))
	after := m.paintStats
	if after.ticks-before.ticks != 1 || after.inputBytes-before.inputBytes != 1 ||
		after.wrappedBytes-before.wrappedBytes != len("seam ab") ||
		after.copiedBytes-before.copiedBytes > len("seam a") || after.lineWrites-before.lineWrites != 1 ||
		after.markdown != before.markdown || after.reflows != before.reflows {
		t.Fatalf("one live byte touched more than the affected tail row: %+v → %+v", before, after)
	}
	if b.lineCount() != 641 || b.line(b.lineCount()-1) != "seam ab" || b.prefix.line(640) != "seam " {
		t.Fatal("appending to the live tail changed the page's rows or split the seam")
	}
}

func TestCoreTUIThinkingAcrossTheHistoryHeadKeepsMarkdownOpen(t *testing.T) {
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 2)
	w, cmd := tuiOpenHistoryFixture(t, root, 80, 20)
	p := localipc.RootHistoryParams{Workspace: w.m.cfg.Workspace, TreeID: root.TreeID, HeadSeq: root.HeadSeq}
	req, done := tuiHistoryRead(t, w.peer, cmd, p)
	live := tuiOpenFeatureView(t, tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 1), 80, 20)
	first := driver.Event{Type: "delta", Text: "```go\nfirst()\n```"}
	live.event(tuiDriverEvent(t, root.TreeID, root.RunID, 2, first))
	page := tuiHistoryPage(p, 1, 2, false, tuiHistoryRecord(2, root.RunID, first.Type, "", first.Text))
	w.m.Update(tuiSendHistory(t, w.peer, req, done, page))
	for i, event := range []driver.Event{
		{Type: "thinking", Text: "thinking between replies"},
		{Type: "delta", Text: "```go\nsecond()\n```"},
		{Type: "assistant_end"},
	} {
		seq := int64(3 + i)
		for _, target := range []*tuiFeatureWire{w, live} {
			target.event(tuiDriverEvent(t, root.TreeID, root.RunID, seq, event))
		}
		got := tuiAllOutput(w.m)
		if want := tuiAllOutput(live.m); got != want {
			t.Fatalf("history seam differs from all-live output at %d:\n%s\nwant:\n%s", seq, got, want)
		}
		if event.Type != "assistant_end" && (w.m.history.output.tail().sealed || w.m.paintStats.markdown != 0 || !strings.Contains(got, "```go")) {
			t.Fatalf("%s finalized Markdown before assistant_end", event.Type)
		}
	}
	if got := tuiAllOutput(w.m); w.m.paintStats.markdown != 2 || strings.Contains(got, "```") ||
		!strings.Contains(got, "first()") || !strings.Contains(got, "second()") {
		t.Fatalf("assistant_end did not finalize both sides of the seam: %q", got)
	}
}

func TestCoreTUIKeepsBoundedLiveTailWhileReadingOlderPages(t *testing.T) {
	ctx := tuiTestContext(t)
	client, _ := tuiHistoryClient(t, ctx, true)
	m := tuiTestModel(t, ctx, tuiConfig(t, client, CoreTarget{TreeID: tuiTreeA}, nil))
	m.resetView(m.cfg.Target)
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 260)
	m.replaceRoot(root)
	m.stream = &coreStream{gen: m.gen, ctx: m.ctx, applied: make(chan string, 1)}
	m.history = coreHistory{head: 260, initial: true, ready: true, newer: true, pages: []localipc.RootHistoryPage{
		tuiHistoryPage(localipc.RootHistoryParams{TreeID: tuiTreeA, HeadSeq: 260}, 1, 64, false,
			tuiHistoryRecord(3, tuiRun1, "tool_end", "read", "old detail")),
	}}
	m.projectHistory()
	m.refresh(false)
	anchor := m.outputAnchor()
	text := strings.Repeat("测", 2800)
	for i := range coreLiveTailBlocks + 17 {
		seq := root.HeadSeq + int64(i+1)
		m.Update(coreStreamMsg{gen: m.gen, stream: m.stream, frame: localipc.Event{
			Event: tuiDriverEvent(t, root.TreeID, root.RunID, seq, driver.Event{Type: "tool_end", Tool: "read", Text: fmt.Sprintf("%03d %s", i, text)}),
		}})
		<-m.stream.applied
		if len(m.output.blocks) > coreLiveTailBlocks || m.output.bytes > coreLiveTailBytes || m.root.HeadSeq != seq {
			t.Fatalf("live tail bounds failed at seq %d: %d blocks, %d bytes", seq, len(m.output.blocks), m.output.bytes)
		}
	}
	if m.outputAnchor() != anchor || !m.output.tailLost || m.output.tail().id.seq != m.root.HeadSeq ||
		strings.Contains(tuiAllOutput(m), text) || m.history.head != 260 {
		t.Fatal("live tail displaced an older-page anchor or lost the newest cursor")
	}
}
