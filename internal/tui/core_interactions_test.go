package tui

import (
	"context"
	"encoding/json"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

var tuiInteractionsHandshake = coreclient.Handshake{
	MinMinor: 7, MaxMinor: 7, Capabilities: []string{localipc.HumanInteractions, localipc.LatestRoot, localipc.ListRoots, localipc.RootView, "tree"},
}

func tuiInteractionClient(t *testing.T, ctx context.Context) (*coreclient.Client, net.Conn) {
	t.Helper()
	conn, peer := tuiPipe(t, ctx)
	opened := make(chan *coreclient.Client, 1)
	failed := make(chan error, 1)
	go func() {
		client, err := coreclient.Open(ctx, conn, tuiInteractionsHandshake, nil)
		opened <- client
		failed <- err
	}()
	want := localipc.Hello{Major: 1, Minor: 7, Capabilities: tuiInteractionsHandshake.Capabilities}
	if got := tuiRead(t, peer); !reflect.DeepEqual(got, want) {
		t.Fatalf("hello = %+v, want %+v", got, want)
	}
	tuiSend(t, peer, localipc.HelloAck{Major: 1, Minor: 7, Capabilities: want.Capabilities, InstanceID: tuiInstance})
	client := <-opened
	if err := <-failed; err != nil {
		t.Fatal(err)
	}
	return client, peer
}

func tuiSplitInteraction(t *testing.T, cmd tea.Cmd) (stream, detail tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected stream and detail commands")
	}
	if batch, ok := cmd().(tea.BatchMsg); ok && len(batch) == 2 {
		return batch[0], batch[1]
	}
	t.Fatal("expected exactly one active card lookup and one stream command")
	return nil, nil
}

func tuiInteractionRoot(items ...localipc.Pending) localipc.RootViewSnapshot {
	root := tuiRoot(tuiTreeA, tuiRun1, "running", "root response", 1, 9)
	root.TreeState = []localipc.TreeNode{
		{TaskID: tuiTreeA, State: "waiting"},
		{TaskID: tuiChild, ParentTaskID: tuiTreeA, State: "waiting"},
		{TaskID: tuiGrandA, ParentTaskID: tuiChild, State: "waiting"},
		{TaskID: tuiGrandB, ParentTaskID: tuiTreeA, State: "waiting"},
		{TaskID: tuiHuman, ParentTaskID: tuiTreeA, State: "waiting"},
	}
	root.Pending = items
	return root
}

func tuiInteractionDetail(p localipc.Pending) localipc.InteractionDetail {
	d := localipc.InteractionDetail{
		InteractionParams: localipc.InteractionParams{TreeID: tuiTreeA, TaskID: p.TaskID, Kind: p.Kind, ID: p.ID},
		RunID:             tuiRun1,
		Lineage:           []localipc.LineageEntry{{TaskID: tuiTreeA, AdmissionSeq: 1}},
	}
	switch p.TaskID {
	case tuiGrandA:
		d.Lineage = append(d.Lineage, localipc.LineageEntry{TaskID: tuiChild, AdmissionSeq: 2})
		d.Lineage = append(d.Lineage, localipc.LineageEntry{TaskID: tuiGrandA, AdmissionSeq: 3})
	case tuiGrandB:
		d.Lineage = append(d.Lineage, localipc.LineageEntry{TaskID: tuiGrandB, AdmissionSeq: 4})
	case tuiHuman:
		d.Lineage = append(d.Lineage, localipc.LineageEntry{TaskID: tuiHuman, AdmissionSeq: 5})
	}
	if p.Kind == localipc.ApprovalKind {
		d.Summary = "Permit this operation?"
		d.Effects = new(uint8(driver.FileWrite | driver.Shell))
	} else {
		d.Question = "Choose an answer"
		d.Multiple = new(false)
	}
	return d
}

