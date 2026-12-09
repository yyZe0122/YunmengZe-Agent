package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

func (m *coreModel) interactionHeader(card *coreInteractionCard) []string {
	kind := "提问"
	if card.key.Kind == localipc.ApprovalKind {
		kind = "审批"
	} else if card.detail != nil {
		if *card.detail.Multiple {
			kind += " · 多选"
		} else {
			kind += " · 单选"
		}
	}
	path := m.interactionPath(card.key.TaskID)
	if len(path) == 0 {
		path = []string{card.key.TaskID}
	}
	for i, id := range path {
		path[i] = id[:8]
	}
	q := &m.interactions
	header := fmt.Sprintf("%d/%d · %s · %s", q.focus+1, len(q.cards), kind, strings.Join(path, " → "))
	return m.interactionLines(header)
}

func (m *coreModel) interactionStatus(card *coreInteractionCard) string {
	switch {
	case card.unknown:
		return "run_unresolved · 应答结果未知，请重新打开会话核实"
	case card.submitted:
		return "已提交，等待 Core 更新"
	case m.answerInFlight(card):
		return "正在提交应答"
	case m.phase == coreBlocked:
		return "会话暂不可用"
	case m.phase != coreReady:
		return "正在核实待项"
	case card.notice != "":
		return card.notice
	case card.detail == nil:
		return "正在读取详情"
	default:
		return ""
	}
}

func (m *coreModel) interactionLines(s string) []string {
	return strings.Split(ansi.Hardwrap(cleanCoreText(s), m.width, true), "\n")
}

func (m *coreModel) interactionRows(card *coreInteractionCard) (rows []string, first, end int) {
	first, end = -1, -1
	if card.detail == nil || m.phase != coreReady {
		return
	}
	add := func(s string) { rows = append(rows, m.interactionLines(s)...) }
	choice := func(i int, label string) {
		prefix := "  "
		if i == card.choice {
			first = len(rows)
			prefix = "› "
		}
		add(prefix + label)
		if i == card.choice {
			end = len(rows)
		}
	}
	if card.key.Kind == localipc.ApprovalKind {
		add(card.detail.Summary)
		add("影响 · " + coreEffects(driver.Permission(*card.detail.Effects)))
		choice(0, "允许")
		choice(1, "拒绝")
		return
	}
	add(card.detail.Question)
	for i, option := range card.detail.Options {
		mark := "○"
		if *card.detail.Multiple {
			mark = "☐"
			if card.selected[i] {
				mark = "☑"
			}
		} else if i == card.choice {
			mark = "●"
		}
		choice(i, mark+" "+option)
	}
	choice(len(card.selected), "手输答案")
	if card.manuallyFocused() {
		rows = append(rows, coreAnswerEditorText(card.editor, m.width))
		end = len(rows)
	} else if draft := card.editor.text; draft != "" {
		rows = append(rows, ansi.Truncate(cleanCoreText(answerLine.Replace(draft)), m.width, "…"))
	}
	return
}

var answerLine = strings.NewReplacer("\n", "↵", "\t", "⇥", "\r", "␍")

func coreAnswerEditorText(editor coreAnswerEditor, width int) string {
	before := cleanCoreText(answerLine.Replace(editor.text[:editor.cursor]))
	after := cleanCoreText(answerLine.Replace(editor.text[editor.cursor:]))
	start := max(0, ansi.StringWidth(before)-width+4)
	before = ansi.TruncateLeft(before, start, "…")
	return "  " + ansi.Truncate(before+"▏"+after, width-2, "…")
}

func coreEffects(effects driver.Permission) string {
	var names []string
	for _, effect := range []struct {
		bit   driver.Permission
		label string
	}{
		{driver.FileWrite, "写入文件"}, {driver.Shell, "执行命令"},
		{driver.MCP, "调用 MCP"}, {driver.Task, "启动子任务"},
	} {
		if effects&effect.bit != 0 {
			names = append(names, effect.label)
		}
	}
	if unknown := effects &^ driver.AllEffects; unknown != 0 {
		names = append(names, fmt.Sprintf("未知影响 0x%x", unknown))
	}
	if len(names) == 0 {
		return "无"
	}
	return strings.Join(names, "、")
}

func (m *coreModel) interactionPage(card *coreInteractionCard) int {
	budget := m.outputAndPanelHeight() - 1 - len(m.interactionHeader(card))
	if notice := m.interactionStatus(card); notice != "" {
		budget -= len(m.interactionLines(notice))
	}
	return max(1, budget)
}

func (m *coreModel) clampInteractionScroll(card *coreInteractionCard) {
	rows, _, _ := m.interactionRows(card)
	card.scroll = min(card.scroll, max(0, len(rows)-m.interactionPage(card)))
}

func (m *coreModel) revealInteractionChoice(card *coreInteractionCard) {
	rows, first, end := m.interactionRows(card)
	page := m.interactionPage(card)
	if first >= 0 {
		card.scroll = max(card.scroll, end-page)
		card.scroll = min(card.scroll, first, max(0, len(rows)-page))
	}
}

func (m *coreModel) interactionText() string {
	card := m.currentInteraction()
	header := m.interactionHeader(card)
	notice := m.interactionStatus(card)
	rows, _, _ := m.interactionRows(card)
	page := m.interactionPage(card)
	start := min(card.scroll, max(0, len(rows)-page))
	lines := append(header, rows[start:min(len(rows), start+page)]...)
	if notice != "" {
		lines = append(lines, m.interactionLines(notice)...)
	}
	return strings.Join(lines, "\n")
}

func (m *coreModel) interactionHints() string {
	card := m.currentInteraction()
	hints := "←→ 切卡 · Esc/F6 收起"
	switch {
	case !m.canEditInteraction(card):
		return hints
	case card.key.Kind == localipc.ApprovalKind:
		return hints + " · ↑↓ 选择 · Enter 确认 · PgUp/PgDn 滚动"
	case *card.detail.Multiple:
		return hints + " · ↑↓ 选项/手输 · Space 勾选 · Enter 回答 · PgUp/PgDn 滚动"
	default:
		return hints + " · ↑↓ 选项/手输 · Enter 回答 · PgUp/PgDn 滚动"
	}
}
