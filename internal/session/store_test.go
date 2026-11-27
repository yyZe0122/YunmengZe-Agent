package session

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/store/sqlite"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func TestRecordsDecodeLegacyImageMessage(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(dir, "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := New(db.SQL())
	s, err := store.Create(ctx, Session{Workspace: dir, Model: "test/model"})
	if err != nil {
		t.Fatal(err)
	}
	const message = `{"role":"tool","content":"previous result","tool_call_id":"call-1","images":[{"mime":"image/png","base64":"AA"}]}`
	if _, err := db.SQL().ExecContext(ctx, `INSERT INTO chat_messages(session_id,message,created_at) VALUES(?,?,?)`, s.ID, message, s.CreatedAt); err != nil {
		t.Fatal(err)
	}
	records, err := store.Records(ctx, s.ID, 0)
	if err != nil || len(records) != 1 {
		t.Fatalf("read legacy message: got %d records, error = %v", len(records), err)
	}
	if got := records[0].Message; got.Role != providerapi.RoleTool || got.Content != "previous result" || got.ToolCallID != "call-1" {
		t.Fatalf("legacy message = %+v", got)
	}
}

func TestLeaseOwnerComparesRFC3339NanoInstants(t *testing.T) {
	const early = "2026-11-27T00:00:00.1Z"
	const nextNanosecond = "2026-11-27T00:00:00.100000001Z"
	const late = "2026-11-27T00:00:00.11Z"
	for _, test := range []struct{ name, now, until, want string }{
		{"unexpired in same second", early, late, "owner"},
		{"expired in same second", late, early, ""},
		{"one nanosecond before expiry", early, nextNanosecond, "owner"},
		{"one nanosecond after expiry", nextNanosecond, early, ""},
		{"exact expiry", late, late, ""},
		{"invalid stored expiry", early, "invalid", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			stamp, err := time.Parse(time.RFC3339Nano, test.now)
			if err != nil {
				t.Fatal(err)
			}
			if got := activeLeaseOwner("owner", test.until, stamp); got != test.want {
				t.Fatalf("owner at %s with deadline %s = %q, want %q", test.now, test.until, got, test.want)
			}
		})
	}
}

func TestAppendWithLeaseChecksExpiryAfterSQLiteWriteLock(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "core.db")
	db, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	lockDB, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer lockDB.Close()

	store := New(db.SQL())
	s, err := store.Create(ctx, Session{Workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	token, err := store.Acquire(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := lockDB.SQL().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	until := time.Now().Add(time.Second)
	if _, err := db.SQL().ExecContext(ctx, `UPDATE chat_sessions SET lease_until=? WHERE session_id=?`, until.UTC().Format(time.RFC3339Nano), s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer lock.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")

	result := make(chan error, 1)
	go func() {
		_, err := store.AppendWithLease(ctx, s.ID, token, providerapi.Message{Role: providerapi.RoleUser, Content: "stale write"}, providerapi.Usage{})
		result <- err
	}()
	for db.SQL().Stats().InUse == 0 {
		select {
		case err := <-result:
			t.Fatalf("append returned before waiting for the write lock: %v", err)
		default:
		}
		if !time.Now().Before(until) {
			t.Fatal("append did not start before lease expiry")
		}
		time.Sleep(time.Millisecond)
	}
	if !time.Now().Before(until) {
		t.Fatal("append reached SQLite after lease expiry")
	}
	timer := time.NewTimer(time.Until(until) + 20*time.Millisecond)
	defer timer.Stop()
	select {
	case err := <-result:
		t.Fatalf("append returned while another connection held the write lock: %v", err)
	case <-timer.C:
	}
	if _, err := lock.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, ErrBusy) {
		t.Fatalf("append after lease expiry = %v, want ErrBusy", err)
	}
	got, err := store.Get(ctx, s.ID)
	if err != nil || got.Title != s.Title || got.UpdatedAt != s.UpdatedAt {
		t.Fatalf("expired append changed session: %+v, %v", got, err)
	}
	if records, err := store.Records(ctx, s.ID, 0); err != nil || len(records) != 0 {
		t.Fatalf("records after expired append = %+v, %v", records, err)
	}
	if newToken, err := store.Acquire(ctx, s.ID); err != nil || newToken == token {
		t.Fatalf("expired lease could not be acquired again: token = %q, error = %v", newToken, err)
	}
}