func tuiInteractionReply(t *testing.T, peer net.Conn, cmd tea.Cmd, want localipc.InteractionParams, detail localipc.InteractionDetail) tea.Msg {
	t.Helper()
	if cmd == nil {
		t.Fatal("detail query was not scheduled")
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	// Public ReadFrame leaves get_interaction query fields deferred.
	req := tuiRequest(t, peer, localipc.GetInteraction)
	raw, err := json.Marshal(req.Params)
	if err != nil {
		t.Fatal(err)
	}
	var params localipc.InteractionParams
	if err := json.Unmarshal(raw, &params); err != nil || params != want {
		t.Fatalf("get_interaction params = %+v, want %+v (%v)", params, want, err)
	}
	tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.InteractionResult{Interaction: detail}})
	return <-done
}

func tuiInteractionEvent(t *testing.T, peer net.Conn, sub string, seq int64, kind string, p localipc.Pending) {
	t.Helper()
	d := tuiInteractionDetail(p)
	tuiSend(t, peer, localipc.Event{SubscriptionID: sub, Event: tuiTaskEvent(t, seq, kind, coreEventData{
		TaskID: p.TaskID, Kind: p.Kind, ID: p.ID, Lineage: d.Lineage,
	})})
}

func TestCoreTUIInteractionQueuePreservesFocusAndDraft(t *testing.T) {
	first := localipc.Pending{TaskID: tuiGrandA, Kind: localipc.QuestionKind, ID: "9"}
	second := localipc.Pending{TaskID: tuiGrandB, Kind: localipc.QuestionKind, ID: "10"}
	third := localipc.Pending{TaskID: tuiHuman, Kind: localipc.QuestionKind, ID: "11"}
	root := tuiInteractionRoot(first)
	ctx := tuiTestContext(t)
	c, peer := tuiInteractionClient(t, ctx)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, nil))
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 28})
	draft := "首行草稿\n保留第二行"
	m.draftKey = tuiTreeA
	m.input.SetValue(draft)
	m.input.CursorUp()
	m.input.SetCursorColumn(2)
	chatCursor := *m.input.Cursor()
	next := tuiReplyRoot(t, m, peer, m.Init(), root)
	sub := tuiSubscribe(t, peer, tuiTreeA, 9, 9)
	tuiInteractionEvent(t, peer, sub, 10, "interaction.requested", second)
	next = tuiStep(t, m, next)
	if next == nil {
		t.Fatalf("first event stopped the stream: %s", m.notice)
	}
	tuiInteractionEvent(t, peer, sub, 11, "interaction.requested", third)
	next = tuiStep(t, m, next)
	tuiInteractionEvent(t, peer, sub, 12, "interaction.requested", second)
	next = tuiStep(t, m, next)
	if m.hasPanel() || !slices.Equal(m.root.Pending, []localipc.Pending{first, second, third}) {
		t.Fatalf("a draft was covered or queue reordered: %+v", m.root.Pending)
	}
	tuiViewContains(t, m, "待项 3")
	late := tuiInteractionReply(t, peer, tuiPress(m, tea.KeyF6), tuiInteractionDetail(first).InteractionParams, tuiInteractionDetail(first))
	secondDetail := tuiInteractionDetail(second)
	secondDetail.Question = "Second question"
	m.Update(tuiInteractionReply(t, peer, tuiPress(m, tea.KeyRight), secondDetail.InteractionParams, secondDetail))
	m.Update(late)
	tuiViewContains(t, m, "2/3 · 提问", "aaaaaaaa → eeeeeeee", "Second question")
	m.Update(tea.PasteMsg{Content: "  second manual answer  "})
	thirdDetail := tuiInteractionDetail(third)
	thirdDetail.Question, thirdDetail.Multiple, thirdDetail.Options = "Third question", new(true), []string{"first option", "second option"}
	m.Update(tuiInteractionReply(t, peer, tuiPress(m, tea.KeyRight), thirdDetail.InteractionParams, thirdDetail))
	tuiPress(m, tea.KeySpace)
	tuiPress(m, tea.KeyDown)
	tuiPress(m, tea.KeyDown)
	m.Update(tea.PasteMsg{Content: "third manual"})
	if tuiPress(m, tea.KeyRight) != nil || m.currentInteraction().key.Pending != third {
		t.Fatal("right endpoint changed card or sent a request")
	}
	if tuiPress(m, tea.KeyEscape) != nil || m.hasPanel() || m.input.Value() != draft || *m.input.Cursor() != chatCursor || m.confirm.gen != 0 {
		t.Fatal("Esc affected the chat contents, cursor, or cancel confirmation")
	}
	if tuiPress(m, tea.KeyF6) != nil {
		t.Fatal("reopening an active, cached card queried again")
	}
	card := m.currentInteraction()
	if card.key.Pending != third || !card.selected[0] || !card.manuallyFocused() || card.editor.text != "third manual" {
		t.Fatal("reopening lost per-card selection, editor or focus")
	}
	tuiPress(m, tea.KeyLeft)
	write := tuiPress(m, tea.KeyEnter)
	req := tuiRequest(t, peer, "answer_question")
	want := localipc.QuestionParams{TreeID: tuiTreeA, TaskID: second.TaskID, QuestionID: "10", Answer: "  second manual answer  "}
	if req.Params != want || tuiPress(m, tea.KeyEnter) != nil {
		t.Fatalf("second answer = %+v, want %+v and no repeat", req.Params, want)
	}
	tuiInteractionEvent(t, peer, sub, 13, "interaction.answered", second)
	next = tuiStep(t, m, next)
	tuiInteractionEvent(t, peer, sub, 14, "interaction.answered", first)
	next = tuiStep(t, m, next)
	tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.Empty{}})
	if tuiStep(t, m, write) != nil || m.currentInteraction() != card || !slices.Equal(m.root.Pending, []localipc.Pending{third}) {
		t.Fatal("answer receipt or an earlier removal displaced the focused third card")
	}
	tuiViewContains(t, m, "1/1 · 提问", "Third question")
	if tuiPress(m, tea.KeyF5) != nil || m.panelMode != coreTasksPanel || tuiToggleSessions(m) == nil || m.sessions == nil ||
		tuiPress(m, tea.KeyF6) != nil || m.sessions != nil || m.panelMode != coreInteractionPanel {
		t.Fatal("F6, F5 and Ctrl+S did not share one panel")
	}
	tuiPress(m, tea.KeyEscape)
	if m.input.Value() != draft || *m.input.Cursor() != chatCursor || m.confirm.gen != 0 || m.work != nil {
		t.Fatal("interaction panel operations wrote a chat turn, cancellation or answer")
	}
}

