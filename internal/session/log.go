package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

const formatVersion = 1

var crcTable = crc32.MakeTable(crc32.Castagnoli)

type logEnvelope struct {
	Version int             `json:"v"`
	CRC     string          `json:"crc"`
	Event   json.RawMessage `json:"event"`
}

type logEvent struct {
	Create    *sessionHeader `json:"create,omitempty"`
	Configure *configuration `json:"configure,omitempty"`
	Message   *logMessage    `json:"message,omitempty"`
	Summary   *logSummary    `json:"summary,omitempty"`
}

type sessionHeader struct {
	ID        string `json:"session_id"`
	ParentID  string `json:"parent_id"`
	Kind      string `json:"kind"`
	Title     string `json:"title"`
	Workspace string `json:"workspace"`
	Mode      Mode   `json:"mode"`
	Model     string `json:"model"`
	CreatedAt string `json:"created_at"`
}

type configuration struct {
	Mode      Mode   `json:"mode"`
	Model     string `json:"model"`
	UpdatedAt string `json:"updated_at"`
}

type logMessage struct {
	ID        int64               `json:"message_id"`
	Message   providerapi.Message `json:"message"`
	Usage     providerapi.Usage   `json:"usage"`
	CreatedAt string              `json:"created_at"`
}

type logSummary struct {
	Text    string              `json:"summary"`
	Through int64               `json:"summary_through"`
	Replay  *providerapi.Replay `json:"summary_replay"`
}

func newCreateEvent(item Session) logEvent {
	return logEvent{Create: &sessionHeader{
		ID: item.ID, ParentID: item.ParentID, Kind: item.Kind, Title: item.Title,
		Workspace: item.Workspace, Mode: item.Mode, Model: item.Model, CreatedAt: item.CreatedAt,
	}}
}

func checksum(data []byte) string {
	return fmt.Sprintf("%08x", crc32.Checksum(data, crcTable))
}

func encodeEvent(event logEvent) ([]byte, string, error) {
	if err := event.validate(); err != nil {
		return nil, "", err
	}
	if err := event.validatePayload(); err != nil {
		return nil, "", err
	}
	data, err := json.Marshal(event)
	if err != nil {
		return nil, "", err
	}
	crc := checksum(data)
	line, err := json.Marshal(logEnvelope{Version: formatVersion, CRC: crc, Event: data})
	if err != nil {
		return nil, "", err
	}
	if err := validateJSON(line); err != nil {
		return nil, "", fmt.Errorf("encoded session event: %w", err)
	}
	return append(line, '\n'), crc, nil
}

func decodeEvent(line []byte) (logEvent, string, error) {
	var envelope logEnvelope
	var event logEvent
	if !utf8.Valid(line) {
		return event, "", errors.New("invalid UTF-8")
	}
	if err := json.Unmarshal(line, &envelope); err != nil {
		return event, "", err
	}
	if envelope.Version != formatVersion {
		return event, "", fmt.Errorf("unsupported event format version %d", envelope.Version)
	}
	if checksum(envelope.Event) != envelope.CRC {
		return event, "", errors.New("event CRC32C mismatch")
	}
	if err := json.Unmarshal(envelope.Event, &event); err != nil {
		return event, "", err
	}
	return event, envelope.CRC, event.validate()
}

func (event logEvent) validate() error {
	fields := 0
	if item := event.Create; item != nil {
		fields++
		if item.ID == "" || item.Workspace == "" || item.Kind == "" || !validMode(item.Mode) || !validTime(item.CreatedAt) {
			return errors.New("invalid create event")
		}
	}
	if item := event.Configure; item != nil {
		fields++
		if !validMode(item.Mode) || !validTime(item.UpdatedAt) {
			return errors.New("invalid configure event")
		}
	}
	if item := event.Message; item != nil {
		fields++
		if item.ID <= 0 || !validTime(item.CreatedAt) {
			return errors.New("invalid message ID or timestamp")
		}
	}
	if event.Summary != nil {
		fields++
	}
	if fields != 1 {
		return errors.New("expected exactly one session event")
	}
	return nil
}

// json.Marshal replaces invalid UTF-8 in strings, while RawMessage can carry
// invalid bytes through unchanged. Validate inputs before either backend writes.
func (event logEvent) validatePayload() error {
	switch {
	case event.Create != nil:
		item := event.Create
		if !validUTF8(item.ID, item.ParentID, item.Kind, item.Title, item.Workspace, item.Model) {
			return errors.New("invalid UTF-8 in create event")
		}
	case event.Configure != nil:
		if !utf8.ValidString(event.Configure.Model) {
			return errors.New("invalid UTF-8 in configure event")
		}
	case event.Message != nil:
		message := event.Message.Message
		if !validUTF8(string(message.Role), message.Content, message.Thinking, message.ToolCallID, event.Message.Usage.Cost.Currency) {
			return errors.New("invalid UTF-8 in message event")
		}
		for _, call := range message.ToolCalls {
			if !validUTF8(call.ID, call.Name, call.Arguments) {
				return errors.New("invalid UTF-8 in tool call")
			}
		}
		return validateReplay(message.Replay)
	case event.Summary != nil:
		if !utf8.ValidString(event.Summary.Text) {
			return errors.New("invalid UTF-8 in summary event")
		}
		return validateReplay(event.Summary.Replay)
	}
	return nil
}

func validUTF8(fields ...string) bool {
	for _, field := range fields {
		if !utf8.ValidString(field) {
			return false
		}
	}
	return true
}

func validateReplay(replay *providerapi.Replay) error {
	if replay == nil {
		return nil
	}
	if !validUTF8(replay.Provider, replay.Model) {
		return errors.New("invalid UTF-8 in replay metadata")
	}
	if replay.Data != nil {
		if err := validateJSON(replay.Data); err != nil {
			return fmt.Errorf("replay data: %w", err)
		}
	}
	return nil
}

