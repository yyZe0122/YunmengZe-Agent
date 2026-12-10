package tui

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

func tuiHistoryClient(t *testing.T, ctx context.Context, history bool, other ...string) (*coreclient.Client, net.Conn) {
	t.Helper()
	conn, peer := tuiPipe(t, ctx)
	handshake := coreclient.Handshake{
		MinMinor: 7, MaxMinor: 7, Capabilities: []string{localipc.RootView, "tree"},
		OptionalCapabilities: append([]string{localipc.RootHistory}, other...),
	}
	opened := make(chan *coreclient.Client, 1)
	go func() {
		c, err := coreclient.Open(ctx, conn, handshake, nil)
		if err != nil {
			t.Error(err)
		}
		opened <- c
	}()
	hello := tuiRead(t, peer).(localipc.Hello)
	if !slices.Contains(hello.Capabilities, localipc.RootHistory) {
		t.Fatal("the fixture did not offer history")
	}
	caps := slices.Clone(hello.Capabilities)
	if !history {
		caps = slices.DeleteFunc(caps, func(capability string) bool { return capability == localipc.RootHistory })
	}
	tuiSend(t, peer, localipc.HelloAck{Major: 1, Minor: 7, Capabilities: caps, InstanceID: tuiInstance})
	c := <-opened
	if c == nil {
		t.Fatal("history fixture could not open a client")
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, peer
}

func tuiHistoryCommands(t *testing.T, cmd tea.Cmd) (stream, history tea.Cmd) {
	t.Helper()
	batch, ok := cmd().(tea.BatchMsg)
	if !ok || len(batch) != 2 {
		t.Fatal("expected one subscription wait and one history read")
	}
	return batch[0], batch[1]
}

func tuiHistoryRead(t *testing.T, peer net.Conn, cmd tea.Cmd, want localipc.RootHistoryParams) (localipc.Request, <-chan tea.Msg) {
	t.Helper()
	if cmd == nil {
		t.Fatalf("missing history read for %+v", want)
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	req := tuiRequest(t, peer, localipc.RootHistory)
	if !reflect.DeepEqual(req.Params, want) {
		t.Fatalf("history request = %+v, want %+v", req.Params, want)
	}
	return req, done
}

func tuiHistoryRecord(seq int64, run, kind, tool, text string) localipc.RootHistoryRecord {
	return localipc.RootHistoryRecord{Seq: seq, At: "2026-12-09T00:00:00Z", RunID: run, Type: kind, Tool: tool, Text: text}
}

func tuiHistoryPage(p localipc.RootHistoryParams, lo, hi int64, more bool, records ...localipc.RootHistoryRecord) localipc.RootHistoryPage {
	return localipc.RootHistoryPage{
		TreeID: p.TreeID, RunID: p.RunID, HeadSeq: p.HeadSeq,
		NextBeforeSeq: lo, NextAfterSeq: hi, HasMore: more, Records: records,
	}
}

func tuiSendHistory(t *testing.T, peer net.Conn, req localipc.Request, done <-chan tea.Msg, page localipc.RootHistoryPage) coreHistoryReply {
	t.Helper()
	tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.RootHistoryResult{RootHistory: page}})
	msg := (<-done).(coreHistoryReply)
	if msg.err != nil {
		t.Fatal(msg.err)
	}
	return msg
}

func tuiOpenHistoryFixture(t *testing.T, root localipc.RootViewSnapshot, width, height int) (*tuiFeatureWire, tea.Cmd) {
	t.Helper()
	ctx := tuiTestContext(t)
	c, peer := tuiHistoryClient(t, ctx, true)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: root.TreeID}, nil))
	m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	stream, page := tuiHistoryCommands(t, tuiReplyRoot(t, m, peer, m.Init(), root))
	sub := tuiSubscribe(t, peer, root.TreeID, root.HeadSeq, root.HeadSeq)
	return &tuiFeatureWire{t, m, peer, stream, sub}, page
}

func tuiPageEdge(t *testing.T, m *coreModel, key rune) tea.Cmd {
	t.Helper()
	for i := 0; i <= m.outputRows(); i++ {
		if cmd := tuiPress(m, key); cmd != nil {
			return cmd
		}
	}
	t.Fatal("scrolling to the edge did not request history")
	return nil
}

func tuiAllOutput(m *coreModel) string {
	var rows []string
	for i := 0; i < m.outputRows(); i++ {
		b, row, text := m.outputRow(i)
		if b != nil {
			text = b.row(row, m.width, false)
		}
		rows = append(rows, text)
	}
	return strings.Join(rows, "\n")
}

func tuiHistoryBlock(t *testing.T, m *coreModel, seq int64) *coreOutputBlock {
	t.Helper()
	for i := range m.history.output.blocks {
		if b := &m.history.output.blocks[i]; b.id.seq == seq {
			return b
		}
	}
	t.Fatalf("missing history block %d", seq)
	return nil
}

