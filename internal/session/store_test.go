package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func openTestStore(t *testing.T, dir string) *Store {
	t.Helper()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func bothStores(t *testing.T, test func(*testing.T, *Store)) {
	t.Helper()
	t.Run("file", func(t *testing.T) {
		test(t, openTestStore(t, filepath.Join(t.TempDir(), "sessions")))
	})
	t.Run("memory", func(t *testing.T) {
		store := NewMemory()
		t.Cleanup(func() { _ = store.Close() })
		test(t, store)
	})
}

func createTestSession(t *testing.T, store *Store, item Session) Session {
	t.Helper()
	got, err := store.Create(t.Context(), item)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func acquireTestTurn(t *testing.T, store *Store, id string) string {
	t.Helper()
	token, err := store.Acquire(t.Context(), id)
	if err != nil || token == "" {
		t.Fatalf("Acquire = %q, %v", token, err)
	}
	t.Cleanup(func() {
		if err := store.Release(t.Context(), id, token); err != nil {
			t.Error(err)
		}
	})
	return token
}

func appendTestRecord(t *testing.T, store *Store, id, token string, message providerapi.Message, usage providerapi.Usage) int64 {
	t.Helper()
	record, err := store.AppendWithLease(t.Context(), id, token, message, usage)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func getTestSession(t *testing.T, store *Store, id string) Session {
	t.Helper()
	got, err := store.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestStoreSessionLifecycle(t *testing.T) {
	bothStores(t, func(t *testing.T, store *Store) {
		ctx := t.Context()
		a := createTestSession(t, store, Session{Workspace: "workspace-a", Model: "test/model"})
		if a.Mode != Agent || a.Kind != "general" || a.CreatedAt != a.UpdatedAt || !validTime(a.CreatedAt) {
			t.Fatalf("unexpected new session: %+v", a)
		}
		b := createTestSession(t, store, Session{Workspace: "workspace-b", Title: "fixed", Mode: Plan})
		child := createTestSession(t, store, Session{Workspace: a.Workspace, ParentID: a.ID, Kind: "explore"})
		if got := getTestSession(t, store, child.ID); got.ParentID != a.ID || got.Kind != "explore" {
			t.Fatalf("child session = %+v", got)
		}

		if err := store.Configure(ctx, a.ID, Plan, "test/other"); err != nil {
			t.Fatal(err)
		}
		token := acquireTestTurn(t, store, a.ID)
		if err := store.Configure(ctx, a.ID, Agent, "test/busy"); !errors.Is(err, ErrBusy) {
			t.Fatalf("Configure during turn = %v", err)
		}
		if id := appendTestRecord(t, store, a.ID, token, providerapi.Message{Role: providerapi.RoleAssistant, Content: "prior"}, providerapi.Usage{}); id != 1 {
			t.Fatalf("first message ID = %d", id)
		}
		if got := getTestSession(t, store, a.ID); got.Title != "" {
			t.Fatalf("assistant set title: %q", got.Title)
		}
		content := strings.Repeat("会", 85) + "next"
		message := providerapi.Message{
			Role: providerapi.RoleUser, Content: content, Thinking: "thought", ToolCallID: "call",
			ToolCalls: []providerapi.ToolCall{{ID: "call", Name: "test", Arguments: `{}`}},
			Replay:    &providerapi.Replay{Provider: "test/native", Model: "model", Data: json.RawMessage(`[{"signature":"ok"}]`)},
		}
		usage := providerapi.Usage{InputTokens: 2, OutputTokens: 3, TotalTokens: 5}
		if id := appendTestRecord(t, store, a.ID, token, message, usage); id != 2 {
			t.Fatalf("second message ID = %d", id)
		}
		records, err := store.Records(ctx, a.ID, 1)
		if err != nil || len(records) != 1 || records[0].ID != 2 ||
			!reflect.DeepEqual(records[0].Message, message) || records[0].Usage != usage || !validTime(records[0].CreatedAt) {
			t.Fatalf("Records after message 1 = %+v, %v", records, err)
		}
		got := getTestSession(t, store, a.ID)
		if got.Title != strings.Repeat("会", 80) || got.UpdatedAt != records[0].CreatedAt || got.Mode != Plan || got.Model != "test/other" {
			t.Fatalf("updated session = %+v", got)
		}
		replay := &providerapi.Replay{Provider: "test/native", Model: "model", Data: json.RawMessage(`[{"native":true}]`)}
		if err := store.SetSummaryWithLease(ctx, a.ID, token, "native summary", 1, replay); err != nil {
			t.Fatal(err)
		}
		native := getTestSession(t, store, a.ID)
		if native.Summary != "native summary" || !reflect.DeepEqual(native.SummaryReplay, replay) || native.SummaryThrough != 1 || native.UpdatedAt != got.UpdatedAt {
			t.Fatalf("native summary = %+v", native)
		}
		listed, err := store.List(ctx, a.Workspace)
		if err != nil || len(listed) != 1 || !reflect.DeepEqual(listed[0], native) {
			t.Fatalf("workspace list = %+v, %v", listed, err)
		}
		if err := store.SetSummaryWithLease(ctx, a.ID, token, "summary", 2, nil); err != nil {
			t.Fatal(err)
		}
		got = getTestSession(t, store, a.ID)
		if got.Summary != "summary" || got.SummaryThrough != 2 || got.SummaryReplay != nil || got.UpdatedAt != native.UpdatedAt {
			t.Fatalf("text summary = %+v", got)
		}
		if err := store.SetSummaryWithLease(ctx, a.ID, token, "bad anchor", 3, nil); err == nil {
			t.Fatal("accepted an anchor past the end of the log")
		}
		otherToken := acquireTestTurn(t, store, b.ID)
		if id := appendTestRecord(t, store, b.ID, otherToken, providerapi.Message{Role: providerapi.RoleUser, Content: "other"}, providerapi.Usage{}); id != 1 {
			t.Fatalf("message ID in another session = %d", id)
		}
		b.UpdatedAt = getTestSession(t, store, b.ID).UpdatedAt
		aUpdated, _ := time.Parse(time.RFC3339Nano, got.UpdatedAt)
		bUpdated, _ := time.Parse(time.RFC3339Nano, b.UpdatedAt)
		want := []Session{b, got}
		if aUpdated.After(bUpdated) || aUpdated.Equal(bUpdated) && a.ID < b.ID {
			want[0], want[1] = want[1], want[0]
		}
		if items, err := store.List(ctx, ""); err != nil || !reflect.DeepEqual(items, want) {
			t.Fatalf("all workspace list = %+v, %v", items, err)
		}
		if err := store.Check(ctx); err != nil {
			t.Fatal(err)
		}
	})
}

func TestStoreTurnToken(t *testing.T) {
	bothStores(t, func(t *testing.T, store *Store) {
		ctx := t.Context()
		item := createTestSession(t, store, Session{Workspace: "workspace"})
		first := acquireTestTurn(t, store, item.ID)
		if _, err := store.Acquire(ctx, item.ID); !errors.Is(err, ErrBusy) {
			t.Fatalf("reentrant Acquire = %v", err)
		}
		if err := store.Release(ctx, item.ID, first); err != nil {
			t.Fatal(err)
		}
		second := acquireTestTurn(t, store, item.ID)
		if first == second {
			t.Fatal("turn token was reused")
		}
		if err := store.Release(ctx, item.ID, first); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Acquire(ctx, item.ID); !errors.Is(err, ErrBusy) {
			t.Fatalf("Acquire after stale release = %v", err)
		}
		for _, stale := range []string{"", first, "wrong-token"} {
			if _, err := store.AppendWithLease(ctx, item.ID, stale, providerapi.Message{}, providerapi.Usage{}); !errors.Is(err, ErrBusy) {
				t.Fatalf("Append with stale token %q = %v", stale, err)
			}
			if err := store.SetSummaryWithLease(ctx, item.ID, stale, "stale", 0, nil); !errors.Is(err, ErrBusy) {
				t.Fatalf("summary with stale token %q = %v", stale, err)
			}
		}
		if id := appendTestRecord(t, store, item.ID, second, providerapi.Message{Role: providerapi.RoleUser, Content: "kept"}, providerapi.Usage{}); id != 1 {
			t.Fatalf("record after rejected writes = %d", id)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AppendWithLease(ctx, item.ID, second, providerapi.Message{}, providerapi.Usage{}); !errors.Is(err, ErrBusy) {
			t.Fatalf("Append after Close = %v", err)
		}
		if store.dir != "" {
			reopened := openTestStore(t, store.dir)
			acquireTestTurn(t, reopened, item.ID)
		}
	})
}

func TestStorePendingTailAndReversePages(t *testing.T) {
	bothStores(t, func(t *testing.T, store *Store) {
		ctx := t.Context()
		item := createTestSession(t, store, Session{Workspace: "workspace"})
		token := acquireTestTurn(t, store, item.ID)
		calls := []providerapi.ToolCall{{ID: "a", Name: "same"}, {ID: "b", Name: "same"}, {ID: "c", Name: "last"}}
		large := strings.Repeat("large tool result ", 8400)
		for _, message := range []providerapi.Message{
			{Role: providerapi.RoleAssistant, ToolCalls: calls[:1]},
			{Role: providerapi.RoleTool, ToolCallID: "a", Content: "old result"},
			{Role: providerapi.RoleUser, Content: "new request"},
			{Role: providerapi.RoleAssistant, ToolCalls: calls},
			{Role: providerapi.RoleTool, ToolCallID: "b", Content: large},
		} {
			appendTestRecord(t, store, item.ID, token, message, providerapi.Usage{})
		}
		if err := store.SetSummaryWithLease(ctx, item.ID, token, "archived", 2, nil); err != nil {
			t.Fatal(err)
		}
		pending, err := store.PendingTailToolCalls(ctx, item.ID, 2)
		if err != nil || !reflect.DeepEqual(pending, []providerapi.ToolCall{calls[0], calls[2]}) {
			t.Fatalf("Pending = %+v, %v", pending, err)
		}
		if pending, err := store.PendingTailToolCalls(ctx, item.ID, 4); err != nil || len(pending) > 0 {
			t.Fatalf("Pending past batch = %+v, %v", pending, err)
		}
		afterAnchor, err := store.Records(ctx, item.ID, 2)
		if err != nil || len(afterAnchor) != 3 || afterAnchor[0].ID != 3 || afterAnchor[2].Message.Content != large {
			t.Fatalf("Records after summary anchor got %d: %v", len(afterAnchor), err)
		}
		var cursor int64
		for _, want := range [][]int64{{4, 5}, {2, 3}, {1}} {
			page, next, more, err := store.PageBefore(ctx, item.ID, cursor, 2)
			var ids []int64
			for _, record := range page {
				ids = append(ids, record.ID)
				if record.ID == 5 && record.Message.Content != large {
					t.Fatalf("large result changed: got %d bytes, want %d", len(record.Message.Content), len(large))
				}
			}
			wantMore := want[0] > 1
			if err != nil || !reflect.DeepEqual(ids, want) || more != wantMore || (next > 0) != wantMore {
				t.Fatalf("page at %d = %v, %d, %t, %v", cursor, ids, next, more, err)
			}
			cursor = next
		}
		if _, _, _, err := store.PageBefore(ctx, item.ID, 1<<60, 1); err == nil {
			t.Fatal("out-of-range page cursor accepted")
		}
		appendTestRecord(t, store, item.ID, token, providerapi.Message{Role: providerapi.RoleUser, Content: "next"}, providerapi.Usage{})
		if pending, err := store.PendingTailToolCalls(ctx, item.ID, 2); err != nil || len(pending) > 0 {
			t.Fatalf("Pending after a non-tool tail = %+v, %v", pending, err)
		}
	})
}

func TestMemoryStoreOwnsMessageAndReplayData(t *testing.T) {
	store := NewMemory()
	defer store.Close()
	item := createTestSession(t, store, Session{Workspace: "workspace"})
	token := acquireTestTurn(t, store, item.ID)
	replay := &providerapi.Replay{Data: json.RawMessage(`[{"ok":true}]`)}
	message := providerapi.Message{Replay: replay, ToolCalls: []providerapi.ToolCall{{ID: "original"}}}
	if _, err := store.AppendWithLease(t.Context(), item.ID, token, providerapi.Message{Replay: &providerapi.Replay{Data: json.RawMessage(`[`)}}, providerapi.Usage{}); err == nil {
		t.Fatal("invalid replay accepted")
	}
	appendTestRecord(t, store, item.ID, token, message, providerapi.Usage{})
	if err := store.SetSummaryWithLease(t.Context(), item.ID, token, "native", 1, replay); err != nil {
		t.Fatal(err)
	}
	message.ToolCalls[0].ID = "changed"
	replay.Data[0] = '{'
	first, _, _, err := store.PageBefore(t.Context(), item.ID, 0, 1)
	if err != nil || len(first) != 1 || first[0].ID != 1 || first[0].Message.ToolCalls[0].ID != "original" {
		t.Fatalf("page aliases input: %+v, %v", first, err)
	}
	first[0].Message.ToolCalls[0].ID = "also changed"
	first[0].Message.Replay.Data[0] = '{'
	native := getTestSession(t, store, item.ID)
	native.SummaryReplay.Data[0] = '{'
	got, err := store.Records(t.Context(), item.ID, 0)
	if err != nil || len(got) != 1 || got[0].Message.ToolCalls[0].ID != "original" ||
		string(got[0].Message.Replay.Data) != `[{"ok":true}]` || string(getTestSession(t, store, item.ID).SummaryReplay.Data) != `[{"ok":true}]` {
		t.Fatalf("stored values aliased a previous read: %+v, %v", got, err)
	}
}

func TestStoreRejectsInvalidEventPayload(t *testing.T) {
	bothStores(t, func(t *testing.T, store *Store) {
		ctx := t.Context()
		if _, err := store.Create(ctx, Session{Workspace: "workspace", Title: "\xff"}); err == nil || !strings.Contains(err.Error(), "invalid UTF-8") {
			t.Fatalf("Create with invalid title = %v", err)
		}
		if items, err := store.List(ctx, ""); err != nil || len(items) != 0 {
			t.Fatalf("List after invalid create = %+v, %v", items, err)
		}
		item := createTestSession(t, store, Session{Workspace: "workspace"})
		token := acquireTestTurn(t, store, item.ID)
		appendTestRecord(t, store, item.ID, token, providerapi.Message{Content: "prior"}, providerapi.Usage{})
		replay := &providerapi.Replay{Data: json.RawMessage(`{"valid":true}`)}
		if err := store.SetSummaryWithLease(ctx, item.ID, token, "prior summary", 1, replay); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []struct {
			data json.RawMessage
			want string
		}{
			{json.RawMessage{'"', 0xff, '"'}, "invalid UTF-8"},
			{json.RawMessage(`[`), "invalid JSON"},
		} {
			invalid := &providerapi.Replay{Data: bad.data}
			if _, err := store.AppendWithLease(ctx, item.ID, token, providerapi.Message{Replay: invalid}, providerapi.Usage{}); err == nil || !strings.Contains(err.Error(), bad.want) {
				t.Fatalf("Append with replay %q = %v, want %q", bad.data, err, bad.want)
			}
			if err := store.SetSummaryWithLease(ctx, item.ID, token, "bad summary", 0, invalid); err == nil || !strings.Contains(err.Error(), bad.want) {
				t.Fatalf("SetSummary with replay %q = %v, want %q", bad.data, err, bad.want)
			}
		}
		invalidCall := providerapi.Message{ToolCalls: []providerapi.ToolCall{{Arguments: "\xff"}}}
		if _, err := store.AppendWithLease(ctx, item.ID, token, invalidCall, providerapi.Usage{}); err == nil || !strings.Contains(err.Error(), "invalid UTF-8") {
			t.Fatalf("Append with invalid tool call = %v", err)
		}
		if got := getTestSession(t, store, item.ID); got.Summary != "prior summary" || got.SummaryThrough != 1 || !reflect.DeepEqual(got.SummaryReplay, replay) {
			t.Fatalf("invalid write changed summary: %+v", got)
		}
		if id := appendTestRecord(t, store, item.ID, token, providerapi.Message{Content: "next"}, providerapi.Usage{}); id != 2 {
			t.Fatalf("message ID after rejected writes = %d, want 2", id)
		}
		if records, err := store.Records(ctx, item.ID, 0); err != nil || len(records) != 2 || records[0].Message.Content != "prior" || records[1].Message.Content != "next" {
			t.Fatalf("Records after rejected writes = %+v, %v", records, err)
		}
		if err := store.Check(ctx); err != nil {
			t.Fatal(err)
		}
	})
}

func TestFileStoreCreatesNestedSessionsDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new-home", "data", "sessions")
	store := openTestStore(t, dir)
	item := createTestSession(t, store, Session{Workspace: "workspace"})
	if got := getTestSession(t, openTestStore(t, dir), item.ID); got.Workspace != item.Workspace {
		t.Fatalf("created session workspace = %q, want %q", got.Workspace, item.Workspace)
	}
}

func TestFileStoreCheckAbsentAndHashedID(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent", "sessions")
	store := openTestStore(t, dir)
	ctx := t.Context()
	if err := store.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if listed, err := store.List(ctx, ""); err != nil || len(listed) != 0 {
		t.Fatalf("List absent = %+v, %v", listed, err)
	}
	if _, err := os.Stat(filepath.Dir(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read commands created storage: %v", err)
	}
	id := `../path\with:characters/会话`
	stamp := now()
	if err := store.createFile(ctx, Session{ID: id, Workspace: "different", Kind: "general", Mode: Agent, CreatedAt: stamp, UpdatedAt: stamp}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	key := sessionKey(id)
	if err != nil || len(entries) != 1 || entries[0].Name() != key || !entries[0].IsDir() || len(key) != 64 {
		t.Fatalf("unexpected directory for %q: %v, %v", id, entries, err)
	}
	reopened := openTestStore(t, dir)
	if got := getTestSession(t, reopened, id); got.ID != id || got.Workspace != "different" {
		t.Fatalf("direct session lookup = %+v", got)
	}
	entries, err = os.ReadDir(filepath.Join(dir, key))
	if err != nil || len(entries) != 4 || entries[0].Name() != logName || entries[1].Name() != ioLockName || entries[2].Name() != metaName || entries[3].Name() != lockName {
		t.Fatalf("unexpected session files: %v, %v", entries, err)
	}
	ioPath := filepath.Join(dir, key, ioLockName)
	if err := os.Remove(ioPath); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ioPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Check created io.lock: %v", err)
	}
	token := acquireTestTurn(t, reopened, id)
	appendTestRecord(t, reopened, id, token, providerapi.Message{}, providerapi.Usage{})
	if _, err := os.Stat(ioPath); err != nil {
		t.Fatalf("first append did not create io.lock: %v", err)
	}
}

func TestFileStoreReadWaitsForAppendRollback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := openTestStore(t, filepath.Join(t.TempDir(), "sessions"))
	reader := openTestStore(t, store.dir)
	item := createTestSession(t, store, Session{Workspace: "workspace"})
	token := acquireTestTurn(t, store, item.ID)
	appendTestRecord(t, store, item.ID, token, providerapi.Message{Content: "prior"}, providerapi.Usage{})
	log, err := openLog(ctx, store.sessionDir(item.ID), item.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	line := testEventLine(t, logEvent{Message: &logMessage{
		ID: 2, CreatedAt: now(), Message: providerapi.Message{Content: "rolled back"},
	}})
	written := make(chan struct{})
	resume := make(chan struct{})
	finishWrite := sync.OnceFunc(func() { close(resume) })
	writeDone := make(chan struct{})
	syncErr := errors.New("injected Sync failure")
	var appendErr error
	go func() {
		defer close(writeDone)
		lock, err := lockIO(ctx, filepath.Join(log.dir, ioLockName), true)
		if err != nil {
			appendErr = err
			return
		}
		defer unlockFile(lock)
		appendErr = log.appendLine(line, func() error {
			close(written)
			<-resume
			return syncErr
		})
	}()
	defer func() {
		finishWrite()
		<-writeDone
	}()
	select {
	case <-written:
	case <-writeDone:
		t.Fatalf("append ended before Sync: %v", appendErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	reading := make(chan struct{})
	readDone := make(chan struct{})
	var records []Record
	var readErr error
	go func() {
		defer close(readDone)
		close(reading)
		records, readErr = reader.Records(ctx, item.ID, 1)
	}()
	<-reading
	select {
	case <-readDone:
		t.Fatalf("read completed before append rollback: %+v, %v", records, readErr)
	case <-time.After(100 * time.Millisecond):
	}
	finishWrite()
	select {
	case <-writeDone:
		if !errors.Is(appendErr, syncErr) {
			t.Fatalf("append = %v, want Sync failure", appendErr)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-readDone:
		if readErr != nil || len(records) != 0 {
			t.Fatalf("read after rollback = %+v, %v", records, readErr)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if id := appendTestRecord(t, store, item.ID, token, providerapi.Message{Content: "committed"}, providerapi.Usage{}); id != 2 {
		t.Fatalf("message ID after rollback = %d, want 2", id)
	}
	if got, err := reader.Records(ctx, item.ID, 1); err != nil || len(got) != 1 || got[0].ID != 2 || got[0].Message.Content != "committed" {
		t.Fatalf("incremental read after rollback = %+v, %v", got, err)
	}
}

func TestFileStoreIgnoresThenTruncatesPartialTail(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "sessions"))
	ctx := t.Context()
	item := createTestSession(t, store, Session{Workspace: "workspace"})
	path := filepath.Join(store.sessionDir(item.ID), logName)
	committed := readTestFile(t, path)
	torn := []byte(strings.Repeat("partial", 25000))
	appendTestBytes(t, path, torn)
	if _, err := store.Get(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	if records, _, more, err := store.PageBefore(ctx, item.ID, 0, 2); err != nil || len(records) > 0 || more {
		t.Fatalf("page over partial tail = %+v, %t, %v", records, more, err)
	}
	assertDamage(t, store.Check(ctx), item.ID, int64(len(committed)), "unterminated event")
	if got := readTestFile(t, path); !bytes.Equal(got, append(bytes.Clone(committed), torn...)) {
		t.Fatal("read or Check modified a partial tail")
	}
	token := acquireTestTurn(t, store, item.ID)
	if got := readTestFile(t, path); !bytes.Equal(got, committed) {
		t.Fatal("Acquire did not repair the partial tail")
	}
	if id := appendTestRecord(t, store, item.ID, token, providerapi.Message{Role: providerapi.RoleUser, Content: "first"}, providerapi.Usage{}); id != 1 {
		t.Fatalf("first valid message ID = %d", id)
	}
	if err := store.Check(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestFileStoreReportsCorruptCompleteEvents(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		line         func(*testing.T) []byte
	}{
		{"json", "invalid character", func(*testing.T) []byte { return []byte("{bad}\n") }},
		{"crc", "CRC32C", func(t *testing.T) []byte {
			return bytes.Replace(testEventLine(t, logEvent{Message: &logMessage{
				ID: 2, CreatedAt: now(), Message: providerapi.Message{Content: "original"},
			}}), []byte("original"), []byte("modified"), 1)
		}},
		{"message ID", "message_id 1, want 2", func(t *testing.T) []byte {
			return testEventLine(t, logEvent{Message: &logMessage{ID: 1, CreatedAt: now()}})
		}},
		{"summary anchor", "summary_through 2", func(t *testing.T) []byte {
			return testEventLine(t, logEvent{Summary: &logSummary{Through: 2}})
		}},
		{"version", "format version 2", func(t *testing.T) []byte {
			return bytes.Replace(testEventLine(t, logEvent{Summary: &logSummary{}}), []byte(`"v":1`), []byte(`"v":2`), 1)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			store := openTestStore(t, filepath.Join(t.TempDir(), "sessions"))
			item := createTestSession(t, store, Session{Workspace: "workspace"})
			token := acquireTestTurn(t, store, item.ID)
			appendTestRecord(t, store, item.ID, token, providerapi.Message{Role: providerapi.RoleUser}, providerapi.Usage{})
			path := filepath.Join(store.sessionDir(item.ID), logName)
			offset := int64(len(readTestFile(t, path)))
			line := test.line(t)
			appendTestBytes(t, path, line)
			_, err := store.Get(ctx, item.ID)
			assertDamage(t, err, item.ID, offset, test.reason)
			assertDamage(t, store.Check(ctx), item.ID, offset, test.reason)
			_, err = store.AppendWithLease(ctx, item.ID, token, providerapi.Message{}, providerapi.Usage{})
			assertDamage(t, err, item.ID, offset, test.reason)
			if !bytes.Equal(readTestFile(t, path)[offset:], line) {
				t.Fatal("complete corrupt line was discarded or modified")
			}
		})
	}
}

func TestFileStoreReplaysMissingAndStaleCache(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t, filepath.Join(t.TempDir(), "sessions"))
	item := createTestSession(t, store, Session{Workspace: "workspace"})
	token := acquireTestTurn(t, store, item.ID)
	dir := store.sessionDir(item.ID)
	path := filepath.Join(dir, metaName)
	appendTestRecord(t, store, item.ID, token, providerapi.Message{Role: providerapi.RoleUser, Content: "old message"}, providerapi.Usage{})
	old := readTestFile(t, path)
	appendTestRecord(t, store, item.ID, token, providerapi.Message{Role: providerapi.RoleAssistant, Content: "anchor"}, providerapi.Usage{})
	replay := &providerapi.Replay{Provider: "test/native", Data: json.RawMessage(`[{"window":"kept only in events"}]`)}
	if err := store.SetSummaryWithLease(ctx, item.ID, token, "text kept only in events", 2, replay); err != nil {
		t.Fatal(err)
	}
	appendTestRecord(t, store, item.ID, token, providerapi.Message{Role: providerapi.RoleUser, Content: "new message"}, providerapi.Usage{})
	published := readTestFile(t, path)
	if bytes.Contains(published, []byte("kept only in events")) {
		t.Fatal("full summary or replay was copied into the cache")
	}
	for _, test := range []struct {
		name string
		raw  []byte
		bad  bool
	}{
		{"stale", old, false},
		{"missing", nil, false},
		{"invalid JSON", []byte("{"), true},
		{"altered fields", bytes.Replace(bytes.Clone(published), []byte(`"workspace":"workspace"`), []byte(`"workspace":"altered"`), 1), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.raw != nil {
				if err := os.WriteFile(path, test.raw, 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			checkErr := store.Check(ctx)
			if (checkErr != nil) != test.bad {
				t.Fatalf("Check with %s cache = %v", test.name, checkErr)
			}
			got := getTestSession(t, store, item.ID)
			if got.SummaryThrough != 2 || got.Title != "old message" || got.Summary != "text kept only in events" ||
				got.Workspace != "workspace" || !reflect.DeepEqual(got.SummaryReplay, replay) {
				t.Fatalf("Get rebuilt wrong session: %+v", got)
			}
			records, err := store.Records(ctx, item.ID, got.SummaryThrough)
			if err != nil || len(records) != 1 || records[0].ID != 3 || records[0].Message.Content != "new message" {
				t.Fatalf("Records from rebuilt anchor = %+v, %v", records, err)
			}
			if test.raw == nil {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("reads recreated cache: %v", err)
				}
			} else if !bytes.Equal(readTestFile(t, path), test.raw) {
				t.Fatal("reads modified the cache")
			}
		})
	}
	if err := os.WriteFile(path, published, 0o600); err != nil {
		t.Fatal(err)
	}
	cache, err := readMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	cache.CoveredOffset--
	if err := writeMeta(dir, cache); err != nil {
		t.Fatal(err)
	}
	assertDamage(t, store.Check(ctx), item.ID, cache.CoveredOffset, "covered offset")
	if got := getTestSession(t, store, item.ID); got.SummaryThrough != 2 || got.Summary != "text kept only in events" {
		t.Fatalf("Get trusted invalid cache offset: %+v", got)
	}
	if id := appendTestRecord(t, store, item.ID, token, providerapi.Message{Role: providerapi.RoleAssistant}, providerapi.Usage{}); id != 4 {
		t.Fatalf("message following bad cache = %d", id)
	}
	if err := store.Check(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestFileStoreKeepsCommittedLogWhenCacheCannotPublish(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t, filepath.Join(t.TempDir(), "sessions"))
	item := createTestSession(t, store, Session{Workspace: "workspace"})
	dir := store.sessionDir(item.ID)
	path := filepath.Join(dir, metaName)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	token := acquireTestTurn(t, store, item.ID)
	if id := appendTestRecord(t, store, item.ID, token, providerapi.Message{Role: providerapi.RoleUser, Content: "synced"}, providerapi.Usage{}); id != 1 {
		t.Fatalf("message following cache failure = %d", id)
	}
	reopened := openTestStore(t, store.dir)
	got, err := reopened.Records(ctx, item.ID, 0)
	if err != nil || len(got) != 1 || got[0].Message.Content != "synced" {
		t.Fatalf("after cache failure got %+v, %v", got, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if id := appendTestRecord(t, store, item.ID, token, providerapi.Message{Role: providerapi.RoleAssistant}, providerapi.Usage{}); id != 2 {
		t.Fatalf("message after cache failure = %d", id)
	}
	if err := store.Check(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestFileStoreCheckReadsArchivedPrefix(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "sessions"))
	item := createTestSession(t, store, Session{Workspace: "workspace"})
	token := acquireTestTurn(t, store, item.ID)
	path := filepath.Join(store.sessionDir(item.ID), logName)
	offset := int64(len(readTestFile(t, path)))
	for _, content := range []string{"obsolete", "anchor", "latest"} {
		appendTestRecord(t, store, item.ID, token, providerapi.Message{Role: providerapi.RoleUser, Content: content}, providerapi.Usage{})
	}
	if err := store.SetSummaryWithLease(t.Context(), item.ID, token, "summary", 2, nil); err != nil {
		t.Fatal(err)
	}
	data := bytes.Replace(readTestFile(t, path), []byte("obsolete"), []byte("corrupt!"), 1)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := store.Records(t.Context(), item.ID, 2)
	if err != nil || len(got) != 1 || got[0].Message.Content != "latest" {
		t.Fatalf("Records did not seek to the summary anchor: %+v, %v", got, err)
	}
	_, err = store.Records(t.Context(), item.ID, 0)
	assertDamage(t, err, item.ID, offset, "CRC32C")
	assertDamage(t, store.Check(t.Context()), item.ID, offset, "CRC32C")
}

func TestFileStoreCrossProcessLock(t *testing.T) {
	if dir := os.Getenv("STARSCODE_TEST_LOCK_DIR"); dir != "" {
		store, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Acquire(t.Context(), os.Getenv("STARSCODE_TEST_LOCK_ID")); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, "locked")
		if _, err := bufio.NewReader(os.Stdin).ReadByte(); err != nil {
			t.Fatal(err)
		}
		os.Exit(0) // exercise kernel cleanup without calling Release or Close
	}

	store := openTestStore(t, filepath.Join(t.TempDir(), "sessions"))
	item := createTestSession(t, store, Session{Workspace: "workspace"})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFileStoreCrossProcessLock$")
	cmd.Env = append(os.Environ(), "STARSCODE_TEST_LOCK_DIR="+store.dir, "STARSCODE_TEST_LOCK_ID="+item.ID)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatalf("lock helper = %q, %v", line, err)
	}
	if _, err := store.Acquire(t.Context(), item.ID); !errors.Is(err, ErrBusy) {
		t.Fatalf("Acquire while child holds lock = %v", err)
	}
	if err := store.Configure(t.Context(), item.ID, Plan, "test/other"); !errors.Is(err, ErrBusy) {
		t.Fatalf("Configure while child holds lock = %v", err)
	}
	if _, err := store.Get(t.Context(), item.ID); err != nil {
		t.Fatalf("read while child holds lock: %v", err)
	}
	if _, err := stdin.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("lock helper exit = %v, stderr %s", err, stderr.String())
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		token, err := store.Acquire(t.Context(), item.ID)
		if err == nil {
			if err := store.Release(t.Context(), item.ID, token); err != nil {
				t.Fatal(err)
			}
			break
		}
		if !errors.Is(err, ErrBusy) || time.Now().After(deadline) {
			t.Fatalf("Acquire after child exit = %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func testEventLine(t *testing.T, event logEvent) []byte {
	t.Helper()
	line, _, err := encodeEvent(event)
	if err != nil {
		t.Fatal(err)
	}
	return line
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func appendTestBytes(t *testing.T, path string, data []byte) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.Write(data)
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
}

func assertDamage(t *testing.T, err error, id string, offset int64, reason string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("session %q at offset %d:", id, offset)) || !strings.Contains(err.Error(), reason) {
		t.Fatalf("damage = %v, want session %q, offset %d, %q", err, id, offset, reason)
	}
}
