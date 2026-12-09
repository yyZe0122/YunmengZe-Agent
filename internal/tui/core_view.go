package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func (m *coreModel) openPanel(content string) {
	m.stopSessions()
	m.panel = content
	m.confirm = coreRunView{}
	m.refresh(false)
}

func (m *coreModel) closePanel() bool {
	if m.panel == "" && m.sessions == nil {
		return false
	}
	m.stopSessions()
	m.panel = ""
	m.refresh(false)
	return true
}

func (m *coreModel) panelText() string {
	var lines []string
	if m.sessions != nil {
		lines = append(lines, cleanText(m.sessionsText()))
	} else if m.panel != "" {
		lines = append(lines, cleanText(m.panel))
	}
	if m.busy() {
		lines = append(lines, "本轮运行中，输入保留为下一轮草稿")
	}
	if m.confirm.gen != 0 && m.confirm == m.turnView() {
		lines = append(lines, "取消当前轮？再按 Esc 或 Enter 确认")
	}
	return ansi.Wrap(strings.Join(lines, "\n"), m.width, "")
}

func (m *coreModel) refresh(bottom bool) {
	bottom = bottom || m.viewport.AtBottom()
	var lines []string
	if m.root.RunID != "" && m.target.RunID == m.root.RunID {
		lines = append(lines, "轮次 "+m.root.RunID)
	}
	if m.root.RootReply.Text != "" {
		lines = append(lines, cleanText(m.root.RootReply.Text))
	}
	if m.partial {
		lines = append(lines, "部分会话无法读取，最近会话结果可能不完整")
	}
	if m.truncated {
		lines = append(lines, "事件历史已截断")
	}
	if m.root.RootReply.Truncated {
		lines = append(lines, "根回复节选已截断")
	}
	if len(m.root.Pending) != 0 {
		lines = append(lines, fmt.Sprintf("待项 %d", len(m.root.Pending)))
	}
	if m.notice != "" {
		lines = append(lines, cleanText(m.notice))
	}
	panelHeight := 0
	if panel := m.panelText(); panel != "" {
		panelHeight = lipgloss.Height(panel)
	}
	m.viewport.SetWidth(m.width)
	m.viewport.SetHeight(max(1, m.height-m.input.Height()-panelHeight-3))
	m.viewport.SetContent(ansi.Wrap(strings.Join(lines, "\n"), m.width, ""))
	if bottom {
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
	if id := m.root.TreeID; id != "" {
		footer = append(footer, id[:min(8, len(id))])
	}
	if selection := m.root.Selection; selection.Driver != "" {
		footer = append(footer, selection.Driver, selection.Model, selection.Mode)
	}
	hints := "Shift+Enter 换行 · PgUp/PgDn 滚动 · Ctrl+C 退出"
	if m.sessions != nil {
		hints = "↑↓ 选择 · Enter 打开 · Esc 收起 · Ctrl+S 会话"
	} else if m.panel != "" {
		hints = "Esc 收起面板 · " + hints
	} else if m.canCancel() {
		hints = "Esc 取消 · " + hints
	} else if m.phase == coreReady && m.work == nil && !m.busy() {
		hints = "Enter 发送 · " + hints
	}
	if m.sessions == nil && m.panel == "" {
		hints = "Ctrl+S 会话 · " + hints
	}
	before := m.viewport.View() + "\n"
	if panel := m.panelText(); panel != "" {
		before += accent.Render(panel) + "\n"
	}
	before += muted.Render(strings.Repeat("─", m.width)) + "\n"
	view := tea.NewView(before + m.input.View() + "\n" +
		accent.Render(ansi.Truncate(cleanText(strings.Join(footer, " · ")), m.width, "…")) + "\n" +
		muted.Render(ansi.Truncate(hints, m.width, "…")))
	view.AltScreen = true
	if cursor := m.input.Cursor(); cursor != nil && m.sessions == nil {
		cursor.Y += strings.Count(before, "\n")
		view.Cursor = cursor
	}
	return view
}