func TestCoreTUIRootHistoryWindowAndLiveSeam(t *testing.T) {
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "placeholder-only", 1, 256)
	root.RootReply.Truncated = true
	root.Pending = []localipc.Pending{{TaskID: tuiTreeA, Kind: localipc.QuestionKind, ID: "9"}}
	w, cmd := tuiOpenHistoryFixture(t, root, 80, 20)
	m := w.m
	p := localipc.RootHistoryParams{Workspace: m.cfg.Workspace, TreeID: root.TreeID, HeadSeq: root.HeadSeq}
	first, done := tuiHistoryRead(t, w.peer, cmd, p)
	if m.stream.sub.LastApplied() != p.HeadSeq {
		t.Fatal("subscription did not start at the root_view head")
	}
	tuiViewContains(t, m, "placeholder-only", "根回复节选已截断")
	w.event(tuiDriverEvent(t, tuiTreeA, tuiRun1, 257, driver.Event{Type: "delta", Text: "31m正文\x1b[0m\n```"}))
	tuiSend(t, w.peer, localipc.Event{SubscriptionID: w.sub, Event: tuiDriverEvent(t, tuiTreeA, tuiRun1, 258, driver.Event{Type: "assistant_end"})})
	end := w.next()
	records := func(lo, hi int64) []localipc.RootHistoryRecord {
		var rows []localipc.RootHistoryRecord
		for seq := lo; seq <= hi; seq++ {
			rows = append(rows, tuiHistoryRecord(seq, tuiRun1, "tool_end", "read", fmt.Sprintf("detail %d\nsecond line %d", seq, seq)))
		}
		return rows
	}
	latest := tuiHistoryPage(p, 193, 256, true, append(records(193, 255), tuiHistoryRecord(256, tuiRun1, "delta", "", "```text\n接缝\x1b["))...)
	before := m.root
	binding := m.binding
	msg := tuiSendHistory(t, w.peer, first, done, latest)
	m.Update(msg)
	m.Update(msg) // Duplicate result, with a token already consumed.
	if !reflect.DeepEqual(before, m.root) || binding != m.binding || m.stream.sub.LastApplied() != 257 {
		t.Fatalf("history changed the subscription, binding or pending items: %+v", m.root)
	}
	_, w.next = m.Update(end)
	view := tuiAllOutput(m)
	if strings.Count(view, "接缝正文") != 1 || strings.Contains(view, "placeholder-only") ||
		strings.Contains(view, "根回复节选已截断") || strings.Contains(view, "31m") || strings.Contains(view, "```") {
		t.Fatalf("unexpected first page and live seam: %q", view)
	}

	p.BeforeSeq = new(int64(193))
	req, pending := tuiHistoryRead(t, w.peer, tuiPageEdge(t, m, tea.KeyPgUp), p)
	if cmd := tuiPress(m, tea.KeyPgUp); cmd != nil {
		t.Fatal("a second read was scheduled while the first was pending")
	}
	// Scroll, fold, resize and accept another live event while the page is
	// pending. The current first visible row must win over the request row.
	tuiPress(m, tea.KeyPgDown)
	tuiOutputKey(m)
	m.output.focus = tuiHistoryBlock(t, m, 205).id
	tuiPress(m, tea.KeyEnter)
	m.Update(tea.WindowSizeMsg{Width: 44, Height: 18})
	tuiPress(m, tea.KeyPgUp)
	anchor := m.outputAnchor()
	w.event(tuiDriverEvent(t, tuiTreeA, tuiRun1, 259, driver.Event{Type: "delta", Text: "live while browsing"}))
	if got := m.outputAnchor(); got != anchor {
		t.Fatalf("live paint moved an old viewport from %+v to %+v", anchor, got)
	}
	tuiSend(t, w.peer, localipc.Error{RequestID: req.RequestID, Code: "storage_error", Detail: "retry fixture"})
	m.Update(<-pending)
	if got := m.outputAnchor(); got != anchor || len(m.history.pages) != 1 || !strings.Contains(m.history.notice, "retry fixture") {
		t.Fatalf("failing history changed the anchor or window: %+v, %+v", got, m.history.pages)
	}
	if m.history.requestAnchor != (coreOutputAnchor{}) {
		t.Fatal("failed history retained its request anchor")
	}

	req, pending = tuiHistoryRead(t, w.peer, tuiPageEdge(t, m, tea.KeyPgUp), p)
	tuiPress(m, tea.KeyPgDown)
	anchor = m.outputAnchor()
	mid := tuiHistoryPage(p, 129, 192, true, records(129, 192)...)
	reply := tuiSendHistory(t, w.peer, req, pending, mid)
	wrong := reply
	wrong.token.cursor--
	m.Update(wrong)
	if len(m.history.pages) != 1 || m.history.cancel == nil {
		t.Fatal("a result for a different cursor took over the pending request")
	}
	m.Update(reply)
	if got := m.outputAnchor(); got.id != anchor.id || got.row != anchor.row || got.screenRow != anchor.screenRow {
		t.Fatalf("prepend did not preserve the anchor at reply time: %+v, want %+v", got, anchor)
	}
	if !tuiHistoryBlock(t, m, 205).expanded {
		t.Fatal("the page changed a folded block")
	}
	stableRows := tuiHistoryBlock(t, m, 160).lines

	p.BeforeSeq = new(int64(129))
	req, pending = tuiHistoryRead(t, w.peer, tuiPageEdge(t, m, tea.KeyPgUp), p)
	m.Update(tuiSendHistory(t, w.peer, req, pending, tuiHistoryPage(p, 65, 128, true, records(65, 128)...)))
	p.BeforeSeq = new(int64(65))
	req, pending = tuiHistoryRead(t, w.peer, tuiPageEdge(t, m, tea.KeyPgUp), p)
	if len(m.history.pages) != 3 || m.history.cancel == nil {
		t.Fatal("expected three resident pages and only one request")
	}
	m.Update(tuiSendHistory(t, w.peer, req, pending, tuiHistoryPage(p, 1, 64, false, records(1, 64)...)))
	if len(m.history.pages) != 3 || !m.history.newer || m.history.older || m.history.pages[2].NextAfterSeq != 192 ||
		m.output.blocks[0].prefix != nil || strings.Contains(tuiAllOutput(m), "live while browsing") {
		t.Fatal("older page did not evict the newest page and detach its live seam")
	}
	for _, b := range m.history.output.blocks {
		if b.id.seq > 192 {
			t.Fatalf("evicted page left rendered state at %d", b.id.seq)
		}
	}
	if keep := tuiHistoryBlock(t, m, 160).lines; &stableRows[0] != &keep[0] {
		t.Fatal("eviction rerendered a retained block")
	}

	p.BeforeSeq, p.AfterSeq = nil, new(int64(192))
	req, pending = tuiHistoryRead(t, w.peer, tuiPageEdge(t, m, tea.KeyPgDown), p)
	latest.HasMore = false
	m.Update(tuiSendHistory(t, w.peer, req, pending, latest))
	view = tuiAllOutput(m)
	if len(m.history.pages) != 3 || m.history.newer || m.history.pages[0].NextBeforeSeq != 65 ||
		!tuiHistoryBlock(t, m, 205).expanded || strings.Count(view, "接缝正文") != 1 ||
		strings.Count(view, "live while browsing") != 1 {
		t.Fatal("forward paging did not restore folds and reconnect the live tail exactly once")
	}
}

