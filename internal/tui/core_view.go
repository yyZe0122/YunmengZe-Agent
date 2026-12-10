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
	coreSkillsPanel
)

func (m *coreModel) setPanel(mode corePanelMode) {
	m.stopSessions()
	m.modelPicker = nil
	if m.handoff != nil {
		m.handoff.stopPrepare()
		m.handoff = nil
	}
	m.stopHandoffInfo()
	m.slash.selected = ""
	m.panel, m.panelMode, m.confirm = "", mode, coreRunView{}
}

func (m *coreModel) openPanel(content string) {
	m.setPanel(coreNoPanel)
	m.panel = content
	m.refresh(false)
}

func (m *coreModel) togglePanel(mode corePanelMode) {
	if m.panelMode == mode {
		m.closePanel()
		return
	}
	m.setPanel(mode)
	m.output.reveal = mode == coreOutputPanel
	m.refresh(false)
}

func (m *coreModel) hasPanel() bool {
	return m.panel != "" || m.sessions != nil || m.modelPicker != nil || m.handoff != nil || m.handoffInfo != nil || m.panelMode != coreNoPanel
}

func (m *coreModel) closePanel() bool {
	if !m.hasPanel() {
		return false
	}
	if m.panelMode == coreInteractionPanel {
		m.interactions.hidden = true
	}
	m.setPanel(coreNoPanel)
	m.refresh(false)
	return true
}

