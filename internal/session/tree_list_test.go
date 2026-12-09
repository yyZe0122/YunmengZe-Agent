package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

func requireTreeList(t *testing.T, log *TreeLog, match func(TreeEvent) (bool, error), ids []string, truncated, partial bool) TreeList {
	t.Helper()
	list, err := log.ListTrees(t.Context(), match)
	if err != nil || len(list.Trees) != len(ids) || list.Truncated != truncated || list.Partial != partial {
		t.Fatalf("ListTrees returned %+v, %v, want %d trees, truncated=%t, partial=%t", list, err, len(ids), truncated, partial)
	}
	for i, id := range ids {
		if list.Trees[i].TreeID != id {
			t.Fatalf("ListTrees row %d = %+v, want %s", i, list.Trees[i], id)
		}
	}
	return list
}

func TestListTreesRanksAllBatchesAndCapsResults(t *testing.T) {
	const sameInstant = "2026-01-01T00:00:00.1Z"
	const newer = "2026-01-01T00:00:01Z"
	testTreeBackends(t, func(t *testing.T, log *TreeLog) {
		var ids []string
		for _, count := range []int{0, 1, 50, 51, 130} {
			for len(ids) < count {
				id := fmt.Sprintf("%032x", len(ids)+1)
				stamp := sameInstant
				if len(ids)%2 == 0 {
					stamp = "2026-01-01T00:00:00.100Z"
				}
				seedLatestTree(t, log, id, latestTestLine(1, stamp, "run.started", strconv.Quote(id)))
				ids = append(ids, id)
			}
			list := requireTreeList(t, log, matchAnyTree, ids[:min(count, 50)], count > 50, false)
			if count != 0 {
				requireLatestTree(t, log, matchAnyTree, list.Trees[0].TreeID, false, nil)
			}
		}

		var scanned []string
		observe := func(event TreeEvent) (bool, error) {
			id, err := strconv.Unquote(string(event.Payload))
			scanned = append(scanned, id)
			return true, err
		}
		requireTreeList(t, log, observe, ids[:50], true, false)
		if len(scanned) != len(ids) {
			t.Fatalf("visited %d trees, want %d", len(scanned), len(ids))
		}
		last := scanned[len(scanned)-1]
		seedLatestTree(t, log, last, latestTestLine(1, sameInstant, "run.started", strconv.Quote(last)),
			latestTestLine(2, newer, "driver.event", `{"task_id":"child"}`))
		want := append([]string{last}, slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == last })[:49]...)
		scanned = nil
		list := requireTreeList(t, log, observe, want, true, false)
		if log.Persistent() && (len(scanned) != len(ids) || scanned[len(scanned)-1] != last) {
			t.Fatal("disk fixture did not promote the final enumerated tree")
		}
		if got := list.Trees[0].UpdatedAt.Format(time.RFC3339Nano); got != newer {
			t.Fatalf("child activity time = %s, want %s", got, newer)
		}
		requireLatestTree(t, log, matchAnyTree, list.Trees[0].TreeID, false, nil)
	})
}