func TestCoreTUIRootHistoryToolsAcrossEmptyPages(t *testing.T) {
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 260)
	root.TreeState = append(root.TreeState, localipc.TreeNode{TaskID: tuiChild, ParentTaskID: root.TreeID, State: "running"},
		localipc.TreeNode{TaskID: tuiGrandA, ParentTaskID: tuiChild, State: "running"})
	w, first := tuiOpenHistoryFixture(t, root, 85, 40)
	m := w.m
	p := localipc.RootHistoryParams{Workspace: m.cfg.Workspace, TreeID: root.TreeID, HeadSeq: root.HeadSeq}
	req, done := tuiHistoryRead(t, w.peer, first, p)
	page := tuiHistoryPage(p, 197, 260, true,
		tuiHistoryRecord(252, tuiRun1, "tool_end", "grep", "root second result"),
		tuiHistoryRecord(253, tuiRun1, "tool_end", "grep", "root first result"),
		tuiHistoryRecord(254, tuiRun1, "tool_end", "", "orphan result"),
		tuiHistoryRecord(255, tuiRun1, "tool_start", "ask_user", ""),
		tuiHistoryRecord(256, tuiRun1, "tool_progress", "ask_user", ""),
		tuiHistoryRecord(257, tuiRun1, "tool_end", "ask_user", ""))
	m.Update(tuiSendHistory(t, w.peer, req, done, page))
	for i, event := range []driver.Event{
		{Type: "tool_start", Tool: "grep", Text: "root live start"},
		{Type: "tool_start", TaskID: tuiGrandA, Tool: "grep", Text: "grandchild start"},
		{Type: "delta", TaskID: tuiGrandA, Text: "grandchild body"},
		{Type: "tool_end", TaskID: tuiGrandA, Tool: "grep", Text: "grandchild result"},
		{Type: "tool_end", Tool: "grep", Text: "root live result"},
		{Type: "tool_end", Tool: "ask_user", Text: "private reply"},
	} {
		w.event(tuiDriverEvent(t, tuiTreeA, tuiRun1, int64(261+i), event))
	}
	view := tuiAllOutput(m)
	if strings.Count(view, "结果 · grep") != 3 || strings.Count(view, "调用 · grep") != 1 ||
		strings.Count(view, "ask_user") != 4 || !strings.Contains(view, "工具（名称未记录）") {
		t.Fatalf("tool names did not stay on their own rows: %q", view)
	}
	tuiOutputKey(m)
	for i, want := range []string{"", "root live result", "root live start", "", "", "orphan result", "root first result", "root second result"} {
		if i != 0 {
			tuiPress(m, tea.KeyUp)
		}
		tuiPress(m, tea.KeyEnter)
		all := tuiAllOutput(m)
		if !strings.Contains(all, want) || strings.Contains(all, "private reply") || strings.Contains(all, "grandchild") {
			t.Fatalf("unexpected body for focused tool %d: %q", m.output.focus.seq, all)
		}
	}
	if m.historyRequestID != 1 {
		t.Fatal("rendering tool results performed a name lookup")
	}

	for _, bounds := range [][2]int64{{133, 196}, {69, 132}, {5, 68}, {1, 4}} {
		lo, hi := bounds[0], bounds[1]
		p.BeforeSeq = new(hi + 1)
		req, done = tuiHistoryRead(t, w.peer, tuiPageEdge(t, m, tea.KeyPgUp), p)
		var starts []localipc.RootHistoryRecord
		if lo == 1 {
			starts = []localipc.RootHistoryRecord{
				tuiHistoryRecord(1, tuiRun1, "run.started", "", ""),
				tuiHistoryRecord(2, tuiRun1, "tool_start", "grep", "root first start"),
				tuiHistoryRecord(3, tuiRun1, "tool_start", "grep", "root second start"),
			}
		}
		m.Update(tuiSendHistory(t, w.peer, req, done, tuiHistoryPage(p, lo, hi, lo > 1, starts...)))
	}
	if view = tuiAllOutput(m); strings.Count(view, "调用 · grep") != 2 || strings.Contains(view, "grandchild") ||
		m.historyRequestID != 5 || tuiPress(m, tea.KeyPgUp) != nil {
		t.Fatalf("five explicit reads did not reach the starts through empty pages: %q", view)
	}
}

