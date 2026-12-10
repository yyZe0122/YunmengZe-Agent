package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

const coreStatusInterval = 5 * time.Second

// One stream belongs to one Core subscription. The worker waits for Update to
// commit each projection before returning success to the subscription cursor.
type coreStream struct {
	ctx        context.Context
	stop       context.CancelFunc
	gen        uint64
	msgs       chan coreStreamMsg
	applied    chan string              // the active run after projection, or empty while idle
	subscribed chan struct{}            // closed after the subscribe request is sent
	sub        *coreclient.Subscription // published by closing subscribed
}

type coreStreamMsg struct {
	stream *coreStream
	gen    uint64
	frame  localipc.Frame
	status *coreRunStatus
	err    error
}

type coreRunStatus struct {
	runID, state string
	err          error
}

func (m *coreModel) follow() tea.Cmd {
	ctx, stop := context.WithCancel(m.ctx)
	s := &coreStream{
		ctx: ctx, stop: stop, gen: m.gen,
		msgs: make(chan coreStreamMsg), applied: make(chan string, 1), subscribed: make(chan struct{}),
	}
	m.stream = s
	if b := m.output.tail(); b != nil && b.dirty {
		m.schedulePaint()
	}
	params := localipc.SubscribeParams{TreeID: m.root.TreeID, AfterSeq: m.root.HeadSeq}
	go s.follow(m.ctx, m.client, params, m.followedRun())
	return tea.Batch(m.nextStream(), m.checkTree(), m.requestInitialHistory())
}

func (m *coreModel) detach() {
	m.stopHistoryQuery()
	m.stopPaint()
	m.stopTreeQuery()
	m.stopInteractionQuery()
	m.invalidateHandoff("")
	if m.stream != nil {
		m.stream.stop()
		m.stream = nil
	}
}

func (m *coreModel) nextStream() tea.Cmd {
	s, timer := m.stream, m.output.tick
	var tick <-chan time.Time
	if timer != nil {
		tick = timer.C
	}
	return func() tea.Msg {
		// Prioritize a due draw even when there is an unbroken stream of text.
		select {
		case <-tick:
			return corePaintTick{stream: s, timer: timer}
		default:
		}
		select {
		case msg := <-s.msgs:
			return msg
		case <-tick:
			return corePaintTick{stream: s, timer: timer}
		case <-s.ctx.Done():
			return nil
		}
	}
}