func TestCoreTUIInteractionRepeatedEnterCannotApproveNextCard(t *testing.T) {
	ctx := tuiTestContext(t)
	client, peer := tuiInteractionClient(t, ctx)
	m := tuiTestModel(t, ctx, tuiConfig(t, client, CoreTarget{TreeID: tuiTreeA}, nil))
	if !m.View().KeyboardEnhancements.ReportEventTypes {
		t.Fatal("Core TUI did not request repeat key events")
	}
	first := localipc.Pending{TaskID: tuiGrandA, Kind: localipc.ApprovalKind, ID: "9"}
	second := localipc.Pending{TaskID: tuiGrandB, Kind: localipc.ApprovalKind, ID: "10"}
	root := tuiInteractionRoot(first, second)
	root.HeadSeq = 10
	stream, ask := tuiSplitInteraction(t, tuiReplyRoot(t, m, peer, m.Init(), root))
	sub := tuiSubscribe(t, peer, root.TreeID, 10, 10)
	firstDetail, secondDetail := tuiInteractionDetail(first), tuiInteractionDetail(second)
	m.Update(tuiInteractionReply(t, peer, ask, firstDetail.InteractionParams, firstDetail))
	m.Update(tuiInteractionReply(t, peer, tuiPress(m, tea.KeyRight), secondDetail.InteractionParams, secondDetail))
	if _, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyUp, IsRepeat: true}); cmd != nil || m.currentInteraction().choice != -1 {
		t.Fatal("repeated Up selected an approval decision")
	}
	tuiPress(m, tea.KeyUp)
	secondCard := m.currentInteraction()
	tuiPress(m, tea.KeyLeft)
	tuiPress(m, tea.KeyDown)
	write := tuiPress(m, tea.KeyEnter)
	req := tuiRequest(t, peer, "answer_approval")
	if want := (localipc.ApprovalParams{TreeID: root.TreeID, TaskID: first.TaskID, ApprovalID: first.ID, Decision: "deny"}); req.Params != want {
		t.Fatalf("first approval = %+v, want %+v", req.Params, want)
	}
	tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.Empty{}})
	tuiStep(t, m, write)
	tuiInteractionEvent(t, peer, sub, 11, "interaction.answered", first)
	tuiStep(t, m, stream)
	if _, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter, IsRepeat: true}); cmd != nil || m.work != nil ||
		m.currentInteraction() != secondCard || secondCard.choice != 0 || secondCard.submitted || !slices.Equal(m.root.Pending, []localipc.Pending{second}) {
		t.Fatal("repeated Enter submitted or displaced the next, preselected card")
	}
	// The next wire request after the repeat is read-only.
	turn := m.turnView().RunParams
	checked := make(chan error, 1)
	go func() {
		_, _, err := client.Status(ctx, turn)
		checked <- err
	}()
	status := tuiRequest(t, peer, "status")
	tuiSend(t, peer, localipc.Result{RequestID: status.RequestID, Value: localipc.StatusResult{State: "running"}})
	if err := <-checked; err != nil {
		t.Fatal(err)
	}
	m.Update(tea.KeyReleaseMsg{Code: tea.KeyEnter})
	write = tuiPress(m, tea.KeyEnter)
	req = tuiRequest(t, peer, "answer_approval")
	if want := (localipc.ApprovalParams{TreeID: root.TreeID, TaskID: second.TaskID, ApprovalID: second.ID, Decision: "allow"}); req.Params != want {
		t.Fatalf("second approval = %+v, want %+v", req.Params, want)
	}
	tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.Empty{}})
	tuiStep(t, m, write)
}

