package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	ctx     context.Context
	stop    context.CancelFunc
	gen     uint64
	msgs    chan coreStreamMsg
	applied chan string // the active run after projection, or empty while idle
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
	s := &coreStream{ctx: ctx, stop: stop, gen: m.gen, msgs: make(chan coreStreamMsg), applied: make(chan string, 1)}
	m.stream = s
	params := localipc.SubscribeParams{TreeID: m.root.TreeID, AfterSeq: m.root.HeadSeq}
	go s.follow(m.ctx, m.client, params, m.activeRun())
	return s.next()
}

func (m *coreModel) detach() {
	if m.stream != nil {
		m.stream.stop()
		m.stream = nil
	}
}

func (s *coreStream) next() tea.Cmd {
	return func() tea.Msg {
		select {
		case msg := <-s.msgs:
			return msg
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
	defer sub.Unsubscribe(life)
	err = s.consume(c, sub, params.TreeID, active)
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

func (m *coreModel) applyStream(msg coreStreamMsg) tea.Cmd {
	if msg.gen != m.gen || msg.stream != m.stream {
		return nil
	}
	if msg.err != nil {
		m.detach()
		m.confirm = coreRunView{}
		if m.canRedial(msg.err) {
			m.phase = coreReconnecting
		} else {
			m.phase = coreBlocked
			m.notice = msg.err.Error()
		}
		m.refresh(false)
		return m.advance()
	}
	if msg.status != nil && msg.status.runID == m.activeRun() {
		switch {
		case msg.status.err != nil:
			m.notice = msg.status.err.Error()
		case driver.TaskTerminal(msg.status.state).Valid():
			m.finishRun(msg.status.state, "")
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
		rebuild, err := m.projectEvent(frame.Event)
		if err != nil {
			return m.applyStream(coreStreamMsg{stream: msg.stream, gen: msg.gen, err: err})
		}
		if rebuild {
			return m.rebuildView()
		}
		m.root.HeadSeq = frame.Event.Seq
	}
	m.refresh(false)
	msg.stream.applied <- m.activeRun()
	return msg.stream.next()
}

func (m *coreModel) rebuildView() tea.Cmd {
	m.detach()
	m.confirm = coreRunView{}
	m.phase = coreRebuilding
	m.refresh(true)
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
	Selection    localipc.HandoffSelection `json:"selection"`
	Event        driver.Event              `json:"event"`
	Handoff      *struct {
		Source struct {
			Selection localipc.HandoffSelection `json:"selection"`
		} `json:"source"`
	} `json:"handoff"`
}

func (m *coreModel) projectEvent(event localipc.TreeEvent) (bool, error) {
	switch event.Type {
	case "run.started", "run.finished", "driver.event", "handoff.applied", "task.admitted", "task.state", "task.cancel_requested", "interaction.requested", "interaction.answered":
	default:
		return false, nil
	}
	var row coreEventData
	if err := json.Unmarshal(event.Payload, &row); err != nil {
		return false, fmt.Errorf("tui: invalid %s event: %w", event.Type, err)
	}
	if event.Type == "run.started" {
		if m.target.RunID != "" && row.RunID != m.target.RunID {
			return false, nil
		}
		if !coreID.MatchString(row.RunID) || row.Selection.Driver == "" {
			return false, errors.New("tui: run.started has no valid run identity or selection")
		}
		root := localipc.RootViewSnapshot{
			TreeID: event.TreeID, RunID: row.RunID, StartSeq: event.Seq, State: "running", Selection: row.Selection,
			TreeState: []localipc.TreeNode{{TaskID: event.TreeID, State: "queued"}},
		}
		// An exact status may already have confirmed the replayed run's outcome.
		if m.root.TreeID == root.TreeID && m.root.RunID == root.RunID && driver.TaskTerminal(m.root.State).Valid() {
			root.State = m.root.State
			root.TreeState[0].State = m.root.State
		}
		m.replaceRoot(root)
		m.notice = ""
		if row.Handoff != nil {
			m.handoff = row.Selection
			m.root.Selection = row.Handoff.Source.Selection
			m.root.HandoffState = localipc.HandoffUnconfirmed
			if root.State == "running" {
				m.root.HandoffState = localipc.HandoffPending
			}
		}
		return false, nil
	}
	if row.RunID != m.root.RunID {
		return false, nil
	}
	switch event.Type {
	case "driver.event":
		m.projectDriverEvent(row.Event)
	case "run.finished":
		if !driver.TaskTerminal(row.State).Valid() {
			return false, fmt.Errorf("tui: invalid run.finished state %q", row.State)
		}
		m.finishRun(row.State, row.Error)
	case "handoff.applied":
		if m.handoff.Driver == "" {
			// The first screen can seed a pending handoff with only the source binding.
			return true, nil
		}
		m.root.Selection = m.handoff
		m.root.HandoffState = localipc.HandoffApplied
	case "task.admitted":
		node := localipc.TreeNode{TaskID: row.TaskID, ParentTaskID: row.ParentTaskID, State: "admitted"}
		if i := m.nodeIndex(row.TaskID); i >= 0 {
			m.root.TreeState[i] = node
		} else {
			m.root.TreeState = append(m.root.TreeState, node)
		}
	case "task.state":
		m.setNodeState(row.TaskID, row.State)
	case "task.cancel_requested":
		m.root.Pending = slices.DeleteFunc(m.root.Pending, func(p localipc.Pending) bool {
			for id := p.TaskID; id != ""; {
				if id == row.TaskID {
					return true
				}
				i := m.nodeIndex(id)
				if i < 0 {
					return false
				}
				id = m.root.TreeState[i].ParentTaskID
			}
			return false
		})
	case "interaction.requested":
		if m.root.State == "running" {
			m.root.Pending = append(m.root.Pending, localipc.Pending{TaskID: row.TaskID, Kind: row.Kind, ID: row.ID})
			m.setNodeState(row.TaskID, "waiting")
		}
	case "interaction.answered":
		m.root.Pending = slices.DeleteFunc(m.root.Pending, func(p localipc.Pending) bool {
			return p.TaskID == row.TaskID && p.Kind == row.Kind && p.ID == row.ID
		})
		m.setNodeState(row.TaskID, "queued")
	}
	return false, nil
}

func (m *coreModel) projectDriverEvent(event driver.Event) {
	if event.TaskID != "" && event.TaskID != m.root.TreeID {
		switch event.Type {
		case "task_start":
			m.setNodeState(event.TaskID, "running")
		case "task_end":
			m.setNodeState(event.TaskID, string(event.State))
		}
		return
	}
	switch event.Type {
	case "delta":
		if event.Text != "" {
			if m.replyEnded && m.root.RootReply.Text != "" {
				m.root.RootReply.Text += "\n\n"
			}
			m.root.RootReply.Text += event.Text
			m.replyEnded = false
		}
	case "assistant_end":
		m.replyEnded = true
	}
}

func (m *coreModel) nodeIndex(taskID string) int {
	return slices.IndexFunc(m.root.TreeState, func(node localipc.TreeNode) bool { return node.TaskID == taskID })
}

func (m *coreModel) setNodeState(taskID, state string) {
	if taskID == m.root.TreeID && driver.TaskTerminal(m.root.State).Valid() {
		state = m.root.State
	}
	if i := m.nodeIndex(taskID); i >= 0 {
		m.root.TreeState[i].State = state
	}
}

func (m *coreModel) finishRun(state, detail string) {
	if m.root.State == "running" {
		m.root.State = state
		m.root.Pending = nil
		m.setNodeState(m.root.TreeID, state)
		if m.root.HandoffState == localipc.HandoffPending {
			m.root.HandoffState = localipc.HandoffUnconfirmed
		}
		m.confirm, m.cancelSent = coreRunView{}, false
		m.notice = detail
	} else if m.root.State == state && detail != "" {
		m.notice = detail
	}
}
