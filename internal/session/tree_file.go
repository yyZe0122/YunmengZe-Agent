package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

const treeCommitName = "commit.json"

var errTreeAlreadyPublished = errors.New("tree was published by another writer")

func (l *TreeLog) appendFile(ctx context.Context, id string, expected int64, typ string, payload json.RawMessage) (TreeEvent, error) {
	dir := filepath.Join(l.dir, id)
	file, head, err := l.openTreeSnapshot(ctx, dir, id)
	if errors.Is(err, fs.ErrNotExist) {
		if err := ioContextErr(ctx); err != nil {
			return TreeEvent{}, err
		}
		if expected != 0 {
			return TreeEvent{}, treeSeqConflict(id, expected, 0)
		}
		event, createErr := l.createFileTree(ctx, dir, id, typ, payload)
		if !errors.Is(createErr, errTreeAlreadyPublished) {
			return event, createErr
		}
		file, head, err = l.openTreeSnapshot(ctx, dir, id)
		if err != nil {
			return TreeEvent{}, err
		}
	} else if err != nil {
		return TreeEvent{}, err
	}
	for retry := false; ; retry = true {
		_, err := l.validateFilePrefix(ctx, file, id, head, 0)
		_ = file.Close()
		if err != nil {
			return TreeEvent{}, err
		}
		if retry && expected != head.Seq {
			return TreeEvent{}, treeSeqConflict(id, expected, head.Seq)
		}

		lock, err := l.lockTreeIO(ctx, dir, id, true)
		if err != nil {
			return TreeEvent{}, err
		}
		current, err := readTreeHead(dir, id)
		if err != nil {
			_ = unlockFile(lock)
			return TreeEvent{}, err
		}
		if current != head {
			// Capture and validate the new prefix outside the exclusive lock.
			if err := unlockFile(lock); err != nil {
				return TreeEvent{}, err
			}
			if err := ioContextErr(ctx); err != nil {
				return TreeEvent{}, err
			}
			file, head, err = l.openTreeSnapshot(ctx, dir, id)
			if err != nil {
				return TreeEvent{}, err
			}
			continue
		}
		defer unlockFile(lock)
		if err := ioContextErr(ctx); err != nil {
			return TreeEvent{}, err
		}
		if expected != current.Seq {
			return TreeEvent{}, treeSeqConflict(id, expected, current.Seq)
		}
		line, next, event, err := nextTreeCommit(current, typ, payload)
		if err != nil {
			return TreeEvent{}, err
		}
		return l.commitTreeLine(ctx, dir, id, current, next, line, event)
	}
}

func (l *TreeLog) createFileTree(ctx context.Context, dir, id, typ string, payload json.RawMessage) (TreeEvent, error) {
	line, head, event, err := nextTreeCommit(treeHead{}, typ, payload)
	if err != nil {
		return TreeEvent{}, err
	}
	if err := ioContextErr(ctx); err != nil {
		return TreeEvent{}, err
	}
	if err := ensureTreeRoot(l.dir, l.syncDirectory); err != nil {
		return TreeEvent{}, err
	}
	staged, err := os.MkdirTemp(l.dir, ".create-*")
	if err != nil {
		return TreeEvent{}, err
	}
	defer os.RemoveAll(staged)
	log, err := os.OpenFile(filepath.Join(staged, logName), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return TreeEvent{}, err
	}
	if err := errors.Join(l.writeLine(log, line, 0), log.Close()); err != nil {
		return TreeEvent{}, err
	}
	for _, entry := range []struct {
		name string
		data []byte
	}{
		{treeCommitName, encodeTreeHead(head)},
		{ioLockName, nil},
	} {
		file, err := os.OpenFile(filepath.Join(staged, entry.name), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			return TreeEvent{}, err
		}
		if err := writeTreeFile(file, entry.data); err != nil {
			return TreeEvent{}, err
		}
	}
	if err := l.syncDirectory(staged); err != nil {
		return TreeEvent{}, err
	}
	if err := ioContextErr(ctx); err != nil {
		return TreeEvent{}, err
	}
	if err := publishDir(staged, dir); err != nil {
		// Windows and Unix can report different errors for an existing
		// destination. A competing publication is handled by the normal CAS.
		if _, statErr := os.Stat(dir); statErr == nil {
			return TreeEvent{}, errTreeAlreadyPublished
		}
		return TreeEvent{}, err
	}
	if err := l.syncDirectory(l.dir); err != nil {
		return event, fmt.Errorf("%w: publish tree %q: %w", ErrTreeCommitUnknown, id, err)
	}
	l.recordIndexedAppend(id, treeHead{}, head)
	return event, nil
}