func TestListTreesClassifiesCorruptionAtCommittedBoundaries(t *testing.T) {
	const lastAt = "2026-01-01T12:00:00Z"
	testTreeBackends(t, func(t *testing.T, log *TreeLog) {
		requireTreeList(t, log, matchLatestTestRoot, nil, false, false)
		if log.Persistent() {
			if _, err := os.Stat(log.dir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("query touched missing storage: %v", err)
			}
			log.syncDirectory = func(string) error {
				t.Error("list attempted directory sync")
				return errors.New("unexpected sync")
			}
		}
		bad := []byte("corrupt event\n")
		first := latestTestLine(1, testTreeStamp, "run.started", `"work"`)
		seedLatestTree(t, log, fmt.Sprintf("%032x", 1), latestTestLine(1, testTreeStamp, "run.started", `"other"`), bad)
		seedLatestTree(t, log, fmt.Sprintf("%032x", 2), latestTestLine(1, testTreeStamp, "task.admitted", `"work"`), bad)
		requireTreeList(t, log, matchLatestTestRoot, nil, false, false)
		seedLatestTree(t, log, fmt.Sprintf("%032x", 3), bad, latestTestLine(2, lastAt, "driver.event", `null`))
		seedLatestTree(t, log, fmt.Sprintf("%032x", 4), first, bad)
		if list, err := log.ListTrees(t.Context(), matchLatestTestRoot); !errors.Is(err, ErrTreeCorrupt) || len(list.Trees) != 0 || list.Partial || list.Truncated {
			t.Fatalf("no healthy matches = %+v, %v", list, err)
		}

		last := latestTestLine(3, lastAt, "driver.event", `null`)
		seedLatestTree(t, log, testTreeID, first, bad, last)
		uncommitted := latestTestLine(4, "9999-01-01T00:00:00Z", "driver.event", `true`)
		if log.Persistent() {
			dir := filepath.Join(log.dir, testTreeID)
			writeTreeTestPath(t, filepath.Join(dir, logName), bytes.Join([][]byte{first, bad, last, uncommitted}, nil))
			before := readTreeTestFiles(t, dir)
			t.Cleanup(func() { assertTreeFilesUnchanged(t, dir, before) })
		} else {
			value, _ := log.memory.Load(testTreeID)
			tree := value.(*memoryTree)
			tree.lines = append(tree.lines, uncommitted)
		}
		list := requireTreeList(t, log, matchLatestTestRoot, []string{testTreeID}, false, true)
		if got := list.Trees[0].UpdatedAt.Format(time.RFC3339Nano); got != lastAt {
			t.Fatalf("activity time = %s, want committed time %s", got, lastAt)
		}
		want := []string{testTreeID}
		for i := 10; i < 60; i++ {
			id := fmt.Sprintf("%032x", i)
			seedLatestTree(t, log, id, latestTestLine(1, "2001-01-01T00:00:00Z", "run.started", `"work"`))
			want = append(want, id)
		}
		requireTreeList(t, log, matchLatestTestRoot, want[:50], true, true)
	})
}

func TestListTreesKeepsItsSnapshotDuringAppend(t *testing.T) {
	testTreeBackends(t, func(t *testing.T, log *TreeLog) {
		older := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)
		newer := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
		seedLatestTree(t, log, testTreeID, latestTestLine(1, older, "run.started", `true`), latestTestLine(2, older, "driver.event", `null`))
		seedLatestTree(t, log, otherTestTreeID, latestTestLine(1, newer, "run.started", `false`))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		list, err := log.ListTrees(ctx, func(first TreeEvent) (bool, error) {
			if string(first.Payload) == `true` {
				_, err := log.Append(ctx, testTreeID, 2, "driver.event", []byte(`null`))
				return true, err
			}
			return true, nil
		})
		if err != nil || list.Partial || list.Truncated || len(list.Trees) != 2 || list.Trees[0].TreeID != otherTestTreeID {
			t.Fatalf("snapshot during append = %+v, %v", list, err)
		}
		requireTreeList(t, log, matchAnyTree, []string{testTreeID, otherTestTreeID}, false, false)
	})
}

func TestListTreesPropagatesEnumerationAndLockErrors(t *testing.T) {
	t.Run("enumeration", func(t *testing.T) {
		log := openTestTreeLog(t, t.TempDir())
		if err := os.MkdirAll(filepath.Dir(log.dir), 0o700); err != nil {
			t.Fatal(err)
		}
		writeTreeTestPath(t, log.dir, nil)
		if list, err := log.ListTrees(t.Context(), matchAnyTree); err == nil || errors.Is(err, ErrTreeCorrupt) || list.Partial {
			t.Fatalf("enumeration error = %+v, %v", list, err)
		}
	})
	testTreeBackends(t, func(t *testing.T, log *TreeLog) {
		seedLatestTree(t, log, testTreeID, treeTestLine(1, `null`))
		if log.Persistent() {
			lock, err := lockIO(t.Context(), filepath.Join(log.dir, testTreeID, ioLockName), true)
			if err != nil {
				t.Fatal(err)
			}
			defer unlockFile(lock)
		} else {
			value, _ := log.memory.Load(testTreeID)
			tree := value.(*memoryTree)
			tree.sem <- struct{}{}
			defer func() { <-tree.sem }()
		}
		log.lockTimeout = 30 * time.Millisecond
		if list, err := log.ListTrees(t.Context(), matchAnyTree); !errors.Is(err, context.DeadlineExceeded) || list.Partial {
			t.Fatalf("lock timeout = %+v, %v", list, err)
		}
	})
}
