package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	testTreeID      = "0123456789abcdef0123456789abcdef"
	otherTestTreeID = "abcdef0123456789abcdef0123456789"
)

func testTreeBackends(t *testing.T, test func(t *testing.T, log *TreeLog)) {
	t.Helper()
	t.Run("disk", func(t *testing.T) {
		test(t, openTestTreeLog(t, t.TempDir()))
	})
	t.Run("memory", func(t *testing.T) {
		test(t, NewMemoryTreeLog())
	})
}

func openTestTreeLog(t *testing.T, configDir string) *TreeLog {
	t.Helper()
	log, err := OpenTreeLog(configDir)
	if err != nil {
		t.Fatal(err)
	}
	return log
}

func appendTestTree(t *testing.T, log *TreeLog, id string, expected int64, payload string) {
	t.Helper()
	seq, err := log.Append(t.Context(), id, expected, "example", json.RawMessage(payload))
	if err != nil || seq != expected+1 {
		t.Fatalf("Append(%d) = %d, %v; want %d", expected, seq, err, expected+1)
	}
}

func openTestTreeReplay(t *testing.T, log *TreeLog, id string, after int64) *TreeReplay {
	t.Helper()
	replay, err := log.OpenReplay(t.Context(), id, after)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := replay.Close(); err != nil {
			t.Error(err)
		}
	})
	return replay
}

func nextTestTreePage(t *testing.T, replay *TreeReplay, limit int) []TreeEvent {
	t.Helper()
	page, err := replay.Next(t.Context(), limit)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestTreeLogInput(t *testing.T) {
	testTreeBackends(t, func(t *testing.T, log *TreeLog) {
		for _, id := range []string{"../../trees", "0123456789ABCDEF0123456789abcdef", testTreeID[:31], testTreeID + "0", testTreeID + "\n"} {
			seq, err := log.Append(t.Context(), id, 0, "example", json.RawMessage("null"))
			if seq != 0 || !errors.Is(err, ErrInvalidTreeInput) {
				t.Fatalf("Append(%q) = %d, %v", id, seq, err)
			}
			if replay, err := log.OpenReplay(t.Context(), id, 0); replay != nil || !errors.Is(err, ErrInvalidTreeInput) {
				t.Fatalf("OpenReplay(%q) = %v, %v", id, replay, err)
			}
		}
		cases := []struct {
			name, typ string
			payload   json.RawMessage
		}{
			{"empty type", "", json.RawMessage("null")},
			{"uppercase type", "Example", json.RawMessage("null")},
			{"invalid first type character", "1example", json.RawMessage("null")},
			{"invalid type character", "ex/ample", json.RawMessage("null")},
			{"overlong type", strings.Repeat("a", 65), json.RawMessage("null")},
			{"bad UTF-8", "example", json.RawMessage{'"', 0xff, '"'}},
			{"empty payload", "example", nil},
			{"whitespace payload", "example", json.RawMessage(" \t\n")},
			{"bad JSON", "example", json.RawMessage(`{"a":}`)},
			{"trailing token", "example", json.RawMessage("null true")},
			{"oversized raw payload", "example", json.RawMessage(strings.Repeat(" ", treeMaxLineBytes) + "null")},
			{"oversized escaped line", "example", json.RawMessage(`"` + strings.Repeat("&", treeMaxLineBytes/6) + `"`)},
		}
		const validType = "new.kind-9_v2"
		if seq, err := log.Append(t.Context(), testTreeID, 0, validType, json.RawMessage("null")); seq != 1 || err != nil {
			t.Fatalf("explicit null append = %d, %v", seq, err)
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				for _, target := range []struct {
					id       string
					expected int64
				}{{otherTestTreeID, 0}, {testTreeID, 1}} {
					seq, err := log.Append(t.Context(), target.id, target.expected, tc.typ, tc.payload)
					if seq != 0 || !errors.Is(err, ErrInvalidTreeInput) {
						t.Fatalf("Append(%s, %d) = %d, %v", target.id, target.expected, seq, err)
					}
				}
			})
		}
		if seq, err := log.Append(t.Context(), testTreeID, -1, validType, json.RawMessage("null")); seq != 0 || !errors.Is(err, ErrInvalidTreeInput) {
			t.Fatalf("negative expected sequence = %d, %v", seq, err)
		}
		if replay, err := log.OpenReplay(t.Context(), otherTestTreeID, 0); replay != nil || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("invalid inputs published a tree: %v, %v", replay, err)
		}
		page := nextTestTreePage(t, openTestTreeReplay(t, log, testTreeID, 0), 64)
		if len(page) != 1 || page[0].Seq != 1 || page[0].Type != validType || string(page[0].Payload) != "null" || !validTime(page[0].At) {
			t.Fatalf("first event after invalid appends = %+v", page)
		}
		payloadAtLimit := strings.Repeat(" ", treeMaxLineBytes-len("null")) + "null"
		appendTestTree(t, log, testTreeID, 1, payloadAtLimit)
		page = nextTestTreePage(t, openTestTreeReplay(t, log, testTreeID, 1), 1)
		if len(page) != 1 || page[0].Seq != 2 || string(page[0].Payload) != "null" {
			t.Fatalf("raw payload at the size limit = %+v", page)
		}
	})
}

