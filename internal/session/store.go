// Package session stores conversations and coordinates exclusive turns.
package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

type Mode string

const (
	Agent Mode = "agent"
	Plan  Mode = "plan"
)

func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "agent":
		return Agent, nil
	case "plan":
		return Plan, nil
	}
	return "", errors.New("mode must be plan or agent")
}

type Session struct {
	SummaryReplay  *providerapi.Replay `json:"summary_replay,omitempty"`
	ID             string              `json:"id"`
	ParentID       string              `json:"parent_id,omitempty"`
	Kind           string              `json:"kind"`
	Title          string              `json:"title"`
	Workspace      string              `json:"workspace"`
	Mode           Mode                `json:"mode"`
	Model          string              `json:"model"`
	Summary        string              `json:"summary,omitempty"`
	SummaryThrough int64               `json:"summary_through,omitempty"`
	CreatedAt      string              `json:"created_at"`
	UpdatedAt      string              `json:"updated_at"`
}

type Record struct {
	ID        int64               `json:"id"`
	Message   providerapi.Message `json:"message"`
	Usage     providerapi.Usage   `json:"usage"`
	CreatedAt string              `json:"created_at"`
}

type Store struct {
	dir    string
	mu     sync.RWMutex
	turns  map[string]turn
	memory map[string]*memorySession
	closed bool
}

type turn struct {
	token string
	lock  *os.File
}

var ErrBusy = errors.New("session is already running")

const listLimit = 200

// Open opens a file store. Only Create needs to create the storage directory.
func Open(dir string) (*Store, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil && !info.IsDir() {
		return nil, fmt.Errorf("session store %q is not a directory", dir)
	}
	return &Store{dir: dir, turns: make(map[string]turn)}, nil
}

func NewID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	clear(s.memory)
	var err error
	for id, held := range s.turns {
		err = errors.Join(err, s.release(id, held))
	}
	return err
}

// readLock keeps in-memory snapshots stable. File readers use a bounded view of
// the log so they can proceed while a turn is running or a cache is replaced.
func (s *Store) readLock(ctx context.Context) (func(), error) {
	s.mu.RLock()
	if err := s.ready(ctx); err != nil {
		s.mu.RUnlock()
		return nil, err
	}
	if s.memory == nil {
		s.mu.RUnlock()
		return func() {}, nil
	}
	return s.mu.RUnlock, nil
}

func (s *Store) ready(ctx context.Context) error {
	if s.closed {
		return os.ErrClosed
	}
	return ctx.Err()
}

func (s *Store) Create(ctx context.Context, item Session) (Session, error) {
	mode, err := ParseMode(string(item.Mode))
	if err != nil {
		return item, err
	}
	if item.Workspace == "" || !utf8.ValidString(item.Workspace) {
		return item, errors.New("a valid session workspace is required")
	}
	item.Mode = mode
	item.ID, item.CreatedAt = NewID(), now()
	item.UpdatedAt = item.CreatedAt
	item.Summary, item.SummaryThrough, item.SummaryReplay = "", 0, nil
	if item.Kind == "" {
		item.Kind = "general"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(ctx); err != nil {
		return item, err
	}
	if s.memory != nil {
		if err := newCreateEvent(item).validatePayload(); err != nil {
			return item, err
		}
		s.memory[item.ID] = &memorySession{item: item}
		return item, nil
	}
	return item, s.createFile(ctx, item)
}

func (s *Store) Get(ctx context.Context, id string) (Session, error) {
	unlock, err := s.readLock(ctx)
	if err != nil {
		return Session{}, err
	}
	defer unlock()
	if s.memory != nil {
		item, err := s.getMemory(id)
		if err != nil {
			return Session{}, err
		}
		return cloneSession(item.item), nil
	}
	log, meta, err := s.fileView(ctx, id)
	if err != nil {
		return Session{}, err
	}
	defer log.Close()
	return log.session(meta)
}

func (s *Store) List(ctx context.Context, workspace string) ([]Session, error) {
	unlock, err := s.readLock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if s.memory != nil {
		return s.listMemory(workspace), nil
	}
	return s.listFiles(ctx, workspace)
}

func sessionOrder(aTime, aID, bTime, bID string) int {
	// Removing Z lets whole seconds sort before fractions of the same second.
	if byTime := strings.Compare(strings.TrimSuffix(bTime, "Z"), strings.TrimSuffix(aTime, "Z")); byTime != 0 {
		return byTime
	}
	return strings.Compare(aID, bID)
}

func (s *Store) Configure(ctx context.Context, id string, mode Mode, model string) (err error) {
	mode, err = ParseMode(string(mode))
	if err != nil {
		return err
	}
	token, err := s.Acquire(ctx, id)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.Release(ctx, id, token)) }()
	_, err = s.write(ctx, id, token, logEvent{Configure: &configuration{Mode: mode, Model: model}})
	return err
}

