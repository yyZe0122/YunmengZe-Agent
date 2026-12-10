package session

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const treeIndexStride = 64

// A checkpoint names the start of rows 1, 65, 129, and so on.
type treeLineIndex struct {
	mu      sync.Mutex
	head    treeHead
	offsets []int64
}

func (l *TreeLog) fileIndex(id string) *treeLineIndex {
	if index, ok := l.fileIndexes.Load(id); ok {
		return index.(*treeLineIndex)
	}
	index, _ := l.fileIndexes.LoadOrStore(id, &treeLineIndex{})
	return index.(*treeLineIndex)
}

// Keep ordinary replay and append validation intact. Capture the offsets on
// that same scan only when it can extend the indexed prefix.
func (l *TreeLog) validateFilePrefix(ctx context.Context, file *os.File, id string, head treeHead, after int64) (int64, error) {
	index := l.fileIndex(id)
	index.mu.Lock()
	build := index.head.Seq < head.Seq
	index.mu.Unlock()
	if !build {
		return l.scanPrefix(ctx, file, id, head, after, nil)
	}

	var offsets []int64
	offset, err := l.scanPrefix(ctx, file, id, head, after, &offsets)
	if err != nil {
		return 0, err
	}
	index.mu.Lock()
	if index.head.Seq < head.Seq {
		index.head, index.offsets = head, offsets
	}
	index.mu.Unlock()
	return offset, nil
}

func (l *TreeLog) recordIndexedAppend(id string, old, next treeHead) {
	index := l.fileIndex(id)
	index.mu.Lock()
	defer index.mu.Unlock()
	if index.head == old {
		if old.Seq%treeIndexStride == 0 {
			index.offsets = append(index.offsets, old.End)
		}
		index.head = next
	}
}

// FirstEvent inspects just the committed first row, before the caller
// decides whether to validate and load the rest of a tree.
func (l *TreeLog) FirstEvent(ctx context.Context, id string) (TreeEvent, error) {
	r, err := l.openPageSnapshot(ctx, id)
	if err != nil {
		return TreeEvent{}, err
	}
	defer r.Close()
	page, err := r.Next(ctx, 1)
	if err != nil {
		return TreeEvent{}, err
	}
	return page[0], nil
}

// ReadPage returns up to 64 consecutive rows at or below the fixed head.
// A zero limit checks the committed boundary for an empty page.
func (l *TreeLog) ReadPage(ctx context.Context, id string, head, first int64, limit int) ([]TreeEvent, error) {
	if head < 1 || first < 1 || limit < 0 || limit > treeMaxPageEvents ||
		limit > 0 && int64(limit-1) > head-first {
		return nil, fmt.Errorf("%w: invalid tree page range", ErrInvalidTreeInput)
	}
	r, err := l.openPageSnapshot(ctx, id)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if head > r.head.Seq {
		return nil, treeCorrupt(id, r.head.End, errors.New("committed boundary precedes the requested head"))
	}
	if r.file != nil {
		if err := l.positionFilePage(ctx, r, head, first, limit); err != nil {
			return nil, err
		}
	} else {
		r.after = first - 1
	}
	if limit == 0 {
		return []TreeEvent{}, ioContextErr(ctx)
	}
	skip := int(first - 1 - r.after)
	return r.next(ctx, limit, skip)
}

func (l *TreeLog) openPageSnapshot(ctx context.Context, id string) (*TreeReplay, error) {
	if !treeIDPattern.MatchString(id) {
		return nil, fmt.Errorf("%w: invalid tree ID", ErrInvalidTreeInput)
	}
	if err := ioContextErr(ctx); err != nil {
		return nil, err
	}
	if l.dir == "" {
		r, err := l.replayMemory(ctx, id, 0)
		if err != nil {
			return nil, err
		}
		r.onDecode = l.onDecode
		return r, nil
	}
	file, head, err := l.openTreeSnapshot(ctx, filepath.Join(l.dir, id), id)
	if err != nil {
		return nil, err
	}
	return &TreeReplay{id: id, file: file, head: head, onDecode: l.onDecode}, nil
}

func (l *TreeLog) positionFilePage(ctx context.Context, r *TreeReplay, head, first int64, limit int) error {
	if err := checkTreeEnd(r.file, r.id, r.head); err != nil {
		return err
	}
	index := l.fileIndex(r.id)
	index.mu.Lock()
	covered := index.head.Seq >= head
	index.mu.Unlock()
	if !covered {
		if _, err := l.validateFilePrefix(ctx, r.file, r.id, r.head, 0); err != nil {
			return err
		}
	}

	index.mu.Lock()
	indexed := index.head
	if limit > 0 {
		block := (first - 1) / treeIndexStride
		r.after = block * treeIndexStride
		r.offset = index.offsets[block]
	}
	index.mu.Unlock()
	// A concurrent snapshot may be newer or older than the index. Sequence
	// and byte boundaries must advance together.
	if cmp.Compare(indexed.Seq, r.head.Seq) != cmp.Compare(indexed.End, r.head.End) || r.offset >= r.head.End {
		return treeCorrupt(r.id, r.head.End, errors.New("commit marker disagrees with the validated prefix"))
	}
	if r.offset > 0 {
		return checkTreeLF(r.file, r.id, r.offset-1)
	}
	return nil
}
