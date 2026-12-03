package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	logName    = "events.jsonl"
	metaName   = "meta.json"
	lockName   = "turn.lock"
	ioLockName = "io.lock"
)

func sessionKey(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func (s *Store) sessionDir(id string) string {
	return filepath.Join(s.dir, sessionKey(id))
}

func (s *Store) createFile(ctx context.Context, item Session) error {
	event := newCreateEvent(item)
	line, crc, err := encodeEvent(event)
	if err != nil {
		return err
	}
	if err := ensureDirSynced(s.dir); err != nil {
		return err
	}
	// Publish the hashed directory only after all authoritative files exist.
	dir, err := os.MkdirTemp(s.dir, ".create-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{lockName, ioLockName} {
		lock, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		if err := errors.Join(lock.Sync(), lock.Close()); err != nil {
			return err
		}
	}
	log, err := os.OpenFile(filepath.Join(dir, logName), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(writeSync(log, line, 0, log.Sync), log.Close()); err != nil {
		return err
	}
	meta := metadata{
		Version: formatVersion, sessionHeader: *event.Create, UpdatedAt: item.UpdatedAt,
		CoveredOffset: int64(len(line)), BoundaryCRC: crc,
	}
	_ = writeMeta(dir, meta) // the synced log can always rebuild the cache
	if err := syncDir(dir); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := publishDir(dir, s.sessionDir(item.ID)); err != nil {
		return err
	}
	return syncDir(s.dir)
}

func ensureDirSynced(dir string) error {
	dir = filepath.Clean(dir)
	paths := []string{dir}
	for path := dir; ; {
		_, err := os.Stat(path)
		parent := filepath.Dir(path)
		if err == nil {
			// A concurrent creator may not have synced the sessions entry yet.
			if path == dir && parent != path {
				paths = append(paths, parent)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) || parent == path {
			return err
		}
		paths = append(paths, parent)
		path = parent
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, path := range paths {
		if err := syncDir(path); err != nil {
			return err
		}
	}
	return nil
}

func openLog(ctx context.Context, dir, id string, writable bool) (*sessionLog, error) {
	path := filepath.Join(dir, logName)
	var file *os.File
	var err error
	if writable {
		file, err = os.OpenFile(path, os.O_RDWR, 0)
	} else {
		file, err = openRead(path)
	}
	if err != nil {
		return nil, fmt.Errorf("read session %q: %w", id, err)
	}
	log := &sessionLog{File: file, dir: dir, id: id}
	if writable {
		err = log.measure()
	} else {
		err = log.measureCommitted(ctx)
	}
	if err != nil {
		_ = file.Close()
		if errors.Is(err, context.Cause(ctx)) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, log.corrupt(log.size, err)
	}
	return log, nil
}

func (l *sessionLog) measureCommitted(ctx context.Context) error {
	path := filepath.Join(l.dir, ioLockName)
	lock, err := lockIO(ctx, path, false)
	if errors.Is(err, os.ErrNotExist) {
		// An older session gets io.lock on its first write. Recheck the lock
		// after measuring so that a writer cannot race an unlocked snapshot.
		measureErr := l.measure()
		lock, err = lockIO(ctx, path, false)
		if errors.Is(err, os.ErrNotExist) {
			return measureErr
		}
	}
	if err != nil {
		return err
	}
	return errors.Join(l.measure(), unlockFile(lock))
}

func (l *sessionLog) measure() error {
	info, err := l.Stat()
	if err != nil {
		return err
	}
	l.size, l.end = info.Size(), info.Size()
	if l.end == 0 {
		return nil
	}
	var last [1]byte
	if _, err := l.ReadAt(last[:], l.end-1); err != nil {
		return err
	}
	if last[0] != '\n' {
		reverse := reverseReader{file: l.File}
		l.end, err = reverse.newline(l.end)
	}
	return err
}

func (s *Store) repairFileTail(ctx context.Context, id string) error {
	log, err := openLog(ctx, s.sessionDir(id), id, true)
	if err != nil {
		return err
	}
	defer log.Close()
	if log.end == log.size {
		return nil
	}
	lock, err := lockIO(ctx, filepath.Join(log.dir, ioLockName), true)
	if err != nil {
		return err
	}
	defer unlockFile(lock)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(ctx); err != nil {
		return err
	}
	return log.repairTail()
}

// The caller holds the exclusive I/O lock.
func (l *sessionLog) repairTail() error {
	if l.end == l.size {
		return nil
	}
	if err := l.Truncate(l.end); err != nil {
		return l.corrupt(l.end, err)
	}
	l.size = l.end
	return l.Sync()
}

func openView(ctx context.Context, dir, id string) (*sessionLog, metadata, error) {
	// Read the cache before measuring the log, since publishers can advance it
	// between opens. The cache and the visible log may have different lengths.
	cache, _ := readMeta(dir)
	log, err := openLog(ctx, dir, id, false)
	if err != nil {
		return nil, metadata{}, err
	}
	meta, err := log.load(ctx, cache)
	if err != nil {
		_ = log.Close()
		return nil, metadata{}, err
	}
	return log, meta, nil
}

func (s *Store) fileView(ctx context.Context, id string) (*sessionLog, metadata, error) {
	return openView(ctx, s.sessionDir(id), id)
}

func (s *Store) writeFile(ctx context.Context, id, token string, event logEvent) (int64, error) {
	dir := s.sessionDir(id)
	lock, err := lockIO(ctx, filepath.Join(dir, ioLockName), true)
	if err != nil {
		return 0, err
	}
	defer unlockFile(lock)
	log, err := openLog(ctx, dir, id, true)
	if err != nil {
		return 0, err
	}
	defer log.Close()
	cache, _ := readMeta(dir)
	meta, err := log.load(ctx, cache)
	if err != nil {
		return 0, err
	}
	var recordID int64
	switch {
	case event.Message != nil:
		recordID = meta.LastMessageID + 1
		event.Message.ID, event.Message.CreatedAt = recordID, now()
	case event.Configure != nil:
		event.Configure.UpdatedAt = now()
	}
	line, crc, err := encodeEvent(event)
	if err != nil {
		return 0, err
	}
	if err := log.apply(ctx, &meta, event, log.end, log.end+int64(len(line)), crc); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeReady(ctx, id, token); err != nil {
		return 0, err
	}
	if err := log.repairTail(); err != nil {
		return 0, err
	}
	if err := ioContextErr(ctx); err != nil {
		return 0, err
	}
	if err := log.appendLine(line, func() error { return s.syncLog(log.File) }); err != nil {
		return 0, err
	}
	// The synced log is authoritative even when there is no time left to
	// update the cache.
	if ioContextErr(ctx) == nil {
		_ = writeMeta(dir, meta)
	}
	return recordID, nil
}

// The caller holds the exclusive I/O lock through the append or its rollback.
func (l *sessionLog) appendLine(line []byte, syncFile func() error) error {
	if err := writeSync(l.File, line, l.end, syncFile); err != nil {
		rollback := l.Truncate(l.end)
		if rollback == nil {
			rollback = l.Sync()
		}
		return l.corrupt(l.end, errors.Join(err, rollback))
	}
	return nil
}

func writeSync(file *os.File, data []byte, offset int64, syncFile func() error) error {
	n, err := file.WriteAt(data, offset)
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	return syncFile()
}

func (s *Store) sessionDirs() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var directories []string
	for _, entry := range entries {
		name := entry.Name()
		if len(name) != sha256.Size*2 || strings.ToLower(name) != name {
			continue
		}
		if _, err := hex.DecodeString(name); err != nil {
			continue
		}
		if !entry.IsDir() {
			return nil, fmt.Errorf("session path %q is not a directory", name)
		}
		directories = append(directories, filepath.Join(s.dir, name))
	}
	return directories, nil
}

func (s *Store) listFiles(ctx context.Context, workspace string) ([]Session, error) {
	dirs, err := s.sessionDirs()
	if err != nil {
		return nil, err
	}
	var items []metadata
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		log, meta, err := openView(ctx, dir, "")
		if err != nil {
			return nil, err
		}
		_ = log.Close()
		if meta.ParentID == "" && (workspace == "" || meta.Workspace == workspace) {
			items = append(items, meta)
		}
	}
	slices.SortFunc(items, func(a, b metadata) int {
		return sessionOrder(a.UpdatedAt, a.ID, b.UpdatedAt, b.ID)
	})
	items = items[:min(listLimit, len(items))]
	out := make([]Session, 0, len(items))
	for _, meta := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		item, err := s.listedSession(meta)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *Store) listedSession(meta metadata) (Session, error) {
	if meta.SummaryOffset == 0 {
		return meta.session(), nil
	}
	dir := s.sessionDir(meta.ID)
	file, err := openRead(filepath.Join(dir, logName))
	if err != nil {
		return Session{}, err
	}
	defer file.Close()
	log := sessionLog{File: file, dir: dir, id: meta.ID}
	return log.session(meta)
}

func (s *Store) checkFiles(ctx context.Context) error {
	dirs, err := s.sessionDirs()
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkFile(ctx, dir); err != nil {
			return err
		}
	}
	return nil
}

func checkFile(ctx context.Context, dir string) error {
	cache, cacheErr := readMeta(dir)
	log, err := openLog(ctx, dir, "", false)
	if err != nil {
		return err
	}
	defer log.Close()
	if cache.Version == formatVersion && sessionKey(cache.ID) == filepath.Base(dir) {
		log.id = cache.ID
	}
	var state metadata
	var cacheMatches bool
	err = log.scan(ctx, 0, func(event logEvent, offset, next int64, crc string) error {
		if err := log.apply(ctx, &state, event, offset, next, crc); err != nil {
			return err
		}
		if next == cache.CoveredOffset {
			cacheMatches = state == cache
		}
		return nil
	})
	if err != nil {
		return err
	}
	if log.size != log.end {
		return log.corrupt(log.end, errors.New("unterminated event at end of log"))
	}
	if state.ID == "" {
		return log.corrupt(0, errors.New("missing create event"))
	}
	switch {
	case cacheErr == nil && !cacheMatches:
		return log.corrupt(cache.CoveredOffset, errors.New("meta.json does not match the log at its covered offset"))
	case cacheErr != nil && !errors.Is(cacheErr, os.ErrNotExist):
		return log.corrupt(0, fmt.Errorf("read meta.json: %w", cacheErr))
	}
	info, err := os.Stat(filepath.Join(dir, lockName))
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("session %q: %s is not a regular file", log.id, lockName)
	}
	return nil
}
