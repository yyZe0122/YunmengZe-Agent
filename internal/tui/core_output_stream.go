package tui

import (
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
)

const (
	corePaintInterval  = 50 * time.Millisecond
	coreLiveTailBytes  = 2 << 20
	coreLiveTailBlocks = 256
)

type corePaintStats struct {
	scheduled, ticks, inputBytes, wrappedBytes, markdown, reflows, joinedRows int
	copiedBytes, lineWrites                                                   int
}

type corePaintTick struct {
	stream *coreStream
	timer  *time.Timer
}

// The ANSI decoder carries just its state across reads, even while discarding
// a terminal string. raw and body belong to the current display block.
type coreTextStream struct {
	raw, body            []byte
	processed, keptBytes int
	state                parser.State
}

func (s *coreTextStream) consume(stats *corePaintStats) bool {
	start := len(s.body)
	src := s.raw[s.processed:]
	stats.inputBytes += len(src)
	s.processed = len(s.raw)
	for len(src) != 0 {
		r, n := utf8.DecodeRune(src)
		var keep bool
		switch {
		case r < utf8.RuneSelf || r >= 0x80 && r <= 0x9f:
			next, action := parser.Table.Transition(s.state, byte(r))
			keep = action == parser.PrintAction || s.state == parser.GroundState && (r == '\n' || r == '\t')
			s.state = next
		default:
			keep = s.state == parser.GroundState && !unicode.IsControl(r)
		}
		if keep {
			if n > cap(s.body)-len(s.body) {
				stats.copiedBytes += len(s.body)
			}
			s.body = append(s.body, src[:n]...)
		}
		src = src[n:]
	}
	return len(s.body) != start
}

func (b *coreOutputBlock) wrapMore(width int, stats *corePaintStats) {
	body := b.stream.body
	if len(body) == 0 && b.prefixLines == 0 {
		return
	}
	start := 0
	if len(b.lines) != 0 {
		tail := len(b.lines) - 1
		start = b.lineStarts[tail]
		b.lines, b.lineStarts = b.lines[:tail], b.lineStarts[:tail]
	}
	stats.wrappedBytes += len(body) - start
	cells := 0
	addLine := func(end int) {
		stats.lineWrites++
		if len(b.lines) == cap(b.lines) {
			stats.lineWrites += len(b.lines)
		}
		if len(b.lineStarts) == cap(b.lineStarts) {
			stats.lineWrites += len(b.lineStarts)
		}
		b.lines = append(b.lines, strings.ReplaceAll(string(body[start:end]), "\t", "    "))
		b.lineStarts = append(b.lineStarts, start)
		cells = 0
	}
	for i := start; i < len(body); {
		if body[i] == '\n' {
			addLine(i)
			i++
			start = i
			continue
		}
		n, size := 1, 1
		switch {
		case body[i] == '\t':
			size = 4
		case body[i] >= utf8.RuneSelf || i+1 < len(body) && body[i+1] >= utf8.RuneSelf:
			cluster, w := ansi.FirstGraphemeCluster(body[i:], ansi.GraphemeWidth)
			n, size = len(cluster), w
		}
		if cells+size > width {
			addLine(i)
			start = i
		}
		cells += size
		i += n
	}
	addLine(len(body))
	b.updateThinkingSummary()
}

func (b *coreOutputBlock) updateThinkingSummary() {
	if b.kind == "thinking" {
		// Keep the summary at the first nonblank row, including when a
		// later fragment completes a previously blank last row.
		b.first = max(0, min(b.first, b.lineCount()-1))
		for b.first < b.lineCount() && strings.TrimSpace(b.line(b.first)) == "" {
			b.first++
		}
	}
}

func (m *coreModel) schedulePaint() {
	if m.output.tick == nil {
		m.output.tick = time.NewTimer(corePaintInterval)
		m.paintStats.scheduled++
	}
}

func (m *coreModel) stopPaint() {
	if m.output.tick != nil {
		m.output.tick.Stop()
		m.output.tick = nil
	}
}