func TestCoreTUIRootHistoryAnchorsWithinAReplySpanningPages(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		t.Run(fmt.Sprintf("sealed=%t", sealed), func(t *testing.T) {
			root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 128)
			w, cmd := tuiOpenHistoryFixture(t, root, 42, 17)
			m := w.m
			p := localipc.RootHistoryParams{Workspace: m.cfg.Workspace, TreeID: root.TreeID, HeadSeq: root.HeadSeq}
			page := func(lo, hi int64, more bool) localipc.RootHistoryPage {
				rows := make([]localipc.RootHistoryRecord, 0, hi-lo+1)
				for seq := lo; seq <= hi; seq++ {
					text := fmt.Sprintf("source-%03d %s\n\n", seq, strings.Repeat("界", 26))
					rows = append(rows, tuiHistoryRecord(seq, tuiRun1, "delta", "", text))
				}
				if sealed && hi == 128 {
					rows[len(rows)-1] = tuiHistoryRecord(128, tuiRun1, "assistant_end", "", "")
				}
				return tuiHistoryPage(p, lo, hi, more, rows...)
			}
			req, done := tuiHistoryRead(t, w.peer, cmd, p)
			m.Update(tuiSendHistory(t, w.peer, req, done, page(65, 128, true)))

			p.BeforeSeq = new(int64(65))
			req, done = tuiHistoryRead(t, w.peer, tuiPageEdge(t, m, tea.KeyPgUp), p)
			tuiPress(m, tea.KeyPgDown)
			m.Update(tea.WindowSizeMsg{Width: 34, Height: 17})
			before, visible := m.outputAnchor(), m.viewportView()
			if !before.inSource || before.id.seq <= 65 {
				t.Fatalf("the fixture did not scroll into the middle of the reply: %+v", before)
			}
			m.Update(tuiSendHistory(t, w.peer, req, done, page(1, 64, false)))
			after := m.outputAnchor()
			if after.screenRow != before.screenRow || m.viewportView() != visible ||
				!after.inSource || after.id != before.id || after.sourceByte != before.sourceByte {
				t.Fatalf("joining the older part of the same block moved the first visible source: %+v → %+v", before, after)
			}
		})
	}
}

