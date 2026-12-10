package tui

import (
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"charm.land/glamour/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

type coreBlockID struct {
	localipc.RunParams
	seq int64
}

type coreOutputSource struct {
	seq   int64
	start int
}

type coreOutputBlock struct {
	id               coreBlockID
	lastSeq          int64
	kind, tool, text string
	sealed, expanded bool
	dirty            bool
	truncated        bool
	stream           *coreTextStream
	lines            []string
	lineStarts       []int
	sources          []coreOutputSource
	width, end       int
	first            int // first nonblank thinking row
	prefix           *coreOutputBlock
	prefixLines      int // complete history rows borrowed by the live block
	prefixBytes      int // bytes of the history tail row in the live body buffer
}

// Each block's end includes a separating blank row. The index lets the view
// seek directly to a scroll offset even when one reply has thousands of rows.
type coreOutputSection struct {
	blocks     []coreOutputBlock
	hiddenLast bool
}

func (s *coreOutputSection) tail() *coreOutputBlock {
	if len(s.blocks) == 0 {
		return nil
	}
	return &s.blocks[len(s.blocks)-1]
}

func (s *coreOutputSection) rows() int {
	blocks := s.visibleBlocks()
	if len(blocks) != 0 {
		return max(0, blocks[len(blocks)-1].end-1)
	}
	return 0
}

func (s *coreOutputSection) visibleBlocks() []coreOutputBlock {
	if s.hiddenLast {
		return s.blocks[:len(s.blocks)-1]
	}
	return s.blocks
}

func (s *coreOutputSection) indexFrom(index int) {
	end := 0
	if index > 0 {
		end = s.blocks[index-1].end
	}
	for i := index; i < len(s.blocks); i++ {
		b := &s.blocks[i]
		if rows := b.rows(); rows > 0 {
			end += rows + 1
		}
		b.end = end
	}
}

func (s *coreOutputSection) blockAt(row int) (*coreOutputBlock, int) {
	blocks := s.visibleBlocks()
	i := sort.Search(len(blocks), func(i int) bool { return blocks[i].end > row })
	b := &blocks[i]
	return b, row - (b.end - b.rows() - 1)
}

type coreOutput struct {
	coreOutputSection
	// Older peers can only restore a known pinned run from its local projection.
	reply  strings.Builder
	ended  bool
	focus  coreBlockID
	reveal bool
	tick   *time.Timer

	bytes      int
	tailLost   bool
	seamClosed bool // a boundary separates the history from the first live block
	seamSealed bool // a boundary has finalized the open history segment
}

func (o *coreOutput) firstLive() int {
	if len(o.blocks) != 0 && o.blocks[0].kind == "excerpt" {
		return 1
	}
	return 0
}

func (m *coreModel) resetOutput() {
	m.stopPaint()
	m.output = coreOutput{}
	m.addReplyExcerpt()
}

func (m *coreModel) addReplyExcerpt() {
	o := &m.output
	reply := m.root.RootReply
	if !m.supportsRootHistory() {
		o.reply.Reset()
		o.reply.WriteString(reply.Text)
	}
	if reply.Text != "" || reply.Truncated {
		// The excerpt has a head but carries no original block boundaries.
		b := coreOutputBlock{
			id: coreBlockID{m.turnView().RunParams, m.root.HeadSeq}, lastSeq: m.root.HeadSeq,
			kind: "excerpt", text: reply.Text, sealed: true, truncated: reply.Truncated,
		}
		b.layout(m.width, &m.paintStats)
		o.bytes += len(b.text)
		o.blocks = slices.Insert(o.blocks, 0, b)
		o.indexFrom(0)
	}
}

func (m *coreModel) addOutput(seq int64, kind, tool, text string, sealed bool) *coreOutputBlock {
	o := &m.output
	streaming := kind == "delta" || kind == "thinking"
	switch kind {
	case "run.started":
		m.sealOutput()
	case "tool_start", "tool_progress", "tool_end":
		// Keep the dirty blocks contiguous when inserting a tool row.
		if tail := o.tail(); tail != nil && tail.dirty {
			m.paintTail()
		}
	}
	b := coreOutputBlock{
		id: coreBlockID{m.turnView().RunParams, seq}, lastSeq: seq,
		kind: kind, tool: tool, text: text, sealed: sealed,
	}
	if streaming {
		b.stream = &coreTextStream{}
	} else {
		b.layout(m.width, &m.paintStats)
	}
	o.bytes += len(text) + len(tool)
	o.blocks = append(o.blocks, b)
	o.indexFrom(len(o.blocks) - 1)
	if m.panelMode == coreOutputPanel && o.focus == (coreBlockID{}) && o.tail().foldable() {
		o.focus = o.tail().id
	}
	return o.tail()
}

func (o *coreOutput) sealTail(width int, stats *corePaintStats) {
	if start := sealOutputBlocks(o.blocks, width, stats); start != len(o.blocks) {
		o.indexFrom(start)
	}
}

func closesOutputSegment(kind string) bool {
	return kind == "assistant_end" || kind == "run.started" || kind == "run.finished"
}

func sealOutputBlocks(blocks []coreOutputBlock, width int, stats *corePaintStats) int {
	start := len(blocks)
	for i := len(blocks) - 1; i >= 0; i-- {
		b := &blocks[i]
		if closesOutputSegment(b.kind) || b.stream != nil && b.sealed {
			break
		}
		if b.stream != nil {
			start = i
		}
	}
	for i := start; i < len(blocks); i++ {
		b := &blocks[i]
		if b.stream == nil {
			continue
		}
		b.sealed = true
		if b.kind == "delta" {
			b.width = 0
		}
		b.paint(width, stats)
	}
	return start
}

func (m *coreModel) projectRootOutput(seq int64, event driver.Event) bool {
	o := &m.output
	b := o.tail()
	history := m.supportsRootHistory()
	switch event.Type {
	case "delta", "thinking":
		if event.Text == "" {
			return false
		}
		if b == nil || b.kind != event.Type || b.sealed {
			b = m.addOutput(seq, event.Type, "", "", false)
		}
		b.lastSeq = seq
		b.dirty = true
		b.stream.raw = append(b.stream.raw, event.Text...)
		o.bytes += len(event.Text)
		if !history && event.Type == "delta" {
			if o.ended && o.reply.Len() != 0 {
				o.reply.WriteString("\n\n")
			}
			o.reply.WriteString(event.Text)
			m.root.RootReply.Text = o.reply.String()
		}
		if event.Type == "delta" {
			o.ended = false
		}
		return true
	case "assistant_end":
		m.sealOutput()
		o.ended = true
	case "tool_start", "tool_progress", "tool_end":
		if event.Tool == "ask_user" {
			event.Text = ""
		}
		if !history && event.Type == "tool_progress" && b != nil && !b.sealed && b.kind == event.Type && b.tool == event.Tool {
			o.bytes += len(event.Text) - len(b.text)
			b.text, b.width = event.Text, 0
			b.layout(m.width, &m.paintStats)
			o.indexFrom(len(o.blocks) - 1)
		} else {
			m.addOutput(seq, event.Type, event.Tool, event.Text, event.Type != "tool_progress" || history)
		}
	}
	return false
}

func (m *coreModel) sealOutput() {
	o := &m.output
	anchor, follow := m.outputAnchor(), m.atOutputBottom()
	if m.shouldTrimLiveOutput() {
		m.paintTail()
		m.trimLiveOutput()
	}
	if o.firstLive() == len(o.blocks) {
		o.seamClosed = true
	}
	o.seamSealed = true
	m.syncOutputSeam()
	o.sealTail(m.width, &m.paintStats)
	if !m.history.newer {
		h := &m.history.output
		blocks := h.visibleBlocks()
		if start := sealOutputBlocks(blocks, m.width, &m.paintStats); start != len(blocks) {
			h.indexFrom(start)
		}
	}
	if !follow {
		m.restoreOutputAnchor(anchor, false)
	}
}

func (b *coreOutputBlock) foldable() bool {
	return b.kind == "thinking" || b.kind == "tool_start" || b.kind == "tool_end"
}

func (b *coreOutputBlock) lineCount() int { return b.prefixLines + len(b.lines) }

func (b *coreOutputBlock) line(i int) string {
	if i < b.prefixLines {
		return b.prefix.lines[i]
	}
	return b.lines[i-b.prefixLines]
}

func (b *coreOutputBlock) rows() int {
	if b.foldable() && !b.expanded {
		if b.width != 0 {
			return 1
		}
		return 0
	}
	if b.kind == "thinking" {
		return 1 + b.lineCount()
	}
	return b.lineCount()
}

func (b *coreOutputBlock) row(i, width int, focused bool) string {
	if i < 0 || i >= b.rows() {
		return ""
	}
	if b.foldable() && i == 0 {
		label := b.label()
		if b.kind == "thinking" && !b.expanded && b.first < b.lineCount() {
			label = appendOutputLabel(label, b.line(b.first))
		}
		mark := "▸ "
		if b.expanded {
			mark = "▾ "
		}
		if focused {
			mark = "› " + mark
		}
		return ansi.Truncate(mark+label, width, "…")
	}
	if b.kind == "thinking" {
		i-- // The first row is the disclosure label.
	}
	return b.line(i)
}

func (b *coreOutputBlock) label() string {
	switch b.kind {
	case "thinking":
		return "思考"
	case "tool_start":
		return appendOutputLabel("调用", outputToolName(b.tool))
	case "tool_end":
		return appendOutputLabel("结果", outputToolName(b.tool))
	default:
		return ""
	}
}

func outputToolName(name string) string {
	if strings.TrimSpace(cleanCoreText(name)) == "" {
		return "工具（名称未记录）"
	}
	return name
}

func (b *coreOutputBlock) layout(width int, stats *corePaintStats) {
	if b.width == width {
		return
	}
	b.width = width
	if b.stream != nil {
		s := b.stream
		s.consume(stats)
		b.lineStarts = nil
		b.prefixLines, b.first = 0, 0
		if b.kind == "delta" && b.sealed {
			var body string
			if b.prefix == nil {
				body = string(s.body)
			} else {
				var combined strings.Builder
				combined.Grow(len(b.prefix.stream.body) + len(s.body) - b.prefixBytes)
				combined.Write(b.prefix.stream.body)
				combined.Write(s.body[b.prefixBytes:])
				body = combined.String()
			}
			markdown := terminalMarkdown{width: max(10, width)}
			stats.markdown++
			b.lines = coreWrappedLines(cleanCoreText(markdown.render(body)), width)
			if len(b.historySources()) != 0 {
				b.lineStarts = markdownSourceStarts(body, b.lines)
			}
		} else {
			if p := b.prefix; p != nil && len(p.lines) != 0 {
				b.prefixLines, b.first = len(p.lines)-1, p.first
				tail := p.stream.body[p.lineStarts[b.prefixLines]:]
				if len(tail) != 0 || b.prefixBytes != 0 {
					s.body = slices.Concat(tail, s.body[b.prefixBytes:])
					stats.copiedBytes += len(s.body)
				}
				b.prefixBytes = len(tail)
			}
			b.lines = nil
			b.wrapMore(width, stats)
		}
		return
	}
	body := cleanCoreText(b.text)
	switch b.kind {
	case "excerpt":
		body = "历史节选\n" + body
		if b.truncated {
			body += "\n… 根回复节选已截断 …"
		}
	case "tool_progress":
		label := appendOutputLabel("进度", outputToolName(b.tool))
		body = strings.TrimSpace(body)
		b.lines = []string{ansi.Truncate(appendOutputLabel(label, body[strings.LastIndexByte(body, '\n')+1:]), width, "…")}
		return
	case "tool_start", "tool_end":
		// The disclosure label is drawn independently of the cached body.
		b.lines = []string{""}
		if body != "" {
			b.lines = append(b.lines, coreWrappedLines(body, width)...)
		}
		return
	case "run.started":
		body = "轮次 " + b.id.RunID
	case "run.finished":
		body = "轮次 · " + body
	}
	b.lines = coreWrappedLines(body, width)
}

func coreWrappedLines(text string, width int) []string {
	return strings.Split(ansi.Hardwrap(strings.ReplaceAll(text, "\t", "    "), width, true), "\n")
}

type terminalMarkdown struct {
	width    int
	renderer *glamour.TermRenderer
}

func (m *terminalMarkdown) render(text string) string {
	if m.renderer == nil {
		m.renderer, _ = glamour.NewTermRenderer(glamour.WithStandardStyle("notty"), glamour.WithWordWrap(m.width))
	}
	if m.renderer != nil {
		if rendered, err := m.renderer.Render(text); err == nil {
			return strings.TrimSpace(rendered)
		}
	}
	return ansi.Wrap(text, m.width, "")
}

func cleanText(text string) string {
	return strings.Map(func(r rune) rune {
		if r < 32 && r != '\n' && r != '\t' || r == 127 {
			return -1
		}
		return r
	}, ansi.Strip(text))
}

func cleanCoreText(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, cleanText(text))
}

