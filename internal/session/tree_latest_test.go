package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func latestTestLine(seq int64, stamp, typ, payload string) []byte {
	return treeTestEnvelope(2, "event", treeTestEvent(seq, stamp, typ, payload))
}

func seedLatestTree(t *testing.T, log *TreeLog, id string, lines ...[]byte) {
	t.Helper()
	if log.Persistent() {
		seedTreeWireFilesForID(t, log, id, lines...)
		return
	}
	var end int64
	for _, line := range lines {
		end += int64(len(line))
	}
	log.memory.Store(id, &memoryTree{sem: make(chan struct{}, 1), lines: lines, head: treeHead{Seq: int64(len(lines)), End: end}})
}

func matchLatestTestRoot(event TreeEvent) (bool, error) {
	return event.Type == "run.started" && string(event.Payload) == `"work"`, nil
}

func matchAnyTree(TreeEvent) (bool, error) { return true, nil }

func requireLatestTree(t *testing.T, log *TreeLog, match func(TreeEvent) (bool, error), want string, partial bool, wantErr error) {
	t.Helper()
	id, gotPartial, err := log.LatestTreeID(t.Context(), match)
	if id != want || gotPartial != partial || !errors.Is(err, wantErr) {
		t.Fatalf("LatestTreeID = (%q, %t, %v), want (%q, %t, %v)", id, gotPartial, err, want, partial, wantErr)
	}
}

func TestLatestTreeIDRanksCommittedActivity(t *testing.T) {
	const (
		firstAt = "2026-01-01T00:00:00Z"
		laterAt = "2026-01-01T00:00:01Z"
		old     = "00000000000000000000000000000002"
		tied    = "00000000000000000000000000000001"
	)
	testTreeBackends(t, func(t *testing.T, log *TreeLog) {
		requireLatestTree(t, log, matchLatestTestRoot, "", false, nil)
		first := latestTestLine(1, firstAt, "run.started", `"work"`)
		seedLatestTree(t, log, old, first)
		requireLatestTree(t, log, matchLatestTestRoot, old, false, nil)
		for i := 3; i <= 208; i++ {
			id := fmt.Sprintf("%032x", i)
			seedLatestTree(t, log, id, latestTestLine(1, laterAt, "run.started", `"work"`))
		}
		for i, row := range []struct{ typ, workspace string }{
			{"run.started", `"other"`}, {"v1.branch", `"work"`}, {"task.admitted", `"work"`},
		} {
			seedLatestTree(t, log, fmt.Sprintf("%032x", 209+i), latestTestLine(1, "2026-01-01T00:00:02Z", row.typ, row.workspace))
		}
		requireLatestTree(t, log, matchLatestTestRoot, fmt.Sprintf("%032x", 3), false, nil)

		seedLatestTree(t, log, old, first,
			latestTestLine(2, "2026-01-01T00:00:01.1Z", "driver.event", `{"task_id":"child"}`))
		requireLatestTree(t, log, matchLatestTestRoot, old, false, nil)
		seedLatestTree(t, log, tied, latestTestLine(1, laterAt, "run.started", `"work"`),
			latestTestLine(2, "2026-01-01T00:00:01.100Z", "handoff.applied", `{"backend_ref":"target"}`))
		requireLatestTree(t, log, matchLatestTestRoot, tied, false, nil)
	})
}

