package tui

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

type coreViewport struct {
	offset, height int
	header, footer []string
	content        string
	contentOffset  int
	painted        bool
}

func (v *coreViewport) invalidate() {
	v.content, v.painted = "", false
}

type coreOutputAnchor struct {
	id             coreBlockID
	row, screenRow int
	offset         int
	sourceByte     int
	inSource       bool
	text           string
	blockRow       int
	blockRows      int
	blockEnd       int64
}

func (m *coreModel) reflowOutput() {
	m.paintStats.reflows++
	for _, s := range [2]*coreOutputSection{&m.history.output, &m.output.coreOutputSection} {
		for i := range s.blocks {
			s.blocks[i].layout(m.width, &m.paintStats)
		}
		s.indexFrom(0)
	}
}

func (m *coreModel) refreshOutputFrame() {
	v := &m.viewport
	v.invalidate()
	v.header, v.footer = nil, nil
	if m.root.RunID != "" && m.target.RunID == m.root.RunID {
		v.header = coreWrappedLines("轮次 "+m.root.RunID, m.width)
	}
	if m.output.tailLost && !m.history.newer {
		v.footer = append(v.footer, coreWrappedLines("… 实时输出较早部分已截断 …", m.width)...)
	}
	var notices []string
	if m.partial {
		notices = append(notices, "部分会话无法读取，最近会话结果可能不完整")
	}
	if m.truncated {
		notices = append(notices, "事件历史已截断")
	}
	if m.history.notice != "" {
		notices = append(notices, cleanCoreText(m.history.notice))
	}
	if m.notice != "" {
		notices = append(notices, cleanCoreText(m.notice))
	}
	if m.initialModelError != "" {
		notices = append(notices, "--model · "+cleanCoreText(m.initialModelError)+" · 使用 /model 或 Ctrl+L 改选或清除模型")
	}
	if len(notices) != 0 {
		v.footer = append(v.footer, strings.Split(ansi.Wrap(strings.Join(notices, "\n"), m.width, ""), "\n")...)
	}
	panelHeight := 0
	if panel := m.panelText(); panel != "" {
		panelHeight = lipgloss.Height(panel)
	}
	v.height = max(1, m.outputAndPanelHeight()-panelHeight)
}

func (m *coreModel) outputRows() int {
	rows := len(m.viewport.header) + len(m.viewport.footer)
	sections := m.outputSections()
	for _, s := range sections {
		if s != nil {
			rows += s.rows()
		}
	}
	if sections[1] != nil && sections[0].rows() > 0 && sections[1].rows() > 0 {
		rows++
	}
	return rows
}

func (m *coreModel) outputBottom() int {
	return max(0, m.outputRows()-m.viewport.height)
}

func (m *coreModel) atOutputBottom() bool {
	return !m.history.newer && m.viewport.offset >= m.outputBottom()
}

func (m *coreModel) placeOutput(follow bool) {
	end := m.outputBottom()
	if follow && !m.history.newer {
		m.viewport.offset = end
	} else {
		m.viewport.offset = min(m.viewport.offset, end)
	}
}

// outputRow is called only for visible rows. Blank separators have no source.
func (m *coreModel) outputRow(row int) (*coreOutputBlock, int, string) {
	v := &m.viewport
	if row < len(v.header) {
		return nil, 0, v.header[row]
	}
	row -= len(v.header)
	seen := false
	for _, s := range m.outputSections() {
		if s == nil || s.rows() == 0 {
			continue
		}
		if seen {
			if row == 0 {
				return nil, 0, ""
			}
			row--
		}
		if row < s.rows() {
			b, within := s.blockAt(row)
			return b, within, ""
		}
		row -= s.rows()
		seen = true
	}
	if row < len(v.footer) {
		return nil, 0, v.footer[row]
	}
	return nil, 0, ""
}

func (m *coreModel) outputAnchor() coreOutputAnchor {
	v := &m.viewport
	for i := 0; i < v.height; i++ {
		if b, row, _ := m.outputRow(v.offset + i); b != nil && row < b.rows() {
			a := coreOutputAnchor{id: b.id, row: row, screenRow: i, offset: v.offset}
			bodyRow := row
			if b.kind == "thinking" {
				bodyRow--
			}
			if b.kind == "delta" {
				a.text = strings.TrimSpace(b.line(bodyRow))
				a.blockRow, a.blockRows, a.blockEnd = bodyRow, b.lineCount(), b.lastSeq
			}
			if b.prefix != nil {
				if bodyRow < 0 {
					a.id = b.prefix.id
				}
				a.row = max(0, row-b.prefixLines)
			}
			if sources := b.historySources(); len(sources) != 0 && bodyRow >= 0 && b.lineCount() != 0 {
				start := b.lineStart(bodyRow)
				if b.prefix == nil || start < len(b.prefix.stream.body) {
					j := max(0, sort.Search(len(sources), func(j int) bool { return sources[j].start > start })-1)
					a.id.seq = sources[j].seq
					a.row, a.sourceByte, a.inSource = row, start-sources[j].start, true
				}
			}
			return a
		}
	}
	return coreOutputAnchor{offset: v.offset}
}

func (m *coreModel) outputPosition(id coreBlockID, line int) (int, bool) {
	return m.anchorPosition(coreOutputAnchor{id: id, row: line})
}