func TestCoreTUIRootHistoryKeepsTheVisiblePageOfFinalMarkdown(t *testing.T) {
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 256)
	w, cmd := tuiOpenHistoryFixture(t, root, 42, 17)
	m := w.m
	p := localipc.RootHistoryParams{Workspace: m.cfg.Workspace, TreeID: root.TreeID, HeadSeq: root.HeadSeq}
	for hi := int64(256); hi >= 128; hi -= 64 {
		lo := hi - 63
		if hi != 256 {
			p.BeforeSeq = new(hi + 1)
			cmd = tuiPageEdge(t, m, tea.KeyPgUp)
		}
		req, done := tuiHistoryRead(t, w.peer, cmd, p)
		var records []localipc.RootHistoryRecord
		for seq := lo; seq <= hi; seq++ {
			if seq == 256 {
				records = append(records, tuiHistoryRecord(seq, tuiRun1, "assistant_end", "", ""))
			} else {
				text := fmt.Sprintf("source-%03d %s\n\n", seq, strings.Repeat("界", 26))
				records = append(records, tuiHistoryRecord(seq, tuiRun1, "delta", "", text))
			}
		}
		m.Update(tuiSendHistory(t, w.peer, req, done, tuiHistoryPage(p, lo, hi, true, records...)))
	}
	block := tuiHistoryBlock(t, m, 65)
	if !block.sealed || block.lastSeq != 255 {
		t.Fatal("expected one finalized block spanning three pages")
	}
	last := len(m.viewport.header) + block.rows() - 1
	m.viewport.offset = last
	if a := m.outputAnchor(); !a.inSource || a.id.seq != 255 {
		t.Fatalf("last Markdown row has the wrong source: %+v", a)
	}
	p.BeforeSeq = new(int64(65))
	req, done := tuiHistoryRead(t, w.peer, tuiPageEdge(t, m, tea.KeyPgUp), p)
	if anchor := m.history.requestAnchor; anchor.id.seq != 65 || anchor.text != "" {
		t.Fatalf("page request should keep only the first row's source identity: %+v", anchor)
	}
	for i := 0; i < m.outputRows() && !m.atOutputBottom(); i++ {
		tuiPress(m, tea.KeyPgDown)
	}
	before, visible := m.outputAnchor(), m.viewportView()
	if !m.atOutputBottom() || !before.inSource || before.id.seq < 193 || before.id.seq > 255 {
		t.Fatalf("visible Markdown row was not attributed to the newest page: %+v", before)
	}
	older := tuiHistoryPage(p, 1, 64, false, tuiHistoryRecord(64, tuiRun1, "delta", "", "older reply\n\n"))
	m.Update(tuiSendHistory(t, w.peer, req, done, older))
	if len(m.history.pages) != 3 || m.history.pages[2].NextAfterSeq != 256 || m.history.newer ||
		m.outputAnchor() != before || m.viewportView() != visible {
		t.Fatal("an older reply evicted the visible page or moved the viewport")
	}
	if m.history.requestAnchor != (coreOutputAnchor{}) {
		t.Fatal("settled history retained its request anchor")
	}
}

func TestCoreTUIRootHistorySealedMarkdownLeadingWhitespaceBoundary(t *testing.T) {
	root := tuiRoot(tuiTreeA, tuiRun1, "completed", "", 1, 256)
	w, cmd := tuiOpenHistoryFixture(t, root, 44, 17)
	m := w.m
	p := localipc.RootHistoryParams{Workspace: m.cfg.Workspace, TreeID: root.TreeID, HeadSeq: root.HeadSeq}
	// Page 3 (193-256): visible Markdown body finalized at 256.
	req, done := tuiHistoryRead(t, w.peer, cmd, p)
	m.Update(tuiSendHistory(t, w.peer, req, done, tuiHistoryPage(p, 193, 256, true,
		tuiHistoryRecord(193, tuiRun1, "delta", "", "visible-on-page-3\n"),
		tuiHistoryRecord(256, tuiRun1, "assistant_end", "", ""),
	)))
	// Page 2 (129-192): ends with a leading-whitespace-only delta at seq 192 that joins page 3's block.
	p.BeforeSeq = new(int64(193))
	req, done = tuiHistoryRead(t, w.peer, tuiPageEdge(t, m, tea.KeyPgUp), p)
	m.Update(tuiSendHistory(t, w.peer, req, done, tuiHistoryPage(p, 129, 192, true,
		tuiHistoryRecord(129, tuiRun1, "run.started", "", ""),
		tuiHistoryRecord(192, tuiRun1, "delta", "", "\n\n"),
	)))
	// Page 1 (65-128): fills 3 resident pages.
	p.BeforeSeq = new(int64(129))
	req, done = tuiHistoryRead(t, w.peer, tuiPageEdge(t, m, tea.KeyPgUp), p)
	m.Update(tuiSendHistory(t, w.peer, req, done, tuiHistoryPage(p, 65, 128, true,
		tuiHistoryRecord(65, tuiRun1, "delta", "", "page-1-line\n"),
		tuiHistoryRecord(128, tuiRun1, "assistant_end", "", ""),
	)))
	// Request older page 0 (1-64), then scroll down so the first visible line is row 0 of the 192/193 block.
	p.BeforeSeq = new(int64(65))
	req, done = tuiHistoryRead(t, w.peer, tuiPageEdge(t, m, tea.KeyPgUp), p)
	blockRow, ok := m.outputPosition(coreBlockID{localipc.RunParams{TreeID: root.TreeID, RunID: tuiRun1}, 192}, 0)
	if !ok {
		t.Fatal("missing merged Markdown block")
	}
	m.viewport.offset = blockRow
	before := m.outputAnchor()
	if !before.inSource || before.id.seq != 193 {
		t.Fatalf("first visible Markdown row attributed to %+v, want seq 193 (skipping whitespace-only seq 192)", before)
	}
	m.Update(tuiSendHistory(t, w.peer, req, done, tuiHistoryPage(p, 1, 64, false,
		tuiHistoryRecord(1, tuiRun1, "delta", "", "oldest\n"),
	)))
	if len(m.history.pages) != 3 || m.history.pages[2].NextAfterSeq != 256 || !strings.Contains(m.viewportView(), "visible-on-page-3") {
		t.Fatalf("older reply evicted page 193-256 while viewing seq 193: pages=%+v", m.history.pages)
	}
}