func TestLatestTreeIDEmptyRootAndEnumerationError(t *testing.T) {
	config := t.TempDir()
	log := openTestTreeLog(t, config)
	requireLatestTree(t, log, matchAnyTree, "", false, nil)
	if _, err := os.Stat(filepath.Join(config, "platform")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("query touched absent storage: %v", err)
	}
	if err := os.MkdirAll(log.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	requireLatestTree(t, log, matchAnyTree, "", false, nil)
	for _, name := range []string{".create-pending", "not-a-tree", strings.ToUpper(testTreeID)} {
		if err := os.Mkdir(filepath.Join(log.dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeTreeTestPath(t, filepath.Join(log.dir, otherTestTreeID), nil)
	requireLatestTree(t, log, matchAnyTree, "", false, nil)

	blocked := openTestTreeLog(t, t.TempDir())
	if err := os.MkdirAll(filepath.Dir(blocked.dir), 0o700); err != nil {
		t.Fatal(err)
	}
	writeTreeTestPath(t, blocked.dir, nil)
	if id, partial, err := blocked.LatestTreeID(t.Context(), matchAnyTree); id != "" || partial || err == nil || errors.Is(err, ErrTreeCorrupt) {
		t.Fatalf("enumeration error = (%q, %t, %v)", id, partial, err)
	}
}

func TestLatestTreeIDReadsOnlyCommittedBoundaries(t *testing.T) {
	log := openTestTreeLog(t, t.TempDir())
	log.syncDirectory = func(string) error {
		t.Error("latest tree query requested directory sync")
		return errors.New("unexpected sync")
	}
	first := treeTestLine(1, `null`)
	last := treeTestLine(2, `"`+strings.Repeat("x", treeMaxLineBytes-len(treeTestLine(2, `""`)))+`"`)
	if len(last) != treeMaxLineBytes {
		t.Fatalf("fixture last line = %d bytes", len(last))
	}
	dir, _ := seedTreeWireFiles(t, log, first, last)
	tail := latestTestLine(3, "9999-01-01T00:00:00Z", "example", `true`)
	writeTreeTestPath(t, filepath.Join(dir, logName), bytes.Join([][]byte{first, last, tail}, nil))
	before := readTreeTestFiles(t, dir)
	requireLatestTree(t, log, matchAnyTree, testTreeID, false, nil)
	seedLatestTree(t, log, otherTestTreeID, latestTestLine(1, "9998-01-01T00:00:00Z", "example", `null`))
	requireLatestTree(t, log, matchAnyTree, otherTestTreeID, false, nil)
	assertTreeFilesUnchanged(t, dir, before)

	// Both boundary windows leave the corrupt middle line to full replay.
	first = treeTestLine(1, `"`+strings.Repeat("x", treeMaxLineBytes-len(treeTestLine(1, `""`)))+`"`)
	middle := bytes.Replace(treeTestLine(2, `null`), []byte(`null`), []byte(`true`), 1)
	last = treeTestLine(3, `"`+strings.Repeat("x", treeMaxLineBytes-len(treeTestLine(3, `""`)))+`"`)
	seedTreeWireFiles(t, log, first, middle, last)
	requireLatestTree(t, log, func(event TreeEvent) (bool, error) { return event.At == testTreeStamp, nil }, testTreeID, false, nil)
	if replay, err := log.OpenReplay(t.Context(), testTreeID, 0); replay != nil || !errors.Is(err, ErrTreeCorrupt) {
		t.Fatalf("OpenReplay = %v, %v, want corruption", replay, err)
	}
}

func TestLatestTreeIDClassifiesCorruptFileTrees(t *testing.T) {
	first := latestTestLine(1, testTreeStamp, "run.started", `"work"`)
	last := treeTestLine(2, `null`)
	badFirst := bytes.Replace(first, []byte(`"work"`), []byte(`"bad!"`), 1)
	badLast := bytes.Replace(last, []byte(`null`), []byte(`true`), 1)
	for _, tc := range []struct {
		name    string
		lines   [][]byte
		remove  string
		badHead []byte
	}{
		{name: "empty official directory"},
		{name: "missing lock", lines: [][]byte{first}, remove: ioLockName},
		{name: "missing marker", lines: [][]byte{first}, remove: treeCommitName},
		{name: "missing log", lines: [][]byte{first}, remove: logName},
		{name: "bad head", lines: [][]byte{first}, badHead: []byte(`{}`)},
		{name: "single row with a wrong committed end", lines: [][]byte{first, last}, badHead: treeTestMark(1, int64(len(first)+len(last)))},
		{name: "bad first CRC", lines: [][]byte{badFirst, last}},
		{name: "wrong first sequence", lines: [][]byte{latestTestLine(2, testTreeStamp, "run.started", `"work"`), last}},
		{name: "bad last CRC", lines: [][]byte{first, badLast}},
		{name: "wrong last sequence", lines: [][]byte{first, treeTestLine(3, `null`)}},
		{name: "missing last LF", lines: [][]byte{first, last[:len(last)-1]}},
		{name: "oversized last row", lines: [][]byte{first, treeTestLine(2, `"`+strings.Repeat("x", treeMaxLineBytes)+`"`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := openTestTreeLog(t, t.TempDir())
			dir := filepath.Join(log.dir, testTreeID)
			if len(tc.lines) == 0 {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				seedTreeWireFiles(t, log, tc.lines...)
			}
			if tc.remove != "" {
				if err := os.Remove(filepath.Join(dir, tc.remove)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.badHead != nil {
				writeTreeTestPath(t, filepath.Join(dir, treeCommitName), tc.badHead)
			}
			before := readTreeTestFiles(t, dir)
			requireLatestTree(t, log, matchLatestTestRoot, "", false, ErrTreeCorrupt)
			seedLatestTree(t, log, otherTestTreeID, first)
			requireLatestTree(t, log, matchLatestTestRoot, otherTestTreeID, true, nil)
			assertTreeFilesUnchanged(t, dir, before)
		})
	}
}

func TestLatestTreeIDSkipsExcludedTail(t *testing.T) {
	testTreeBackends(t, func(t *testing.T, log *TreeLog) {
		other := latestTestLine(1, testTreeStamp, "run.started", `"other"`)
		seedLatestTree(t, log, testTreeID, other, []byte("corrupt last line\n"))
		requireLatestTree(t, log, matchLatestTestRoot, "", false, nil)
		requireLatestTree(t, log, matchAnyTree, "", false, ErrTreeCorrupt)
		seedLatestTree(t, log, otherTestTreeID, latestTestLine(1, testTreeStamp, "run.started", `"work"`))
		requireLatestTree(t, log, matchLatestTestRoot, otherTestTreeID, false, nil)
	})
}

func TestLatestTreeIDKeepsSnapshotDuringAppend(t *testing.T) {
	testTreeBackends(t, func(t *testing.T, log *TreeLog) {
		before := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)
		between := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
		seedLatestTree(t, log, testTreeID, latestTestLine(1, before, "example", `"older"`), latestTestLine(2, before, "example", `null`))
		seedLatestTree(t, log, otherTestTreeID, latestTestLine(1, between, "example", `"newer"`))

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		snapshot, release := make(chan struct{}), make(chan struct{})
		type outcome struct {
			id      string
			partial bool
			err     error
		}
		result := make(chan outcome, 1)
		go func() {
			id, partial, err := log.LatestTreeID(ctx, func(event TreeEvent) (bool, error) {
				if string(event.Payload) == `"older"` {
					close(snapshot)
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				return true, nil
			})
			result <- outcome{id, partial, err}
		}()
		select {
		case <-snapshot:
		case <-ctx.Done():
			t.Fatal("query did not obtain a snapshot")
		}
		if seq, err := log.Append(ctx, testTreeID, 2, "example", json.RawMessage(`true`)); seq != 3 || err != nil {
			t.Fatalf("append while matching first row = %d, %v", seq, err)
		}
		close(release)
		select {
		case got := <-result:
			if got.id != otherTestTreeID || got.partial || got.err != nil {
				t.Fatalf("query using the old snapshot = %+v", got)
			}
		case <-ctx.Done():
			t.Fatal("query did not complete")
		}
		requireLatestTree(t, log, matchAnyTree, testTreeID, false, nil)
		appendTestTree(t, log, testTreeID, 3, `false`)
	})
}

func TestLatestTreeIDLockWaitIsAnOperationError(t *testing.T) {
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
		requireLatestTree(t, log, matchAnyTree, "", false, context.DeadlineExceeded)
		log.lockTimeout = treeLockTimeout
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		waiting := make(chan struct{})
		ctx = ioWaitContext{ctx, sync.OnceFunc(func() { close(waiting) })}
		done := make(chan error, 1)
		go func() {
			id, partial, err := log.LatestTreeID(ctx, matchAnyTree)
			if id != "" || partial {
				err = fmt.Errorf("canceled query returned (%q, %t): %v", id, partial, err)
			}
			done <- err
		}()
		select {
		case <-waiting:
		case <-time.After(time.Second):
			t.Fatal("query did not start waiting for the lock")
		}
		cause := errors.New("stop waiting for latest tree")
		cancel(cause)
		select {
		case err := <-done:
			if !errors.Is(err, cause) || errors.Is(err, ErrTreeCorrupt) {
				t.Fatalf("canceled lock wait = %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("query did not cancel its lock wait")
		}
	})
}