func (m *coreModel) anchorPosition(a coreOutputAnchor) (int, bool) {
	start := len(m.viewport.header)
	seen := false
	for _, s := range m.outputSections() {
		if s == nil || s.rows() == 0 {
			continue
		}
		if seen {
			start++
		}
		for i := range s.visibleBlocks() {
			b := &s.blocks[i]
			if b.rows() == 0 || b.id.RunParams != a.id.RunParams {
				continue
			}
			at := start + b.end - b.rows() - 1
			if a.inSource && b.visibleBody() {
				row, found := b.rowForSource(a.id.seq, a.sourceByte)
				if found {
					if b.kind == "delta" && b.sealed {
						row = b.anchorRow(a, row)
					}
					return at + row, true
				}
			}
			if b.id.seq <= a.id.seq && a.id.seq <= b.lastSeq {
				return at + b.anchorRow(a, a.row+b.prefixLines), true
			}
			if p := b.prefix; p != nil && p.id.seq <= a.id.seq && a.id.seq <= p.lastSeq {
				return at + b.anchorRow(a, a.row), true
			}
		}
		start += s.rows()
		seen = true
	}
	return 0, false
}

func (b *coreOutputBlock) visibleBody() bool { return !b.foldable() || b.expanded }

func (b *coreOutputBlock) historySources() []coreOutputSource {
	if b.prefix != nil {
		return b.prefix.sources
	}
	return b.sources
}

func (b *coreOutputBlock) lineStart(i int) int {
	if i < b.prefixLines {
		return b.prefix.lineStarts[i]
	}
	start := b.lineStarts[i-b.prefixLines]
	if b.prefixLines != 0 {
		start += len(b.prefix.stream.body) - b.prefixBytes
	}
	return start
}

func (b *coreOutputBlock) rowForSource(seq int64, offset int) (int, bool) {
	sources := b.historySources()
	i := sort.Search(len(sources), func(i int) bool { return sources[i].seq >= seq })
	if i == len(sources) || sources[i].seq != seq || b.lineCount() == 0 {
		return 0, false
	}
	start := sources[i].start + offset
	line := sort.Search(b.lineCount(), func(i int) bool { return b.lineStart(i) >= start })
	if line == b.lineCount() || b.lineStart(line) > start {
		line = max(0, line-1)
	}
	if b.kind == "thinking" {
		line++
	}
	return line, true
}

func (b *coreOutputBlock) anchorRow(a coreOutputAnchor, fallback int) int {
	row := min(fallback, b.rows()-1)
	if a.blockRows == 0 || b.kind != "delta" || a.text == "" {
		return row
	}
	if !a.inSource && a.id.seq != b.id.seq && a.blockEnd == b.lastSeq {
		// Prepending to a Markdown segment can add or rewrap lines before
		// the anchor. Start from its old distance from the unchanged end.
		row = max(0, b.lineCount()-(a.blockRows-a.blockRow))
	}
	for step := 0; step < b.lineCount(); step++ {
		if i := row - step; i >= 0 && strings.TrimSpace(b.line(i)) == a.text {
			return i
		}
		if i := row + step; i < b.lineCount() && strings.TrimSpace(b.line(i)) == a.text {
			return i
		}
	}
	return row
}

// Markdown can rewrap or remove source syntax. Locate rendered row starts by
// their share of the nonblank text, so whitespace added by wrapping does not
// shift the source position. Keep the endpoints of the source span explicit.
func markdownSourceStarts(body string, lines []string) []int {
	starts := make([]int, len(lines))
	if len(lines) == 0 {
		return starts
	}
	first, last, found := 0, 0, false
	for i, r := range body {
		if !unicode.IsSpace(r) {
			if !found {
				first, found = i, true
			}
			last = i
		}
	}
	starts[0] = first
	if len(lines) < 2 {
		return starts
	}
	starts[len(starts)-1] = last
	weight := func(text string) int {
		n := 0
		for _, r := range text {
			if !unicode.IsSpace(r) {
				n++
			}
		}
		return n
	}
	source, total := weight(body), 0
	for _, line := range lines {
		total += weight(line)
	}
	at, read, shown := first, 0, 0
	for i := 1; i < len(lines)-1; i++ {
		shown += weight(lines[i-1])
		target := int(int64(source) * int64(shown) / int64(max(1, total)))
		for at < len(body) {
			r, n := utf8.DecodeRuneInString(body[at:])
			if !unicode.IsSpace(r) {
				if read == target {
					break
				}
				read++
			}
			at += n
		}
		starts[i] = at
	}
	return starts
}

func (m *coreModel) restoreOutputAnchor(anchor coreOutputAnchor, follow bool) {
	m.viewport.offset = anchor.offset
	if !follow && anchor.id != (coreBlockID{}) {
		if row, ok := m.anchorPosition(anchor); ok {
			m.viewport.offset = max(0, row-anchor.screenRow)
		} else if pages := m.history.pages; len(pages) != 0 {
			switch {
			case anchor.id.seq < pages[0].NextBeforeSeq:
				m.viewport.offset = 0
			case m.history.newer && anchor.id.seq > pages[len(pages)-1].NextAfterSeq:
				m.viewport.offset = m.outputBottom()
			}
		}
	}
	m.placeOutput(follow)
}

func (m *coreModel) viewportView() string {
	v := &m.viewport
	if v.painted && v.contentOffset == v.offset {
		return v.content
	}
	var view strings.Builder
	for i := 0; i < v.height; i++ {
		if i > 0 {
			view.WriteByte('\n')
		}
		b, row, text := m.outputRow(v.offset + i)
		if b != nil {
			focused := m.panelMode == coreOutputPanel && (m.output.focus == b.id || b.prefix != nil && m.output.focus == b.prefix.id)
			text = b.row(row, m.width, focused)
		}
		view.WriteString(text)
		m.paintStats.joinedRows++
	}
	v.content, v.contentOffset, v.painted = view.String(), v.offset, true
	return v.content
}
