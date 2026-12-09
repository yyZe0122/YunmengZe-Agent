package tui

import (
	"context"
	"slices"

	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

const coreHandoffStale = "交接确认已失效，请重新准备"

type coreHandoffPanel struct {
	turn      coreRunView
	instance  string
	input     string
	selection coreTurnSelection
	params    localipc.PrepareHandoffParams
	stop      context.CancelFunc
	prepared  *localipc.PrepareHandoffResult
	editor    *coreAnswerEditor
	scroll    int
	confirm   bool
	stale     bool
	notice    string
}

type coreHandoffPrepared struct {
	panel  *coreHandoffPanel
	result localipc.PrepareHandoffResult
	err    error
}

func (p *coreHandoffPanel) stopPrepare() {
	if p.stop != nil {
		p.stop()
		p.stop = nil
	}
}

func (m *coreModel) handoffBoundary() bool {
	return m.root.TreeID != "" && m.root.TreeID == m.target.TreeID &&
		m.root.RunID == m.binding.runID && driver.TaskTerminal(m.root.State).Valid() &&
		m.binding.selection.BackendRef != "" && !m.busy()
}

func (m *coreModel) openHandoff(input string, selection coreTurnSelection) tea.Cmd {
	ack := m.client.Negotiated()
	switch {
	case ack.Minor < 1 || !slices.Contains(ack.Capabilities, localipc.TurnSelection):
		m.selectionNotice("unsupported_command · Core 未启用 turn_selection")
	case ack.Minor < 5 || !slices.Contains(ack.Capabilities, localipc.TurnHandoff):
		m.selectionNotice("unsupported_command · Core 未启用 turn_handoff")
	case m.busy():
		m.selectionNotice("run_busy · 当前根轮仍在运行")
	case !m.handoffBoundary():
		m.selectionNotice("invalid_handoff · 请在最新根轮结束后准备交接")
	default:
		params := localipc.PrepareHandoffParams{
			Workspace: m.cfg.Workspace, TreeID: m.root.TreeID,
			Driver: selection.model.targetDriver(m.binding.selection.Driver), Model: selection.model.ref,
		}
		if selection.mode != nil {
			params.Mode = new(string(*selection.mode))
		}
		m.setPanel(coreNoPanel)
		p := &coreHandoffPanel{turn: m.turnView(), instance: ack.InstanceID, input: input, selection: selection, params: params}
		m.handoff = p
		m.notice = ""
		return m.prepareHandoff(p, nil)
	}
	return nil
}

func (m *coreModel) prepareHandoff(p *coreHandoffPanel, body *string) tea.Cmd {
	p.prepared, p.confirm, p.scroll, p.notice = nil, false, 0, ""
	ctx, stop := context.WithCancel(m.ctx)
	p.stop = stop
	c, params := m.client, p.params
	params.Body = body
	m.refresh(false)
	return func() tea.Msg {
		defer stop()
		result, err := c.PrepareHandoff(ctx, params)
		return coreHandoffPrepared{p, result, err}
	}
}

func (m *coreModel) applyHandoffPrepared(msg coreHandoffPrepared) {
	p := msg.panel
	if p != m.handoff || p.stop == nil {
		return
	}
	p.stopPrepare()
	result := msg.result
	switch {
	case msg.err != nil:
		p.notice = msg.err.Error()
	default:
		_, err := driver.NewHandoff(result.Body)
		if err != nil || result.Bytes != len(result.Body) || result.ConfirmationSHA256 == "" ||
			result.Source.Seq < 1 || result.Source.Seq > result.BaseSeq ||
			result.Target.Driver != p.params.Driver || result.Target.Model != p.params.Model ||
			(p.params.Mode != nil && result.Target.RequestedMode != *p.params.Mode) {
			m.invalidateHandoff("invalid_handoff · Core 返回的交接预览与请求不符")
		} else {
			p.prepared, p.editor = &result, nil
		}
	}
	m.reconcileHandoff()
	m.refresh(false)
}

func (m *coreModel) invalidateHandoff(reason string) {
	if p := m.handoff; p != nil && !p.stale {
		p.stopPrepare()
		p.prepared, p.editor, p.confirm, p.stale, p.scroll = nil, nil, false, true, 0
		p.notice = coreHandoffStale
		if reason != "" {
			p.notice = reason + " · " + p.notice
		}
	}
}

func (m *coreModel) reconcileHandoff() {
	if p := m.handoff; p != nil && !p.stale {
		switch {
		case m.binding.running:
			m.invalidateHandoff("run_busy · 当前根轮已开始")
		case p.turn != m.turnView() || p.instance != m.client.Negotiated().InstanceID ||
			p.selection != m.selections[m.draftKey] || p.input != m.input.Value() || !m.handoffBoundary():
			m.invalidateHandoff("")
		case p.prepared != nil:
			result := p.prepared
			if m.root.HeadSeq > result.BaseSeq ||
				(m.root.HeadSeq == result.BaseSeq && m.binding.selection != result.Source.Selection) {
				m.invalidateHandoff("")
			}
		}
	}
}

func (m *coreModel) handoffReady(p *coreHandoffPanel) bool {
	// The existing subscription applies the missing prefix when preparation is ahead.
	return p.prepared != nil && m.root.HeadSeq == p.prepared.BaseSeq && m.readyToWrite()
}

func (m *coreModel) handoffKey(p *coreHandoffPanel, msg tea.KeyPressMsg) tea.Cmd {
	pressed := msg.String()
	if pressed == "tab" && p.editor == nil && !p.stale {
		m.toggleMode()
		return nil
	}
	if p.stop != nil || p.stale {
		return nil
	}
	if p.editor != nil {
		switch pressed {
		case "enter":
			body := p.editor.text
			if _, err := driver.NewHandoff(body); err == nil {
				return m.prepareHandoff(p, &body)
			}
			p.notice = "invalid_handoff · 正文须为非空白 UTF-8，最多 8192 字节"
		case "ctrl+u":
			*p.editor = coreAnswerEditor{}
			p.notice = ""
		default:
			before := p.editor.text
			p.editor.key(msg)
			if p.editor.text != before {
				p.notice = ""
			}
		}
		m.refresh(false)
		return nil
	}
	switch pressed {
	case "left", "right":
		p.confirm = pressed == "right" && m.handoffReady(p)
	case "enter":
		if !m.handoffReady(p) {
			return nil
		}
		if !p.confirm {
			m.closePanel()
			return nil
		}
		return m.confirmHandoff(p)
	case "e":
		if m.handoffReady(p) {
			body := p.prepared.Body
			p.editor = &coreAnswerEditor{text: body, cursor: len(body)}
			p.prepared, p.confirm, p.scroll = nil, false, 0
		}
	default:
		m.scrollHandoff(&p.scroll, pressed, m.handoffRows(p), m.handoffActions(p))
		return nil
	}
	m.refresh(false)
	return nil
}

func (m *coreModel) confirmHandoff(p *coreHandoffPanel) tea.Cmd {
	m.reconcileHandoff()
	if !m.handoffReady(p) {
		m.refresh(false)
		return nil
	}
	request, result := p.params, p.prepared
	params := localipc.StartTurnParams{
		Workspace: request.Workspace, SessionID: &request.TreeID, Input: p.input,
		Driver: &request.Driver, Model: &request.Model, Provider: request.Provider, Mode: request.Mode,
		Handoff: &localipc.HandoffConfirmation{
			Confirmed: true, BaseSeq: result.BaseSeq, Body: result.Body, ConfirmationSHA256: result.ConfirmationSHA256,
		},
	}
	m.setPanel(coreNoPanel)
	return m.sendTurn(params, p.selection)
}

type coreHandoffInfo struct {
	turn    coreRunView
	stop    context.CancelFunc
	loading bool
	record  *localipc.TurnHandoffRecord
	notice  string
	scroll  int
}

type coreHandoffInfoReply struct {
	panel *coreHandoffInfo
	localipc.TurnHandoffResult
	err error
}

func (m *coreModel) openHandoffInfo() tea.Cmd {
	if m.handoffInfo != nil {
		m.closePanel()
		return nil
	}
	if m.root.RunID == "" || !m.readyToWrite() {
		return nil
	}
	m.setPanel(coreNoPanel)
	return m.queryHandoffInfo(m.turnView(), 0)
}

func (m *coreModel) refreshHandoffInfo() tea.Cmd {
	p := m.handoffInfo
	if p == nil || p.turn != m.turnView() || !m.readyToWrite() || m.ctx.Err() != nil {
		return nil
	}
	if !p.loading && (p.record == nil || p.record.State == localipc.HandoffUnconfirmed ||
		(p.record.State == localipc.HandoffApplied && p.record.Effective.Seq > 0)) {
		return nil
	}
	return m.queryHandoffInfo(p.turn, p.scroll)
}

func (m *coreModel) queryHandoffInfo(turn coreRunView, scroll int) tea.Cmd {
	m.stopHandoffInfo()
	ctx, stop := context.WithCancel(m.ctx)
	p := &coreHandoffInfo{turn: turn, stop: stop, loading: true, notice: "正在读取交接详情", scroll: scroll}
	m.handoffInfo = p
	m.refresh(false)
	c := m.client
	return func() tea.Msg {
		defer stop()
		result, err := c.GetTurnHandoff(ctx, p.turn.RunParams)
		return coreHandoffInfoReply{p, result, err}
	}
}

func (m *coreModel) stopHandoffInfo() {
	if p := m.handoffInfo; p != nil {
		p.stop()
		m.handoffInfo = nil
	}
}

func (m *coreModel) applyHandoffInfo(msg coreHandoffInfoReply) {
	p := msg.panel
	if p != m.handoffInfo || p.turn != m.turnView() {
		return
	}
	p.loading, p.record, p.notice = false, msg.Handoff, ""
	switch {
	case msg.err != nil:
		p.notice = msg.err.Error()
	case p.record == nil:
		p.notice = "此轮无交接记录"
	default:
		m.observeHandoffOutcome(p.turn.RunParams, p.record.State, p.record.Effective)
	}
	m.refresh(false)
}

type coreHandoffOutcome struct {
	state     string
	effective localipc.HandoffBinding
}

// Committed outcomes survive reopening a view and replaying older rows on the
// same Core. A root_view carries the effective selection but no binding sequence.
func (m *coreModel) observeHandoffOutcome(turn localipc.RunParams, state string, effective localipc.HandoffBinding) bool {
	outcome := m.handoffOutcomes[turn]
	switch state {
	case localipc.HandoffApplied:
		if outcome.state != state {
			outcome = coreHandoffOutcome{state: state}
		}
		if outcome.effective.Seq == 0 && effective.Seq > 0 {
			outcome.effective.Seq = effective.Seq
			if effective.Selection.Driver != "" {
				outcome.effective.Selection = effective.Selection
			}
		} else if outcome.effective.Selection.Driver == "" {
			outcome.effective.Selection = effective.Selection
		}
	case localipc.HandoffUnconfirmed:
		if outcome.state == "" {
			outcome = coreHandoffOutcome{state: state, effective: effective}
		}
	}
	if outcome.state == "" {
		return false
	}
	latest := turn.TreeID == m.root.TreeID && turn.RunID == m.binding.runID
	if latest && outcome.state == localipc.HandoffApplied && outcome.effective.Selection.Driver == "" {
		outcome.effective.Selection = m.binding.handoffTarget
	}
	if p := m.handoffInfo; p != nil && p.turn.RunParams == turn && p.record != nil {
		if outcome.state == localipc.HandoffApplied {
			if outcome.effective.Seq > 0 {
				if outcome.effective.Selection.Driver == "" {
					outcome.effective.Selection = p.record.Target
				}
				p.record.State = outcome.state
				p.record.Effective = outcome.effective
			}
		} else {
			p.record.State = outcome.state
			p.record.Effective = p.record.Source
		}
	}
	m.handoffOutcomes[turn] = outcome
	if outcome.effective.Selection.Driver == "" {
		// The application event may arrive after a source-only first screen.
		return false
	}
	if latest {
		m.binding.selection, m.binding.handoffState = outcome.effective.Selection, outcome.state
	}
	if turn == m.turnView().RunParams {
		m.root.Selection, m.root.HandoffState = outcome.effective.Selection, outcome.state
	}
	return true
}
