package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"time"
)

type memoryTree struct {
	sem   chan struct{}
	head  treeHead
	lines [][]byte
}

// NewMemoryTreeLog opens an independent tree store with no filesystem access.
func NewMemoryTreeLog() *TreeLog { return &TreeLog{lockTimeout: treeLockTimeout} }

func lockMemoryTree(ctx context.Context, tree *memoryTree, timeout time.Duration) error {
	if err := ioContextErr(ctx); err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case tree.sem <- struct{}{}:
	case <-wait.Done():
		return context.Cause(wait)
	}
	if err := ioContextErr(wait); err != nil {
		<-tree.sem
		return err
	}
	return nil
}

func (l *TreeLog) appendMemory(ctx context.Context, id string, expected int64, typ string, payload json.RawMessage) (TreeEvent, error) {
	value, exists := l.memory.Load(id)
	if !exists {
		if expected != 0 {
			return TreeEvent{}, treeSeqConflict(id, expected, 0)
		}
		line, head, event, err := nextTreeCommit(treeHead{}, typ, payload)
		if err != nil {
			return TreeEvent{}, err
		}
		if err := ioContextErr(ctx); err != nil {
			return TreeEvent{}, err
		}
		first := &memoryTree{sem: make(chan struct{}, 1), head: head, lines: [][]byte{line}}
		value, exists = l.memory.LoadOrStore(id, first)
		if !exists {
			return event, nil
		}
	}

	tree := value.(*memoryTree)
	if err := lockMemoryTree(ctx, tree, l.lockTimeout); err != nil {
		return TreeEvent{}, err
	}
	defer func() { <-tree.sem }()
	if expected != tree.head.Seq {
		return TreeEvent{}, treeSeqConflict(id, expected, tree.head.Seq)
	}
	line, head, event, err := nextTreeCommit(tree.head, typ, payload)
	if err != nil {
		return TreeEvent{}, err
	}
	if err := ioContextErr(ctx); err != nil {
		return TreeEvent{}, err
	}
	// Encoded lines are owned by the tree and immutable after publication.
	tree.lines = append(tree.lines, line)
	tree.head = head
	return event, nil
}

func (l *TreeLog) replayMemory(ctx context.Context, id string, after int64) (*TreeReplay, error) {
	value, exists := l.memory.Load(id)
	if !exists {
		return nil, fmt.Errorf("tree %q: %w", id, fs.ErrNotExist)
	}
	tree := value.(*memoryTree)
	if err := lockMemoryTree(ctx, tree, l.lockTimeout); err != nil {
		return nil, err
	}
	defer func() { <-tree.sem }()
	if err := checkTreeCursor(after, tree.head.Seq); err != nil {
		return nil, err
	}
	return &TreeReplay{id: id, head: tree.head, lines: tree.lines, after: after}, nil
}

func (l *TreeLog) scanMemoryTrees(ctx context.Context, matchFirst func(TreeEvent) (bool, error), visit func(string, string, error) error) error {
	var scanErr error
	l.memory.Range(func(key, value any) bool {
		id, tree := key.(string), value.(*memoryTree)
		if err := lockMemoryTree(ctx, tree, l.lockTimeout); err != nil {
			scanErr = err
			return false
		}
		head := tree.head
		first, last := tree.lines[0], tree.lines[head.Seq-1]
		<-tree.sem

		event, matched, err := matchTreeFirst(id, first, matchFirst)
		var at string
		if err == nil && matched {
			if head.Seq > 1 {
				event, err = decodeTreeEvent(last, head.Seq)
				if err != nil {
					err = treeCorrupt(id, head.End-int64(len(last)), err)
				}
			}
			at = event.At
		}
		scanErr = visit(id, at, err)
		return scanErr == nil
	})
	return scanErr
}