func (m *coreModel) applyPaint(msg corePaintTick) bool {
	if msg.stream != m.stream || msg.timer != m.output.tick || msg.timer == nil {
		return false
	}
	m.stopPaint()
	m.paintStats.ticks++
	follow := m.atOutputBottom()
	tailLost := m.output.tailLost
	m.paintTail()
	m.viewport.invalidate()
	if !follow {
		m.trimLiveOutput()
	}
	if m.output.tailLost != tailLost {
		m.refreshOutputFrame()
	}
	m.placeOutput(follow)
	return true
}

func (m *coreModel) paintTail() {
	o := &m.output
	m.syncOutputSeam()
	start := len(o.blocks)
	for start > 0 && o.blocks[start-1].dirty {
		start--
	}
	for i := start; i < len(o.blocks); i++ {
		o.blocks[i].paint(m.width, &m.paintStats)
	}
	if start != len(o.blocks) {
		o.indexFrom(start)
	}
}

func (b *coreOutputBlock) paint(width int, stats *corePaintStats) {
	b.dirty = false
	if b.width != width {
		b.layout(width, stats)
	} else if b.stream.consume(stats) {
		b.wrapMore(width, stats)
	}
}

func (m *coreModel) shouldTrimLiveOutput() bool {
	o := &m.output
	if !m.history.ready || o.bytes <= coreLiveTailBytes && len(o.blocks) <= coreLiveTailBlocks {
		return false
	}
	if m.history.newer {
		return true
	}
	anchor := m.outputAnchor()
	return !m.atOutputBottom() && anchor.id.seq != 0 && anchor.id.seq <= m.history.head
}

func (m *coreModel) trimLiveOutput() {
	if !m.shouldTrimLiveOutput() {
		return
	}
	o := &m.output
	// Drop complete live blocks before cutting into the remaining body.
	first := o.firstLive()
	o.tailLost = true
	end := first
	for len(o.blocks)-end > 1 && (o.bytes > coreLiveTailBytes || len(o.blocks)-end > coreLiveTailBlocks) {
		b := &o.blocks[end]
		o.bytes -= len(b.tool) + len(b.text)
		if b.stream != nil {
			o.bytes -= len(b.stream.raw) + b.stream.keptBytes
		}
		end++
	}
	if end != first {
		o.blocks = deleteOutputBlocks(o.blocks, first, end)
		o.indexFrom(first)
	}
	m.syncOutputSeam()
	if b := o.tail(); o.bytes > coreLiveTailBytes && b != nil && b.stream != nil {
		s := b.stream
		if s.consume(&m.paintStats) && !b.sealed {
			b.wrapMore(m.width, &m.paintStats)
		}
		drop := max(0, len(s.body)-coreLiveTailBytes/2)
		row := sort.SearchInts(b.lineStarts, drop)
		if row < len(b.lineStarts) && !(b.kind == "delta" && b.sealed) {
			drop = b.lineStarts[row]
			b.lines = slices.Clone(b.lines[row:])
			b.lineStarts = slices.Clone(b.lineStarts[row:])
			for j := range b.lineStarts {
				b.lineStarts[j] -= drop
			}
			b.first = max(0, b.first-row)
			b.updateThinkingSummary()
		} else {
			for drop < len(s.body) && !utf8.RuneStart(s.body[drop]) {
				drop++
			}
			b.width = 0
		}
		o.bytes -= len(s.raw) + s.keptBytes
		s.body = append([]byte(nil), s.body[drop:]...)
		s.raw, s.processed, s.keptBytes = nil, 0, len(s.body)
		o.bytes += s.keptBytes
		if b.width == 0 {
			b.layout(m.width, &m.paintStats)
		}
		o.indexFrom(len(o.blocks) - 1)
	}
}

func deleteOutputBlocks(blocks []coreOutputBlock, start, end int) []coreOutputBlock {
	n := copy(blocks[start:], blocks[end:])
	clear(blocks[start+n:])
	return blocks[:start+n]
}