func appendOutputLabel(label, detail string) string {
	if detail = strings.Join(strings.Fields(cleanCoreText(detail)), " "); detail != "" {
		return label + " · " + detail
	}
	return label
}

func (m *coreModel) outputSections() [2]*coreOutputSection {
	if m.history.newer {
		return [2]*coreOutputSection{&m.history.output}
	}
	return [2]*coreOutputSection{&m.history.output, &m.output.coreOutputSection}
}

func (m *coreModel) outputKey(pressed string) bool {
	sections := m.outputSections()
	var candidates []coreBlockID
	for _, s := range sections {
		if s == nil {
			continue
		}
		for i := range s.visibleBlocks() {
			if b := &s.blocks[i]; b.foldable() && b.rows() != 0 {
				candidates = append(candidates, b.id)
			}
		}
	}
	i := slices.Index(candidates, m.output.focus)
	if i < 0 && m.history.output.hiddenLast && m.output.focus == m.history.output.tail().id {
		i = slices.Index(candidates, m.output.blocks[m.output.firstLive()].id)
	}
	if i < 0 {
		if len(candidates) == 0 {
			m.output.focus = coreBlockID{}
			return false
		}
		i = len(candidates) - 1
	}
	switch pressed {
	case "up":
		i = max(0, i-1)
	case "down":
		i = min(len(candidates)-1, i+1)
	}
	m.output.focus = candidates[i]
	m.output.reveal = true
	if pressed == "enter" {
		for _, s := range sections {
			if s == nil {
				continue
			}
			for i := range s.visibleBlocks() {
				b := &s.blocks[i]
				if b.id == m.output.focus {
					b.expanded = !b.expanded
					if s == &m.history.output {
						m.history.setExpanded(b)
					} else if b.prefix != nil {
						h := &m.history.output
						b.prefix.expanded = b.expanded
						m.history.setExpanded(b.prefix)
						h.indexFrom(len(h.blocks) - 1)
					}
					s.indexFrom(i)
					return true
				}
			}
		}
	}
	return true
}