func validateJSON(raw []byte) error {
	if !utf8.Valid(raw) {
		return errors.New("invalid UTF-8")
	}
	if !json.Valid(raw) {
		return errors.New("invalid JSON")
	}
	return nil
}

func validMode(mode Mode) bool { return mode == Agent || mode == Plan }

func validTime(stamp string) bool {
	_, err := time.Parse(time.RFC3339Nano, stamp)
	return err == nil && strings.HasSuffix(stamp, "Z")
}

type sessionLog struct {
	*os.File
	reader    io.ReaderAt // set by a byte-backed read-only view
	dir, id   string
	size, end int64 // end skips an optional incomplete trailing line
}

func (l *sessionLog) readerAt() io.ReaderAt {
	if l.reader != nil {
		return l.reader
	}
	return l.File
}

func (l *sessionLog) corrupt(offset int64, err error) error {
	id := l.id
	if id == "" {
		id = filepath.Base(l.dir)
	}
	return fmt.Errorf("session %q at offset %d: %w", id, offset, err)
}

func (l *sessionLog) decode(line []byte, offset int64) (logEvent, string, error) {
	event, crc, err := decodeEvent(line)
	if err != nil {
		err = l.corrupt(offset, err)
	}
	return event, crc, err
}

func (l *sessionLog) scan(ctx context.Context, start int64, visit func(logEvent, int64, int64, string) error) error {
	return l.scanLines(ctx, start, l.end, func(event logEvent, offset, next int64, crc string, _ []byte) error {
		return visit(event, offset, next, crc)
	})
}

func (l *sessionLog) scanLines(ctx context.Context, start, end int64, visit func(logEvent, int64, int64, string, []byte) error) error {
	reader := bufio.NewReader(io.NewSectionReader(l.readerAt(), start, end-start))
	for offset := start; offset < end; {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return l.corrupt(offset, err)
		}
		event, crc, err := l.decode(line, offset)
		if err != nil {
			return err
		}
		next := offset + int64(len(line))
		if err := visit(event, offset, next, crc, line); err != nil {
			return err
		}
		offset = next
	}
	return nil
}

func (l *sessionLog) eventAt(offset, end int64) (logEvent, int64, error) {
	if offset < 0 || offset >= end {
		return logEvent{}, 0, l.corrupt(offset, errors.New("invalid event offset"))
	}
	file := l.readerAt()
	if offset > 0 {
		var separator [1]byte
		if _, err := file.ReadAt(separator[:], offset-1); err != nil {
			return logEvent{}, 0, l.corrupt(offset, err)
		}
		if separator[0] != '\n' {
			return logEvent{}, 0, l.corrupt(offset, errors.New("event offset is not on a line boundary"))
		}
	}
	reader := bufio.NewReader(io.NewSectionReader(file, offset, end-offset))
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return logEvent{}, 0, l.corrupt(offset, err)
	}
	event, _, err := l.decode(line, offset)
	return event, offset + int64(len(line)), err
}

// reverseReader reuses a fixed block and reads a spanning line only after
// finding its start. It keeps no index or maximum line length.
type reverseReader struct {
	file  io.ReaderAt
	start int64
	used  int
	buf   [32 * 1024]byte
}

func (r *reverseReader) load(at int64) error {
	if at >= r.start && at < r.start+int64(r.used) {
		return nil
	}
	r.start = max(0, at+1-int64(len(r.buf)))
	r.used = int(at + 1 - r.start)
	_, err := r.file.ReadAt(r.buf[:r.used], r.start)
	return err
}

// newline returns the offset just after the last newline before end.
func (r *reverseReader) newline(end int64) (int64, error) {
	for end > 0 {
		if err := r.load(end - 1); err != nil {
			return 0, err
		}
		if index := bytes.LastIndexByte(r.buf[:end-r.start], '\n'); index >= 0 {
			return r.start + int64(index) + 1, nil
		}
		end = r.start
	}
	return 0, nil
}

func (r *reverseReader) lineBefore(end int64) ([]byte, int64, error) {
	if err := r.load(end - 1); err != nil {
		return nil, 0, err
	}
	if r.buf[end-1-r.start] != '\n' {
		return nil, 0, errors.New("offset is not on a line boundary")
	}
	start, err := r.newline(end - 1)
	if err != nil {
		return nil, 0, err
	}
	if start >= r.start && end <= r.start+int64(r.used) {
		return r.buf[start-r.start : end-1-r.start], start, nil
	}
	line := make([]byte, end-1-start)
	_, err = r.file.ReadAt(line, start)
	return line, start, err
}

// A negative expected ID starts from an arbitrary event boundary. All other
// callers know the ID of the first message they should see.
func (l *sessionLog) reverseMessages(ctx context.Context, end, expected, after int64, visit func(Record, int64, int64) bool) error {
	reader := reverseReader{file: l.readerAt()}
	for end > 0 && (expected < 0 || expected > after) {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, start, err := reader.lineBefore(end)
		if err != nil {
			return l.corrupt(end, err)
		}
		event, _, err := l.decode(line, start)
		if err != nil {
			return err
		}
		record := event.Message
		if record != nil {
			if expected >= 0 && record.ID != expected {
				return l.corrupt(start, fmt.Errorf("message_id %d, want %d", record.ID, expected))
			}
			expected = record.ID - 1
			if !visit(Record(*record), start, end) {
				return nil
			}
		}
		end = start
	}
	if end == 0 && expected > after {
		return l.corrupt(0, fmt.Errorf("missing message_id %d", expected))
	}
	return nil
}
