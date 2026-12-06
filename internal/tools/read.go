package tools

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	readPageLimit  = 16 << 10
	readBufferSize = 32 << 10
	readLineLimit  = 2000
)

var (
	errReadGrew    = errors.New("file grew beyond 8 MiB during read")
	errReadByBytes = errors.New("line offset above 1 is unavailable for files over 8 MiB; start with offset_bytes: 0")
	errReadUTF8    = errors.New("file is not UTF-8 text")
	errReadBudget  = errors.New("read JSON page budget cannot fit the metadata or make progress")
	errReadOffset  = errors.New("offset_bytes exceeds file size")
)

type readArgs struct {
	path        string
	offset      int
	limit       int
	pageOnly    bool
	offsetBytes *int64
}

func parseReadArgs(raw json.RawMessage) (readArgs, error) {
	args := readArgs{offset: 1, limit: readLineLimit}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		return args, errors.New("read arguments must be a JSON object")
	}
	seen := make(map[string]bool, 5)
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return args, err
		}
		name := key.(string)
		if seen[name] {
			return args, fmt.Errorf("duplicate argument %q", name)
		}
		seen[name] = true
		var target any
		switch name {
		case "path":
			target = &args.path
		case "offset":
			target = &args.offset
		case "limit":
			target = &args.limit
		case "page_only":
			target = &args.pageOnly
		case "offset_bytes":
			target = &args.offsetBytes
		default:
			return args, fmt.Errorf("unknown argument %q", name)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return args, err
		}
		if bytes.Equal(value, []byte("null")) {
			return args, fmt.Errorf("%s cannot be null", name)
		}
		if err := json.Unmarshal(value, target); err != nil {
			return args, fmt.Errorf("%s: %w", name, err)
		}
	}
	if _, err := decoder.Token(); err != nil {
		return args, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return args, errors.New("unexpected data after read arguments")
	}
	switch {
	case !seen["path"]:
		return args, errors.New("path is required")
	case args.offset < 1:
		return args, errors.New("offset must be at least 1")
	case args.limit < 1:
		return args, errors.New("limit must be at least 1")
	case args.offsetBytes != nil:
		switch {
		case *args.offsetBytes < 0:
			return args, errors.New("offset_bytes must be nonnegative")
		case seen["offset"]:
			return args, errors.New("offset and offset_bytes are mutually exclusive")
		case seen["page_only"] && !args.pageOnly:
			return args, errors.New("offset_bytes requires page_only to be true or omitted")
		}
		args.pageOnly = true
	}
	args.limit = min(args.limit, readLineLimit)
	return args, nil
}

type readPage struct {
	Path            string `json:"path"`
	Content         string `json:"content"`
	SHA256          string `json:"sha256,omitempty"`
	TotalLines      int    `json:"total_lines,omitempty"`
	Offset          int    `json:"offset,omitempty"`
	NextOffset      int    `json:"next_offset,omitempty"`
	PageOnly        bool   `json:"page_only,omitempty"`
	NextOffsetBytes *int64 `json:"next_offset_bytes,omitempty"`
	EOF             *bool  `json:"eof,omitempty"`
}

func (r *Registry) registerRead(versions *FileVersions) {
	r.Register(Tool{
		Name:        "read",
		Description: "Read a bounded UTF-8 page. The default uses a 1-based line offset and records the full SHA-256 for files up to 8 MiB. Use page_only for a fast page, or offset_bytes (start at 0, then use next_offset_bytes) for direct byte paging without a write proof.",
		ReadOnly:    true,
		Schema:      Schema(`{"path":{"type":"string"},"offset":{"type":"integer","minimum":1},"limit":{"type":"integer","minimum":1},"page_only":{"type":"boolean"},"offset_bytes":{"type":"integer","minimum":0}}`, "path"),
		Handler: func(ctx context.Context, env Env, raw json.RawMessage) (any, error) {
			args, err := parseReadArgs(raw)
			if err != nil {
				return nil, err
			}
			path, err := env.FilePath(args.path)
			if err != nil {
				return nil, err
			}
			budget := min(r.MaxOutput, readPageLimit)
			if budget <= 0 {
				return nil, errReadBudget
			}
			source := path
			var ticket *fileReadTicket
			if !args.pageOnly {
				ticket, err = beginFileRead(versions, env.SessionID, path)
				if err != nil {
					return nil, err
				}
				defer versions.cancelRead(ticket)
				source = ticket.target.exactPath
			}
			page, err := readUserFilePage(ctx, env, source, env.displayFilePath(path), args, budget)
			if err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !page.PageOnly {
				if err := versions.finishRead(ctx, ticket, page.SHA256); err != nil {
					return nil, err
				}
			}
			return page, nil
		},
	})
}

