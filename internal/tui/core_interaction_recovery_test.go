package tui

import (
	"context"
	"errors"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

type tuiInteractionHost struct {
	*tuiHost
	other   localipc.RootViewSnapshot
	list    localipc.ListRootsResult
	details map[localipc.InteractionParams]localipc.InteractionDetail
	answer  func(localipc.QuestionParams) error
}

func (h *tuiInteractionHost) RootView(params localipc.RootViewParams) (localipc.RootViewResult, error) {
	if params.TreeID == h.other.TreeID {
		return localipc.RootViewResult{RootView: h.other}, nil
	}
	return h.tuiHost.RootView(params)
}

func (h *tuiInteractionHost) ListRoots(context.Context, localipc.ListRootsParams) (localipc.ListRootsResult, error) {
	return h.list, nil
}

func (h *tuiInteractionHost) GetInteraction(params localipc.InteractionParams) (localipc.InteractionResult, error) {
	if detail, exists := h.details[params]; exists {
		return localipc.InteractionResult{Interaction: detail}, nil
	}
	return localipc.InteractionResult{}, localipc.CommandError("interaction_not_pending")
}

func (h *tuiInteractionHost) AnswerQuestion(params localipc.QuestionParams) error {
	return h.answer(params)
}

func tuiInteractionServer(t *testing.T, instance string, host *tuiInteractionHost) *localipc.Server {
	t.Helper()
	s, err := localipc.NewServer(instance, tuiInteractionsHandshake.Capabilities, host)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func tuiOpenInteractionServer(t *testing.T, ctx context.Context, conn net.Conn, redial coreclient.Redial) *coreclient.Client {
	t.Helper()
	c, err := coreclient.Open(ctx, conn, tuiInteractionsHandshake, redial)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func tuiSubmitQuestion(t *testing.T, m *coreModel, reqs <-chan localipc.Request) (tea.Cmd, tea.Cmd, localipc.Request) {
	t.Helper()
	stream, ask := tuiSplitInteraction(t, tuiStep(t, m, m.Init()))
	tuiRecorded(t, m.ctx, reqs, localipc.RootView)
	tuiRecorded(t, m.ctx, reqs, "subscribe")
	tuiStep(t, m, ask)
	tuiRecorded(t, m.ctx, reqs, localipc.GetInteraction)
	m.Update(tea.PasteMsg{Content: "frozen answer"})
	write := tuiPress(m, tea.KeyEnter)
	return stream, write, tuiRecorded(t, m.ctx, reqs, "answer_question")
}

func TestCoreTUIInteractionCompetingEndpointAndExpiry(t *testing.T) {
	ctx := tuiTestContext(t)
	contested := localipc.Pending{TaskID: tuiGrandA, Kind: localipc.QuestionKind, ID: "9"}
	expiring := localipc.Pending{TaskID: tuiGrandB, Kind: localipc.QuestionKind, ID: "10"}
	root := tuiInteractionRoot(contested, expiring)
	root.HeadSeq = 10
	reached, externalWon := make(chan struct{}), make(chan struct{})
	var wins atomic.Int32
	var expired atomic.Bool
	h := &tuiInteractionHost{
		tuiHost: &tuiHost{root: root},
		details: make(map[localipc.InteractionParams]localipc.InteractionDetail),
		answer: func(p localipc.QuestionParams) error {
			switch {
			case p.QuestionID == expiring.ID && expired.Load():
				return localipc.CommandError("interaction_not_pending")
			case p.QuestionID == contested.ID && p.Answer == "from tui":
				close(reached)
				select {
				case <-externalWon:
					return localipc.CommandError("interaction_not_pending")
				case <-ctx.Done():
					return ctx.Err()
				}
			case p.QuestionID == contested.ID && p.Answer == "from other client":
				wins.Add(1)
				close(externalWon)
				return nil
			default:
				return localipc.CommandError("invalid_answer")
			}
		},
	}
	for _, p := range root.Pending {
		d := tuiInteractionDetail(p)
		h.details[d.InteractionParams] = d
	}
	server := tuiInteractionServer(t, tuiInstance, h)
	tuiSeed(t, server, tuiTreeA, 10)
	reqs := make(chan localipc.Request, 16)
	client := tuiOpenInteractionServer(t, ctx, tuiServePipe(t, ctx, server, reqs, ""), nil)
	other := tuiOpenInteractionServer(t, ctx, tuiServePipe(t, ctx, server, nil, ""), nil)
	m := tuiTestModel(t, ctx, tuiConfig(t, client, CoreTarget{TreeID: tuiTreeA}, nil))
	next, ask := tuiSplitInteraction(t, tuiStep(t, m, m.Init()))
	tuiRecorded(t, ctx, reqs, localipc.RootView)
	tuiRecorded(t, ctx, reqs, "subscribe")
	_ = tuiStep(t, m, ask)
	tuiRecorded(t, ctx, reqs, localipc.GetInteraction)
	// Hold a root_view that started before either rejection.
	m.treeSync.needed = true
	staleView := m.checkTree()()
	tuiRecorded(t, ctx, reqs, localipc.RootView)
	m.Update(tea.PasteMsg{Content: "from tui"})
	write := tuiPress(m, tea.KeyEnter)
	tuiRecorded(t, ctx, reqs, "answer_question")
	select {
	case <-reached:
	case <-ctx.Done():
		t.Fatal("TUI answer did not reach the host")
	}
	if _, err := other.AnswerQuestion(ctx, localipc.QuestionParams{TreeID: tuiTreeA, TaskID: contested.TaskID, QuestionID: contested.ID, Answer: "from other client"}); err != nil {
		t.Fatal(err)
	}
	ask = tuiStep(t, m, write)
	if !slices.Equal(m.root.Pending, []localipc.Pending{expiring}) || wins.Load() != 1 {
		t.Fatal("competing write did not retire just the losing card")
	}
	_ = tuiStep(t, m, ask)
	tuiRecorded(t, ctx, reqs, localipc.GetInteraction)
	tuiViewContains(t, m, "该项已失效")
	expired.Store(true)
	m.Update(tea.PasteMsg{Content: "after expiry"})
	write = tuiPress(m, tea.KeyEnter)
	tuiRecorded(t, ctx, reqs, "answer_question")
	_ = tuiStep(t, m, write)
	if _, cmd := m.Update(staleView); cmd != nil || len(m.root.Pending) != 0 || m.hasPanel() || wins.Load() != 1 {
		t.Fatal("late calibration resurrected an externally answered or expired card")
	}
	row := coreEventData{TaskID: contested.TaskID, Kind: contested.Kind, ID: contested.ID}
	tuiPublish(t, server, tuiTaskEvent(t, 11, "interaction.answered", row))
	_ = tuiStep(t, m, next)
	if len(m.root.Pending) != 0 {
		t.Fatal("late committed answer restored a consumed item")
	}
}

func TestCoreTUIInteractionSubtreeCancelAndTerminal(t *testing.T) {
	grandchild := localipc.Pending{TaskID: tuiGrandA, Kind: localipc.QuestionKind, ID: "9"}
	sibling := localipc.Pending{TaskID: tuiHuman, Kind: localipc.ApprovalKind, ID: "10"}
	expired := localipc.Pending{TaskID: tuiGrandB, Kind: localipc.QuestionKind, ID: "11"}
	root := tuiInteractionRoot(grandchild, sibling, expired)
	root.HeadSeq = 11
	ctx := tuiTestContext(t)
	c, peer := tuiInteractionClient(t, ctx)
	m := tuiTestModel(t, ctx, tuiConfig(t, c, CoreTarget{TreeID: tuiTreeA}, nil))
	next, ask := tuiSplitInteraction(t, tuiReplyRoot(t, m, peer, m.Init(), root))
	sub := tuiSubscribe(t, peer, tuiTreeA, 11, 11)
	d := tuiInteractionDetail(grandchild)
	stale := tuiInteractionReply(t, peer, ask, d.InteractionParams, d)
	tuiSend(t, peer, localipc.Event{SubscriptionID: sub, Event: tuiTaskEvent(t, 12, "task.cancel_requested", coreEventData{TaskID: tuiChild})})
	next, ask = tuiSplitInteraction(t, tuiStep(t, m, next))
	if m.root.TreeState[m.tasks.index[tuiGrandA]].State != "waiting" || !slices.Equal(m.root.Pending, []localipc.Pending{sibling, expired}) {
		t.Fatalf("cancel removed a healthy sibling or set terminal early: %+v", m.root)
	}
	m.Update(stale)
	if card := m.currentInteraction(); card.key.Pending != sibling || card.detail != nil {
		t.Fatal("a detail from the cancelled subtree replaced the healthy card")
	}
	healthy := tuiInteractionDetail(sibling)
	m.Update(tuiInteractionReply(t, peer, ask, healthy.InteractionParams, healthy))
	tuiSend(t, peer, localipc.Event{SubscriptionID: sub, Event: tuiTaskEvent(t, 13, "driver.event", coreEventData{
		AdmissionSeq: 3, Event: driver.Event{Type: "task_end", TaskID: tuiGrandA, State: driver.TaskCancelled},
	})})
	next = tuiStep(t, m, next)
	if m.root.TreeState[m.tasks.index[tuiGrandA]].State != "cancelled" {
		t.Fatal("real task terminal state was lost")
	}
	ask = tuiPress(m, tea.KeyRight)
	done := make(chan tea.Msg, 1)
	go func() { done <- ask() }()
	req := tuiRequest(t, peer, localipc.GetInteraction)
	tuiSend(t, peer, localipc.Error{RequestID: req.RequestID, Code: "interaction_not_pending"})
	m.Update(<-done)
	if m.currentInteraction().key.Pending != sibling || !slices.Equal(m.root.Pending, []localipc.Pending{sibling}) {
		t.Fatal("detail expiry removed more than the exact card or missed the previous focus")
	}
	tuiPress(m, tea.KeyUp)
	write := tuiPress(m, tea.KeyEnter)
	answer := tuiRequest(t, peer, "answer_approval")
	if answer.Params != (localipc.ApprovalParams{TreeID: tuiTreeA, TaskID: tuiHuman, ApprovalID: sibling.ID, Decision: "allow"}) {
		t.Fatalf("healthy answer = %+v", answer)
	}
	tuiSend(t, peer, localipc.Result{RequestID: answer.RequestID, Value: localipc.Empty{}})
	_ = tuiStep(t, m, write)
	tuiSend(t, peer, localipc.Event{SubscriptionID: sub, Event: tuiTaskEvent(t, 14, "run.finished", coreEventData{State: "cancelled"})})
	_ = tuiStep(t, m, next)
	if len(m.root.Pending) != 0 || m.hasPanel() || m.root.State != "cancelled" {
		t.Fatal("run finished with stale pending items")
	}
}

func TestCoreTUIInteractionRecoversReceiptOnTheCurrentTree(t *testing.T) {
	for _, changed := range []bool{false, true} {
		name := "same instance after switching trees"
		if changed {
			name = "changed instance"
		}
		t.Run(name, func(t *testing.T) {
			ctx := tuiTestContext(t)
			p := localipc.Pending{TaskID: tuiGrandA, Kind: localipc.QuestionKind, ID: "9"}
			root := tuiInteractionRoot(p)
			other := tuiRoot(tuiTreeB, tuiRun2, "running", "other tree", 1, 5)
			d := tuiInteractionDetail(p)
			allowAnswer := make(chan struct{})
			var writes, dials atomic.Int32
			h := &tuiInteractionHost{
				tuiHost: &tuiHost{root: root}, other: other,
				details: map[localipc.InteractionParams]localipc.InteractionDetail{d.InteractionParams: d},
				answer: func(p localipc.QuestionParams) error {
					writes.Add(1)
					select {
					case <-allowAnswer:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				},
			}
			server := tuiInteractionServer(t, tuiInstance, h)
			tuiSeed(t, server, root.TreeID, 9)
			tuiSeed(t, server, other.TreeID, 5)
			nextServer := server
			if changed {
				nextServer = tuiInteractionServer(t, tuiRestarted, h)
			}
			previousReqs, nextReqs := make(chan localipc.Request, 20), make(chan localipc.Request, 20)
			recoveryConn := tuiServePipe(t, ctx, nextServer, nextReqs, "")
			dialing, release := make(chan struct{}), make(chan struct{})
			redial := func(ctx context.Context) (net.Conn, error) {
				if dials.Add(1) != 1 {
					return nil, errors.New("unexpected second redial")
				}
				close(dialing)
				select {
				case <-release:
					return recoveryConn, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			client := tuiOpenInteractionServer(t, ctx, tuiServePipe(t, ctx, server, previousReqs, "answer_question"), redial)
			m := tuiTestModel(t, ctx, tuiConfig(t, client, CoreTarget{TreeID: root.TreeID}, redial))
			next, ask := tuiSplitInteraction(t, tuiStep(t, m, m.Init()))
			tuiRecorded(t, ctx, previousReqs, localipc.RootView)
			tuiRecorded(t, ctx, previousReqs, "subscribe")
			_ = tuiStep(t, m, ask)
			tuiRecorded(t, ctx, previousReqs, localipc.GetInteraction)
			m.Update(tea.PasteMsg{Content: "frozen answer"})
			write := tuiPress(m, tea.KeyEnter)
			initial := tuiRecorded(t, ctx, previousReqs, "answer_question")
			if tuiPress(m, tea.KeyEnter) != nil {
				t.Fatal("a duplicate Enter started another write")
			}
			if !changed {
				tuiPress(m, tea.KeyEscape)
				m.input.SetValue("/resume " + tuiTreeB)
				open := tuiPress(m, tea.KeyEnter)
				tuiRecorded(t, ctx, previousReqs, localipc.RootView)
				next = tuiStep(t, m, open)
				tuiRecorded(t, ctx, previousReqs, "subscribe")
				tuiPublish(t, server, tuiDriverEvent(t, tuiTreeB, tuiRun2, 6, driver.Event{Type: "delta", Text: " current"}))
				next = tuiStep(t, m, next)
				if m.root.TreeID != tuiTreeB || m.root.HeadSeq != 6 {
					t.Fatalf("the second tree was not live during the first tree's write: %+v", m.root)
				}
			}
			close(allowAnswer)
			select {
			case <-dialing:
			case <-ctx.Done():
				t.Fatal("the dropped receipt did not start recovery")
			}
			if tuiStep(t, m, next) != nil || m.phase != coreReconnecting || dials.Load() != 1 {
				t.Fatal("the read side did not wait for the in-flight answer recovery")
			}
			close(release)
			next = tuiStep(t, m, write)
			if writes.Load() != 1 || dials.Load() != 1 {
				t.Fatalf("write executed %d times and redial ran %d times", writes.Load(), dials.Load())
			}
			if changed {
				tuiViewContains(t, m, "run_unresolved", "应答结果未知")
				if m.client != client || next != nil || tuiPress(m, tea.KeyEnter) != nil || m.work != nil {
					t.Fatal("unknown answer changed clients or enabled a second submission")
				}
				select {
				case req := <-nextReqs:
					t.Fatalf("a business frame was sent to the new instance: %+v", req)
				default:
				}
				return
			}
			if replayed := tuiRecorded(t, ctx, nextReqs, "answer_question"); replayed != initial {
				t.Fatalf("receipt retrieval changed ID or params: %+v vs %+v", replayed, initial)
			}
			resumed := tuiRecorded(t, ctx, nextReqs, "subscribe")
			if resumed.Params != (localipc.SubscribeParams{TreeID: tuiTreeB, AfterSeq: 6}) || m.client == client || len(m.root.Pending) != 0 {
				t.Fatalf("answer recovery subscribed away from current applied cursor: %+v", resumed)
			}
			tuiPublish(t, server, tuiDriverEvent(t, tuiTreeB, tuiRun2, 7, driver.Event{Type: "delta", Text: " view"}))
			_ = tuiStep(t, m, next)
			if m.root.TreeID != tuiTreeB || m.root.HeadSeq != 7 || m.root.RootReply.Text != "other tree current view" {
				t.Fatalf("recovered client did not follow the current tree: %+v", m.root)
			}
		})
	}
}

func TestCoreTUIInteractionExplicitReopenAfterUnknownAnswer(t *testing.T) {
	for _, picker := range []bool{false, true} {
		name := "/resume exact turn"
		if picker {
			name = "Ctrl+S picker"
		}
		t.Run(name, func(t *testing.T) {
			ctx := tuiTestContext(t)
			p := localipc.Pending{TaskID: tuiGrandA, Kind: localipc.QuestionKind, ID: "9"}
			root := tuiInteractionRoot(p)
			d := tuiInteractionDetail(p)
			var dials, answers atomic.Int32
			answer := func(localipc.QuestionParams) error {
				answers.Add(1)
				return nil
			}
			oldHost := &tuiInteractionHost{
				tuiHost: &tuiHost{root: root},
				details: map[localipc.InteractionParams]localipc.InteractionDetail{d.InteractionParams: d},
				answer:  answer,
			}
			checked := tuiRoot(root.TreeID, root.RunID, "completed", "verified response", 1, 11)
			newHost := &tuiInteractionHost{
				tuiHost: &tuiHost{root: checked}, answer: answer,
				list: localipc.ListRootsResult{Roots: []localipc.RootSummary{{RootID: root.TreeID, UpdatedAt: "2026-01-01T00:00:00Z"}}},
			}
			head := checked.HeadSeq
			if !picker {
				newHost.other = tuiRoot(root.TreeID, tuiRun2, "completed", "newer turn", 12, 14)
				head = newHost.other.HeadSeq
			}
			oldServer, newServer := tuiInteractionServer(t, tuiInstance, oldHost), tuiInteractionServer(t, tuiRestarted, newHost)
			tuiSeed(t, oldServer, root.TreeID, root.HeadSeq)
			tuiSeed(t, newServer, root.TreeID, head)
			oldReqs, replayReqs, readReqs := make(chan localipc.Request, 16), make(chan localipc.Request, 16), make(chan localipc.Request, 16)
			replayConn := tuiServePipe(t, ctx, newServer, replayReqs, "")
			readConn := tuiServePipe(t, ctx, newServer, readReqs, "")
			redial := func(context.Context) (net.Conn, error) {
				switch dials.Add(1) {
				case 1:
					return replayConn, nil
				case 2:
					return readConn, nil
				default:
					return nil, errors.New("unexpected extra dial")
				}
			}
			client := tuiOpenInteractionServer(t, ctx, tuiServePipe(t, ctx, oldServer, oldReqs, "answer_question"), redial)
			m := tuiTestModel(t, ctx, tuiConfig(t, client, CoreTarget{TreeID: root.TreeID}, redial))
			_, write, _ := tuiSubmitQuestion(t, m, oldReqs)
			if tuiStep(t, m, write) != nil || m.phase != coreBlocked || m.client != client || dials.Load() != 1 {
				t.Fatal("lost receipt across a Core restart did not leave the original view blocked")
			}
			tuiViewContains(t, m, "run_unresolved", "应答结果未知")
			if exit := m.exitResult(); exit != (CoreExit{}) {
				t.Fatalf("unknown answer produced a takeover identity before verification: %+v", exit)
			}
			turn := localipc.RunParams{TreeID: root.TreeID, RunID: root.RunID}
			if picker {
				retry := tuiStep(t, m, tuiToggleSessions(m))
				tuiStep(t, m, retry)
				if req := tuiRecorded(t, ctx, readReqs, localipc.ListRoots); req.Params != (localipc.ListRootsParams{Workspace: m.cfg.Workspace}) {
					t.Fatalf("workspace list request = %+v", req)
				}
				if m.sessions == nil || m.sessions.client != m.client || m.sessions.loading || len(m.sessions.Roots) != 1 ||
					m.sessions.Roots[0].RootID != root.TreeID || m.phase != coreBlocked || m.readyToWrite() {
					t.Fatal("new Core list did not load or re-enabled the unverified view")
				}
			} else {
				tuiPress(m, tea.KeyEscape)
				m.input.SetValue("/resume " + turn.TreeID + " " + turn.RunID)
			}
			tuiStep(t, m, tuiPress(m, tea.KeyEnter))
			if req := tuiRecorded(t, ctx, readReqs, localipc.RootView); req.Params != (localipc.RootViewParams{Workspace: m.cfg.Workspace, TreeID: root.TreeID}) {
				t.Fatalf("reopen root_view = %+v", req)
			}
			if !picker {
				if req := tuiRecorded(t, ctx, readReqs, "status"); req.Params != turn {
					t.Fatalf("verification did not query the exact old turn: %+v", req)
				}
			}
			if req := tuiRecorded(t, ctx, readReqs, "subscribe"); req.Params != (localipc.SubscribeParams{TreeID: turn.TreeID, AfterSeq: head}) {
				t.Fatalf("reopened subscription = %+v", req)
			}
			if m.client.Negotiated().InstanceID != tuiRestarted || m.turnView().RunParams != turn || m.phase != coreReady ||
				m.root.State != "completed" || len(m.root.Pending) != 0 || answers.Load() != 1 || dials.Load() != 2 {
				t.Fatalf("reopen did not verify the old turn on the new Core: %+v, answers=%d dials=%d", m.root, answers.Load(), dials.Load())
			}
			select {
			case req := <-replayReqs:
				t.Fatalf("write recovery sent a business frame to the changed instance: %+v", req)
			case req := <-readReqs:
				t.Fatalf("explicit verification sent an extra frame: %+v", req)
			default:
			}
		})
	}
}

func TestCoreTUIInteractionUnknownAnswerFollowsOriginalTree(t *testing.T) {
	ctx := tuiTestContext(t)
	p := localipc.Pending{TaskID: tuiGrandA, Kind: localipc.QuestionKind, ID: "9"}
	root := tuiInteractionRoot(p)
	other := tuiRoot(tuiTreeB, tuiRun2, "running", "tree B", 1, 5)
	other.TreeState = append(other.TreeState, localipc.TreeNode{TaskID: tuiChild, ParentTaskID: other.TreeID, State: "running"})
	d := tuiInteractionDetail(p)
	settle := make(chan struct{})
	var dials, answers atomic.Int32
	h := &tuiInteractionHost{
		tuiHost: &tuiHost{root: root}, other: other,
		details: map[localipc.InteractionParams]localipc.InteractionDetail{d.InteractionParams: d},
		answer: func(localipc.QuestionParams) error {
			answers.Add(1)
			select {
			case <-settle:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	oldServer, newServer := tuiInteractionServer(t, tuiInstance, h), tuiInteractionServer(t, tuiRestarted, h)
	tuiSeed(t, oldServer, root.TreeID, root.HeadSeq)
	tuiSeed(t, oldServer, other.TreeID, other.HeadSeq)
	tuiSeed(t, newServer, root.TreeID, root.HeadSeq)
	oldReqs, replayReqs, readReqs := make(chan localipc.Request, 16), make(chan localipc.Request, 16), make(chan localipc.Request, 16)
	replayConn := tuiServePipe(t, ctx, newServer, replayReqs, "")
	readConn := tuiServePipe(t, ctx, newServer, readReqs, "")
	redial := func(context.Context) (net.Conn, error) {
		switch dials.Add(1) {
		case 1:
			return replayConn, nil
		case 2:
			return readConn, nil
		default:
			return nil, errors.New("unexpected extra dial")
		}
	}
	client := tuiOpenInteractionServer(t, ctx, tuiServePipe(t, ctx, oldServer, oldReqs, "answer_question"), redial)
	m := tuiTestModel(t, ctx, tuiConfig(t, client, CoreTarget{TreeID: root.TreeID}, redial))
	_, write, _ := tuiSubmitQuestion(t, m, oldReqs)
	tuiPress(m, tea.KeyEscape)
	m.input.SetValue("/resume " + other.TreeID)
	stream := tuiStep(t, m, tuiPress(m, tea.KeyEnter))
	tuiRecorded(t, ctx, oldReqs, localipc.RootView)
	tuiRecorded(t, ctx, oldReqs, "subscribe")
	tuiPublish(t, oldServer, tuiDriverEvent(t, other.TreeID, other.RunID, 6, driver.Event{Type: "delta", Text: " live"}))
	tuiStep(t, m, stream)
	tuiPress(m, tea.KeyF5)
	tuiPress(m, tea.KeyDown)
	if m.root.TreeID != other.TreeID || m.tasks.focus != tuiChild || m.root.HeadSeq != 6 {
		t.Fatal("tree B was not open with a live subscription and child focus")
	}
	active, before := m.stream, m.View().Content
	close(settle)
	// Deliver the answer outcome before the queued stream disconnection.
	if tuiStep(t, m, write) != nil || m.stream != active || active.ctx.Err() != nil || m.View().Content != before ||
		m.root.TreeID != other.TreeID || m.root.HeadSeq != 6 || m.tasks.focus != tuiChild || m.panelMode != coreTasksPanel {
		t.Fatal("tree A's unknown answer disturbed the view, focus or subscription of tree B")
	}
	if !strings.Contains(m.unresolved[root.TreeID], "run_unresolved") || m.unresolved[other.TreeID] != "" {
		t.Fatal("the unresolved answer was not saved with tree A")
	}
	tuiPress(m, tea.KeyEscape)
	m.input.SetValue("/resume " + root.TreeID)
	_, ask := tuiSplitInteraction(t, tuiStep(t, m, tuiPress(m, tea.KeyEnter)))
	tuiRecorded(t, ctx, readReqs, localipc.RootView)
	if req := tuiRecorded(t, ctx, readReqs, "subscribe"); req.Params != (localipc.SubscribeParams{TreeID: root.TreeID, AfterSeq: root.HeadSeq}) {
		t.Fatalf("reopened tree A subscribed at the wrong cursor: %+v", req)
	}
	tuiStep(t, m, ask)
	tuiRecorded(t, ctx, readReqs, localipc.GetInteraction)
	if card := m.currentInteraction(); m.root.TreeID != root.TreeID || card == nil || card.key.Pending != p || card.submitted ||
		answers.Load() != 1 || dials.Load() != 2 {
		t.Fatal("tree A's matching pending card was not verified without replaying its answer")
	}
	tuiViewContains(t, m, "run_unresolved", "应答结果未知", "question 9")
	select {
	case req := <-replayReqs:
		t.Fatalf("write replay on a changed Core: %+v", req)
	case req := <-readReqs:
		t.Fatalf("unexpected frame after reopening tree A: %+v", req)
	default:
	}
}

func TestCoreTUIInteractionReceiptRecoveryKeepsSessionPicker(t *testing.T) {
	for _, state := range []string{"loaded", "loading", "opening selection"} {
		t.Run(state, func(t *testing.T) {
			ctx := tuiTestContext(t)
			p := localipc.Pending{TaskID: tuiGrandA, Kind: localipc.QuestionKind, ID: "9"}
			root := tuiInteractionRoot(p)
			other := tuiRoot(tuiTreeB, tuiRun2, "completed", "selected tree B", 1, 5)
			d := tuiInteractionDetail(p)
			settle, dialing, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var dials, answers atomic.Int32
			h := &tuiInteractionHost{
				tuiHost: &tuiHost{root: root}, other: other,
				list: localipc.ListRootsResult{Roots: []localipc.RootSummary{
					{RootID: root.TreeID, UpdatedAt: "2026-01-02T00:00:00Z"},
					{RootID: other.TreeID, UpdatedAt: "2026-01-01T00:00:00Z"},
				}},
				details: map[localipc.InteractionParams]localipc.InteractionDetail{d.InteractionParams: d},
				answer: func(localipc.QuestionParams) error {
					answers.Add(1)
					select {
					case <-settle:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				},
			}
			server := tuiInteractionServer(t, tuiInstance, h)
			tuiSeed(t, server, root.TreeID, root.HeadSeq)
			tuiSeed(t, server, other.TreeID, other.HeadSeq)
			oldReqs, nextReqs := make(chan localipc.Request, 16), make(chan localipc.Request, 16)
			nextConn := tuiServePipe(t, ctx, server, nextReqs, "")
			redial := func(ctx context.Context) (net.Conn, error) {
				if dials.Add(1) != 1 {
					return nil, errors.New("unexpected second redial")
				}
				close(dialing)
				select {
				case <-release:
					return nextConn, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			client := tuiOpenInteractionServer(t, ctx, tuiServePipe(t, ctx, server, oldReqs, "answer_question"), redial)
			m := tuiTestModel(t, ctx, tuiConfig(t, client, CoreTarget{TreeID: root.TreeID}, redial))
			stream, write, initial := tuiSubmitQuestion(t, m, oldReqs)
			list := tuiToggleSessions(m)
			picker := m.sessions
			late := list()
			tuiRecorded(t, ctx, oldReqs, localipc.ListRoots)
			if state != "loading" {
				m.Update(late)
				tuiPress(m, tea.KeyDown)
				tuiViewContains(t, m, other.TreeID)
			}
			close(settle)
			select {
			case <-dialing:
			case <-ctx.Done():
				t.Fatal("answer did not start same-instance recovery")
			}
			if tuiStep(t, m, stream) != nil || m.phase != coreReconnecting {
				t.Fatal("stream did not wait for answer recovery")
			}
			if state == "opening selection" {
				if tuiStep(t, m, tuiPress(m, tea.KeyEnter)) != nil || m.resume == nil || m.resume.picker != picker || m.root.TreeID != root.TreeID {
					t.Fatal("selected tree was not held while the connection was recovering")
				}
			}
			close(release)
			next := tuiStep(t, m, write)
			if replayed := tuiRecorded(t, ctx, nextReqs, "answer_question"); replayed != initial || answers.Load() != 1 || dials.Load() != 1 {
				t.Fatalf("same-instance recovery changed the logical answer: %+v", replayed)
			}
			if m.sessions != picker || m.client == client || picker.client != m.client {
				t.Fatal("answer receipt closed the picker or left it on the old client")
			}
			open := next
			if state != "opening selection" {
				tuiRecorded(t, ctx, nextReqs, "subscribe")
				if state == "loading" {
					m.Update(late)
					if !picker.loading || len(picker.Roots) != 0 {
						t.Fatal("the old list response populated the picker after replacement")
					}
					batch, ok := next().(tea.BatchMsg)
					if !ok || len(batch) != 2 {
						t.Fatal("an in-flight list was not refreshed alongside the subscription")
					}
					tuiStep(t, m, batch[0])
					tuiRecorded(t, ctx, nextReqs, localipc.ListRoots)
					tuiPress(m, tea.KeyDown)
				}
				if picker.loading || !slices.Equal(picker.Roots, h.list.Roots) || picker.focus != 1 {
					t.Fatal("the picker lost its list or selected tree")
				}
				tuiViewContains(t, m, "工作区会话", other.TreeID)
				open = tuiPress(m, tea.KeyEnter)
			}
			if req := tuiRecorded(t, ctx, nextReqs, localipc.RootView); req.Params != (localipc.RootViewParams{Workspace: m.cfg.Workspace, TreeID: other.TreeID}) {
				t.Fatalf("selection did not query tree B on the replacement: %+v", req)
			}
			tuiStep(t, m, open)
			if req := tuiRecorded(t, ctx, nextReqs, "subscribe"); req.Params != (localipc.SubscribeParams{TreeID: other.TreeID, AfterSeq: other.HeadSeq}) ||
				m.root.TreeID != other.TreeID || m.sessions != nil || dials.Load() != 1 {
				t.Fatalf("selection did not open tree B on the replacement: %+v", req)
			}
		})
	}
}

func TestCoreTUIInteractionEvictionAndOldViewReplies(t *testing.T) {
	ctx := tuiTestContext(t)
	client, peer := tuiInteractionClient(t, ctx)
	m := tuiTestModel(t, ctx, tuiConfig(t, client, CoreTarget{TreeID: tuiTreeA, RunID: tuiRun1}, nil))
	p := localipc.Pending{TaskID: tuiGrandA, Kind: localipc.ApprovalKind, ID: "9"}
	second := localipc.Pending{TaskID: tuiGrandB, Kind: localipc.ApprovalKind, ID: "10"}
	firstRoot := tuiInteractionRoot(p, second)
	firstRoot.HeadSeq = 10
	next, ask := tuiSplitInteraction(t, tuiReplyRoot(t, m, peer, m.Init(), firstRoot))
	sub := tuiRequest(t, peer, "subscribe")
	tuiSend(t, peer, localipc.Result{RequestID: sub.RequestID, Value: localipc.SubscribeResult{Mode: "snapshot", HeadSeq: 80}})
	valid := tuiInteractionDetail(p)
	m.Update(tuiInteractionReply(t, peer, ask, valid.InteractionParams, valid))
	tuiPress(m, tea.KeyUp)
	staleDetail := tuiInteractionDetail(second)
	staleDetail.Summary = "old A reply"
	delayed := tuiInteractionReply(t, peer, tuiPress(m, tea.KeyRight), staleDetail.InteractionParams, staleDetail)
	tuiPress(m, tea.KeyLeft)
	tuiSend(t, peer, localipc.Snapshot{SubscriptionID: sub.RequestID, View: localipc.TreeView{TreeID: tuiTreeA, Seq: 80}})
	lookup := tuiStep(t, m, next)
	if tuiPress(m, tea.KeyEnter) != nil || m.work.kind != coreLoad || m.phase != coreRebuilding {
		t.Fatal("approval on an evicted cursor could submit during the authoritative lookup")
	}
	latest := tuiRoot(tuiTreeA, tuiRun2, "running", "new round", 75, 81)
	latest.Pending = []localipc.Pending{{TaskID: tuiTreeA, Kind: localipc.ApprovalKind, ID: "80"}}
	req := tuiRequest(t, peer, localipc.RootView)
	tuiSend(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.RootViewResult{RootView: latest}})
	status := tuiRequest(t, peer, "status")
	if status.Params != (localipc.RunParams{TreeID: tuiTreeA, RunID: tuiRun1}) {
		t.Fatalf("exact target status = %+v", status.Params)
	}
	tuiSend(t, peer, localipc.Result{RequestID: status.RequestID, Value: localipc.StatusResult{State: "completed"}})
	_ = tuiStep(t, m, lookup)
	tuiSubscribe(t, peer, tuiTreeA, 81, 81)
	if m.root.RunID != tuiRun1 || len(m.root.Pending) != 0 || m.hasPanel() {
		t.Fatal("explicit older round inherited the newest round's pending items")
	}
	other := tuiRoot(tuiTreeB, tuiRun2, "completed", "", 1, 9)
	m.input.SetValue("/resume " + tuiTreeB)
	_ = tuiReplyRoot(t, m, peer, tuiPress(m, tea.KeyEnter), other)
	tuiSubscribe(t, peer, tuiTreeB, 9, 9)
	m.input.SetValue("/resume " + tuiTreeA)
	latest.TreeState = append(latest.TreeState, localipc.TreeNode{TaskID: tuiGrandB, ParentTaskID: tuiTreeA, State: "waiting"})
	latest.Pending = []localipc.Pending{{TaskID: tuiGrandB, Kind: localipc.ApprovalKind, ID: "80"}}
	_, ask = tuiSplitInteraction(t, tuiReplyRoot(t, m, peer, tuiPress(m, tea.KeyEnter), latest))
	tuiSubscribe(t, peer, tuiTreeA, 81, 81)
	card := m.currentInteraction()
	if _, cmd := m.Update(delayed); cmd != nil || m.currentInteraction() != card || card.detail != nil ||
		!reflect.DeepEqual(m.root.Pending, latest.Pending) || strings.Contains(m.View().Content, staleDetail.Summary) {
		t.Fatal("an old A reply changed the returned A view")
	}
	if ask == nil {
		t.Fatal("returned A did not start its own detail query")
	}
}

func TestCoreTUIInteractionRechecksReopenedCardAfterOldReceipt(t *testing.T) {
	ctx := tuiTestContext(t)
	client, peer := tuiInteractionClient(t, ctx)
	m := tuiTestModel(t, ctx, tuiConfig(t, client, CoreTarget{TreeID: tuiTreeA}, nil))
	p := localipc.Pending{TaskID: tuiGrandA, Kind: localipc.ApprovalKind, ID: "9"}
	root := tuiInteractionRoot(p)
	_, ask := tuiSplitInteraction(t, tuiReplyRoot(t, m, peer, m.Init(), root))
	tuiSubscribe(t, peer, tuiTreeA, 9, 9)
	detail := tuiInteractionDetail(p)
	m.Update(tuiInteractionReply(t, peer, ask, detail.InteractionParams, detail))
	tuiPress(m, tea.KeyUp)
	write := tuiPress(m, tea.KeyEnter)
	receipt := tuiRequest(t, peer, "answer_approval")

	tuiPress(m, tea.KeyEscape)
	other := tuiRoot(tuiTreeB, tuiRun2, "completed", "", 1, 4)
	m.input.SetValue("/resume " + other.TreeID)
	_ = tuiReplyRoot(t, m, peer, tuiPress(m, tea.KeyEnter), other)
	tuiSubscribe(t, peer, other.TreeID, 4, 4)

	m.input.SetValue("/resume " + tuiTreeA)
	_, ask = tuiSplitInteraction(t, tuiReplyRoot(t, m, peer, tuiPress(m, tea.KeyEnter), root))
	tuiSubscribe(t, peer, tuiTreeA, 9, 9)
	m.Update(tuiInteractionReply(t, peer, ask, detail.InteractionParams, detail))
	tuiPress(m, tea.KeyUp)
	current := m.currentInteraction()
	if tuiPress(m, tea.KeyEnter) != nil {
		t.Fatal("a new view submitted the same approval while its first write was in flight")
	}
	tuiSend(t, peer, localipc.Result{RequestID: receipt.RequestID, Value: localipc.Empty{}})
	lookup := tuiStep(t, m, write)
	if m.phase != coreRebuilding || current != m.currentInteraction() || current.submitted || tuiPress(m, tea.KeyEnter) != nil {
		t.Fatal("a late receipt changed the returned A card or let it submit before a fresh head")
	}
	root.HeadSeq, root.Pending = 10, nil
	root.TreeState[2].State = "queued"
	_ = tuiReplyRoot(t, m, peer, lookup, root)
	tuiSubscribe(t, peer, tuiTreeA, 10, 10)
	if len(m.root.Pending) != 0 || m.hasPanel() || m.root.HeadSeq != 10 {
		t.Fatal("a fresh head did not retire the consumed card")
	}
}