func TestCoreTUIInteractionRequiresCapabilityAndIdleFocus(t *testing.T) {
	p := localipc.Pending{TaskID: tuiTreeA, Kind: localipc.ApprovalKind, ID: "9"}
	t.Run("capability absent", func(t *testing.T) {
		w := tuiOpenFeatureView(t, tuiInteractionRoot(p), 80, 27)
		if tuiPress(w.m, tea.KeyF6) != nil || tuiPress(w.m, tea.KeyEnter) != nil || w.m.hasPanel() {
			t.Fatal("unsupported interaction opened a panel or scheduled an IPC command")
		}
		tuiViewContains(t, w.m, "unsupported_command", "待项 1")
		tuiSend(t, w.peer, localipc.Event{SubscriptionID: w.sub, Event: tuiTaskEvent(t, 10, "run.finished", coreEventData{State: "completed"})})
		_ = tuiStep(t, w.m, w.next)
		w.m.input.SetValue("chat")
		write := tuiPress(w.m, tea.KeyEnter)
		req := tuiRequest(t, w.peer, "start_turn")
		tuiSend(t, w.peer, localipc.Error{RequestID: req.RequestID, Code: "busy"})
		tuiStep(t, w.m, write)
	})
	t.Run("other panels and escape", func(t *testing.T) {
		ctx := tuiTestContext(t)
		c, peer := tuiInteractionClient(t, ctx)
		m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, nil))
		next := tuiReplyRoot(t, m, peer, m.Init(), tuiInteractionRoot())
		sub := tuiSubscribe(t, peer, tuiTreeA, 9, 9)
		tuiOutputKey(m)
		tuiInteractionEvent(t, peer, sub, 10, "interaction.requested", p)
		next = tuiStep(t, m, next)
		if m.panelMode != coreOutputPanel || tuiPress(m, tea.KeyEscape) != nil || m.hasPanel() {
			t.Fatal("pending item stole the output browser or reopened after closing it")
		}
		detail := tuiInteractionDetail(p)
		m.Update(tuiInteractionReply(t, peer, tuiPress(m, tea.KeyF6), detail.InteractionParams, detail))
		tuiPress(m, tea.KeyEscape)
		p2 := localipc.Pending{TaskID: tuiHuman, Kind: localipc.ApprovalKind, ID: "11"}
		tuiInteractionEvent(t, peer, sub, 11, "interaction.requested", p2)
		_ = tuiStep(t, m, next)
		if m.hasPanel() || strings.Contains(ansi.Strip(m.View().Content), detail.Summary) {
			t.Fatal("a later pending item reopened an Esc-hidden panel")
		}
		tuiViewContains(t, m, "待项 2")
	})
}

