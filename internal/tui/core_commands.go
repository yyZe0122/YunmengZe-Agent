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
	selection   coreTurnSelection
	prevRun     string
	handoffBase int64 // confirmed tree head, zero for an ordinary start
	target      CoreTarget
	picker      *coreSessionPicker
	priorOutput []coreOutputBlock // retained by Update until an exact resume completes
	retryResume bool              // the lookup lost its transport while a write owned recovery
	stop        context.CancelFunc
	done        chan struct{}
	result      coreWorkResult // published by closing done
}

func (w *coreWork) allowsResume() bool { return w.kind == coreStart || w.kind == coreAnswer }

type coreWorkResult struct {
	client          *coreclient.Client
	started         localipc.StartTurnResult
	root            localipc.RootViewSnapshot
	binding         coreRootBinding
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
		// A workspace lookup can switch the view while a write owns recovery.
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
	follow := m.atOutputBottom()
	m.work = nil
	if w.stop != nil {
		w.stop()
	}
	r := w.result
	var listCmd, infoCmd tea.Cmd
	reconnected := r.client != nil && r.client != m.client
	if reconnected {
		m.detach()
		if r.instanceChanged {
			clear(m.handoffOutcomes)
			m.stopHandoffInfo()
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
		hadHistory := m.historyCapable
		m.historyCapable = slices.Contains(m.client.Negotiated().Capabilities, localipc.RootHistory)
		if hadHistory && !m.historyCapable && (w.kind != coreLoad || r.replay) {
			hadExcerpt := !m.history.ready
			m.setHistoryHead(0)
			m.syncOutputSeam()
			if !hadExcerpt {
				m.addReplyExcerpt()
			} else {
				m.output.reply.WriteString(m.root.RootReply.Text)
			}
		}
		if p := m.sessions; p != nil {
			p.client = m.client
			if p.loading && p != w.picker {
				p.stop()
				listCmd = m.querySessions(p)
			}
		}
		if card := m.currentInteraction(); card != nil {
			if m.supportsInteractions() {
				card.retryDetail()
			} else {
				m.closePanel()
				m.notice = coreInteractionsUnsupported
			}
		}
		if w.kind != coreLoad && m.phase == coreReconnecting {
			m.phase = coreReady
		}
	}
	if w.kind == coreStart {
		if r.err != nil {
			m.restoreRejectedDraft(w)
		} else {
			m.consumeSelection(w)
			if w.gen != m.gen && w.draftKey == "" && m.draftKey != "" && w.gen == m.blankGen {
				m.moveBlankDraft(r.started.TreeID)
			}
		}
		if w.gen != m.gen && w.draftKey == m.draftKey {
			m.refresh(false)
		}
	}
	if w.kind == coreAnswer {
		m.finishInteractionAnswer(w.answer, r.err)
		return listCmd
	}
	if w.gen == m.gen {
		switch w.kind {
		case coreLoad:
			m.finishLoad(r, m.output.blocks)
			infoCmd = m.refreshHandoffInfo()
		case coreResume:
			m.finishResume(w)
			follow = true
		case coreListSessions:
			if w.picker == m.sessions {
				m.finishSessions(w.picker, r.list, r.err)
			}
		case coreStart:
			if r.err == nil {
				var replayAfter int64
				if reconnected {
					replayAfter = w.handoffBase
				}
				m.acceptStart(r.started, w.prevRun, replayAfter)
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
		m.refresh(follow)
	}
	return tea.Batch(listCmd, infoCmd)
}

func (m *coreModel) restoreRejectedDraft(w *coreWork) {
	err := w.result.err
	code := coreErrorCode(err)
	current, late := w.draftKey == m.draftKey, w.gen != m.gen
	rejected := code != "" && code != "run_unresolved" && code != "protocol_error"
	draft := m.drafts[w.draftKey]
	if current {
		draft = m.input.Value()
	}
	// A late reply with an uncertain outcome leaves newer edits intact.
	if !late || rejected || draft == "" {
		input := w.input
		if draft != "" {
			input += "\n" + draft
		}
		if current {
			m.input.SetValue(input)
			m.input.CursorEnd()
		} else {
			m.drafts[w.draftKey] = input
		}
	}
	switch {
	case !current || late && code == "run_unresolved":
		m.unresolved[w.draftKey] = err.Error()
	case !late || code == string(driver.BindingMismatch) && w.draftKey != "" && w.draftKey == m.root.TreeID:
		m.writeError(err)
	case rejected:
		m.notice = err.Error()
	}
	if w.handoffBase == 0 {
		return
	}
	switch code {
	case "run_unresolved":
		if late || !current {
			m.notice = fmt.Sprintf("run_unresolved · 会话 %.8s 的交接结果未知", w.draftKey)
			m.refresh(false)
		}
	case "run_busy", string(driver.InvalidHandoff):
		notice := err.Error() + " · " + coreHandoffStale
		if current {
			m.notice = notice
			if !late && !m.hasPanel() {
				// Require a return to the draft before another send.
				m.openPanel(notice)
			}
		} else {
			m.unresolved[w.draftKey] = notice
		}
	}
}

func (m *coreModel) writeError(err error) {
	m.notice = err.Error()
	switch coreErrorCode(err) {
	case "run_unresolved":
		m.detach()
		m.phase = coreBlocked
		m.markRunUnavailable("run_unresolved")
		return
	case string(driver.BindingMismatch):
		if m.root.TreeID != "" {
			m.detach()
			m.confirm = coreRunView{}
			m.phase = coreRebuilding
			return
		}
	}
	if m.stream == nil && m.canRedial(err) && m.phase == coreReady {
		m.phase = coreReconnecting
	}
}

func (m *coreModel) loadView() tea.Cmd {
	phase, cfg, c := m.phase, m.cfg, m.client
	target, prior := m.target, m.root
	return m.begin(&coreWork{kind: coreLoad}, func(ctx context.Context) coreWorkResult {
		var r coreWorkResult
		var verifyRun string
		if phase == coreCheckingReceipt {
			verifyRun = prior.RunID
		}
		if phase != coreReconnecting {
			r = locateCoreView(ctx, c, cfg.Workspace, target, prior, verifyRun)
			if !cfg.Persistent || cfg.Redial == nil || !coreTransportLost(r.err) || ctx.Err() != nil {
				return r
			}
		}
		next, changed, err := redialCore(ctx, c, cfg.Redial)
		if err != nil {
			r.err = err
			return r
		}
		if phase == coreReconnecting && !changed {
			return coreWorkResult{client: next, replay: true}
		}
		if changed {
			verifyRun = prior.RunID
		}
		r = locateCoreView(ctx, next, cfg.Workspace, target, prior, verifyRun)
		r.client, r.instanceChanged = next, changed
		if changed && verifyRun != "" && r.err != nil {
			r.err = fmt.Errorf("run_unresolved: Core 已换代，无法确认轮次 %s: %w", verifyRun, r.err)
		}
		return r
	})
}

func redialCore(ctx context.Context, c *coreclient.Client, redial coreclient.Redial) (*coreclient.Client, bool, error) {
	next, err := c.Reconnect(ctx, redial)
	if err != nil {
		return nil, false, fmt.Errorf("重新连接 Core: %w", err)
	}
	if err := ctx.Err(); err != nil {
		_ = next.Close()
		return nil, false, err
	}
	return next, next.Negotiated().InstanceID != c.Negotiated().InstanceID, nil
}

func (m *coreModel) finishLoad(r coreWorkResult, priorOutput []coreOutputBlock) {
	m.partial = m.partial || r.partial
	if r.err != nil {
		m.phase = coreBlocked
		m.notice = r.err.Error()
		m.sealOutput()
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
		m.binding = r.binding
		m.setHistoryHead(r.root.HeadSeq)
		m.replaceRoot(r.root)
		latest := localipc.RunParams{TreeID: r.root.TreeID, RunID: r.binding.runID}
		m.observeHandoffOutcome(latest, r.binding.handoffState, localipc.HandoffBinding{Selection: r.binding.selection})
		if r.root.RunID != r.binding.runID {
			m.observeHandoffOutcome(m.turnView().RunParams, "", localipc.HandoffBinding{})
		}
		if r.keepOutput && priorOutput != nil && !m.supportsRootHistory() {
			// Status or a same-run root_view confirmed the current run. Keep its
			// known live blocks instead of discarding non-excerpt tool/thinking blocks.
			m.output.blocks, m.output.focus, m.output.reveal = priorOutput, focus, true
			m.output.indexFrom(0)
			if r.root.State != "running" {
				m.output.sealTail(m.width, &m.paintStats)
			}
		}
		if m.target.Continue && r.root.TreeID != "" {
			m.moveBlankSelection(r.root.TreeID)
		}
		m.switchDraft(r.root.TreeID)
		m.target.TreeID = r.root.TreeID
		m.target.Continue = false
	}
	m.phase = coreReady
}

func (m *coreModel) markRunUnavailable(state string) {
	m.binding.running = false
	if m.root.State == "running" {
		m.root.State = state
		m.replacePending(nil)
		m.sealOutput()
		m.confirm = coreRunView{}
	}
}

// The root query is also the workspace check. A run-specific status alone
// cannot authorize opening the tree or identify the owner of its projection.
func locateCoreView(ctx context.Context, c *coreclient.Client, workspace string, target CoreTarget, prior localipc.RootViewSnapshot, verifyRun string) coreWorkResult {
	var partial bool
	if target.Continue {
		latest, err := c.LatestRoot(ctx, localipc.LatestRootParams{Workspace: workspace})
		if err != nil || latest.RootID == "" {
			return coreWorkResult{err: err}
		}
		target.TreeID, partial = latest.RootID, latest.Partial
	}
	if target.TreeID == "" {
		return coreWorkResult{partial: partial}
	}
	wanted := target.RunID
	if wanted == "" {
		wanted = verifyRun
	}
	for attempt := 0; ; attempt++ {
		result, err := c.RootView(ctx, localipc.RootViewParams{Workspace: workspace, TreeID: target.TreeID})
		if err != nil {
			return coreWorkResult{partial: partial, err: err}
		}
		root := result.RootView
		if root.TreeID != target.TreeID {
			return coreWorkResult{partial: partial, err: errors.New("tui: root_view returned a different tree")}
		}
		r := coreWorkResult{
			root: root, partial: partial,
			binding: coreRootBinding{
				runID: root.RunID, selection: root.Selection,
				handoffState: root.HandoffState, running: root.State == "running",
			},
		}
		if wanted == "" || root.RunID == wanted {
			r.keepOutput = target.RunID != "" && prior.TreeID == root.TreeID && prior.RunID == root.RunID
			return r
		}
		status, _, err := c.Status(ctx, localipc.RunParams{TreeID: target.TreeID, RunID: wanted})
		if err != nil {
			return coreWorkResult{partial: partial, err: err}
		}
		if driver.TaskTerminal(status.State).Valid() {
			if target.RunID == "" {
				return r // the former run was confirmed, keep following the tree
			}
			r.root = olderCoreTurn(root, prior, wanted, status.State)
			r.keepOutput = prior.TreeID == root.TreeID && prior.RunID == wanted
			return r
		}
		if status.State != "running" || attempt != 0 {
			return coreWorkResult{partial: partial, err: localipc.Error{Code: "run_unresolved", Detail: "无法确认轮次 " + wanted + " 的首屏"}}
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