func beginFileRead(versions *FileVersions, sessionID, path string) (*fileReadTicket, error) {
	// A read snapshot and ticket are taken together relative to a publication.
	fileMutation.Lock()
	defer fileMutation.Unlock()
	path, err := resolveFileTarget(path)
	if err != nil {
		return nil, err
	}
	target, err := snapshotFileTarget(path)
	if err != nil {
		return nil, err
	}
	return versions.beginRead(sessionID, target), nil
}

type readSource interface {
	io.ReadSeeker
	io.ReaderAt
}

func readUserFilePage(ctx context.Context, env Env, source, path string, args readArgs, budget int) (readPage, error) {
	file, size, err := env.openRegularUserFile(source)
	if err != nil {
		return readPage{}, err
	}
	defer file.Close()
	return scanFilePage(ctx, file, size, path, args, budget)
}

func scanFilePage(ctx context.Context, file readSource, size int64, path string, args readArgs, budget int) (readPage, error) {
	if size > fileSizeLimit && args.offset > 1 {
		return readPage{}, errReadByBytes
	}
	fast := args.pageOnly || size > fileSizeLimit
	input := &readChunks{ctx: ctx, source: file, bounded: !fast || args.offset > 1}
	space := readContentBudget{limit: budget}
	if fast {
		space = fastReadBudget(path, budget)
	} else {
		input.hash = sha256.New()
	}
	stream := readStream{buffer: bufio.NewReaderSize(input, readBufferSize), line: 1}
	if args.offsetBytes != nil {
		if err := stream.seek(file, size, *args.offsetBytes, input); err != nil {
			return readPage{}, err
		}
	}
	page, err := stream.collect(args.offset, args.limit, space)
	if err == errReadGrew && args.offset > 1 {
		return readPage{}, errReadByBytes
	}
	if err != nil {
		return readPage{}, err
	}
	if fast {
		return fitFastRead(path, page, budget, space)
	}
	if !page.eof {
		for {
			_, _, err := stream.next()
			if err == io.EOF {
				break
			}
			if err == errReadGrew {
				if args.offset > 1 {
					return readPage{}, errReadByBytes
				}
				return fitFastRead(path, page, budget, fastReadBudget(path, budget))
			}
			if err != nil {
				return readPage{}, err
			}
		}
	}
	result := readPage{
		Path:       path,
		SHA256:     hex.EncodeToString(input.hash.Sum(nil)),
		TotalLines: stream.line,
		Offset:     args.offset,
	}
	return fitLineRead(result, page, budget)
}

// readChunks bounds validation and hashing to a single pass, with one extra
// byte to detect growth beyond the full-read limit.
type readChunks struct {
	ctx     context.Context
	source  io.Reader
	hash    hash.Hash
	read    int64
	bounded bool
	eof     bool
}

func (r *readChunks) Read(block []byte) (int, error) {
	if r.eof {
		return 0, io.EOF
	}
	// The registry checks before dispatch. Check again between blocks, and
	// after closing the file before returning a page or publishing a proof.
	if r.read > 0 {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
	}
	if r.bounded {
		block = block[:min(int64(len(block)), fileSizeLimit+1-r.read)]
	}
	n, err := io.ReadFull(r.source, block)
	r.read += int64(n)
	if r.bounded && r.read > fileSizeLimit {
		return 0, errReadGrew
	}
	if r.hash != nil {
		r.hash.Write(block[:n])
	}
	if err == io.ErrUnexpectedEOF {
		err = io.EOF
	}
	r.eof = err == io.EOF
	return n, err
}

type readStream struct {
	buffer   *bufio.Reader
	position int64
	line     int
}

func (s *readStream) seek(file readSource, size, cursor int64, input *readChunks) error {
	if _, err := file.Seek(cursor, io.SeekStart); err != nil {
		return err
	}
	s.position = cursor
	if cursor == 0 {
		return nil
	}
	first, err := s.buffer.Peek(1)
	var prevByte byte
	rescanned := false
	if err == io.EOF {
		if size != 0 {
			var before [1]byte
			n, err := file.ReadAt(before[:], cursor-1)
			if n == len(before) {
				return nil
			}
			if err == io.EOF {
				return errReadOffset
			}
			return err
		}
		prevByte, err = s.rescanToCursor(file, cursor, input)
		if err != nil {
			return err
		}
		rescanned = true
		first, err = s.buffer.Peek(1)
		if err == io.EOF {
			return nil
		}
	}
	if err != nil {
		return err
	}
	if first[0]&0xc0 == 0x80 {
		return errors.New("offset_bytes points inside a UTF-8 character or BOM")
	}
	if first[0] == '\n' {
		if !rescanned {
			var before [1]byte
			if _, err := file.ReadAt(before[:], cursor-1); err != nil {
				return err
			}
			prevByte = before[0]
		}
		if prevByte == '\r' {
			return errors.New("offset_bytes points inside CRLF")
		}
	}
	return nil
}

