package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

type corePanelMode uint8

const (
	coreNoPanel corePanelMode = iota
	coreTasksPanel
	coreOutputPanel
	coreInteractionPanel
)

func (m *coreModel) openPanel(content string) {
	m.stopSessions()
	m.panel, m.panelMode = content, coreNoPanel
	m.confirm = coreRunView{}
	m.refresh(false)
}

func (m *coreModel) togglePanel(mode corePanelMode) {
	if m.panelMode == mode {
		m.closePanel()
		return
	}
	m.stopSessions()
	m.panel, m.panelMode, m.confirm = "", mode, coreRunView{}
	m.output.reveal = mode == coreOutputPanel
	m.refresh(false)
}

func (m *coreModel) hasPanel() bool {
	return m.panel != "" || m.sessions != nil || m.panelMode != coreNoPanel
}

func (m *coreModel) closePanel() bool {
	if !m.hasPanel() {
		return false
	}
	m.stopSessions()
	if m.panelMode == coreInteractionPanel {
		m.interactions.hidden = true
	}
	m.panel, m.panelMode = "", coreNoPanel
	m.refresh(false)
	return true
}

func (m *coreModel) panelText() string {
	if m.panelMode == coreInteractionPanel {
		return m.interactionText()
	}
	var lines []string
	if m.sessions != nil {
		lines = append(lines, cleanCoreText(m.sessionsText()))
	} else if m.panelMode == coreOutputPanel && m.output.focus == (coreBlockID{}) {
		lines = append(lines, "暂无可展开的输出")
	} else if m.panel != "" {
		lines = append(lines, cleanCoreText(m.panel))
	}
	if m.busy() {
		lines = append(lines, "本轮运行中，输入保留为下一轮草稿")
	}
	if m.confirm.gen != 0 && m.confirm == m.turnView() {
		lines = append(lines, "取消当前轮？再按 Esc 或 Enter 确认")
	}
	panel := ansi.Wrap(strings.Join(lines, "\n"), m.width, "")
	if m.panelMode != coreTasksPanel {
		return panel
	}
	budget := m.outputAndPanelHeight() - 1 // Keep one reply row visible.
	if panel == "" {
		return m.taskTreeText(budget)
	}
	return m.taskTreeText(budget-lipgloss.Height(panel)) + "\n" + panel
}

func (m *coreModel) outputAndPanelHeight() int {
	return m.height - m.input.Height() - 3 // The separator, status and key hints each take one row.
}

func (m *coreModel) refresh(bottom bool) {
	bottom = bottom || m.viewport.AtBottom()
	var lines []string
	if m.root.RunID != "" && m.target.RunID == m.root.RunID {
		lines = append(lines, ansi.Hardwrap("轮次 "+m.root.RunID, m.width, true))
	}
	output, focus := m.outputText()
	if output != "" {
		if focus >= 0 && len(lines) != 0 {
			focus += strings.Count(lines[0], "\n") + 1
		}
		lines = append(lines, output)
	}
	var notices []string
	if m.partial {
		notices = append(notices, "部分会话无法读取，最近会话结果可能不完整")
	}
	if m.truncated {
		notices = append(notices, "事件历史已截断")
	}
	if m.notice != "" {
		notices = append(notices, cleanCoreText(m.notice))
	}
	if len(notices) != 0 {
		lines = append(lines, ansi.Wrap(strings.Join(notices, "\n"), m.width, ""))
	}
	panelHeight := 0
	if panel := m.panelText(); panel != "" {
		panelHeight = lipgloss.Height(panel)
	}
	m.viewport.SetWidth(m.width)
	m.viewport.SetHeight(max(1, m.outputAndPanelHeight()-panelHeight))
	m.viewport.SetContent(strings.Join(lines, "\n"))
	if focus >= 0 {
		if m.output.reveal {
			m.viewport.SetYOffset(focus)
			m.output.reveal = false
		}
	} else if bottom {
		m.viewport.GotoBottom()
	}
}

func (m *coreModel) View() tea.View {
	state := m.root.State
	switch m.phase {
	case coreOpening:
		state = "正在打开会话"
	case coreCheckingReceipt, coreRebuilding:
		state = "正在读取轮次"
	case coreReconnecting:
		state = "正在重新连接"
	case coreBlocked:
		if state == "" {
			state = "会话不可用"
		}
	}
	if state == "" {
		state = "新会话"
	}
	footer := []string{state}
	if n := len(m.root.Pending); n != 0 {
		pending := fmt.Sprintf("待项 %d", n)
		if m.panelMode != coreInteractionPanel {
			pending += " (F6)"
		}
		footer = append(footer, pending)
	}
	if id := m.root.TreeID; id != "" {
		footer = append(footer, id[:min(8, len(id))])
	}
	if id := m.root.RunID; id != "" {
		footer = append(footer, "轮次 "+id[:min(8, len(id))])
	}
	if selection := m.root.Selection; selection.Driver != "" {
		footer = append(footer, selection.Driver, selection.Model, selection.Mode)
	}
	before := m.viewport.View() + "\n"
	if panel := m.panelText(); panel != "" {
		before += accent.Render(panel) + "\n"
	}
	before += muted.Render(strings.Repeat("─", m.width)) + "\n"
	view := tea.NewView(before + m.input.View() + "\n" +
		accent.Render(ansi.Truncate(cleanCoreText(strings.Join(footer, " · ")), m.width, "…")) + "\n" +
		muted.Render(ansi.Truncate(m.keyHints(), m.width, "…")))
	view.AltScreen = true
	view.KeyboardEnhancements.ReportEventTypes = true
	if cursor := m.input.Cursor(); cursor != nil && !m.hasPanel() {
		cursor.Y += strings.Count(before, "\n")
		view.Cursor = cursor
	}
	return view
}

func (m *coreModel) keyHints() string {
	switch {
	case m.panelMode == coreInteractionPanel:
		return m.interactionHints()
	case m.sessions != nil:
		return "↑↓ 选择 · Enter 打开 · Esc 收起 · F5 任务树"
	case m.panelMode == coreTasksPanel:
		return "↑↓ 选择 · ←→ 折叠/展开 · Esc/F5 收起"
	case m.panelMode == coreOutputPanel && m.output.focus == (coreBlockID{}):
		return "Esc/Ctrl+O 返回 · Ctrl+C 退出"
	case m.panelMode == coreOutputPanel:
		return "↑↓ 选择 · Enter 展开/折叠 · Esc 返回 · PgUp/PgDn 滚动"
	case m.panel != "":
		return "Esc 收起面板"
	}
	hints := "F5 任务树 · F6 待项 · Ctrl+O 输出 · Ctrl+S 会话"
	if m.canCancel() {
		return hints + " · Esc 取消 · Ctrl+C 退出"
	}
	if m.readyToWrite() && !m.busy() {
		return hints + " · Enter 发送 · Shift+Enter 换行 · Ctrl+C 退出"
	}
	return hints + " · PgUp/PgDn 滚动 · Ctrl+C 退出"
}
