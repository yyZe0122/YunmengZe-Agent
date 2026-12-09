package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

type coreSessionPicker struct {
	gen    uint64
	client *coreclient.Client
	stop   context.CancelFunc
	localipc.ListRootsResult
	focus   int
	loading bool
	redial  bool
	notice  string
}

type coreSessionsMsg struct {
	picker *coreSessionPicker
	client *coreclient.Client
	list   localipc.ListRootsResult
	err    error
}

func (m *coreModel) openSessions() tea.Cmd {
	p := &coreSessionPicker{gen: m.gen, client: m.client, loading: true}
	m.sessions, m.panel, m.panelMode, m.confirm = p, "", coreNoPanel, coreRunView{}
	m.refresh(false)
	return m.querySessions(p)
}

func (m *coreModel) querySessions(p *coreSessionPicker) tea.Cmd {
	ctx, stop := context.WithCancel(m.ctx)
	p.stop, p.redial = stop, false
	client, params := p.client, localipc.ListRootsParams{Workspace: m.cfg.Workspace}
	return func() tea.Msg {
		list, err := client.ListRoots(ctx, params)
		return coreSessionsMsg{picker: p, client: client, list: list, err: err}
	}
}

func (m *coreModel) stopSessions() {
	if p := m.sessions; p != nil {
		p.stop()
		if w := m.resumeWork(); w != nil && w.picker == p {
			w.stop()
		}
		m.sessions = nil
	}
}

func (m *coreModel) applySessions(msg coreSessionsMsg) {
	p := msg.picker
	if p != m.sessions || p.gen != m.gen || msg.client != p.client || !p.loading {
		return
	}
	p.stop()
	if m.canRedial(msg.err) && m.ctx.Err() == nil {
		p.redial = true
		return
	}
	m.finishSessions(p, msg.list, msg.err)
}

func (m *coreModel) retrySessions() tea.Cmd {
	p := m.sessions
	if p == nil || !p.redial || m.work != nil || m.resume != nil || m.ctx.Err() != nil {
		return nil
	}
	p.redial = false
	client, life, cfg := p.client, m.ctx, m.cfg
	w := &coreWork{kind: coreListSessions, picker: p}
	cmd := m.begin(w, func(ctx context.Context) coreWorkResult {
		next, changed, err := redialCore(ctx, life, client, cfg.Redial)
		r := coreWorkResult{client: next, instanceChanged: changed, err: err}
		if err == nil {
			r.list, r.err = next.ListRoots(ctx, localipc.ListRootsParams{Workspace: cfg.Workspace})
		}
		return r
	})
	p.stop = w.stop
	return cmd
}

func (m *coreModel) finishSessions(p *coreSessionPicker, list localipc.ListRootsResult, err error) {
	p.loading = false
	if err != nil {
		p.notice = err.Error()
	} else {
		p.ListRootsResult = list
	}
	m.refresh(false)
}

func (m *coreModel) sessionsKey(pressed string) tea.Cmd {
	p := m.sessions
	if w := m.resumeWork(); len(p.Roots) == 0 || w != nil && w.picker == p {
		return nil
	}
	switch pressed {
	case "up":
		p.focus = max(0, p.focus-1)
	case "down":
		p.focus = min(len(p.Roots)-1, p.focus+1)
	case "enter":
		return m.resumeView(CoreTarget{TreeID: p.Roots[p.focus].RootID})
	default:
		return nil
	}
	m.refresh(false)
	return nil
}

func (m *coreModel) resumeCommand(args []string) tea.Cmd {
	m.confirm = coreRunView{}
	if len(args) == 1 {
		m.input.Reset()
		return m.openSessions()
	}
	if args[0] == "/sessions" || len(args) > 3 || !coreID.MatchString(args[1]) ||
		len(args) == 3 && !coreID.MatchString(args[2]) {
		m.resumeNotice("用法 /sessions 或 /resume [会话 ID [轮次 ID]]，ID 须为 32 位小写十六进制")
		return nil
	}
	target := CoreTarget{TreeID: args[1]}
	if len(args) == 3 {
		target.RunID = args[2]
	}
	if m.canResume() {
		m.input.Reset()
	}
	return m.resumeView(target)
}

func (m *coreModel) resumeView(target CoreTarget) tea.Cmd {
	if !m.canResume() {
		m.resumeNotice("请等待当前 Core 请求完成")
		return nil
	}
	m.confirm = coreRunView{}
	m.resumeNotice("正在打开会话")
	w := &coreWork{kind: coreResume, target: target, picker: m.sessions}
	if target.RunID != "" && target.TreeID == m.root.TreeID && target.RunID == m.root.RunID {
		w.turn = m.turnView()
	}
	return m.lookupResume(w)
}

