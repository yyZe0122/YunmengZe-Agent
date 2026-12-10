package session

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	treeFormatVersion = 2
	treeMaxLineBytes  = 256 * 1024
	treeMaxPageEvents = 64
	treeLockTimeout   = 3 * time.Second
	maxListedTrees    = 50
)

var (
	ErrInvalidTreeInput  = errors.New("invalid tree log input")
	ErrTreeSeqConflict   = errors.New("tree log sequence conflict")
	ErrTreeCommitUnknown = errors.New("tree log commit result unknown")
	ErrTreeCorrupt       = errors.New("corrupt tree log")

	treeIDPattern   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	treeTypePattern = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	treeTimePattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z$`)
)

// TreeLog stores independent, ordered event streams. Use OpenTreeLog for
// persistent trees and NewMemoryTreeLog for process-local trees.
type TreeLog struct {
	dir           string
	memory        sync.Map
	fileIndexes   sync.Map // tree ID -> *treeLineIndex
	lockTimeout   time.Duration
	scanPrefix    func(context.Context, *os.File, string, treeHead, int64, *[]int64) (int64, error)
	onDecode      func(skipped bool)
	writeLine     func(*os.File, []byte, int64) error
	replaceCommit func(string, string) error
	syncDirectory func(string) error
}

// TreeEvent is a single committed event in a tree.
type TreeEvent struct {
	Seq     int64           `json:"seq"`
	At      string          `json:"at"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

type treeHead struct {
	Seq int64 `json:"seq"`
	End int64 `json:"end"`
}

// OpenTreeLog resolves the storage path without creating any files.
func OpenTreeLog(configDir string) (*TreeLog, error) {
	if configDir == "" {
		return nil, fmt.Errorf("%w: empty config directory", ErrInvalidTreeInput)
	}
	dir := configDir
	if runtime.GOOS != "windows" || !strings.HasPrefix(dir, `\\?\`) {
		var err error
		dir, err = filepath.Abs(configDir)
		if err != nil {
			return nil, err
		}
	}
	return &TreeLog{
		dir:         filepath.Join(dir, "platform", "v2", "trees"),
		lockTimeout: treeLockTimeout,
		scanPrefix:  scanTreePrefix,
		writeLine: func(file *os.File, line []byte, offset int64) error {
			return writeSync(file, line, offset, file.Sync)
		},
		replaceCommit: replaceTreeCommit,
		syncDirectory: syncDir,
	}, nil
}

func (l *TreeLog) Persistent() bool { return l.dir != "" }

// Append commits one event if expectedSeq matches the current head. Only an
// expected sequence of zero can create a tree.
func (l *TreeLog) Append(ctx context.Context, treeID string, expectedSeq int64, typ string, payload json.RawMessage) (int64, error) {
	event, err := l.AppendEvent(ctx, treeID, expectedSeq, typ, payload)
	if err != nil {
		return 0, err
	}
	return event.Seq, nil
}

// AppendEvent returns the exact encoded event. On ErrTreeCommitUnknown it
// returns the candidate for ConfirmEvent. Other errors return no event.
func (l *TreeLog) AppendEvent(ctx context.Context, treeID string, expectedSeq int64, typ string, payload json.RawMessage) (TreeEvent, error) {
	if !treeIDPattern.MatchString(treeID) || expectedSeq < 0 || !treeTypePattern.MatchString(typ) {
		return TreeEvent{}, fmt.Errorf("%w: invalid tree ID, expected sequence or event type", ErrInvalidTreeInput)
	}
	if len(payload) > treeMaxLineBytes {
		return TreeEvent{}, fmt.Errorf("%w: payload exceeds %d bytes", ErrInvalidTreeInput, treeMaxLineBytes)
	}
	if err := validateJSON(payload); err != nil {
		return TreeEvent{}, fmt.Errorf("%w: payload: %v", ErrInvalidTreeInput, err)
	}
	if err := ioContextErr(ctx); err != nil {
		return TreeEvent{}, err
	}
	if l.dir == "" {
		return l.appendMemory(ctx, treeID, expectedSeq, typ, payload)
	}
	return l.appendFile(ctx, treeID, expectedSeq, typ, payload)
}

// ConfirmEvent checks the committed row and synchronizes its directory
// before a caller publishes the row or a view replayed through it.
func (l *TreeLog) ConfirmEvent(ctx context.Context, treeID string, candidate TreeEvent) (TreeEvent, error) {
	if candidate.Seq <= 0 {
		return TreeEvent{}, fmt.Errorf("%w: missing append candidate for tree %q", ErrTreeCommitUnknown, treeID)
	}
	replay, err := l.OpenReplay(ctx, treeID, candidate.Seq-1)
	if err != nil {
		return TreeEvent{}, fmt.Errorf("%w: %w", ErrTreeCommitUnknown, err)
	}
	defer replay.Close()
	page, err := replay.Next(ctx, 1)
	if err != nil {
		return TreeEvent{}, fmt.Errorf("%w: %w", ErrTreeCommitUnknown, err)
	}
	if len(page) != 1 || page[0].At != candidate.At || page[0].Type != candidate.Type ||
		!bytes.Equal(page[0].Payload, candidate.Payload) {
		return TreeEvent{}, fmt.Errorf("%w: tree %q does not contain the candidate at seq %d", ErrTreeCommitUnknown, treeID, candidate.Seq)
	}
	if l.dir != "" {
		dir := l.dir
		if candidate.Seq > 1 {
			dir = filepath.Join(dir, treeID)
		}
		if err := l.syncDirectory(dir); err != nil {
			return TreeEvent{}, fmt.Errorf("%w: confirm tree %q publication: %w", ErrTreeCommitUnknown, treeID, err)
		}
	}
	if err := ioContextErr(ctx); err != nil {
		return TreeEvent{}, fmt.Errorf("%w: %w", ErrTreeCommitUnknown, err)
	}
	return page[0], nil
}

// OpenReplay opens a fixed snapshot positioned just after afterSeq.
func (l *TreeLog) OpenReplay(ctx context.Context, treeID string, afterSeq int64) (*TreeReplay, error) {
	if !treeIDPattern.MatchString(treeID) || afterSeq < 0 {
		return nil, fmt.Errorf("%w: invalid tree ID or replay sequence", ErrInvalidTreeInput)
	}
	if err := ioContextErr(ctx); err != nil {
		return nil, err
	}
	if l.dir == "" {
		return l.replayMemory(ctx, treeID, afterSeq)
	}
	return l.replayFile(ctx, treeID, afterSeq)
}

// LatestTreeID selects the matching tree with the latest committed event.
// matchFirst reports an error when a first event's payload cannot be trusted.
// Partial reports that at least one corrupt tree could not be ruled out.
func (l *TreeLog) LatestTreeID(ctx context.Context, matchFirst func(TreeEvent) (bool, error)) (id string, partial bool, err error) {
	var best TreeSummary
	corrupt, err := l.scanTreeTimes(ctx, matchFirst, func(candidate TreeSummary) {
		if best.TreeID == "" || compareTreeActivity(candidate, best) < 0 {
			best = candidate
		}
	})
	if err != nil {
		return "", false, err
	}
	if best.TreeID == "" && corrupt != nil {
		return "", false, corrupt
	}
	return best.TreeID, corrupt != nil, nil
}

// TreeSummary reports a tree's last committed event time.
type TreeSummary struct {
	TreeID    string
	UpdatedAt time.Time
}

// TreeList contains the most recently active matching trees. Partial indicates
// that at least one corrupt tree could not be ruled out.
type TreeList struct {
	Trees     []TreeSummary
	Truncated bool
	Partial   bool
}

// ListTrees returns up to 50 matching trees, newest first, breaking ties by ID.
// Like LatestTreeID, it inspects only the first and last committed events.
func (l *TreeLog) ListTrees(ctx context.Context, matchFirst func(TreeEvent) (bool, error)) (TreeList, error) {
	list := TreeList{Trees: make([]TreeSummary, 0, maxListedTrees)}
	corrupt, err := l.scanTreeTimes(ctx, matchFirst, func(candidate TreeSummary) {
		if len(list.Trees) == maxListedTrees {
			list.Truncated = true
			last := len(list.Trees) - 1
			if compareTreeActivity(candidate, list.Trees[last]) >= 0 {
				return
			}
			list.Trees = list.Trees[:last]
		}
		index, _ := slices.BinarySearchFunc(list.Trees, candidate, compareTreeActivity)
		list.Trees = slices.Insert(list.Trees, index, candidate)
	})
	if err != nil {
		return TreeList{}, err
	}
	if len(list.Trees) == 0 && corrupt != nil {
		return TreeList{}, corrupt
	}
	list.Partial = corrupt != nil
	return list, nil
}

func compareTreeActivity(a, b TreeSummary) int {
	if order := b.UpdatedAt.Compare(a.UpdatedAt); order != 0 {
		return order
	}
	return cmp.Compare(a.TreeID, b.TreeID)
}

func (l *TreeLog) scanTreeTimes(ctx context.Context, matchFirst func(TreeEvent) (bool, error), visit func(TreeSummary)) (corrupt, err error) {
	if err := ioContextErr(ctx); err != nil {
		return nil, err
	}
	consider := func(id, stamp string, err error) error {
		if errors.Is(err, ErrTreeCorrupt) {
			if corrupt == nil {
				corrupt = err
			}
			return nil
		}
		if err == nil && stamp != "" {
			at, _ := time.Parse(time.RFC3339Nano, stamp) // Already validated by decodeTreeEvent.
			visit(TreeSummary{TreeID: id, UpdatedAt: at})
		}
		return err
	}
	if l.dir == "" {
		err = l.scanMemoryTrees(ctx, matchFirst, consider)
	} else {
		err = l.scanFileTrees(ctx, matchFirst, consider)
	}
	if err := ioContextErr(ctx); err != nil {
		return nil, err
	}
	return corrupt, err
}

func matchTreeFirst(id string, line []byte, matchFirst func(TreeEvent) (bool, error)) (event TreeEvent, matched bool, err error) {
	event, err = decodeTreeEvent(line, 1)
	if err == nil {
		matched, err = matchFirst(event)
	}
	if err != nil {
		err = treeCorrupt(id, 0, err)
	}
	return event, matched, err
}

// TreeReplay is a cursor over a fixed committed boundary. Close releases the
// file handle of a persistent snapshot.
type TreeReplay struct {
	id       string
	head     treeHead
	file     *os.File
	lines    [][]byte
	after    int64
	offset   int64
	closed   bool
	onDecode func(skipped bool)
}

// Next reads a page in sequence order. Errors leave the cursor at the start
// of the page.
func (r *TreeReplay) Next(ctx context.Context, limit int) ([]TreeEvent, error) {
	if limit < 1 || limit > treeMaxPageEvents {
		return nil, fmt.Errorf("%w: page limit must be between 1 and %d", ErrInvalidTreeInput, treeMaxPageEvents)
	}
	return r.next(ctx, limit, 0)
}

// next also validates the rows skipped when starting from a file index entry.
func (r *TreeReplay) next(ctx context.Context, limit, skip int) ([]TreeEvent, error) {
	if r.closed {
		return nil, os.ErrClosed
	}
	if err := ioContextErr(ctx); err != nil {
		return nil, err
	}
	count := min(int64(limit+skip), r.head.Seq-r.after)
	page := make([]TreeEvent, 0, count-int64(skip))
	if count == 0 {
		return page, nil
	}

	offset := r.offset
	var reader *bufio.Reader
	if r.file != nil {
		end := offset + min(r.head.End-offset, count*treeMaxLineBytes)
		reader = newTreeLineReader(r.file, offset, end)
	}
	for i := int64(0); i < count; i++ {
		if err := ioContextErr(ctx); err != nil {
			return nil, err
		}
		var line []byte
		if reader != nil {
			var err error
			line, err = readTreeLine(reader)
			if err != nil {
				return nil, treeCorrupt(r.id, offset, err)
			}
		} else {
			line = r.lines[r.after+i]
		}
		event, err := decodeTreeEvent(line, r.after+i+1)
		if err != nil {
			return nil, treeCorrupt(r.id, offset, err)
		}
		if r.onDecode != nil {
			r.onDecode(i < int64(skip))
		}
		if i >= int64(skip) {
			page = append(page, event)
		}
		offset += int64(len(line))
	}
	if err := ioContextErr(ctx); err != nil {
		return nil, err
	}
	r.after += count
	r.offset = offset
	return page, nil
}

// Close releases this snapshot. Repeated calls are safe.
func (r *TreeReplay) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.lines = nil
	if r.file != nil {
		return r.file.Close()
	}
	return nil
}

func nextTreeLine(head treeHead, typ string, payload json.RawMessage) ([]byte, treeHead, error) {
	line, next, _, err := nextTreeCommit(head, typ, payload)
	return line, next, err
}

func nextTreeCommit(head treeHead, typ string, payload json.RawMessage) ([]byte, treeHead, TreeEvent, error) {
	const maxInt64 = 1<<63 - 1
	if head.Seq == maxInt64 {
		return nil, treeHead{}, TreeEvent{}, fmt.Errorf("%w: event sequence would overflow", ErrInvalidTreeInput)
	}
	event := TreeEvent{Seq: head.Seq + 1, At: now(), Type: typ, Payload: payload}
	raw, err := json.Marshal(event)
	if err != nil {
		return nil, treeHead{}, TreeEvent{}, fmt.Errorf("%w: encode event: %v", ErrInvalidTreeInput, err)
	}
	line := encodeTreeEnvelope("event", raw)
	if len(line) > treeMaxLineBytes {
		return nil, treeHead{}, TreeEvent{}, fmt.Errorf("%w: event line exceeds %d bytes", ErrInvalidTreeInput, treeMaxLineBytes)
	}
	if head.End > maxInt64-int64(len(line)) {
		return nil, treeHead{}, TreeEvent{}, fmt.Errorf("%w: event offset would overflow", ErrInvalidTreeInput)
	}
	committed, err := decodeTreeEvent(line, event.Seq)
	if err != nil {
		return nil, treeHead{}, TreeEvent{}, fmt.Errorf("%w: encoded event: %v", ErrInvalidTreeInput, err)
	}
	return line, treeHead{Seq: committed.Seq, End: head.End + int64(len(line))}, committed, nil
}

func encodeTreeHead(head treeHead) []byte {
	raw := fmt.Appendf(nil, `{"seq":%d,"end":%d}`, head.Seq, head.End)
	return encodeTreeEnvelope("head", raw)
}

func encodeTreeEnvelope(field string, raw []byte) []byte {
	line := fmt.Appendf(nil, `{"v":%d,"crc":"%s","%s":`, treeFormatVersion, checksum(raw), field)
	return append(append(line, raw...), '}', '\n')
}

func decodeTreeEnvelope(data []byte, field string) (json.RawMessage, error) {
	// Validate the whole value so its nesting includes the envelope and body.
	if err := validateJSON(data); err != nil {
		return nil, err
	}
	var version int
	var crc string
	var raw json.RawMessage
	if err := decodeTreeObject(data, map[string]any{"v": &version, "crc": &crc, field: &raw}); err != nil {
		return nil, err
	}
	if version != treeFormatVersion {
		return nil, fmt.Errorf("unsupported tree format version %d", version)
	}
	if crc != checksum(raw) {
		return nil, fmt.Errorf("%s CRC32C mismatch", field)
	}
	return raw, nil
}

func decodeTreeEvent(line []byte, expected int64) (TreeEvent, error) {
	var event TreeEvent
	if len(line) == 0 || len(line) > treeMaxLineBytes || line[len(line)-1] != '\n' {
		return event, errors.New("invalid event line length or missing LF")
	}
	raw, err := decodeTreeEnvelope(line, "event")
	if err != nil {
		return event, err
	}
	if err := decodeTreeObject(raw, map[string]any{
		"seq": &event.Seq, "at": &event.At, "type": &event.Type, "payload": &event.Payload,
	}); err != nil {
		return event, err
	}
	if event.Seq != expected {
		return event, fmt.Errorf("event seq %d, want %d", event.Seq, expected)
	}
	if !treeTypePattern.MatchString(event.Type) || !treeTimePattern.MatchString(event.At) || !validTime(event.At) {
		return event, errors.New("invalid event type or timestamp")
	}
	return event, nil
}

func decodeTreeHead(data []byte) (treeHead, error) {
	var head treeHead
	raw, err := decodeTreeEnvelope(data, "head")
	if err != nil {
		return head, err
	}
	if err := decodeTreeObject(raw, map[string]any{"seq": &head.Seq, "end": &head.End}); err != nil {
		return head, err
	}
	if head.Seq <= 0 || head.End <= 0 {
		return head, errors.New("nonpositive head sequence or offset")
	}
	return head, nil
}

// decodeTreeObject matches literal field names and consumes each exactly once.
// RawMessage destinations retain the value bytes used by the checksum.
func decodeTreeObject(raw []byte, fields map[string]any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') {
		return errors.New("expected JSON object")
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return errors.New("expected JSON object key")
		}
		target, known := fields[key]
		if !known {
			return fmt.Errorf("unknown field %q", key)
		}
		if target == nil {
			return fmt.Errorf("duplicate field %q", key)
		}
		if err := decoder.Decode(target); err != nil {
			return fmt.Errorf("field %q: %w", key, err)
		}
		fields[key] = nil
	}
	if _, err := decoder.Token(); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("trailing data after JSON object")
	}
	for key, target := range fields {
		if target != nil {
			return fmt.Errorf("missing field %q", key)
		}
	}
	return nil
}

func treeCorrupt(id string, offset int64, err error) error {
	return fmt.Errorf("%w: tree %q at offset %d: %v", ErrTreeCorrupt, id, offset, err)
}

func treeSeqConflict(id string, expected, actual int64) error {
	return fmt.Errorf("%w: tree %q has seq %d, expected %d", ErrTreeSeqConflict, id, actual, expected)
}

func checkTreeCursor(after, head int64) error {
	if after > head {
		return fmt.Errorf("%w: replay sequence %d is past head %d", ErrInvalidTreeInput, after, head)
	}
	return nil
}
