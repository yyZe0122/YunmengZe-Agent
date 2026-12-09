package tui

import (
	"slices"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

type coreBlockID struct {
	localipc.RunParams
	seq int64
}

type coreOutputBlock struct {
	id               coreBlockID
	kind, tool, text string
	sealed, expanded bool
	width            int
	rendered         string
}

type coreOutput struct {
	blocks []coreOutputBlock
	reply  strings.Builder
	ended  bool
	focus  coreBlockID
	reveal bool
}

func (m *coreModel) resetOutput() {
	m.output = coreOutput{}
	reply := m.root.RootReply
	m.output.reply.WriteString(reply.Text)
	if reply.Text != "" || reply.Truncated {
		// The excerpt has a head but carries no original block boundaries.
		m.addOutput(m.root.HeadSeq, "excerpt", "", reply.Text)
	}
}

func (m *coreModel) addOutput(seq int64, kind, tool, text string) *coreOutputBlock {
	o := &m.output
	o.sealTail()
	o.blocks = append(o.blocks, coreOutputBlock{
		id: coreBlockID{m.turnView().RunParams, seq}, kind: kind, tool: tool, text: text,
	})
	return &o.blocks[len(o.blocks)-1]
}

func (o *coreOutput) tail() *coreOutputBlock {
	if len(o.blocks) == 0 {
		return nil
	}
	return &o.blocks[len(o.blocks)-1]
}

func (o *coreOutput) sealTail() {
	if b := o.tail(); b != nil && !b.sealed {
		b.sealed, b.width = true, 0
	}
}

func (m *coreModel) projectRootOutput(seq int64, event driver.Event) {
	o := &m.output
	b := o.tail()
	switch event.Type {
	case "delta":
		if event.Text == "" {
			return
		}
		if o.ended && o.reply.Len() != 0 {
			o.reply.WriteString("\n\n")
		}
		start := o.reply.Len()
		if b != nil && b.kind == "delta" && !b.sealed {
			start -= len(b.text)
		} else {
			b = m.addOutput(seq, event.Type, "", "")
		}
		o.reply.WriteString(event.Text)
		// Keep the reply projection for D's exact-run recovery. Live blocks
		// refer to slices of the same backing text.
		m.root.RootReply.Text = o.reply.String()
		b.text, b.width = m.root.RootReply.Text[start:], 0
		o.ended = false
	case "assistant_end":
		o.sealTail()
		o.ended = true
	case "thinking":
		if event.Text == "" {
			return
		}
		if b != nil && b.kind == event.Type && !b.sealed {
			b.text += event.Text
			b.width = 0
		} else {
			m.addOutput(seq, event.Type, "", event.Text)
		}
	case "tool_progress":
		if b != nil && b.kind == event.Type && b.tool == event.Tool && !b.sealed {
			b.text, b.width = event.Text, 0
		} else {
			m.addOutput(seq, event.Type, event.Tool, event.Text)
		}
	case "tool_start", "tool_end":
		m.addOutput(seq, event.Type, event.Tool, event.Text)
	}
}

func (b *coreOutputBlock) foldable() bool {
	return b.kind == "thinking" || b.kind == "tool_start" || b.kind == "tool_end"
}

func (o *coreOutput) selectOutput() {
	if o.focus != (coreBlockID{}) {
		return
	}
	for _, b := range slices.Backward(o.blocks) {
		if b.foldable() {
			o.focus, o.reveal = b.id, true
			return
		}
	}
}

func (o *coreOutput) key(pressed string) bool {
	index := slices.IndexFunc(o.blocks, func(b coreOutputBlock) bool { return b.id == o.focus })
	if index < 0 {
		return false
	}
	switch pressed {
	case "enter":
		b := &o.blocks[index]
		b.expanded, b.width = !b.expanded, 0
		o.reveal = true
		return true
	case "up", "down":
		step := 1
		if pressed == "up" {
			step = -1
		}
		for i := index + step; i >= 0 && i < len(o.blocks); i += step {
			if o.blocks[i].foldable() {
				o.focus, o.reveal = o.blocks[i].id, true
				return true
			}
		}
	}
	return false
}

func cleanCoreText(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, cleanText(text))
}

func (b *coreOutputBlock) render(width int, markdown *terminalMarkdown) string {
	if b.width == width {
		return b.rendered
	}
	b.width = width
	text := cleanCoreText(b.text)
	var label string
	switch b.kind {
	case "excerpt":
		label = "历史节选"
	case "delta":
		if b.sealed {
			// Markdown can turn an entity or a link into terminal controls.
			b.rendered = ansi.Hardwrap(cleanCoreText(markdown.render(text)), width, true)
		} else {
			b.rendered = ansi.Wrap(text, width, "")
		}
		return b.rendered
	case "thinking":
		label = "思考"
		if !b.expanded {
			line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
			label = appendOutputLabel(label, line)
		}
	case "tool_progress":
		label = appendOutputLabel("进度", b.tool)
		line := strings.TrimSpace(text)
		label = appendOutputLabel(label, line[strings.LastIndexByte(line, '\n')+1:])
		b.rendered = ansi.Truncate(label, width, "…")
		return b.rendered
	case "tool_start":
		label = appendOutputLabel("调用", b.tool)
	case "tool_end":
		label = appendOutputLabel("结果", b.tool)
	}
	if b.foldable() {
		mark := "▸ "
		if b.expanded {
			mark = "▾ "
		}
		label = ansi.Truncate(mark+label, width-2, "…")
	}
	b.rendered = label
	if text != "" && (!b.foldable() || b.expanded) {
		b.rendered += "\n" + ansi.Wrap(text, width, "")
	}
	return b.rendered
}

func appendOutputLabel(label, detail string) string {
	if detail = strings.Join(strings.Fields(cleanCoreText(detail)), " "); detail != "" {
		return label + " · " + detail
	}
	return label
}

func (m *coreModel) outputText() (string, int) {
	var result strings.Builder
	line, focus := 0, -1
	markdown := terminalMarkdown{width: max(10, m.width)}
	browsing := m.panelMode == coreOutputPanel
	if browsing {
		m.output.selectOutput()
	}
	for i := range m.output.blocks {
		b := &m.output.blocks[i]
		if i != 0 {
			result.WriteString("\n\n")
			line += 2
		}
		if browsing && b.id == m.output.focus {
			result.WriteString("› ")
			focus = line
		}
		rendered := b.render(m.width, &markdown)
		result.WriteString(rendered)
		line += strings.Count(rendered, "\n")
		if b.kind == "excerpt" && m.root.RootReply.Truncated {
			gap := ansi.Wrap("… 根回复节选已截断 …", m.width, "")
			result.WriteString("\n" + gap)
			line += 1 + strings.Count(gap, "\n")
		}
	}
	return result.String(), focus
}