func TestCoreTUIRootHistoryKeepsMergedThinkingExpandedAfterEviction(t *testing.T) {
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 256)
	w, cmd := tuiOpenHistoryFixture(t, root, 42, 17)
	m := w.m
	p := localipc.RootHistoryParams{Workspace: m.cfg.Workspace, TreeID: root.TreeID, HeadSeq: root.HeadSeq}
	for hi := int64(256); hi >= 64; hi -= 64 {
		lo := hi - 63
		if hi != 256 {
			p.BeforeSeq = new(hi + 1)
			cmd = tuiPageEdge(t, m, tea.KeyPgUp)
		}
		req, done := tuiHistoryRead(t, w.peer, cmd, p)
		var records []localipc.RootHistoryRecord
		for seq := lo; seq <= hi; seq++ {
			records = append(records, tuiHistoryRecord(seq, tuiRun1, "thinking", "", fmt.Sprintf("thought-%03d\n", seq)))
		}
		m.Update(tuiSendHistory(t, w.peer, req, done, tuiHistoryPage(p, lo, hi, lo > 1, records...)))
		if hi == 256 {
			tuiOutputKey(m)
			tuiPress(m, tea.KeyEnter)
		}
		if b := tuiHistoryBlock(t, m, lo); !b.expanded || b.rows() <= 1 {
			t.Fatalf("continuous thinking folded after loading %d–%d: %+v", lo, hi, b)
		}
	}
	if len(m.history.pages) != 3 || m.history.pages[2].NextAfterSeq != 192 || !m.history.newer ||
		!strings.Contains(tuiAllOutput(m), "thought-129") || strings.Contains(tuiAllOutput(m), "thought-256") {
		t.Fatal("eviction did not keep the remaining thinking visible")
	}
	// Fold the resident continuous thinking block (Ctrl+O is still open), then PgDn
	// to bring page 4 back; stale expansion recorded on page 4 must not override the newer fold.
	tuiPress(m, tea.KeyEnter)
	if b := tuiHistoryBlock(t, m, 1); b.expanded || b.rows() != 1 {
		t.Fatalf("resident continuous thinking did not fold: %+v", b)
	}
	tuiPress(m, tea.KeyEscape)
	p.BeforeSeq, p.AfterSeq = nil, new(int64(192))
	req, done := tuiHistoryRead(t, w.peer, tuiPageEdge(t, m, tea.KeyPgDown), p)
	var page4 []localipc.RootHistoryRecord
	for seq := int64(193); seq <= 256; seq++ {
		page4 = append(page4, tuiHistoryRecord(seq, tuiRun1, "thinking", "", fmt.Sprintf("thought-%03d\n", seq)))
	}
	m.Update(tuiSendHistory(t, w.peer, req, done, tuiHistoryPage(p, 193, 256, false, page4...)))
	if b := tuiHistoryBlock(t, m, 65); b.expanded || b.rows() != 1 {
		t.Fatalf("re-fetching evicted page 4 resurrected stale expansion: %+v", b)
	}
}