func (m *coreModel) panelText() string {
	if p := m.handoff; p != nil {
		return m.pagedPanel(m.handoffRows(p), p.scroll, m.handoffActions(p))
	}
	if p := m.handoffInfo; p != nil {
		return m.pagedPanel(m.handoffInfoRows(p), p.scroll, nil)
	}
	if m.panelMode == coreInteractionPanel {
		return m.interactionText()
	}
	if m.panelMode == coreSkillsPanel {
		return m.pagedPanel(m.skillsRows(), m.slash.scroll, nil)
	}
	var lines []string
	if m.sessions != nil {
		lines = append(lines, cleanCoreText(m.sessionsText()))
	} else if m.modelPicker != nil {
		lines = append(lines, m.modelPickerText())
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
	if text := m.slashCompletionText(m.outputAndPanelHeight() - len(lines) - 1); text != "" {
		lines = append(lines, text)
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
	// The separator, turn state and key hints each take one row.
	return m.height - m.input.Height() - 3 - lipgloss.Height(m.selectionText())
}

func (m *coreModel) panelPage(actions []string) int {
	return max(1, m.outputAndPanelHeight()-len(actions)-1)
}

func (m *coreModel) pagedPanel(rows []string, scroll int, actions []string) string {
	page := m.panelPage(actions)
	start := min(scroll, max(0, len(rows)-page))
	text := strings.Join(rows[start:min(len(rows), start+page)], "\n")
	if len(actions) != 0 {
		text += "\n" + strings.Join(actions, "\n")
	}
	return text
}

func (m *coreModel) scrollPanel(scroll *int, pressed string, rows, actions []string) {
	page := m.panelPage(actions)
	end := max(0, len(rows)-page)
	at := min(*scroll, end)
	switch pressed {
	case "up":
		at--
	case "down":
		at++
	case "pgup":
		at -= page
	case "pgdown":
		at += page
	case "home":
		at = 0
	case "end":
		at = end
	default:
		return
	}
	*scroll = min(end, max(0, at))
	m.refresh(false)
}

func (m *coreModel) selectionText() string {
	source := m.binding.selection
	current := "当前 · Core 默认"
	if source.Driver != "" {
		current = strings.Join([]string{"当前", source.Driver, source.Model, source.Mode}, " · ")
	}
	if label := coreHandoffLabel(m.binding.handoffState); label != "" {
		current += " · " + label
	}
	lines := []string{current}
	next := m.selections[m.draftKey]
	if next != (coreTurnSelection{}) {
		fields := []string{"下一轮"}
		if next.model != nil {
			driverID := next.model.targetDriver(m.currentDriver())
			if driverID == "" {
				driverID = "沿用当前 Driver"
			}
			fields = append(fields, driverID, next.model.ref)
		}
		if next.mode != nil {
			fields = append(fields, string(*next.mode))
		}
		if next.needsHandoff(source) {
			fields = append(fields, "需交接确认")
		}
		lines = append(lines, strings.Join(fields, " · "))
	}
	for i, line := range lines {
		lines[i] = cleanCoreText(answerLine.Replace(line))
	}
	return ansi.Hardwrap(strings.Join(lines, "\n"), m.width, true)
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
	if m.initialModelError != "" {
		notices = append(notices, "--model · "+cleanCoreText(m.initialModelError)+" · 使用 /model 或 Ctrl+L 改选或清除模型")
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
		footer = append(footer, "轮次 "+id[:min(8, len(id))], "F7 交接详情")
	}
	before := m.viewport.View() + "\n"
	if panel := m.panelText(); panel != "" {
		before += accent.Render(panel) + "\n"
	}
	before += muted.Render(strings.Repeat("─", m.width)) + "\n"
	view := tea.NewView(before + m.input.View() + "\n" +
		accent.Render(ansi.Truncate(cleanCoreText(strings.Join(footer, " · ")), m.width, "…")) + "\n" +
		accent.Render(m.selectionText()) + "\n" +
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
	case m.handoff != nil:
		if m.handoff.stop != nil || m.handoff.stale {
			return "Esc 放弃"
		}
		if m.handoff.editor != nil {
			return "Enter 重新准备 · Shift+Enter 换行 · Ctrl+U 清空 · Esc 放弃"
		}
		if !m.handoffReady(m.handoff) {
			return "PgUp/PgDn 滚动 · Esc 放弃"
		}
		return "←→ 选择 · Enter 执行 · e 编辑 · PgUp/PgDn 滚动 · Esc 放弃"
	case m.handoffInfo != nil:
		return "PgUp/PgDn 滚动 · Esc/F7 收起"
	case m.panelMode == coreInteractionPanel:
		return m.interactionHints()
	case m.panelMode == coreSkillsPanel:
		return "↑↓ / PgUp/PgDn 滚动 · Esc 收起"
	case m.sessions != nil:
		return "↑↓ 选择 · Enter 打开 · Esc 收起 · F5 任务树"
	case m.modelPicker != nil:
		if m.modelPicker.editor != nil {
			return "←→ 编辑 · Enter 暂存 · Esc 收起"
		}
		return "↑↓ 选择 · Enter 确认 · Esc 收起"
	case m.panelMode == coreTasksPanel:
		return "↑↓ 选择 · ←→ 折叠/展开 · Esc/F5 收起"
	case m.panelMode == coreOutputPanel && m.output.focus == (coreBlockID{}):
		return "Esc/Ctrl+O 返回 · Ctrl+C 退出"
	case m.panelMode == coreOutputPanel:
		return "↑↓ 选择 · Enter 展开/折叠 · Esc 返回 · PgUp/PgDn 滚动"
	case m.panel != "":
		return "Esc 收起面板"
	}
	if matches, notice := m.slashMatches(); len(matches) != 0 || notice != "" {
		if len(matches) != 0 {
			return "↑↓ 选择 · 选中后 Enter 补全 · Esc 收起 · Tab 模式"
		}
		return "Esc 收起候选 · Tab 模式"
	}
	hints := "Ctrl+L 模型 · Tab 模式 · F5 任务树 · F6 待项 · Ctrl+O 输出 · Ctrl+S 会话"
	if m.canCancel() {
		return hints + " · Esc 取消 · Ctrl+C 退出"
	}
	if m.readyToWrite() && !m.busy() && m.initialModelError == "" {
		return hints + " · Enter 发送 · Shift+Enter 换行 · Ctrl+C 退出"
	}
	return hints + " · PgUp/PgDn 滚动 · Ctrl+C 退出"
}
