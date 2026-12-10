package tui

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

const coreAnswerLimit = 8 << 10

// Keep the entered UTF-8 bytes, including pasted tabs, newlines and U+FFFD.
// The card sanitizes a separate copy when it renders this editor.
type coreAnswerEditor struct {
	text   string
	cursor int
}

func (e *coreAnswerEditor) insert(text string) {
	e.text = e.text[:e.cursor] + text + e.text[e.cursor:]
	e.cursor += len(text)
}

func (e *coreAnswerEditor) key(msg tea.KeyPressMsg) {
	pressed := msg.String()
	switch pressed {
	case "shift+enter", "ctrl+j":
		e.insert("\n")
	case "tab":
		e.insert("\t")
	case "home", "ctrl+a":
		e.cursor = 0
	case "end", "ctrl+e":
		e.cursor = len(e.text)
	case "left", "ctrl+b", "backspace":
		_, n := utf8.DecodeLastRuneInString(e.text[:e.cursor])
		if pressed == "backspace" {
			e.text = e.text[:e.cursor-n] + e.text[e.cursor:]
		}
		e.cursor -= n
	case "right", "ctrl+f", "delete":
		_, n := utf8.DecodeRuneInString(e.text[e.cursor:])
		if pressed == "delete" {
			e.text = e.text[:e.cursor] + e.text[e.cursor+n:]
		} else {
			e.cursor += n
		}
	default:
		e.insert(msg.Text)
	}
}

func (c *coreInteractionCard) manuallyFocused() bool {
	return c.key.Kind == localipc.QuestionKind && c.choice == len(c.selected)
}

func (m *coreModel) answerInFlight(card *coreInteractionCard) bool {
	return m.work != nil && m.work.kind == coreAnswer && m.work.answer == card.key
}

func (m *coreModel) canEditInteraction(card *coreInteractionCard) bool {
	return m.phase == coreReady && card.detail != nil && !card.submitted && !card.unknown && !m.answerInFlight(card)
}

func (m *coreModel) interactionKey(msg tea.KeyPressMsg) tea.Cmd {
	q := &m.interactions
	card := m.currentInteraction()
	pressed := msg.String()
	switch pressed {
	case "left", "right":
		next := max(0, q.focus-1)
		if pressed == "right" {
			next = min(len(q.cards)-1, q.focus+1)
		}
		if next != q.focus {
			q.focus = next
			q.cards[next].retryDetail()
			m.refresh(false)
		}
		return nil
	case "pgup", "pgdown":
		if pressed == "pgup" {
			card.scroll = max(0, card.scroll-m.interactionPage(card))
		} else {
			card.scroll += m.interactionPage(card)
		}
		m.clampInteractionScroll(card)
		m.refresh(false)
		return nil
	}
	if !m.canEditInteraction(card) {
		return nil
	}
	switch pressed {
	case "up", "down":
		last := len(card.selected) // The manual input is the final row.
		if card.key.Kind == localipc.ApprovalKind {
			if msg.IsRepeat {
				return nil
			}
			last = 1
		}
		if pressed == "up" {
			card.choice = max(0, card.choice-1)
		} else if card.choice == -1 {
			card.choice = last
		} else {
			card.choice = min(last, card.choice+1)
		}
		card.notice = ""
		m.revealInteractionChoice(card)
	case "space":
		if card.manuallyFocused() {
			card.editor.insert(" ")
			card.notice = ""
		} else if card.key.Kind == localipc.QuestionKind && *card.detail.Multiple {
			card.selected[card.choice] = !card.selected[card.choice]
			card.notice = ""
		}
	case "enter":
		return m.submitInteraction(card)
	default:
		if card.manuallyFocused() {
			before := card.editor.text
			card.editor.key(msg)
			if card.editor.text != before {
				card.notice = ""
			}
		}
	}
	m.refresh(false)
	return nil
}

