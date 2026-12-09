package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"

	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

type coreWorkKind uint8

const (
	coreLoad coreWorkKind = iota
	coreStart
	coreCancel
	coreResume
	coreListSessions
	coreAnswer
)

// There is one command that can replace the connection at a time. The stream
// can still render events during a write, but waits for its receipt to reconnect.
type coreWork struct {
	gen         uint64
	kind        coreWorkKind
	turn        coreRunView
	answer      coreInteractionKey
	input       string
	draftKey    string
	prevRun     string
	target      CoreTarget
	picker      *coreSessionPicker
	priorOutput []coreOutputBlock // retained by Update until an exact resume completes
	retryResume bool              // the lookup lost its transport while a write owned recovery
	stop        context.CancelFunc
	done        chan struct{}
	result      coreWorkResult // published by closing done
}

type coreWorkResult struct {
	client          *coreclient.Client
	started         localipc.StartTurnResult
	root            localipc.RootViewSnapshot
	list            localipc.ListRootsResult
	keepOutput      bool
	partial         bool
	replay          bool
	instanceChanged bool
	err             error
}

func (m *coreModel) begin(w *coreWork, fn func(context.Context) coreWorkResult) tea.Cmd {
	w.gen, w.done = m.gen, make(chan struct{})
	ctx := m.ctx
	if w.kind == coreLoad || w.kind == coreResume || w.kind == coreListSessions {
		ctx, w.stop = context.WithCancel(ctx)
	}
	if w.kind == coreResume && m.work != nil {
		// A workspace lookup can switch the view while an answer owns write recovery.
		m.resume = w
	} else {
		m.work = w
	}
	go func() {
		w.result = fn(ctx)
		close(w.done)
	}()
	return func() tea.Msg {
		// Even a superseded lookup must hand back any newly opened client.
		<-w.done
		return w
	}
}

func (m *coreModel) finishWork(w *coreWork) tea.Cmd {
	m.work = nil
	if w.stop != nil {
		w.stop()
	}
	r := w.result
	var listCmd tea.Cmd
	if r.client != nil && r.client != m.client {
		m.detach()
		if r.instanceChanged {
			if w.kind == coreResume && w.picker == m.sessions {
				// The active selection can report its result from the new instance.
				w.picker = nil
			}
			// A list that opened the new connection already queried that instance.
			if w.kind != coreListSessions || w.picker != m.sessions {
				m.stopSessions()
			}
			m.stopResume()
			m.treeSync = coreTreeSync{treeSeq: m.root.HeadSeq}
			if w.kind != coreLoad && m.root.RunID != "" {
				m.confirm = coreRunView{}
				m.phase = coreBlocked
				m.markRunUnavailable("run_unresolved")
			}
		}
		_ = m.client.Close()
		m.client = r.client
		if p := m.sessions; p != nil {
			p.client = m.client
			if p.loading && p != w.picker {
				p.stop()
				listCmd = m.querySessions(p)
			}
		}
		if card := m.currentInteraction(); card != nil {
			card.retryDetail()
		}
		if w.kind != coreLoad && m.phase == coreReconnecting {
			m.phase = coreReady
		}
	}
	if w.kind == coreStart && r.err != nil {
		m.restoreRejectedDraft(w)
	}
	if w.kind == coreAnswer {
		m.finishInteractionAnswer(w.answer, r.err)
		return listCmd
	}
	if w.gen == m.gen {
		switch w.kind {
		case coreLoad:
			m.finishLoad(r, m.output.blocks)
		case coreResume:
			m.finishResume(w)
		case coreListSessions:
			if w.picker == m.sessions {
				m.finishSessions(w.picker, r.list, r.err)
			}
		case coreStart:
			if r.err == nil {
				m.acceptStart(r.started, w.prevRun)
			} else {
				m.writeError(r.err)
			}
		case coreCancel:
			if w.turn == m.turnView() && m.root.State == "running" {
				if r.err == nil {
					m.notice = "已请求取消"
				} else {
					// coreclient reports a lost write receipt as run_unresolved.
					m.cancelSent = coreErrorCode(r.err) == "run_unresolved"
					m.writeError(r.err)
				}
			}
		}
		m.refresh(true)
	}
	return listCmd
}

