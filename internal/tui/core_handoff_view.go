package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

func coreHandoffLabel(state string) string {
	switch state {
	case localipc.HandoffPending:
		return "交接待投递"
	case localipc.HandoffApplied:
		return "交接已生效"
	case localipc.HandoffUnconfirmed:
		return "交接未确认"
	default:
		return ""
	}
}

func coreHandoffSelection(s localipc.HandoffSelection) string {
	return fmt.Sprintf("%s · %s · 请求 %s · 生效 %s", s.Driver, s.Model, s.RequestedMode, s.Mode)
}

var handoffDisplay = strings.NewReplacer("\t", "⇥", "\r", "␍")

func (m *coreModel) handoffLines(s string) []string {
	return strings.Split(ansi.Hardwrap(cleanCoreText(handoffDisplay.Replace(s)), m.width, true), "\n")
}

func handoffBodyText(body string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || r == '\r':
			return r
		case r < ' ':
			return '␀' + r
		case r == 0x7f:
			return '␡'
		case r >= 0x80 && r <= 0x9f:
			return '�'
		default:
			return r
		}
	}, body)
}

func (m *coreModel) handoffRows(p *coreHandoffPanel) []string {
	lines := []string{"根轮交接确认"}
	if p.stop != nil {
		lines = append(lines, "正在准备交接")
	}
	if p.notice != "" {
		lines = append(lines, p.notice)
	}
	if p.editor != nil {
		lines = append(lines, fmt.Sprintf("编辑正文 · %d / %d 字节 · Enter 重新准备", len(p.editor.text), driver.MaxHandoffBytes),
			coreAnswerEditorText(*p.editor, m.width))
	} else if result := p.prepared; result != nil {
		lines = append(lines, "来源 "+coreHandoffSelection(result.Source.Selection),
			"  → "+coreHandoffSelection(result.Target),
			fmt.Sprintf("base_seq %d · %d / %d 字节", result.BaseSeq, result.Bytes, driver.MaxHandoffBytes))
		if !m.handoffReady(p) {
			lines = append(lines, "正在追平树头")
		}
		lines = append(lines, handoffBodyText(result.Body))
	}
	return m.handoffLines(strings.Join(lines, "\n"))
}

func (m *coreModel) handoffActions(p *coreHandoffPanel) []string {
	if !m.handoffReady(p) {
		return nil
	}
	if p.confirm {
		return m.handoffLines("  放弃    › 确认并发送")
	}
	return m.handoffLines("› 放弃      确认并发送")
}

func (m *coreModel) handoffInfoRows(p *coreHandoffInfo) []string {
	lines := []string{"交接详情 · " + p.turn.RunID}
	if p.notice != "" {
		lines = append(lines, p.notice)
	}
	if record := p.record; record != nil {
		lines = append(lines,
			record.State+" · "+coreHandoffLabel(record.State),
			"来源 "+coreHandoffSelection(record.Source.Selection),
			"  → "+coreHandoffSelection(record.Target),
			fmt.Sprintf("effective_binding · seq %d · %s", record.Effective.Seq, coreHandoffSelection(record.Effective.Selection)),
			"backend_ref "+record.Effective.Selection.BackendRef,
			fmt.Sprintf("base_seq %d · %d 字节", record.BaseSeq, record.Bytes),
			"sha256 "+record.SHA256, "confirmation_sha256", record.ConfirmationSHA256,
		)
	}
	return m.handoffLines(strings.Join(lines, "\n"))
}

func (m *coreModel) handoffPage(actions []string) int {
	return max(1, m.outputAndPanelHeight()-len(actions)-1)
}

func (m *coreModel) pagedHandoff(rows []string, scroll int, actions []string) string {
	page := m.handoffPage(actions)
	start := min(scroll, max(0, len(rows)-page))
	text := strings.Join(rows[start:min(len(rows), start+page)], "\n")
	if len(actions) != 0 {
		text += "\n" + strings.Join(actions, "\n")
	}
	return text
}

func (m *coreModel) scrollHandoff(scroll *int, pressed string, rows, actions []string) {
	page := m.handoffPage(actions)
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