func TestTreeLogJSONDepthRoundTrip(t *testing.T) {
	nested := func(depth int) string {
		return strings.Repeat("[", depth) + "null" + strings.Repeat("]", depth)
	}
	testTreeBackends(t, func(t *testing.T, log *TreeLog) {
		appendTestTree(t, log, testTreeID, 0, "null")
		for _, depth := range []int{9999, 10000} {
			payload := json.RawMessage(nested(depth))
			if err := validateJSON(payload); err != nil {
				t.Fatalf("fixture payload at depth %d is invalid: %v", depth, err)
			}
			for _, target := range []struct {
				id       string
				expected int64
			}{{testTreeID, 1}, {otherTestTreeID, 0}} {
				seq, err := log.Append(t.Context(), target.id, target.expected, "example", payload)
				if seq != 0 || !errors.Is(err, ErrInvalidTreeInput) {
					t.Fatalf("Append(%s, %d) at depth %d = %d, %v", target.id, target.expected, depth, seq, err)
				}
			}
		}
		assertTreePayloads(t, log, testTreeID, 0, "null")
		if replay, err := log.OpenReplay(t.Context(), otherTestTreeID, 0); replay != nil || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("invalid payload published a tree: %v, %v", replay, err)
		}

		payload := nested(9998)
		appendTestTree(t, log, testTreeID, 1, payload)
		appendTestTree(t, log, otherTestTreeID, 0, payload)
		assertTreePayloads(t, log, testTreeID, 1, payload)
		assertTreePayloads(t, log, otherTestTreeID, 0, payload)
	})
}

func TestTreeLogDoesNotCreatePathsUntilFirstCommit(t *testing.T) {
	if log, err := OpenTreeLog(""); log != nil || !errors.Is(err, ErrInvalidTreeInput) {
		t.Fatalf("OpenTreeLog(empty) = %v, %v", log, err)
	}
	t.Chdir(t.TempDir())
	log := openTestTreeLog(t, "missing-config")
	if !filepath.IsAbs(log.dir) {
		t.Fatalf("non-absolute path %q", log.dir)
	}
	if replay, err := log.OpenReplay(t.Context(), testTreeID, 0); replay != nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("OpenReplay(missing tree) = %v, %v", replay, err)
	}
	for _, expected := range []int64{1, math.MaxInt64} {
		if seq, err := log.Append(t.Context(), testTreeID, expected, "example", json.RawMessage("null")); seq != 0 || !errors.Is(err, ErrTreeSeqConflict) {
			t.Fatalf("Append(missing tree, %d) = %d, %v", expected, seq, err)
		}
	}
	if _, err := os.Stat("missing-config"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("configuration directory was touched: %v", err)
	}
}

func TestTreeLogExactEventLineLimit(t *testing.T) {
	testTreeBackends(t, func(t *testing.T, log *TreeLog) {
		synctest.Test(t, func(t *testing.T) {
			const emptyLine = `{"v":2,"crc":"00000000","event":{"seq":1,"at":"","type":"example","payload":""}}` + "\n"
			text := strings.Repeat("x", treeMaxLineBytes-len(emptyLine)-len(now()))
			payload := `"` + text + `"`
			appendTestTree(t, log, testTreeID, 0, payload)
			replay := openTestTreeReplay(t, log, testTreeID, 0)
			if replay.head.End != 256*1024 {
				t.Fatalf("committed end = %d, want 256 KiB", replay.head.End)
			}
			if log.dir != "" && len(readTestFile(t, filepath.Join(log.dir, testTreeID, logName))) != 256*1024 {
				t.Fatal("event line on disk is not exactly 256 KiB including LF")
			}
			page := nextTestTreePage(t, replay, 1)
			if len(page) != 1 || page[0].Seq != 1 || string(page[0].Payload) != payload {
				t.Fatal("maximum sized event did not round-trip")
			}
			if seq, err := log.Append(t.Context(), testTreeID, 1, "example", json.RawMessage(`"`+text+`x"`)); seq != 0 || !errors.Is(err, ErrInvalidTreeInput) {
				t.Fatalf("event line one byte over the limit = %d, %v", seq, err)
			}
			if page := nextTestTreePage(t, openTestTreeReplay(t, log, testTreeID, 1), 1); len(page) != 0 {
				t.Fatal("overlong line advanced the head")
			}
		})
	})
}