func (s *coreStream) deliver(msg coreStreamMsg, active *string) error {
	msg.stream, msg.gen = s, s.gen
	select {
	case s.msgs <- msg:
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
	if active != nil {
		select {
		case *active = <-s.applied:
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
	}
	return nil
}

func (s *coreStream) follow(life context.Context, c *coreclient.Client, params localipc.SubscribeParams, active string) {
	sub, err := c.Subscribe(s.ctx, params)
	if err != nil {
		_ = s.deliver(coreStreamMsg{err: err}, nil)
		return
	}
	s.sub = sub
	defer s.sub.Unsubscribe(life)
	close(s.subscribed)
	err = s.consume(c, s.sub, params.TreeID, active)
	if err != nil && s.ctx.Err() == nil {
		_ = s.deliver(coreStreamMsg{err: err}, nil)
	}
}

func (s *coreStream) consume(c *coreclient.Client, sub *coreclient.Subscription, treeID, active string) error {
	idle := time.NewTimer(coreStatusInterval)
	defer idle.Stop()
	apply := func(frame localipc.Frame) error {
		return s.deliver(coreStreamMsg{frame: frame}, &active)
	}
	for {
		var tick <-chan time.Time
		if active != "" {
			idle.Reset(coreStatusInterval)
			tick = idle.C
		}
		applied, err := sub.Next(s.ctx, tick, apply)
		if err != nil {
			return err
		}
		if applied {
			continue
		}
		runID := active
		status, at, err := c.Status(s.ctx, localipc.RunParams{TreeID: treeID, RunID: runID})
		if err == nil && status.State == "running" {
			continue
		}
		// The read loop may have queued earlier deltas or a newer run before
		// receiving this status. Commit that prefix before showing the result.
		for {
			applied, drainErr := sub.ApplyBefore(s.ctx, at, apply)
			if drainErr != nil {
				return drainErr
			}
			if !applied {
				break
			}
		}
		if coreTransportLost(err) {
			return err
		}
		if err := s.deliver(coreStreamMsg{status: &coreRunStatus{runID, status.State, err}}, &active); err != nil {
			return err
		}
	}
}

func (m *coreModel) activeRun() string {
	if m.root.State == "running" {
		return m.root.RunID
	}
	return ""
}

func (m *coreModel) followedRun() string {
	if m.binding.running {
		return m.binding.runID
	}
	return m.activeRun()
}

func (m *coreModel) applyStream(msg coreStreamMsg) tea.Cmd {
	if msg.gen != m.gen || msg.stream != m.stream {
		return nil
	}
	if msg.err != nil {
		follow := m.atOutputBottom()
		m.paintTail()
		if !follow {
			m.trimLiveOutput()
		}
		m.detach()
		m.confirm = coreRunView{}
		if m.canRedial(msg.err) {
			m.phase = coreReconnecting
		} else {
			m.phase = coreBlocked
			m.notice = msg.err.Error()
			m.sealOutput()
		}
		m.refresh(follow)
		return m.advance()
	}
	follow := m.atOutputBottom()
	textOnly := false
	if msg.status != nil && msg.status.runID == m.followedRun() {
		switch {
		case msg.status.err != nil:
			m.notice = msg.status.err.Error()
		case driver.TaskTerminal(msg.status.state).Valid():
			if (msg.status.runID == m.binding.runID && m.binding.handoffState == localipc.HandoffPending) ||
				(msg.status.runID == m.root.RunID && m.root.HandoffState == localipc.HandoffPending) {
				// Status alone cannot tell whether delivery was committed before termination.
				return m.rebuildView()
			}
			m.finishRun(msg.status.runID, msg.status.state, "")
		default:
			m.notice = fmt.Sprintf("Core 返回未知轮次状态 %q", msg.status.state)
		}
	}
	switch frame := msg.frame.(type) {
	case localipc.Snapshot:
		// A snapshot has no run ID. Reject it as a cursor advance and fetch
		// one coherent root_view before accepting any more frames.
		m.truncated = true
		return m.rebuildView()
	case localipc.Event:
		if frame.Event.Seq <= m.root.HeadSeq {
			break
		}
		effect, err := m.projectEvent(frame.Event)
		if err != nil {
			return m.applyStream(coreStreamMsg{stream: msg.stream, gen: msg.gen, err: err})
		}
		if effect == coreEventRebuild {
			return m.rebuildView()
		}
		m.root.HeadSeq = frame.Event.Seq
		treeChanged := m.applyTreeAtHead()
		textOnly = effect == coreEventText && !treeChanged
	}
	m.reconcileHandoff()
	if !textOnly {
		if !follow {
			m.trimLiveOutput()
		}
		m.refresh(follow)
	}
	msg.stream.applied <- m.followedRun()
	return tea.Batch(m.nextStream(), m.checkTree(), m.requestInitialHistory())
}

func (m *coreModel) rebuildView() tea.Cmd {
	m.detach()
	m.confirm = coreRunView{}
	m.phase = coreRebuilding
	m.refresh(false)
	return m.advance()
}

type coreEventData struct {
	RunID        string                    `json:"run_id"`
	TaskID       string                    `json:"task_id"`
	ParentTaskID string                    `json:"parent_task_id"`
	State        string                    `json:"state"`
	Error        string                    `json:"error"`
	Kind         string                    `json:"kind"`
	ID           string                    `json:"id"`
	Lineage      []localipc.LineageEntry   `json:"lineage"`
	AdmissionSeq int64                     `json:"admission_seq"`
	Children     []int64                   `json:"children"`
	Selection    localipc.HandoffSelection `json:"selection"`
	Event        driver.Event              `json:"event"`
	Handoff      *struct {
		Source struct {
			Selection localipc.HandoffSelection `json:"selection"`
		} `json:"source"`
	} `json:"handoff"`
}

type coreEventEffect uint8

const (
	coreEventOther coreEventEffect = iota
	coreEventText
	coreEventRebuild
)

func (m *coreModel) projectEvent(event localipc.TreeEvent) (coreEventEffect, error) {
	switch event.Type {
	case "run.started", "run.finished", "driver.event", "handoff.applied", "task.admitted", "task.state", "task.cancel_requested", "interaction.requested", "interaction.answered":
	default:
		return coreEventOther, nil
	}
	var row coreEventData
	if err := json.Unmarshal(event.Payload, &row); err != nil {
		return coreEventOther, fmt.Errorf("tui: invalid %s event: %w", event.Type, err)
	}
	turn := localipc.RunParams{TreeID: event.TreeID, RunID: row.RunID}
	if event.Type == "run.started" {
		if !coreID.MatchString(row.RunID) || row.Selection.Driver == "" {
			return coreEventOther, errors.New("tui: run.started has no valid run identity or selection")
		}
		m.binding = coreRootBinding{runID: row.RunID, selection: row.Selection, running: true}
		if row.Handoff != nil {
			m.binding.selection = row.Handoff.Source.Selection
			m.binding.handoffTarget = row.Selection
			m.binding.handoffState = localipc.HandoffPending
		}
		m.observeHandoffOutcome(turn, "", localipc.HandoffBinding{})
		if m.target.RunID != "" && row.RunID != m.target.RunID {
			return coreEventOther, nil
		}
		root := localipc.RootViewSnapshot{
			TreeID: event.TreeID, RunID: row.RunID, StartSeq: event.Seq, HeadSeq: event.Seq, State: "running", Selection: m.binding.selection,
			TreeState: []localipc.TreeNode{{TaskID: event.TreeID, State: "queued"}},
		}
		// An exact status may already have confirmed the replayed run's outcome.
		if m.root.TreeID == root.TreeID && m.root.RunID == root.RunID && driver.TaskTerminal(m.root.State).Valid() {
			root.State = m.root.State
			root.TreeState[0].State = m.root.State
			m.binding.running = false
		}
		root.HandoffState = m.binding.handoffState
		keepOutput := m.supportsRootHistory() && m.root.TreeID == event.TreeID
		m.stopHistoryQuery()
		m.installRoot(root, keepOutput)
		if keepOutput {
			m.addOutput(event.Seq, event.Type, "", "", true)
		}
		m.notice = ""
		return coreEventOther, nil
	}
	if event.Type == "handoff.applied" && row.RunID == m.binding.runID && m.binding.handoffState != "" {
		if !m.observeHandoffOutcome(turn, localipc.HandoffApplied, localipc.HandoffBinding{Seq: event.Seq}) {
			return coreEventRebuild, nil
		}
		return coreEventOther, nil
	}
	if event.Type == "run.finished" && (row.RunID == m.binding.runID || row.RunID == m.root.RunID) {
		if !driver.TaskTerminal(row.State).Valid() {
			return coreEventOther, fmt.Errorf("tui: invalid run.finished state %q", row.State)
		}
		m.finishRun(row.RunID, row.State, row.Error)
		if row.RunID == m.root.RunID {
			m.treeSync.treeSeq = event.Seq
			if m.supportsRootHistory() {
				m.addOutput(event.Seq, event.Type, "", row.State, true)
			}
		}
		return coreEventOther, nil
	}
	if m.root.RunID == "" || row.RunID != m.root.RunID {
		return coreEventOther, nil
	}
	var checkTree bool
	switch event.Type {
	case "driver.event":
		if m.projectDriverEvent(event.Seq, row) {
			m.schedulePaint()
			return coreEventText, nil
		}
		return coreEventOther, nil
	case "task.admitted":
		if err := m.admitTask(event.Seq, row); err != nil {
			return coreEventOther, err
		}
	case "task.state":
		switch row.State {
		case "waiting":
			checkTree = m.waitForTasks(row.TaskID, row.Children)
		case "completed", "failed", "cancelled":
			checkTree = m.finishTask(row.TaskID, row.State, row.AdmissionSeq)
		case "admitted", "queued", "running":
			checkTree = !m.setNodeState(row.TaskID, row.State)
		default:
			return coreEventOther, fmt.Errorf("tui: invalid task.state %q", row.State)
		}
	case "task.cancel_requested":
		m.cancelTask(row.TaskID)
	case "interaction.requested", "interaction.answered":
		if !coreID.MatchString(row.TaskID) || row.ID == "" || (row.Kind != localipc.ApprovalKind && row.Kind != localipc.QuestionKind) {
			return coreEventOther, fmt.Errorf("tui: invalid %s identity", event.Type)
		}
		pending := localipc.Pending{TaskID: row.TaskID, Kind: row.Kind, ID: row.ID}
		if event.Type == "interaction.requested" {
			checkTree = m.requestInteraction(pending, row.Lineage)
		} else {
			known := m.interactions.index(pending) >= 0 || m.interactions.expired[pending]
			m.removePending(func(p localipc.Pending) bool { return p == pending })
			if known && m.root.State == "running" && m.tasks.pending[row.TaskID].ID == "" && !m.inCancelledScope(row.TaskID) {
				if i, ok := m.tasks.index[row.TaskID]; !ok {
					checkTree = true
				} else if m.root.TreeState[i].State == "waiting" && len(m.tasks.waiting[row.TaskID]) == 0 {
					m.setNodeState(row.TaskID, "queued")
				}
			}
		}
	}
	m.treeSync.treeSeq = event.Seq
	m.treeSync.needed = m.treeSync.needed || checkTree
	return coreEventOther, nil
}

func (m *coreModel) projectDriverEvent(seq int64, row coreEventData) bool {
	event := row.Event
	if event.TaskID == "" || event.TaskID == m.root.TreeID {
		return m.projectRootOutput(seq, event)
	}
	var checkTree bool
	switch event.Type {
	case "task_start":
		checkTree = !m.setNodeState(event.TaskID, "running")
	case "task_end":
		if !event.State.Valid() {
			return false
		}
		checkTree = m.finishTask(event.TaskID, string(event.State), row.AdmissionSeq)
	default:
		return false
	}
	m.treeSync.treeSeq = seq
	m.treeSync.needed = m.treeSync.needed || checkTree
	return false
}

func (m *coreModel) finishRun(runID, state, detail string) {
	turn := localipc.RunParams{TreeID: m.root.TreeID, RunID: runID}
	if runID == m.binding.runID {
		m.binding.running = false
		if m.binding.handoffState == localipc.HandoffPending {
			m.observeHandoffOutcome(turn, localipc.HandoffUnconfirmed, localipc.HandoffBinding{Selection: m.binding.selection})
		}
	}
	if runID != m.root.RunID {
		return
	}
	if m.root.State == "running" {
		m.root.State = state
		m.replacePending(nil)
		m.setNodeState(m.root.TreeID, state)
		if m.root.HandoffState == localipc.HandoffPending {
			m.observeHandoffOutcome(turn, localipc.HandoffUnconfirmed, localipc.HandoffBinding{Selection: m.root.Selection})
		}
		m.confirm, m.cancelSent = coreRunView{}, false
		m.notice = detail
	} else if m.root.State == state && detail != "" {
		m.notice = detail
	}
	if m.root.State == state {
		m.sealOutput()
	}
}