func (m *coreModel) submitInteraction(card *coreInteractionCard) tea.Cmd {
	if !m.readyToWrite() || !m.supportsInteractions() || !m.matchesInteraction(card, *card.detail) {
		return nil
	}
	var value string
	if card.key.Kind == localipc.ApprovalKind {
		switch card.choice {
		case 0:
			value = string(driver.Allow)
		case 1:
			value = string(driver.Deny)
		default:
			card.notice = "请先选择允许或拒绝"
		}
	} else {
		value = card.questionAnswer()
		switch {
		case value == "":
			card.notice = "请选择或输入答案"
		case len(value) > coreAnswerLimit || !utf8.ValidString(value):
			card.notice = "答案须为 UTF-8 且不超过 8192 字节"
			value = ""
		}
	}
	if value == "" {
		m.refresh(false)
		return nil
	}
	card.notice = ""
	c, k := m.client, card.key
	cmd := m.begin(&coreWork{kind: coreAnswer, answer: k}, func(ctx context.Context) coreWorkResult {
		var next *coreclient.Client
		var err error
		if k.Kind == localipc.ApprovalKind {
			next, err = c.AnswerApproval(ctx, localipc.ApprovalParams{TreeID: k.turn.TreeID, TaskID: k.TaskID, ApprovalID: k.ID, Decision: value})
		} else {
			next, err = c.AnswerQuestion(ctx, localipc.QuestionParams{TreeID: k.turn.TreeID, TaskID: k.TaskID, QuestionID: k.ID, Answer: value})
		}
		return coreWorkResult{client: next, err: err}
	})
	m.refresh(false)
	return cmd
}

func (c *coreInteractionCard) questionAnswer() string {
	if typed := c.editor.text; typed != "" {
		return typed
	}
	if !*c.detail.Multiple {
		if c.choice < len(c.detail.Options) {
			return c.detail.Options[c.choice]
		}
		return ""
	}
	var labels []string
	for i, label := range c.detail.Options {
		if c.selected[i] {
			labels = append(labels, label)
		}
	}
	return strings.Join(labels, "; ")
}

func (m *coreModel) finishInteractionAnswer(key coreInteractionKey, err error) {
	turn, q := m.turnView(), &m.interactions
	code := coreErrorCode(err)
	if key.turn.RunParams != turn.RunParams {
		if code == "run_unresolved" {
			m.unresolved[key.turn.TreeID] = fmt.Sprintf("run_unresolved · 应答结果未知（会话 %.8s，轮次 %.8s，%s %s，任务 %.8s）",
				key.turn.TreeID, key.turn.RunID, key.Kind, key.ID, key.TaskID)
		}
		return
	}
	i := q.index(key.Pending)
	if key.turn != turn {
		// A → B → A can reopen the same item before the old write settles.
		// Let an authoritative head reconcile it without applying the old receipt to this view.
		if i >= 0 && (err == nil || code == "interaction_not_pending" || code == "run_unresolved") {
			m.detach()
			m.confirm = coreRunView{}
			m.phase = coreRebuilding
			if code == "run_unresolved" {
				m.notice = "run_unresolved · 应答结果未知"
			}
			m.refresh(false)
		}
		return
	}
	switch {
	case code == "interaction_not_pending":
		m.expireInteraction(key.Pending)
	case code == "run_unresolved":
		if i >= 0 {
			m.interactionUnknown(q.cards[i])
		} else {
			m.notice = "run_unresolved · 应答结果未知"
		}
	case i >= 0:
		card := q.cards[i]
		if err == nil {
			card.submitted = true
		} else {
			card.notice = err.Error()
			if m.stream == nil && m.canRedial(err) && m.phase == coreReady {
				m.phase = coreReconnecting
			}
		}
	}
	m.refresh(true)
}

func (m *coreModel) interactionUnknown(card *coreInteractionCard) {
	card.unknown = true
	m.notice = "run_unresolved · 应答结果未知，请重新打开会话核实"
	m.detach()
	m.phase = coreBlocked
	// Keep the unknown card visible until the user reopens the view.
	m.root.State = "run_unresolved"
	m.binding.running = false
}