func TestCoreTUIInteractionDecisionsAndExactAnswers(t *testing.T) {
	exact := strings.Repeat("界", 2730) + "é"
	for _, tc := range []struct {
		name     string
		kind     string
		options  []string
		multiple bool
		keys     []rune
		manual   string
		over     bool
		want     string
	}{
		{name: "allow", kind: localipc.ApprovalKind, keys: []rune{tea.KeyUp}, want: "allow"},
		{name: "deny", kind: localipc.ApprovalKind, keys: []rune{tea.KeyDown}, want: "deny"},
		{name: "free text", kind: localipc.QuestionKind, manual: "  保留\r\n第二行\t\uFFFD  ", want: "  保留\r\n第二行\t\uFFFD   "},
		{name: "single label", kind: localipc.QuestionKind, options: []string{"first", "second"}, keys: []rune{tea.KeyDown}, want: "second"},
		{name: "manual before option", kind: localipc.QuestionKind, options: []string{"listed"}, keys: []rune{tea.KeyDown}, manual: "  手输  ", want: "  手输   "},
		{name: "multi preserves labels and order", kind: localipc.QuestionKind, options: []string{"甲; 乙", "丙", "丁"}, multiple: true,
			keys: []rune{tea.KeyDown, tea.KeySpace, tea.KeyUp, tea.KeySpace}, want: "甲; 乙; 丙"},
		{name: "byte limit", kind: localipc.QuestionKind, manual: exact, want: exact},
		{name: "over byte limit", kind: localipc.QuestionKind, manual: exact + "界", over: true, want: exact},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := localipc.Pending{TaskID: tuiGrandA, Kind: tc.kind, ID: "9"}
			ctx := tuiTestContext(t)
			client, peer := tuiInteractionClient(t, ctx)
			m := tuiTestModel(t, ctx, tuiConfig(t, client, CoreTarget{TreeID: tuiTreeA}, nil))
			next, ask := tuiSplitInteraction(t, tuiReplyRoot(t, m, peer, m.Init(), tuiInteractionRoot(p)))
			sub := tuiSubscribe(t, peer, tuiTreeA, 9, 9)
			detail := tuiInteractionDetail(p)
			if tc.kind == localipc.QuestionKind {
				detail.Options, detail.Multiple = tc.options, &tc.multiple
			}
			m.Update(tuiInteractionReply(t, peer, ask, detail.InteractionParams, detail))
			tuiViewContains(t, m, "1/1 ·", "aaaaaaaa → cccccccc → dddddddd")
			if tc.kind == localipc.ApprovalKind {
				tuiViewContains(t, m, detail.Summary, "写入文件", "执行命令")
				if tuiPress(m, tea.KeyEnter) != nil || m.work != nil {
					t.Fatal("Enter without a decision started an approval write")
				}
				tuiViewContains(t, m, "请先选择允许或拒绝")
			} else {
				tuiViewContains(t, m, detail.Question)
				if len(tc.options) == 0 && (tuiPress(m, tea.KeyEnter) != nil || m.work != nil) {
					t.Fatal("empty answer started a write")
				}
			}
			for _, code := range tc.keys {
				if tuiPress(m, code) != nil {
					t.Fatalf("key %v started an IPC command", code)
				}
			}
			if tc.manual != "" {
				m.Update(tea.PasteMsg{Content: tc.manual})
				if len(tc.manual) < coreAnswerLimit {
					tuiPress(m, tea.KeySpace)
				}
				if len(tc.options) != 0 {
					tuiPress(m, tea.KeyUp) // Manual text takes priority even after moving back to a listed option.
				}
			}
			if tc.over {
				card := m.currentInteraction()
				if tuiPress(m, tea.KeyEnter) != nil || m.work != nil || m.currentInteraction() != card || card.editor.text != tc.manual {
					t.Fatal("oversized answer was sent, truncated, or removed")
				}
				tuiViewContains(t, m, "8192 字节")
				tuiPress(m, tea.KeyBackspace)
			}
			write := tuiPress(m, tea.KeyEnter)
			var method string
			var want any
			if tc.kind == localipc.ApprovalKind {
				method = "answer_approval"
				want = localipc.ApprovalParams{TreeID: tuiTreeA, TaskID: p.TaskID, ApprovalID: p.ID, Decision: tc.want}
			} else {
				method = "answer_question"
				want = localipc.QuestionParams{TreeID: tuiTreeA, TaskID: p.TaskID, QuestionID: p.ID, Answer: tc.want}
			}
			req := tuiRequest(t, peer, method)
			if req.Params != want {
				t.Fatalf("%s params = %+v, want %+v", method, req.Params, want)
			}
			tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.Empty{}})
			_ = tuiStep(t, m, write)
			if len(m.root.Pending) != 1 || tuiPress(m, tea.KeyEnter) != nil || m.work != nil {
				t.Fatal("success receipt removed the card or allowed another write")
			}
			tuiInteractionEvent(t, peer, sub, 10, "interaction.answered", p)
			_ = tuiStep(t, m, next)
			if len(m.root.Pending) != 0 || m.hasPanel() {
				t.Fatal("answered card did not close on its committed event")
			}
		})
	}
}

