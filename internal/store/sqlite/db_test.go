package sqlite

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/yyZe0122/yunmengze-agent/internal/session"
	coremigrations "github.com/yyZe0122/yunmengze-agent/migrations/core"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func TestDropMemoryMigrationPreservesSession(t *testing.T) {
	const migration = "033_drop_memory.sql"
	const oldMessage = `{"role":"user","content":"previous request","user_text":"previous request"}`
	const summary = "previous summary"
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "core.db")

	names, err := fs.Glob(coremigrations.Files, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	legacyFiles := fstest.MapFS{}
	for _, name := range names {
		if name >= migration {
			continue
		}
		data, err := coremigrations.Files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		legacyFiles[name] = &fstest.MapFile{Data: data}
	}

	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if err := migrate(ctx, legacy, legacyFiles); err != nil {
		t.Fatal(err)
	}
	legacyStore := session.New(legacy)
	s, err := legacyStore.Create(ctx, session.Session{Workspace: dir, Model: "test/model"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := legacy.ExecContext(ctx, `INSERT INTO chat_messages(session_id,message,created_at) VALUES(?,?,?)`, s.ID, oldMessage, s.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	oldID, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if err := legacyStore.SetSummary(ctx, s.ID, summary, oldID); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.ExecContext(ctx, `
		INSERT INTO memory_entries(entry_id,content,created_at) VALUES('old','former preference','2026-01-01T00:00:00Z');
		INSERT INTO memory_entries_fts(entry_id,content) SELECT entry_id,content FROM memory_entries;
	`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	var last string
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*), MAX(version) FROM schema_migrations WHERE version<=?`, migration).Scan(&count, &last); err != nil {
		t.Fatal(err)
	}
	if count != 33 || last != migration {
		t.Fatalf("applied migrations through 033 = %d, last = %q", count, last)
	}
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name GLOB 'memory_*'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("obsolete tables remaining after migration: %d", count)
	}
	var savedMessage string
	if err := db.SQL().QueryRowContext(ctx, `SELECT message FROM chat_messages WHERE message_id=?`, oldID).Scan(&savedMessage); err != nil || savedMessage != oldMessage {
		t.Fatalf("stored message after migration = %q, %v", savedMessage, err)
	}

	store := session.New(db.SQL())
	got, err := store.Get(ctx, s.ID)
	if err != nil || got.Workspace != s.Workspace || got.Model != s.Model || got.Summary != summary || got.SummaryThrough != oldID {
		t.Fatalf("session after migration = %+v, %v", got, err)
	}
	token, err := store.Acquire(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	newID, err := store.AppendWithLease(ctx, s.ID, token, providerapi.Message{Role: providerapi.RoleUser, Content: "next request"}, providerapi.Usage{})
	if err != nil {
		t.Fatal(err)
	}
	records, err := store.Records(ctx, s.ID, 0)
	if err != nil || len(records) != 2 {
		t.Fatalf("read old and new messages: got %d, %v", len(records), err)
	}
	if records[0].ID != oldID || records[0].Message.Role != providerapi.RoleUser || records[0].Message.Content != "previous request" ||
		records[1].ID != newID || records[1].Message.Content != "next request" {
		t.Fatalf("unexpected messages after migration: %+v", records)
	}
}