func TestCoreTUIRootHistoryRejectsLateViewsAndRebasesAfterEviction(t *testing.T) {
	ctx := tuiTestContext(t)
	c, peer := tuiHistoryClient(t, ctx, true)
	a := tuiRoot(tuiTreeA, tuiRun1, "running", "A excerpt", 1, 10)
	b := tuiRoot(tuiTreeB, tuiRun1, "running", "B excerpt", 1, 10)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: a.TreeID}, nil))
	open := func(cmd tea.Cmd, root localipc.RootViewSnapshot, snapshot bool) (tea.Cmd, string, coreHistoryReply) {
		t.Helper()
		stream, page := tuiHistoryCommands(t, tuiReplyRoot(t, m, peer, cmd, root))
		sub := tuiRequest(t, peer, "subscribe")
		if sub.Params != (localipc.SubscribeParams{TreeID: root.TreeID, AfterSeq: root.HeadSeq}) {
			t.Fatalf("subscribe used a different head: %+v", sub.Params)
		}
		p := localipc.RootHistoryParams{Workspace: m.cfg.Workspace, TreeID: root.TreeID, HeadSeq: root.HeadSeq}
		// Read the history request before acknowledging subscribe. Its send
		// must follow subscribe on the wire but never wait on replay.
		req, done := tuiHistoryRead(t, peer, page, p)
		mode, head := "replay", root.HeadSeq
		if snapshot {
			mode, head = "snapshot", root.HeadSeq+80
		}
		tuiSend(t, peer, localipc.Result{RequestID: sub.RequestID, Value: localipc.SubscribeResult{Mode: mode, HeadSeq: head}})
		result := tuiHistoryPage(p, max(1, p.HeadSeq-63), p.HeadSeq, p.HeadSeq > 64,
			tuiHistoryRecord(p.HeadSeq, root.RunID, "tool_end", "read", root.RootReply.Text+" full"))
		return stream, sub.RequestID, tuiSendHistory(t, peer, req, done, result)
	}
	resume := func(tree string) tea.Cmd {
		m.input.SetValue("/resume " + tree)
		return tuiPress(m, tea.KeyEnter)
	}
	_, _, oldA := open(m.Init(), a, false)
	_, _, oldB := open(resume(b.TreeID), b, false)
	next, sub, preSnapshot := open(resume(a.TreeID), a, true)
	for _, old := range []coreHistoryReply{oldA, oldB} {
		m.Update(old)
		if m.history.ready || m.history.waiting != preSnapshot.token || m.history.head != a.HeadSeq ||
			m.history.cancel == nil || !strings.Contains(tuiAllOutput(m), "A excerpt") {
			t.Fatal("A → B → A accepted an old history response")
		}
	}
	for _, change := range []func(*coreHistoryToken){
		func(q *coreHistoryToken) { q.instance = tuiRestarted },
		func(q *coreHistoryToken) { q.view.gen-- },
		func(q *coreHistoryToken) { q.view.RunID = tuiRun2 },
		func(q *coreHistoryToken) { q.run = tuiRun2 },
		func(q *coreHistoryToken) { q.head++ },
		func(q *coreHistoryToken) { q.id-- },
		func(q *coreHistoryToken) { q.dir = coreHistoryNewer },
	} {
		stale := preSnapshot
		change(&stale.token)
		m.Update(stale)
		if m.history.ready || m.history.waiting != preSnapshot.token {
			t.Fatal("different token fields did not protect the active request")
		}
	}

	if m.history.requestAnchor == (coreOutputAnchor{}) {
		t.Fatal("pending history did not record the excerpt anchor")
	}
	tuiSend(t, peer, localipc.Snapshot{SubscriptionID: sub, View: localipc.TreeView{TreeID: a.TreeID, Seq: a.HeadSeq + 80}})
	rebuild := tuiStep(t, m, next)
	m.Update(preSnapshot)
	if m.root.HeadSeq != a.HeadSeq || m.history.cancel != nil || m.history.ready || m.phase != coreRebuilding {
		t.Fatal("eviction snapshot applied its body, advanced its cursor, or left a history request alive")
	}
	if m.history.requestAnchor != (coreOutputAnchor{}) {
		t.Fatal("cancelled history retained its request anchor")
	}
	rebased := tuiRoot(tuiTreeA, tuiRun2, "running", "rebased excerpt", 88, 91)
	_, _, newPage := open(rebuild, rebased, false)
	m.Update(preSnapshot)
	m.Update(newPage)
	if len(m.history.pages) != 1 || m.history.head != 91 || m.root.HeadSeq != 91 ||
		m.stream.sub.LastApplied() != 91 || m.root.RunID != tuiRun2 || strings.Contains(tuiAllOutput(m), "A excerpt") {
		t.Fatal("history did not restart at the authoritative new head")
	}
	p := localipc.RootHistoryParams{Workspace: m.cfg.Workspace, TreeID: a.TreeID, HeadSeq: 91, BeforeSeq: new(int64(28))}
	req, done := tuiHistoryRead(t, peer, tuiPageEdge(t, m, tea.KeyPgUp), p)
	pending := tuiSendHistory(t, peer, req, done, tuiHistoryPage(p, 1, 27, false))
	m.input.SetValue("/new")
	tuiPress(m, tea.KeyEnter)
	m.Update(pending)
	if m.root.TreeID != "" || m.history.cancel != nil || len(m.history.pages) != 0 || len(m.output.blocks) != 0 {
		t.Fatal("/new did not invalidate its outstanding page")
	}
}