func (m *coreModel) restoreRejectedDraft(w *coreWork) {
	if w.gen != m.gen || w.draftKey != m.draftKey {
		if m.drafts[w.draftKey] == "" && (w.draftKey != m.draftKey || m.input.Value() == "") {
			m.drafts[w.draftKey] = w.input
		}
		if coreErrorCode(w.result.err) == "run_unresolved" {
			m.unresolved[w.draftKey] = w.result.err.Error()
		}
		return
	}
	input := w.input
	if draft := m.input.Value(); draft != "" {
		input += "\n" + draft
	}
	m.input.SetValue(input)
	m.input.CursorEnd()
}

func (m *coreModel) writeError(err error) {
	m.notice = err.Error()
	if coreErrorCode(err) == "run_unresolved" {
		m.detach()
		m.phase = coreBlocked
		m.markRunUnavailable("run_unresolved")
		return
	}
	if m.stream == nil && m.canRedial(err) && m.phase == coreReady {
		m.phase = coreReconnecting
	}
}

func (m *coreModel) loadView() tea.Cmd {
	phase, cfg, c, life := m.phase, m.cfg, m.client, m.ctx
	target, prior := m.target, m.root
	return m.begin(&coreWork{kind: coreLoad}, func(ctx context.Context) coreWorkResult {
		var r coreWorkResult
		var verifyRun string
		if phase == coreCheckingReceipt {
			verifyRun = prior.RunID
		}
		if phase != coreReconnecting {
			r.root, r.partial, r.keepOutput, r.err = locateCoreView(ctx, c, cfg.Workspace, target, prior, verifyRun)
			if !cfg.Persistent || cfg.Redial == nil || !coreTransportLost(r.err) || ctx.Err() != nil {
				return r
			}
		}
		r.client, r.instanceChanged, r.err = redialCore(ctx, life, c, cfg.Redial)
		if r.err != nil {
			return r
		}
		if phase == coreReconnecting && !r.instanceChanged {
			r.replay = true
			return r
		}
		if r.instanceChanged {
			verifyRun = prior.RunID
		}
		r.root, r.partial, r.keepOutput, r.err = locateCoreView(ctx, r.client, cfg.Workspace, target, prior, verifyRun)
		if r.instanceChanged && verifyRun != "" && r.err != nil {
			r.err = fmt.Errorf("run_unresolved: Core 已换代，无法确认轮次 %s: %w", verifyRun, r.err)
		}
		return r
	})
}

func redialCore(ctx, life context.Context, c *coreclient.Client, redial coreclient.Redial) (*coreclient.Client, bool, error) {
	conn, err := redial(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("重新连接 Core: %w", err)
	}
	ack := c.Negotiated()
	stopHandshake := context.AfterFunc(ctx, func() { _ = conn.Close() })
	next, err := coreclient.Open(life, conn, coreclient.Handshake{
		MinMinor: ack.Minor, MaxMinor: ack.Minor, Capabilities: ack.Capabilities,
	}, redial)
	stopHandshake()
	if err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		_ = next.Close()
		return nil, false, err
	}
	return next, next.Negotiated().InstanceID != ack.InstanceID, nil
}

func (m *coreModel) finishLoad(r coreWorkResult, priorOutput []coreOutputBlock) {
	m.partial = m.partial || r.partial
	if r.err != nil {
		m.phase = coreBlocked
		m.notice = r.err.Error()
		switch code := coreErrorCode(r.err); {
		case code == "not_found" || code == "run_unresolved":
			m.markRunUnavailable(code)
		case r.instanceChanged:
			m.markRunUnavailable("run_unresolved")
		}
		return
	}
	if !r.replay {
		focus := m.output.focus
		m.replaceRoot(r.root)
		if r.keepOutput && priorOutput != nil {
			// Status or a same-run root_view confirmed the current run. Keep its
			// known live blocks instead of discarding non-excerpt tool/thinking blocks.
			m.output.blocks, m.output.focus, m.output.reveal = priorOutput, focus, true
			if r.root.State != "running" {
				m.output.sealTail()
			}
		}
		m.switchDraft(r.root.TreeID)
		m.target.TreeID = r.root.TreeID
		m.target.Continue = false
	}
	m.phase = coreReady
}