// commitTreeLine runs under the exclusive io.lock with a validated prefix.
func (l *TreeLog) commitTreeLine(ctx context.Context, dir, id string, old, next treeHead, line []byte, event TreeEvent) (TreeEvent, error) {
	if err := ioContextErr(ctx); err != nil {
		return TreeEvent{}, err
	}
	// An initial publication may be visible while its parent sync is still
	// pending or has failed. Durably publish the directory entry before
	// committing the second event.
	if old.Seq == 1 {
		if err := l.syncDirectory(l.dir); err != nil {
			return TreeEvent{}, err
		}
	}
	path := filepath.Join(dir, logName)
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return TreeEvent{}, treeCorrupt(id, old.End, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return TreeEvent{}, err
	}
	if err := ioContextErr(ctx); err != nil {
		return TreeEvent{}, err
	}
	switch {
	case info.Size() < old.End:
		return TreeEvent{}, treeCorrupt(id, old.End, errors.New("committed offset is past EOF"))
	case info.Size() > old.End:
		if err := file.Truncate(old.End); err != nil {
			return TreeEvent{}, err
		}
		if err := file.Sync(); err != nil {
			return TreeEvent{}, err
		}
	}
	if err := ioContextErr(ctx); err != nil {
		return TreeEvent{}, err
	}
	if err := l.writeLine(file, line, old.End); err != nil {
		return TreeEvent{}, err
	}
	if err := ioContextErr(ctx); err != nil {
		return TreeEvent{}, err
	}
	temp, err := os.CreateTemp(dir, ".commit-*")
	if err != nil {
		return TreeEvent{}, err
	}
	defer os.Remove(temp.Name())
	if err := writeTreeFile(temp, encodeTreeHead(next)); err != nil {
		return TreeEvent{}, err
	}
	if err := ioContextErr(ctx); err != nil {
		return TreeEvent{}, err
	}
	if err := l.replaceCommit(temp.Name(), filepath.Join(dir, treeCommitName)); err != nil {
		return TreeEvent{}, err
	}
	if err := l.syncDirectory(dir); err != nil {
		return event, fmt.Errorf("%w: publish commit for tree %q: %w", ErrTreeCommitUnknown, id, err)
	}
	l.recordIndexedAppend(id, old, next)
	return event, nil
}

func writeTreeFile(file *os.File, data []byte) error {
	return errors.Join(writeSync(file, data, 0, file.Sync), file.Close())
}