// Acquire holds the turn lock until Release or Close. The OS also releases a
// file lock when its owner exits.
func (s *Store) Acquire(ctx context.Context, id string) (_ string, err error) {
	var lock *os.File
	if s.memory == nil {
		s.mu.RLock()
		err = s.ready(ctx)
		s.mu.RUnlock()
		if err != nil {
			return "", err
		}
		// Take the turn lock before holding mu and touching the log.
		lock, err = lockFile(filepath.Join(s.sessionDir(id), lockName))
		if err != nil {
			return "", err
		}
		defer func() {
			if err != nil {
				err = errors.Join(err, unlockFile(lock))
			}
		}()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(ctx); err != nil {
		return "", err
	}
	if _, held := s.turns[id]; held {
		return "", ErrBusy
	}
	if s.memory != nil {
		_, err = s.getMemory(id)
	} else {
		err = s.repairFileTail(id)
	}
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	token := NewID()
	s.turns[id] = turn{token: token, lock: lock}
	return token, nil
}

// Release is safe to call after cancellation and ignores stale tokens.
func (s *Store) Release(_ context.Context, id, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if held, ok := s.turns[id]; ok && held.token == token {
		return s.release(id, held)
	}
	return nil
}

func (s *Store) release(id string, held turn) error {
	delete(s.turns, id)
	if held.lock != nil {
		return unlockFile(held.lock)
	}
	return nil
}

func (s *Store) AppendWithLease(ctx context.Context, id, token string, message providerapi.Message, usage providerapi.Usage) (int64, error) {
	return s.write(ctx, id, token, logEvent{Message: &logMessage{Message: message, Usage: usage}})
}

func (s *Store) SetSummaryWithLease(ctx context.Context, id, token, summary string, through int64, replay *providerapi.Replay) error {
	_, err := s.write(ctx, id, token, logEvent{Summary: &logSummary{Text: summary, Through: through, Replay: replay}})
	return err
}

func (s *Store) write(ctx context.Context, id, token string, event logEvent) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if held, ok := s.turns[id]; !ok || held.token != token {
		return 0, ErrBusy
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.memory != nil {
		return s.memory[id].write(event)
	}
	return s.writeFile(ctx, id, event)
}

func (s *Store) Records(ctx context.Context, id string, after int64) ([]Record, error) {
	unlock, err := s.readLock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if s.memory != nil {
		item, err := s.getMemory(id)
		if err != nil {
			return nil, err
		}
		return cloneRecords(item.records[min(max(after, 0), int64(len(item.records))):]), nil
	}
	log, meta, err := s.fileView(ctx, id)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	return log.records(ctx, meta, after)
}

// PendingTailToolCalls stops at the first non-tool message and keeps results
// scoped to that batch even if an older batch reused the same call IDs.
func (s *Store) PendingTailToolCalls(ctx context.Context, id string, after int64) ([]providerapi.ToolCall, error) {
	unlock, err := s.readLock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	seen := make(map[string]bool)
	var pending []providerapi.ToolCall
	visit := func(record Record, _, _ int64) bool {
		message := record.Message
		switch message.Role {
		case providerapi.RoleTool:
			seen[strings.TrimSpace(message.ToolCallID)] = true
			return true
		case providerapi.RoleAssistant:
			for _, call := range message.ToolCalls {
				key := strings.TrimSpace(call.ID)
				if key != "" && !seen[key] {
					pending = append(pending, call)
					seen[key] = true
				}
			}
		}
		return false
	}
	if s.memory != nil {
		item, err := s.getMemory(id)
		if err != nil {
			return nil, err
		}
		for i := len(item.records) - 1; i >= 0 && item.records[i].ID > after; i-- {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !visit(item.records[i], 0, 0) {
				break
			}
		}
		return pending, nil
	}
	log, meta, err := s.fileView(ctx, id)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	if err := log.reverseMessages(ctx, log.end, meta.LastMessageID, max(after, 0), visit); err != nil {
		return nil, err
	}
	return pending, nil
}

// PageBefore returns messages in ascending order. The returned cursor is
// exclusive. A nonpositive cursor starts at the newest committed record.
func (s *Store) PageBefore(ctx context.Context, id string, beforeOffset int64, limit int) ([]Record, int64, bool, error) {
	if limit <= 0 {
		return nil, 0, false, errors.New("page limit must be positive")
	}
	unlock, err := s.readLock(ctx)
	if err != nil {
		return nil, 0, false, err
	}
	defer unlock()
	if s.memory != nil {
		item, err := s.getMemory(id)
		if err != nil {
			return nil, 0, false, err
		}
		return item.pageBefore(beforeOffset, limit)
	}
	log, meta, err := s.fileView(ctx, id)
	if err != nil {
		return nil, 0, false, err
	}
	defer log.Close()
	return log.pageBefore(ctx, meta.LastMessageID, beforeOffset, limit)
}

// Check validates the complete log and any published cache without modifying it.
func (s *Store) Check(ctx context.Context) error {
	unlock, err := s.readLock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if s.memory != nil {
		return nil
	}
	return s.checkFiles(ctx)
}

func titleFromMessage(title string, message providerapi.Message) string {
	if title == "" && message.Role == providerapi.RoleUser {
		runes := []rune(message.Content)
		return string(runes[:min(80, len(runes))])
	}
	return title
}
