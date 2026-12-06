package tui

import (
	"context"
	"strings"
	"testing"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/agent"
)

func TestDirectTUIQueuesChildQuestionsAndHandlesAnswers(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := model{
		ctx: t.Context(), busy: true, cancel: cancel, input: textarea.New(),
		viewport: viewport.New(viewport.WithWidth(80), viewport.WithHeight(12)), width: 80, height: 23,
	}
	m.input.Focus()
	m.input.SetValue("draft before question")
	update := func(msg tea.Msg) {
		next, _ := m.Update(msg)
		m = next.(model)
	}
	press := func(code rune) { update(tea.KeyPressMsg{Code: code}) }
	view := func() string { return ansi.Strip(m.View().Content) }
	checkReply := func(reply <-chan string, want string) {
		t.Helper()
		select {
		case got := <-reply:
			if got != want {
				t.Fatalf("answer = %q, want %q", got, want)
			}
		default:
			t.Fatalf("missing answer %q", want)
		}
	}
	first, second := make(chan string, 1), make(chan string, 1)
	update(questionMsg{reply: first, question: agent.Question{
		TaskID: "a1b2c3d4abcd", Question: "Pick two options", Options: []string{"one; label", "two", "three"}, Multiple: true,
	}})
	update(questionMsg{reply: second, question: agent.Question{
		TaskID: "b2c3d4e5abcd", Question: "Write an answer", Options: []string{"listed answer"},
	}})
	if got := view(); !strings.Contains(got, "task a1b2c3d4") || !strings.Contains(got, "Pick two options") ||
		strings.Contains(got, "task b2c3d4e5") || strings.Contains(got, "Write an answer") {
		t.Fatalf("first child question view = %q", got)
	}
	press(tea.KeyDown)
	press(tea.KeyDown)
	press(tea.KeySpace)
	press(tea.KeyUp)
	press(tea.KeyUp)
	press(tea.KeySpace)
	press(tea.KeyEnter)
	checkReply(first, "one; label; three")
	if got := view(); !strings.Contains(got, "task b2c3d4e5") || !strings.Contains(got, "Write an answer") ||
		strings.Contains(got, "task a1b2c3d4") || strings.Contains(got, "Pick two options") {
		t.Fatalf("queued child question view = %q", got)
	}
	for _, r := range "a free answer" {
		update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	press(tea.KeyEnter)
	checkReply(second, "a free answer")
	if m.input.Value() != "draft before question" {
		t.Fatalf("question entry replaced draft with %q", m.input.Value())
	}

	stopped := make(chan string, 1)
	update(questionMsg{reply: stopped, question: agent.Question{TaskID: "c3d4e5f6abcd", Question: "Cancel this question"}})
	press(tea.KeyEscape)
	if ctx.Err() != context.Canceled || m.input.Value() != "draft before question" || len(stopped) != 0 {
		t.Fatalf("Esc: context = %v, draft = %q, replies = %d", ctx.Err(), m.input.Value(), len(stopped))
	}
	if got := view(); strings.Contains(got, "Cancel this question") || strings.Contains(got, "task c3d4e5f6") {
		t.Fatalf("cancelled question remained visible: %q", got)
	}
}