func (l *TreeLog) replayFile(ctx context.Context, id string, after int64) (*TreeReplay, error) {
	file, head, err := l.openTreeSnapshot(ctx, filepath.Join(l.dir, id), id)
	if err != nil {
		return nil, err
	}
	offset, err := l.validateFilePrefix(ctx, file, id, head, after)
	if err == nil {
		err = checkTreeCursor(after, head.Seq)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return &TreeReplay{id: id, file: file, head: head, offset: offset, after: after}, nil
}

func (l *TreeLog) scanFileTrees(ctx context.Context, matchFirst func(TreeEvent) (bool, error), visit func(string, string, error) error) error {
	root, err := os.Open(l.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()

	const batchSize = 64
	for {
		if err := ioContextErr(ctx); err != nil {
			return err
		}
		entries, err := root.ReadDir(batchSize)
		if err != nil && err != io.EOF {
			return err
		}
		for _, entry := range entries {
			id := entry.Name()
			if !entry.IsDir() || !treeIDPattern.MatchString(id) {
				continue
			}
			at, err := l.fileTreeTime(ctx, id, matchFirst)
			if err := visit(id, at, err); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}

func (l *TreeLog) fileTreeTime(ctx context.Context, id string, matchFirst func(TreeEvent) (bool, error)) (string, error) {
	file, head, err := l.openTreeSnapshot(ctx, filepath.Join(l.dir, id), id)
	if err != nil {
		return "", err
	}
	defer file.Close()
	line, err := readTreeLine(newTreeLineReader(file, 0, head.End))
	if err != nil {
		return "", treeCorrupt(id, 0, err)
	}
	first, matched, err := matchTreeFirst(id, line, matchFirst)
	if err != nil || !matched {
		return "", err
	}
	firstEnd := int64(len(line))
	if head.Seq == 1 {
		if firstEnd != head.End {
			return "", treeCorrupt(id, firstEnd, errors.New("single event does not end at committed offset"))
		}
		return first.At, nil
	}
	if firstEnd >= head.End {
		return "", treeCorrupt(id, firstEnd, errors.New("missing committed last event"))
	}

	// Read at most one full line and its preceding LF, without crossing the
	// committed end or mistaking the final LF for the previous delimiter.
	start := max(firstEnd-1, head.End-(treeMaxLineBytes+1))
	window := make([]byte, head.End-start)
	if _, err := file.ReadAt(window, start); err != nil {
		return "", treeCorrupt(id, start, err)
	}
	previous := bytes.LastIndexByte(window[:len(window)-1], '\n')
	if previous < 0 {
		return "", treeCorrupt(id, start, errors.New("no LF before the committed last event within the line limit"))
	}
	last, err := decodeTreeEvent(window[previous+1:], head.Seq)
	if err != nil {
		return "", treeCorrupt(id, start+int64(previous)+1, err)
	}
	return last.At, nil
}

func (l *TreeLog) openTreeSnapshot(ctx context.Context, dir, id string) (*os.File, treeHead, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, treeHead{}, fmt.Errorf("tree %q: %w", id, err)
	}
	if !info.IsDir() {
		return nil, treeHead{}, treeCorrupt(id, 0, errors.New("tree path is not a directory"))
	}
	lock, err := l.lockTreeIO(ctx, dir, id, false)
	if err != nil {
		return nil, treeHead{}, err
	}
	defer unlockFile(lock)
	head, err := readTreeHead(dir, id)
	if err != nil {
		return nil, treeHead{}, err
	}
	path := filepath.Join(dir, logName)
	if err := requireTreeFile(path, id); err != nil {
		return nil, treeHead{}, err
	}
	file, err := openRead(path)
	if err != nil {
		return nil, treeHead{}, treeCorrupt(id, 0, err)
	}
	return file, head, nil
}

func (l *TreeLog) lockTreeIO(ctx context.Context, dir, id string, exclusive bool) (*os.File, error) {
	path := filepath.Join(dir, ioLockName)
	// Published trees already contain this file. The shared lock primitive
	// also supports legacy writers that create the lock on first use.
	if err := requireTreeFile(path, id); err != nil {
		return nil, err
	}
	wait, cancel := context.WithTimeout(ctx, l.lockTimeout)
	defer cancel()
	lock, err := lockIO(wait, path, exclusive)
	if errors.Is(err, fs.ErrNotExist) && ioContextErr(wait) == nil {
		return nil, treeCorrupt(id, 0, err)
	}
	return lock, err
}

func requireTreeFile(path, id string) error {
	info, err := os.Stat(path)
	if err != nil {
		return treeCorrupt(id, 0, err)
	}
	if !info.Mode().IsRegular() {
		return treeCorrupt(id, 0, fmt.Errorf("%s is not a regular file", filepath.Base(path)))
	}
	return nil
}

func readTreeHead(dir, id string) (treeHead, error) {
	path := filepath.Join(dir, treeCommitName)
	if err := requireTreeFile(path, id); err != nil {
		return treeHead{}, err
	}
	file, err := openRead(path)
	if err != nil {
		return treeHead{}, treeCorrupt(id, 0, err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, treeMaxLineBytes+1))
	if err != nil {
		return treeHead{}, treeCorrupt(id, 0, err)
	}
	if len(data) > treeMaxLineBytes {
		return treeHead{}, treeCorrupt(id, 0, errors.New("commit marker is too large"))
	}
	head, err := decodeTreeHead(data)
	if err != nil {
		return treeHead{}, treeCorrupt(id, 0, fmt.Errorf("%s: %w", treeCommitName, err))
	}
	return head, nil
}

func checkTreeEnd(file *os.File, id string, head treeHead) error {
	info, err := file.Stat()
	if err != nil {
		return treeCorrupt(id, 0, err)
	}
	if head.End > info.Size() {
		return treeCorrupt(id, head.End, errors.New("committed offset is past EOF"))
	}
	return checkTreeLF(file, id, head.End-1)
}

func checkTreeLF(file *os.File, id string, offset int64) error {
	var last [1]byte
	if _, err := file.ReadAt(last[:], offset); err != nil {
		return treeCorrupt(id, offset, err)
	}
	if last[0] != '\n' {
		return treeCorrupt(id, offset, errors.New("committed offset does not follow LF"))
	}
	return nil
}

func scanTreePrefix(ctx context.Context, file *os.File, id string, head treeHead, after int64, offsets *[]int64) (int64, error) {
	if err := checkTreeEnd(file, id, head); err != nil {
		return 0, err
	}
	reader := newTreeLineReader(file, 0, head.End)
	var seq, offset, cursor int64
	for offset < head.End {
		if err := ioContextErr(ctx); err != nil {
			return 0, err
		}
		if seq == head.Seq {
			return 0, treeCorrupt(id, offset, errors.New("events extend beyond committed sequence"))
		}
		line, err := readTreeLine(reader)
		if err != nil {
			return 0, treeCorrupt(id, offset, err)
		}
		event, err := decodeTreeEvent(line, seq+1)
		if err != nil {
			return 0, treeCorrupt(id, offset, err)
		}
		if offsets != nil && seq%treeIndexStride == 0 {
			*offsets = append(*offsets, offset)
		}
		offset += int64(len(line))
		seq = event.Seq
		if seq == after {
			cursor = offset
		}
	}
	if seq != head.Seq {
		return 0, treeCorrupt(id, offset, fmt.Errorf("log ends at seq %d, want %d", seq, head.Seq))
	}
	return cursor, ioContextErr(ctx)
}

func newTreeLineReader(file *os.File, start, end int64) *bufio.Reader {
	return bufio.NewReaderSize(io.NewSectionReader(file, start, end-start), int(min(end-start, treeMaxLineBytes)))
}

func readTreeLine(reader *bufio.Reader) ([]byte, error) {
	line, err := reader.ReadSlice('\n')
	if err == bufio.ErrBufferFull && len(line) == treeMaxLineBytes {
		return nil, fmt.Errorf("event line exceeds %d bytes", treeMaxLineBytes)
	}
	return line, err
}