func TestCoreTUIInteractionRejectsMismatchedDetailAndKeepsRejectedEdits(t *testing.T) {
	p := localipc.Pending{TaskID: tuiGrandA, Kind: localipc.ApprovalKind, ID: "9"}
	ctx := tuiTestContext(t)
	client, peer := tuiInteractionClient(t, ctx)
	m := tuiTestModel(t, ctx, tuiConfig(t, client, CoreTarget{TreeID: tuiTreeA}, nil))
	_, ask := tuiSplitInteraction(t, tuiReplyRoot(t, m, peer, m.Init(), tuiInteractionRoot(p)))
	tuiSubscribe(t, peer, tuiTreeA, 9, 9)
	m.tasks.admitted[2], m.tasks.admitted[3] = tuiChild, tuiGrandA
	valid := tuiInteractionDetail(p)
	for _, change := range []func(*localipc.InteractionDetail){
		func(d *localipc.InteractionDetail) { d.ID = "8" },
		func(d *localipc.InteractionDetail) { d.RunID = tuiRun2 },
		func(d *localipc.InteractionDetail) { d.Lineage[0].AdmissionSeq = 2 },
		func(d *localipc.InteractionDetail) { d.Lineage[1].TaskID = tuiGrandB },
		func(d *localipc.InteractionDetail) { d.Lineage[2].AdmissionSeq = 4 },
	} {
		bad := tuiInteractionDetail(p)
		bad.Summary = "do not reveal the mismatched summary"
		change(&bad)
		m.Update(tuiInteractionReply(t, peer, ask, valid.InteractionParams, bad))
		card := m.currentInteraction()
		if card.detail != nil || tuiPress(m, tea.KeyUp) != nil || tuiPress(m, tea.KeyEnter) != nil ||
			strings.Contains(ansi.Strip(m.View().Content), bad.Summary) {
			t.Fatal("mismatched detail was shown or enabled a write")
		}
		tuiPress(m, tea.KeyEscape)
		ask = tuiPress(m, tea.KeyF6)
	}
	m.Update(tuiInteractionReply(t, peer, ask, valid.InteractionParams, valid))
	tuiPress(m, tea.KeyUp)
	write := tuiPress(m, tea.KeyEnter)
	req := tuiRequest(t, peer, "answer_approval")
	tuiSend(t, peer, localipc.Error{RequestID: req.RequestID, Code: "invalid_decision"})
	_ = tuiStep(t, m, write)
	if card := m.currentInteraction(); card == nil || card.choice != 0 || card.submitted {
		t.Fatal("validation rejection lost the card or its selection")
	}
	tuiViewContains(t, m, "invalid_decision")
	tuiPress(m, tea.KeyDown)
	write = tuiPress(m, tea.KeyEnter)
	retry := tuiRequest(t, peer, "answer_approval")
	if retry.RequestID == req.RequestID || retry.Params.(localipc.ApprovalParams).Decision != "deny" {
		t.Fatal("a corrected decision did not start a new explicit submission")
	}
	tuiSend(t, peer, localipc.Result{RequestID: retry.RequestID, Value: localipc.Empty{}})
	_ = tuiStep(t, m, write)
}