func (m *coreModel) lookupResume(w *coreWork) tea.Cmd {
	c, life, cfg, prior := m.client, m.ctx, m.cfg, m.root
	prior.TreeState = slices.Clone(prior.TreeState) // The current stream can still update its nodes.
	target, canRedial := w.target, m.work == nil && cfg.Persistent && cfg.Redial != nil
	return m.begin(w, func(ctx context.Context) coreWorkResult {
		var r coreWorkResult
		r.root, r.partial, r.keepOutput, r.err = locateCoreView(ctx, c, cfg.Workspace, target, prior, "")
		if canRedial && coreTransportLost(r.err) && ctx.Err() == nil {
			r.client, r.instanceChanged, r.err = redialCore(ctx, life, c, cfg.Redial)
			if r.err == nil {
				r.root, r.partial, r.keepOutput, r.err = locateCoreView(ctx, r.client, cfg.Workspace, target, prior, "")
			}
		}
		return r
	})
}

func (m *coreModel) resumeWork() *coreWork {
	if m.resume != nil {
		return m.resume
	}
	if m.work != nil && m.work.kind == coreResume {
		return m.work
	}
	return nil
}

func (m *coreModel) stopResume() {
	if m.resume != nil {
		m.resume.stop()
		m.resume = nil
	}
}

func (m *coreModel) canResume() bool {
	return m.resume == nil && (m.work == nil || m.work.kind == coreAnswer && (m.phase == coreReady || m.phase == coreReconnecting))
}

func (m *coreModel) finishConcurrentResume(w *coreWork) {
	w.stop()
	if m.canRedial(w.result.err) && (w.picker == nil || w.picker == m.sessions) {
		w.retryResume = true
		return
	}
	m.resume = nil
	m.finishResume(w)
	m.refresh(true)
}

func (m *coreModel) retryResume() tea.Cmd {
	w := m.resume
	if m.work != nil || w == nil || !w.retryResume {
		return nil
	}
	m.resume = nil
	if w.picker != nil && w.picker != m.sessions || m.ctx.Err() != nil {
		return nil
	}
	return m.lookupResume(w)
}

func (m *coreModel) finishResume(w *coreWork) {
	if m.ctx.Err() != nil || w.picker != nil && w.picker != m.sessions {
		return
	}
	if w.result.err != nil {
		m.resumeNotice(w.result.err.Error())
		return
	}
	priorOutput := w.priorOutput
	if w.turn == m.turnView() {
		priorOutput = m.output.blocks
	}
	recovering := m.phase == coreReconnecting && m.work != nil && m.work.kind == coreAnswer
	m.resetView(w.target)
	m.finishLoad(w.result, priorOutput)
	if recovering {
		m.phase = coreReconnecting
	}
}

func (m *coreModel) resumeNotice(notice string) {
	if m.sessions != nil {
		m.sessions.notice = notice
	} else {
		m.notice = notice
	}
	m.refresh(false)
}

func (m *coreModel) sessionsText() string {
	p := m.sessions
	lines := []string{"工作区会话"}
	switch {
	case p.loading:
		lines = append(lines, "正在读取会话")
	case len(p.Roots) != 0:
		visible := min(len(p.Roots), max(1, (m.height-m.input.Height())/2-4))
		start := min(max(0, p.focus-visible/2), len(p.Roots)-visible)
		now := time.Now()
		for i := start; i < start+visible; i++ {
			root := p.Roots[i]
			at, _ := time.Parse(time.RFC3339Nano, root.UpdatedAt) // Validated by the IPC decoder.
			row := root.RootID[:8] + " · " + relativeRootTime(now.Sub(at))
			if i == p.focus {
				lines = append(lines, "› "+row, "  "+root.RootID+" · "+root.UpdatedAt)
			} else {
				lines = append(lines, "  "+row)
			}
		}
	case p.notice == "":
		lines = append(lines, "此工作区暂无会话")
	}
	if p.Truncated {
		lines = append(lines, "仅显示最近 50 棵")
	}
	if p.Partial {
		lines = append(lines, "部分会话因损坏无法列出")
	}
	if p.notice != "" {
		lines = append(lines, p.notice)
	}
	return strings.Join(lines, "\n")
}

func relativeRootTime(age time.Duration) string {
	direction := "前"
	if age < 0 {
		age, direction = age.Abs(), "后"
	}
	switch {
	case age < time.Minute:
		return "刚刚"
	case age < time.Hour:
		return fmt.Sprintf("%d 分钟%s", age/time.Minute, direction)
	case age < 24*time.Hour:
		return fmt.Sprintf("%d 小时%s", age/time.Hour, direction)
	default:
		return fmt.Sprintf("%d 天%s", age/(24*time.Hour), direction)
	}
}