func (m *coreModel) markRunUnavailable(state string) {
	if m.root.State == "running" {
		m.root.State = state
		m.replacePending(nil)
		m.output.sealTail()
		m.confirm = coreRunView{}
	}
}

// The root query is also the workspace check. A run-specific status alone
// cannot authorize opening the tree or identify the owner of its projection.
func locateCoreView(ctx context.Context, c *coreclient.Client, workspace string, target CoreTarget, prior localipc.RootViewSnapshot, verifyRun string) (root localipc.RootViewSnapshot, partial, keepOutput bool, err error) {
	var empty localipc.RootViewSnapshot
	if target.Continue {
		latest, err := c.LatestRoot(ctx, localipc.LatestRootParams{Workspace: workspace})
		if err != nil || latest.RootID == "" {
			return empty, false, false, err
		}
		target.TreeID, partial = latest.RootID, latest.Partial
	}
	if target.TreeID == "" {
		return empty, partial, false, nil
	}
	wanted := target.RunID
	if wanted == "" {
		wanted = verifyRun
	}
	for attempt := 0; ; attempt++ {
		result, err := c.RootView(ctx, localipc.RootViewParams{Workspace: workspace, TreeID: target.TreeID})
		if err != nil {
			return empty, partial, false, err
		}
		root := result.RootView
		if root.TreeID != target.TreeID {
			return empty, partial, false, errors.New("tui: root_view returned a different tree")
		}
		if wanted == "" || root.RunID == wanted {
			return root, partial, target.RunID != "" && prior.TreeID == root.TreeID && prior.RunID == root.RunID, nil
		}
		status, _, err := c.Status(ctx, localipc.RunParams{TreeID: target.TreeID, RunID: wanted})
		if err != nil {
			return empty, partial, false, err
		}
		if driver.TaskTerminal(status.State).Valid() {
			if target.RunID == "" {
				return root, partial, false, nil // the former run was confirmed, keep following the tree
			}
			return olderCoreTurn(root, prior, wanted, status.State), partial, prior.TreeID == root.TreeID && prior.RunID == wanted, nil
		}
		if status.State != "running" || attempt != 0 {
			return empty, partial, false, localipc.Error{Code: "run_unresolved", Detail: "无法确认轮次 " + wanted + " 的首屏"}
		}
		// The requested turn started between root_view and status. Read a
		// fresh projection, then check the exact status if it already ended.
	}
}

func olderCoreTurn(latest, prior localipc.RootViewSnapshot, runID, state string) localipc.RootViewSnapshot {
	if prior.TreeID != latest.TreeID || prior.RunID != runID {
		prior = localipc.RootViewSnapshot{TreeID: latest.TreeID, RunID: runID}
	}
	prior.TreeState = slices.Clone(prior.TreeState)
	for i, node := range prior.TreeState {
		if node.TaskID == prior.TreeID {
			prior.TreeState[i].State = state
		}
	}
	prior.State, prior.HeadSeq, prior.Pending = state, latest.HeadSeq, nil
	if prior.HandoffState == localipc.HandoffPending {
		prior.HandoffState = localipc.HandoffUnconfirmed
	}
	return prior
}

func (m *coreModel) canRedial(err error) bool {
	return m.cfg.Persistent && m.cfg.Redial != nil && coreTransportLost(err)
}

func coreErrorCode(err error) string {
	var ipcErr localipc.Error
	if errors.As(err, &ipcErr) {
		return ipcErr.Code
	}
	return ""
}

func coreTransportLost(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, io.ErrShortWrite) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, coreclient.ErrSlowConsumer)
}
