package tui

import (
	"context"
	"errors"

	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

type coreTreeSync struct {
	treeSeq int64 // last sequence affecting the task tree or pending items
	needed  bool
	query   *coreTreeQuery
	ahead   *localipc.RootViewSnapshot
}

type coreTreeQuery struct {
	turn coreRunView
	stop context.CancelFunc
}

type coreTreeReply struct {
	query *coreTreeQuery
	root  localipc.RootViewSnapshot
	err   error
}

func (m *coreModel) stopTreeQuery() {
	s := &m.treeSync
	if s.query != nil {
		s.query.stop()
		s.query = nil
	}
	s.ahead = nil
}

func (m *coreModel) checkTree() tea.Cmd {
	s, stream := &m.treeSync, m.stream
	if !s.needed || s.query != nil || s.ahead != nil || stream == nil || m.root.RunID == "" {
		return nil
	}
	ctx, stop := context.WithCancel(stream.ctx)
	q := &coreTreeQuery{turn: m.turnView(), stop: stop}
	s.query = q
	c, params := m.client, localipc.RootViewParams{Workspace: m.cfg.Workspace, TreeID: q.turn.TreeID}
	return func() tea.Msg {
		defer stop()
		select {
		case <-stream.subscribed:
		case <-ctx.Done():
			return coreTreeReply{query: q, err: ctx.Err()}
		}
		result, err := c.RootView(ctx, params)
		return coreTreeReply{query: q, root: result.RootView, err: err}
	}
}

func (m *coreModel) applyTreeReply(msg coreTreeReply) tea.Cmd {
	s := &m.treeSync
	q := msg.query
	if s.query == nil || q != s.query || q.turn != m.turnView() {
		return nil
	}
	s.query = nil
	if msg.err != nil {
		s.needed = coreTransportLost(msg.err) || errors.Is(msg.err, context.Canceled)
		return nil
	}
	root := msg.root
	if root.TreeID != q.turn.TreeID || root.RunID != q.turn.RunID {
		s.needed = false
		return nil
	}
	if root.HeadSeq < s.treeSeq {
		// A newer tree event can make the calibration stale. Output alone cannot.
		return m.checkTree()
	}
	s.ahead = &root
	if m.applyTreeAtHead() {
		m.refresh(false)
	}
	return nil
}

func (m *coreModel) applyTreeAtHead() bool {
	s := &m.treeSync
	root := s.ahead
	if root == nil || root.HeadSeq > m.root.HeadSeq {
		return false
	}
	s.ahead, s.needed = nil, false
	changed := !sameTaskEdges(m.root.TreeState, root.TreeState)
	m.root.TreeState = root.TreeState
	if changed {
		m.tasks.reindex(m.root.TreeState)
	}
	for id := range m.tasks.waiting {
		if i, ok := m.tasks.index[id]; !ok || m.root.TreeState[i].State != "waiting" {
			delete(m.tasks.waiting, id)
		}
	}
	if driver.TaskTerminal(m.root.State).Valid() {
		m.setNodeState(m.root.TreeID, m.root.State)
	}
	if m.root.State != "running" {
		m.replacePending(nil)
	} else {
		m.replacePending(root.Pending)
	}
	return true
}