func TestCoreTUIRootHistoryPinnedRunAndFallback(t *testing.T) {
	t.Run("exact older run", func(t *testing.T) {
		ctx := tuiTestContext(t)
		c, peer := tuiHistoryClient(t, ctx, true)
		m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA, RunID: tuiRun1}, nil))
		work := m.Init()
		req := tuiRequest(t, peer, localipc.RootView)
		current := tuiRoot(tuiTreeA, tuiRun2, "running", "newer excerpt", 9, 10)
		tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.RootViewResult{RootView: current}})
		req = tuiRequest(t, peer, "status")
		if req.Params != (localipc.RunParams{TreeID: tuiTreeA, RunID: tuiRun1}) {
			t.Fatalf("old-run status used %+v", req.Params)
		}
		tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.StatusResult{State: "completed"}})
		stream, page := tuiHistoryCommands(t, tuiStep(t, m, work))
		sub := tuiSubscribe(t, peer, tuiTreeA, 10, 10)
		p := localipc.RootHistoryParams{Workspace: m.cfg.Workspace, TreeID: tuiTreeA, HeadSeq: 10, RunID: tuiRun1}
		req, done := tuiHistoryRead(t, peer, page, p)
		m.Update(tuiSendHistory(t, peer, req, done, tuiHistoryPage(p, 1, 8, false,
			tuiHistoryRecord(1, tuiRun1, "run.started", "", ""),
			tuiHistoryRecord(7, tuiRun1, "delta", "", "only old history"))))
		w := &tuiFeatureWire{t, m, peer, stream, sub}
		w.event(tuiDriverEvent(t, tuiTreeA, tuiRun2, 11, driver.Event{Type: "delta", Text: "newer live"}))
		if view := tuiAllOutput(m); !strings.Contains(view, "only old history") || strings.Contains(view, "newer") ||
			m.root.RunID != tuiRun1 || m.binding.runID != tuiRun2 || m.history.newer {
			t.Fatalf("pinned output mixed other runs or used H as the run endpoint: %q", view)
		}
	})

	for _, capable := range []bool{false, true} {
		t.Run(fmt.Sprintf("root_history=%t", capable), func(t *testing.T) {
			ctx := tuiTestContext(t)
			c, peer := tuiHistoryClient(t, ctx, capable)
			root := tuiRoot(tuiTreeA, tuiRun1, "running", "legacy excerpt", 1, 70)
			root.RootReply.Truncated = true
			m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, nil))
			stream := tuiReplyRoot(t, m, peer, m.Init(), root)
			var page tea.Cmd
			if capable {
				stream, page = tuiHistoryCommands(t, stream)
			}
			sub := tuiSubscribe(t, peer, tuiTreeA, 70, 70)
			if capable {
				p := localipc.RootHistoryParams{Workspace: m.cfg.Workspace, TreeID: tuiTreeA, HeadSeq: 70}
				req, done := tuiHistoryRead(t, peer, page, p)
				tuiSend(t, peer, localipc.Error{RequestID: req.RequestID, Code: "storage_error", Detail: "first history read failed"})
				m.Update(<-done)
			} else if m.historyRequestID != 0 || tuiPress(m, tea.KeyPgUp) != nil {
				t.Fatal("the old Core received a history request")
			}
			w := &tuiFeatureWire{t, m, peer, stream, sub}
			w.event(tuiDriverEvent(t, tuiTreeA, tuiRun1, 71, driver.Event{Type: "delta", Text: "live with excerpt"}))
			tuiViewContains(t, m, "legacy excerpt", "根回复节选已截断", "live with excerpt")
			if capable {
				p := localipc.RootHistoryParams{Workspace: m.cfg.Workspace, TreeID: tuiTreeA, HeadSeq: 70}
				req, done := tuiHistoryRead(t, peer, tuiPageEdge(t, m, tea.KeyPgUp), p)
				m.Update(tuiSendHistory(t, peer, req, done, tuiHistoryPage(p, 7, 70, true,
					tuiHistoryRecord(69, tuiRun1, "delta", "", "restored history"),
					tuiHistoryRecord(70, tuiRun1, "assistant_end", "", ""))))
				if view := tuiAllOutput(m); strings.Contains(view, "legacy excerpt") || strings.Count(view, "live with excerpt") != 1 {
					t.Fatalf("a retry did not replace the excerpt in place: %q", view)
				}
			}
			m.input.SetValue("/new")
			tuiPress(m, tea.KeyEnter)
			// On the old peer, even the final wire frame is only unsubscribe.
			tuiRequest(t, peer, "unsubscribe")
		})
	}
}