func (s *readStream) rescanToCursor(file readSource, cursor int64, input *readChunks) (byte, error) {
	// Some zero-size files, including Linux sysctls, only produce data at offset zero.
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	input.bounded = true
	input.read = 0
	input.eof = false
	s.buffer.Reset(input)

	// Discard refills the existing buffer. Read the final skipped byte for
	// CRLF detection and let readChunks enforce its limit for larger cursors.
	_, err := s.buffer.Discard(int(min(cursor-1, fileSizeLimit)))
	var prevByte byte
	if err == nil {
		prevByte, err = s.buffer.ReadByte()
	}
	if err == io.EOF {
		return 0, errReadOffset
	}
	return prevByte, err
}

func (s *readStream) skipBOM() error {
	if s.position != 0 {
		return nil
	}
	first, err := s.buffer.Peek(3)
	if err != nil && err != io.EOF {
		return err
	}
	if string(first) == "\xef\xbb\xbf" {
		s.buffer.Discard(3)
		s.position += 3
	}
	return nil
}

// next consumes one normalized rune and returns its original byte width.
func (s *readStream) next() (rune, int, error) {
	first, err := s.buffer.Peek(1)
	if err != nil {
		return 0, 0, err
	}
	c := rune(first[0])
	width := 1
	switch {
	case c == '\r':
		pair, err := s.buffer.Peek(2)
		if err != nil && err != io.EOF {
			return 0, 0, err
		}
		if len(pair) == 2 && pair[1] == '\n' {
			c, width = '\n', 2
		}
	case c >= utf8.RuneSelf:
		width = readUTF8LeadWidth(first[0])
		if width == 0 {
			return 0, 0, errReadUTF8
		}
		raw, err := s.buffer.Peek(width)
		if err == io.EOF {
			return 0, 0, errReadUTF8
		}
		if err != nil {
			return 0, 0, err
		}
		c, width = utf8.DecodeRune(raw)
		if c == utf8.RuneError && width == 1 {
			return 0, 0, errReadUTF8
		}
	}
	s.buffer.Discard(width)
	s.position += int64(width)
	if c == '\n' {
		s.line++
	}
	return c, width, nil
}

func readUTF8LeadWidth(b byte) int {
	switch {
	case b < utf8.RuneSelf:
		return 1
	case b >= 0xc2 && b <= 0xdf:
		return 2
	case b >= 0xe0 && b <= 0xef:
		return 3
	case b >= 0xf0 && b <= 0xf4:
		return 4
	default:
		return 0
	}
}

type readText struct {
	content  string
	start    int64
	crlfEnds []int // normalized offsets immediately after CRLF pairs
	nextLine int   // set when the requested line count is reached
	eof      bool
	clipped  bool
}

func (t readText) rawOffset(end int) int64 {
	return t.start + int64(end+sort.SearchInts(t.crlfEnds, end+1))
}

func (s *readStream) collect(offset, limit int, budget readContentBudget) (readText, error) {
	if err := s.skipBOM(); err != nil {
		return readText{}, err
	}
	for s.line < offset {
		if _, _, err := s.next(); err == io.EOF {
			return readText{start: s.position, eof: true}, nil
		} else if err != nil {
			return readText{}, err
		}
	}
	page := readText{start: s.position}
	var text strings.Builder
	escaped := 0
	for {
		first, err := s.buffer.Peek(1)
		if err == io.EOF {
			page.eof = true
			break
		}
		if err != nil {
			return readText{}, err
		}
		if s.line-offset == limit {
			break
		}
		// Validate the rune at the requested page start even if the
		// budget cannot fit it. Once we have a prefix, stop before a
		// rune that cannot appear on the page.
		if text.Len() > 0 {
			b := first[0]
			minWidth := max(1, readUTF8LeadWidth(b))
			minEscaped := minWidth
			if b < utf8.RuneSelf {
				minEscaped = jsonReadRuneSize(rune(b))
			}
			minEnd := s.position + int64(minWidth)
			if !budget.fits(escaped+minEscaped, minEnd, true) {
				page.clipped = true
				break
			}
			// A terminal page saves one JSON byte ("true" vs "false").
			if !budget.fits(escaped+minEscaped, minEnd, false) {
				lookahead := minWidth + 1
				if b == '\r' {
					lookahead = 3 // CRLF can occupy two raw bytes.
				}
				_, err := s.buffer.Peek(lookahead)
				if err == nil {
					page.clipped = true
					break
				}
				if err != io.EOF {
					return readText{}, err
				}
			}
		}
		c, width, err := s.next()
		if err != nil {
			return readText{}, err
		}
		escaped += jsonReadRuneSize(c)
		if !budget.fits(escaped, s.position, true) {
			page.clipped = true
			break
		}
		text.WriteRune(c)
		if c == '\n' && width == 2 {
			page.crlfEnds = append(page.crlfEnds, text.Len())
		}
		if s.line-offset == limit {
			page.nextLine = s.line
		}
	}
	page.content = text.String()
	return page, nil
}