func TestTreeLogSequenceAndOffsetOverflow(t *testing.T) {
	for _, input := range []treeHead{{Seq: math.MaxInt64}, {Seq: 1, End: math.MaxInt64}} {
		if line, head, err := nextTreeLine(input, "example", json.RawMessage("null")); line != nil || head != (treeHead{}) || !errors.Is(err, ErrInvalidTreeInput) {
			t.Fatalf("nextTreeLine(%+v) = %q, %+v, %v", input, line, head, err)
		}
	}
}

// Observe context checks inside a page to act between its first and second events.
type observeTreePage struct {
	context.Context
	check func()
}

func (c observeTreePage) Err() error {
	c.check()
	return c.Context.Err()
}

type testTreeAppendResult struct {
	seq int64
	err error
}

func TestTreeLogSnapshotPaging(t *testing.T) {
	testTreeBackends(t, func(t *testing.T, log *TreeLog) {
		input := json.RawMessage(`{"message":"original"}`)
		if seq, err := log.Append(t.Context(), testTreeID, 0, "example", input); seq != 1 || err != nil {
			t.Fatalf("seed append = %d, %v", seq, err)
		}
		clear(input)
		for expected := int64(1); expected < 65; expected++ {
			appendTestTree(t, log, testTreeID, expected, "null")
		}
		for _, after := range []int64{-1, 66} {
			if replay, err := log.OpenReplay(t.Context(), testTreeID, after); replay != nil || !errors.Is(err, ErrInvalidTreeInput) {
				t.Fatalf("OpenReplay(%d) = %v, %v", after, replay, err)
			}
		}
		if page := nextTestTreePage(t, openTestTreeReplay(t, log, testTreeID, 65), 64); len(page) != 0 {
			t.Fatalf("replay at head = %v", page)
		}
		replay := openTestTreeReplay(t, log, testTreeID, 0)
		for _, limit := range []int{0, 65} {
			if page, err := replay.Next(t.Context(), limit); page != nil || !errors.Is(err, ErrInvalidTreeInput) {
				t.Fatalf("Next(%d) = %v, %v", limit, page, err)
			}
		}
		cancelCtx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		cause := errors.New("page interrupted")
		checks := 0
		canceledPage := observeTreePage{cancelCtx, func() {
			checks++
			if checks == 3 {
				cancel(cause)
			}
		}}
		if page, err := replay.Next(canceledPage, 64); page != nil || !errors.Is(err, cause) || replay.after != 0 || replay.offset != 0 {
			t.Fatalf("canceled page = %d events, %v; cursor %d at %d", len(page), err, replay.after, replay.offset)
		}

		start := make(chan struct{})
		appended := make(chan testTreeAppendResult, 1)
		go func() {
			select {
			case <-t.Context().Done():
				return
			case <-start:
			}
			seq, err := log.Append(t.Context(), testTreeID, 65, "example", json.RawMessage(`"concurrent"`))
			appended <- testTreeAppendResult{seq, err}
		}()
		checks = 0
		concurrentPage := observeTreePage{t.Context(), func() {
			checks++
			if checks == 3 {
				close(start)
				select {
				case result := <-appended:
					if result.seq != 66 || result.err != nil {
						t.Fatalf("concurrent append = %+v", result)
					}
				case <-time.After(4 * time.Second):
					t.Fatal("append blocked during paging")
				}
			}
		}}
		page, err := replay.Next(concurrentPage, 64)
		if err != nil || len(page) != 64 {
			t.Fatalf("full page = %d, %v", len(page), err)
		}
		for i, event := range page {
			if event.Seq != int64(i+1) {
				t.Fatalf("event %d has seq %d", i, event.Seq)
			}
		}
		const original = `{"message":"original"}`
		if string(page[0].Payload) != original {
			t.Fatalf("mutating caller input changed stored payload to %s", page[0].Payload)
		}
		clear(page[0].Payload)
		page[0] = TreeEvent{}
		newPage := nextTestTreePage(t, openTestTreeReplay(t, log, testTreeID, 0), 1)
		if len(newPage) != 1 || newPage[0].Seq != 1 || string(newPage[0].Payload) != original {
			t.Fatalf("mutating page changed stored event: %+v", newPage)
		}
		last := nextTestTreePage(t, replay, 64)
		if len(last) != 1 || last[0].Seq != 65 || string(last[0].Payload) != "null" {
			t.Fatalf("last page of fixed snapshot = %+v", last)
		}
		if page := nextTestTreePage(t, replay, 64); len(page) != 0 || page == nil {
			t.Fatalf("past last page = %v, want an empty slice", page)
		}
		fresh := nextTestTreePage(t, openTestTreeReplay(t, log, testTreeID, 65), 64)
		if len(fresh) != 1 || fresh[0].Seq != 66 || string(fresh[0].Payload) != `"concurrent"` {
			t.Fatalf("fresh snapshot = %+v", fresh)
		}
		for range 2 {
			if err := replay.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if page, err := replay.Next(t.Context(), 1); page != nil || !errors.Is(err, fs.ErrClosed) {
			t.Fatalf("Next after Close = %v, %v", page, err)
		}
	})
}

func TestMemoryTreeLogCASAndNoFilesystem(t *testing.T) {
	config := t.TempDir()
	t.Chdir(config)
	t.Setenv("STARSCODE_HOME", config)
	log := NewMemoryTreeLog()
	ctx := t.Context()
	for _, expected := range []int64{0, 1} {
		start := make(chan struct{})
		done := make(chan testTreeAppendResult, 2)
		for range 2 {
			go func() {
				<-start
				seq, err := log.Append(ctx, testTreeID, expected, "example", json.RawMessage("null"))
				done <- testTreeAppendResult{seq, err}
			}()
		}
		close(start)
		successes, conflicts := 0, 0
		for range 2 {
			result := <-done
			switch {
			case result.seq == expected+1 && result.err == nil:
				successes++
			case result.seq == 0 && errors.Is(result.err, ErrTreeSeqConflict):
				conflicts++
			default:
				t.Fatalf("CAS(%d) = %+v", expected, result)
			}
		}
		if successes != 1 || conflicts != 1 {
			t.Fatalf("CAS(%d) results = %d commits and %d conflicts", expected, successes, conflicts)
		}
	}
	replay := openTestTreeReplay(t, log, testTreeID, 0)
	if page := nextTestTreePage(t, replay, 64); len(page) != 2 || !bytes.Equal(page[0].Payload, []byte("null")) || page[1].Seq != 2 {
		t.Fatalf("memory replay = %+v", page)
	}
	if err := replay.Close(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(config); err != nil || len(entries) != 0 {
		t.Fatalf("memory storage left files: %v, %v", entries, err)
	}
}

func TestMemoryTreeLockWait(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log := NewMemoryTreeLog()
				if log.lockTimeout != treeLockTimeout {
					t.Fatalf("memory lock timeout = %s, want %s", log.lockTimeout, treeLockTimeout)
				}
				log.lockTimeout = 100 * time.Millisecond
				appendTestTree(t, log, testTreeID, 0, "null")
				value, _ := log.memory.Load(testTreeID)
				tree := value.(*memoryTree)
				tree.sem <- struct{}{}
				defer func() { <-tree.sem }()

				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				written := make(chan testTreeAppendResult, 1)
				read := make(chan error, 1)
				start := time.Now()
				go func() {
					seq, err := log.Append(ctx, testTreeID, 1, "example", json.RawMessage("true"))
					written <- testTreeAppendResult{seq, err}
				}()
				go func() {
					replay, err := log.OpenReplay(ctx, testTreeID, 0)
					if replay != nil {
						_ = replay.Close()
						err = fmt.Errorf("replay opened while the tree lock was held: %v", err)
					}
					read <- err
				}()
				synctest.Wait()
				select {
				case result := <-written:
					t.Fatalf("contended append returned early: %+v", result)
				case err := <-read:
					t.Fatalf("contended replay returned early: %v", err)
				default:
				}
				appendTestTree(t, log, otherTestTreeID, 0, "null")
				appendTestTree(t, log, otherTestTreeID, 1, "false")
				assertTreePayloads(t, log, otherTestTreeID, 0, "null", "false")

				wantErr, wantElapsed := context.DeadlineExceeded, log.lockTimeout
				if mode == "cancel" {
					wantErr, wantElapsed = errors.New("cancel tree A only"), 0
					cancel(wantErr)
				}
				guard, cancelGuard := context.WithTimeout(t.Context(), time.Second)
				defer cancelGuard()
				select {
				case result := <-written:
					if result.seq != 0 || !errors.Is(result.err, wantErr) || time.Since(start) != wantElapsed {
						t.Fatalf("contended append = %+v after %s, want %v after %s", result, time.Since(start), wantErr, wantElapsed)
					}
				case <-guard.Done():
					t.Fatal("contended append did not return")
				}
				select {
				case err := <-read:
					if !errors.Is(err, wantErr) || time.Since(start) != wantElapsed {
						t.Fatalf("contended replay = %v after %s, want %v after %s", err, time.Since(start), wantErr, wantElapsed)
					}
				case <-guard.Done():
					t.Fatal("contended replay did not return")
				}
				if tree.head.Seq != 1 {
					t.Fatalf("contended append advanced head to %+v", tree.head)
				}
			})
		})
	}
}
