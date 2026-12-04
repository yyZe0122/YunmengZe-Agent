package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// V1Files holds the authoritative log and optional metadata cache of a session.
// A nil Meta denotes a missing cache.
type V1Files struct {
	Events []byte
	Meta   []byte
}

// V1Anchor identifies a frozen prefix of an original v1 session log.
type V1Anchor struct {
	V1SessionID   string `json:"v1_session_id"`
	ParentID      string `json:"parent_id"`
	Kind          string `json:"kind"`
	Workspace     string `json:"workspace"`
	Mode          Mode   `json:"mode"`
	Model         string `json:"model"`
	Title         string `json:"title"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
	LastMessageID int64  `json:"last_message_id"`
	End           int64  `json:"end"`
	PrefixSHA256  string `json:"prefix_sha256"`
}

// History reads v1 sessions and owns the v2 tree log used to resume roots.
type History struct {
	sessionsDir string
	sources     map[string]V1Files
	trees       *TreeLog

	beforeCaptureLock func()
	afterV1Append     func(error)
	syncTrees         func(string) error
}

// OpenHistory resolves the storage paths without creating files or directories.
func OpenHistory(configDir string) (*History, error) {
	if configDir == "" {
		return nil, fmt.Errorf("%w: empty config directory", ErrInvalidTreeInput)
	}
	dir, err := filepath.Abs(configDir)
	if err != nil {
		return nil, err
	}
	trees, err := OpenTreeLog(dir)
	if err != nil {
		return nil, err
	}
	return &History{sessionsDir: filepath.Join(dir, "sessions"), trees: trees}, nil
}

// NewMemoryHistory copies the input files and uses a process-local tree log.
func NewMemoryHistory(sources map[string]V1Files) (*History, error) {
	owned := make(map[string]V1Files, len(sources))
	for id, files := range sources {
		if err := validateV1ID(id); err != nil {
			return nil, err
		}
		owned[id] = V1Files{Events: bytes.Clone(files.Events), Meta: bytes.Clone(files.Meta)}
	}
	return &History{sources: owned, trees: NewMemoryTreeLog()}, nil
}

// Trees returns the tree log for replaying and appending v2 events.
func (h *History) Trees() *TreeLog { return h.trees }

// ListV1 lists v1 roots in descending update order, with ID breaking ties.
func (h *History) ListV1(ctx context.Context, workspace string) ([]Session, error) {
	if err := ioContextErr(ctx); err != nil {
		return nil, err
	}
	var items []metadata
	add := func(dir, id string) error {
		log, err := h.openV1(ctx, dir, id, false)
		if err != nil {
			return err
		}
		defer log.closeV1()
		state, err := log.replayV1(ctx, log.end, nil)
		if err == nil && state.ParentID == "" && (workspace == "" || workspace == state.Workspace) {
			items = append(items, state)
		}
		return err
	}
	if h.sources != nil {
		for id := range h.sources {
			if err := add(h.v1Dir(id), id); err != nil {
				return nil, err
			}
		}
	} else {
		dirs, err := (&Store{dir: h.sessionsDir}).sessionDirs()
		if err != nil {
			return nil, err
		}
		for _, dir := range dirs {
			if err := add(dir, ""); err != nil {
				return nil, err
			}
		}
	}
	slices.SortFunc(items, func(a, b metadata) int {
		return sessionOrder(a.UpdatedAt, a.ID, b.UpdatedAt, b.ID)
	})
	items = items[:min(listLimit, len(items))]
	out := make([]Session, 0, len(items))
	for _, state := range items {
		item, err := h.listedV1(ctx, state)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, ioContextErr(ctx)
}

func (h *History) listedV1(ctx context.Context, state metadata) (Session, error) {
	if state.SummaryOffset == 0 {
		return state.session(), nil
	}
	log, err := h.openV1(ctx, h.v1Dir(state.ID), state.ID, true)
	if err != nil {
		return Session{}, err
	}
	defer log.closeV1()
	return log.session(state)
}

// ReadV1 returns a session and all its messages, including archived records.
// If at is set, only the frozen prefix is read and verified.
func (h *History) ReadV1(ctx context.Context, id string, at *V1Anchor) (Session, []Record, error) {
	if err := validateV1ID(id); err != nil {
		return Session{}, nil, err
	}
	log, err := h.openV1(ctx, h.v1Dir(id), id, at != nil)
	if err != nil {
		return Session{}, nil, err
	}
	defer log.closeV1()
	var records []Record
	state, err := log.readV1(ctx, at, &records)
	if err != nil {
		return Session{}, nil, err
	}
	item, err := log.session(state)
	if err != nil {
		return Session{}, nil, err
	}
	if err := ioContextErr(ctx); err != nil {
		return Session{}, nil, err
	}
	return item, records, nil
}

func validateV1ID(id string) error {
	if id == "" || !validUTF8(id) {
		return fmt.Errorf("%w: invalid v1 session ID %q", ErrInvalidTreeInput, id)
	}
	return nil
}

func (h *History) v1Dir(id string) string { return filepath.Join(h.sessionsDir, sessionKey(id)) }

func missingV1(id string) error { return fmt.Errorf("session %q: %w", id, fs.ErrNotExist) }

func (h *History) hasV1(id string) (bool, error) {
	if h.sources != nil {
		_, ok := h.sources[id]
		return ok, nil
	}
	info, err := os.Stat(h.v1Dir(id))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("session %q: %w", id, err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("session %q: v1 path is not a directory", id)
	}
	return true, nil
}

func (h *History) openV1(ctx context.Context, dir, id string, frozen bool) (*sessionLog, error) {
	if err := ioContextErr(ctx); err != nil {
		return nil, err
	}
	if h.sources != nil {
		files, ok := h.sources[id]
		if !ok {
			return nil, missingV1(id)
		}
		size := int64(len(files.Events))
		end := size
		if !frozen {
			end = int64(bytes.LastIndexByte(files.Events, '\n') + 1)
		}
		return &sessionLog{reader: bytes.NewReader(files.Events), dir: dir, id: id, size: size, end: end}, nil
	}
	if !frozen {
		return openLog(ctx, dir, id, false)
	}
	// Existing anchor bytes precede any suffix a cooperating v1 writer can
	// append or roll back. Their verification needs no lock on the suffix.
	file, err := openRead(filepath.Join(dir, logName))
	if err != nil {
		return nil, fmt.Errorf("read session %q: %w", id, err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("stat session %q: %w", id, err)
	}
	return &sessionLog{File: file, dir: dir, id: id, size: info.Size(), end: info.Size()}, nil
}

func (l *sessionLog) closeV1() {
	if l.File != nil {
		_ = l.Close()
	}
}

func (l *sessionLog) replayV1(ctx context.Context, end int64, visit func(logEvent, *metadata, []byte)) (metadata, error) {
	var state metadata
	err := l.scanLines(ctx, 0, end, func(event logEvent, offset, next int64, crc string, line []byte) error {
		if err := l.apply(ctx, &state, event, offset, next, crc); err != nil {
			return err
		}
		if visit != nil {
			visit(event, &state, line)
		}
		return nil
	})
	if cause := ioContextErr(ctx); cause != nil {
		return metadata{}, cause
	}
	if err != nil {
		return metadata{}, err
	}
	if state.ID == "" {
		return metadata{}, l.corrupt(0, errors.New("missing create event"))
	}
	return state, nil
}

func (l *sessionLog) readV1(ctx context.Context, at *V1Anchor, records *[]Record) (metadata, error) {
	end := l.end
	if at != nil {
		if at.V1SessionID != l.id || at.End <= 0 {
			return metadata{}, l.corrupt(0, errors.New("invalid v1 anchor identity or end"))
		}
		if at.End > l.size {
			return metadata{}, l.corrupt(at.End, errors.New("v1 anchor is past EOF"))
		}
		end = at.End
	}
	digest := sha256.New()
	state, err := l.replayV1(ctx, end, func(event logEvent, _ *metadata, line []byte) {
		if at != nil {
			_, _ = digest.Write(line)
		}
		if records != nil && event.Message != nil {
			*records = append(*records, Record(*event.Message))
		}
	})
	if err != nil {
		return metadata{}, err
	}
	if at != nil {
		actual := v1Anchor(state, hex.EncodeToString(digest.Sum(nil)))
		if actual.PrefixSHA256 != at.PrefixSHA256 {
			return metadata{}, l.corrupt(end, errors.New("v1 anchor prefix SHA-256 mismatch"))
		}
		if actual != *at {
			return metadata{}, l.corrupt(end, errors.New("v1 anchor metadata does not match the log"))
		}
	}
	return state, nil
}

func v1Anchor(state metadata, digest string) V1Anchor {
	return V1Anchor{
		V1SessionID: state.ID, ParentID: state.ParentID, Kind: state.Kind, Workspace: state.Workspace,
		Mode: state.Mode, Model: state.Model, Title: state.Title, CreatedAt: state.CreatedAt,
		UpdatedAt: state.UpdatedAt, LastMessageID: state.LastMessageID, End: state.CoveredOffset, PrefixSHA256: digest,
	}
}