type readContentBudget struct {
	limit int
	fast  bool
}

func fastReadBudget(path string, budget int) readContentBudget {
	cursor, eof := int64(0), true
	base := readPage{Path: path, PageOnly: true, NextOffsetBytes: &cursor, EOF: &eof}
	return readContentBudget{limit: budget - readPageSize(base) + 1, fast: true}
}

func (b readContentBudget) fits(escaped int, cursor int64, eof bool) bool {
	if b.fast {
		escaped += readDecimalSize(cursor)
		if !eof {
			escaped++ // "false" is one byte longer than "true"
		}
	}
	return escaped <= b.limit
}

func fitFastRead(path string, text readText, budget int, space readContentBudget) (readPage, error) {
	escaped, end := 0, 0
	for i, c := range text.content {
		escaped += jsonReadRuneSize(c)
		next := i + utf8.RuneLen(c)
		eof := text.eof && next == len(text.content)
		if space.fits(escaped, text.rawOffset(next), eof) {
			end = next
		}
	}
	cursor := text.rawOffset(end)
	eof := text.eof && end == len(text.content)
	if !eof && cursor <= text.start {
		return readPage{}, errReadBudget
	}
	page := readPage{Path: path, Content: text.content[:end], PageOnly: true, NextOffsetBytes: &cursor, EOF: &eof}
	return boundReadPage(page, budget)
}

func fitLineRead(page readPage, text readText, budget int) (readPage, error) {
	page.Content = text.content
	if text.nextLine != 0 {
		// Legacy line pages join the selected lines without their last separator.
		page.Content = strings.TrimSuffix(page.Content, "\n")
		page.NextOffset = text.nextLine
	}
	if !text.clipped && readPageSize(page) <= budget {
		return page, nil
	}
	page.Content, page.NextOffset = "", 0
	base := readPageSize(page)
	escaped, nextLine := 0, page.Offset
	var nextByte int64
	setByteCut := func(end int) {
		if end > 0 && text.content[end-1] != '\n' {
			cursor := text.rawOffset(end)
			if base+escaped+len(`,"next_offset_bytes":`)+readDecimalSize(cursor) <= budget {
				page.Content, page.NextOffset, nextByte = text.content[:end], 0, cursor
			}
		}
	}
	for i, c := range text.content {
		if c == '\n' {
			nextLine++
			if base+escaped+len(`,"next_offset":`)+readDecimalSize(int64(nextLine)) <= budget {
				page.Content, page.NextOffset, nextByte = text.content[:i], nextLine, 0
			}
		} else {
			setByteCut(i)
		}
		escaped += jsonReadRuneSize(c)
	}
	if text.clipped {
		setByteCut(len(text.content))
	}
	if nextByte > 0 {
		page.NextOffsetBytes = &nextByte
	} else if page.NextOffset == 0 {
		return readPage{}, errReadBudget
	}
	return boundReadPage(page, budget)
}

func boundReadPage(page readPage, budget int) (readPage, error) {
	if readPageSize(page) > budget {
		return readPage{}, errReadBudget
	}
	return page, nil
}

func readPageSize(page readPage) int {
	encoded, _ := json.Marshal(page) // the page contains only strings, integers and booleans
	return len(encoded)
}

func readDecimalSize(n int64) int {
	size := 1
	for n >= 10 {
		n /= 10
		size++
	}
	return size
}

func jsonReadRuneSize(c rune) int {
	switch c {
	case '"', '\\', '\b', '\f', '\n', '\r', '\t':
		return 2
	case '<', '>', '&', '\u2028', '\u2029':
		return 6
	}
	if c < 0x20 {
		return 6
	}
	return utf8.RuneLen(c)
}
