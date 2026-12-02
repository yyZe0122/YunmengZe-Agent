package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yyZe0122/yunmengze-agent/internal/session"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func TestRunFileProofsFollowSessionsAcrossTurns(t *testing.T) {
	var parentCall, childCall providerapi.ToolCall
	engine, parent := newMemoryTestEngine(t, runBinding(fileProofProvider(&parentCall)))
	engine.Config.MaxIterations = 8
	enableChildModel(engine, fileProofProvider(&childCall))
	for _, name := range []string{"parent.txt", "child.txt"} {
		if err := os.WriteFile(filepath.Join(parent.Workspace, name), []byte("before"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	parentCall = providerapi.ToolCall{ID: "parent-read", Name: "read", Arguments: `{"path":"parent.txt"}`}
	if got := runFileProofTurn(t, engine, parent.ID, parentCall.ID); got.SHA256 == "" || got.Error != "" {
		t.Fatalf("parent read = %+v", got)
	}
	childCall = providerapi.ToolCall{ID: "child-write", Name: "write", Arguments: `{"path":"parent.txt","content":"unexpected"}`}
	parentCall = providerapi.ToolCall{ID: "try-child-write", Name: "task", Arguments: `{"prompt":"try using parent's proof"}`}
	got := runFileProofTurn(t, engine, parent.ID, parentCall.ID)
	if got.TaskID == "" || got.Error != "" {
		t.Fatalf("child task = %+v", got)
	}
	if child := lastFileProofResult(t, engine, got.TaskID); !strings.Contains(child.Error, "already exists") {
		t.Fatalf("child borrowed parent proof: %+v", child)
	}
	parentCall = providerapi.ToolCall{ID: "parent-write", Name: "write", Arguments: `{"path":"parent.txt","content":"parent wrote"}`}
	if got := runFileProofTurn(t, engine, parent.ID, parentCall.ID); got.SHA256 == "" || got.Error != "" {
		t.Fatalf("parent lost proof across turns: %+v", got)
	}

	childCall = providerapi.ToolCall{ID: "child-read", Name: "read", Arguments: `{"path":"child.txt"}`}
	parentCall = providerapi.ToolCall{ID: "start-reader", Name: "task", Arguments: `{"prompt":"read child file"}`}
	reader := runFileProofTurn(t, engine, parent.ID, parentCall.ID).TaskID
	if reader == "" {
		t.Fatal("child reader did not start")
	}
	if got := lastFileProofResult(t, engine, reader); got.SHA256 == "" || got.Error != "" {
		t.Fatalf("child did not read the file: %+v", got)
	}
	parentCall = providerapi.ToolCall{ID: "try-parent-write", Name: "write", Arguments: `{"path":"child.txt","content":"unexpected"}`}
	if got := runFileProofTurn(t, engine, parent.ID, parentCall.ID); !strings.Contains(got.Error, "already exists") {
		t.Fatalf("parent borrowed child proof: %+v", got)
	}
	childCall = providerapi.ToolCall{ID: "sibling-write", Name: "write", Arguments: `{"path":"child.txt","content":"child wrote"}`}
	parentCall = providerapi.ToolCall{ID: "start-sibling", Name: "task", Arguments: `{"prompt":"try using sibling's proof"}`}
	sibling := runFileProofTurn(t, engine, parent.ID, parentCall.ID).TaskID
	if sibling == "" || sibling == reader {
		t.Fatalf("sibling task id = %q, reader = %q", sibling, reader)
	}
	if got := lastFileProofResult(t, engine, sibling); !strings.Contains(got.Error, "already exists") {
		t.Fatalf("sibling borrowed child proof: %+v", got)
	}
	parentCall = providerapi.ToolCall{ID: "resume-reader", Name: "task", Arguments: fmt.Sprintf(`{"prompt":"write child file","task_id":%q}`, reader)}
	if got := runFileProofTurn(t, engine, parent.ID, parentCall.ID); got.TaskID != reader || got.Error != "" {
		t.Fatalf("resume original child = %+v", got)
	}
	if got := lastFileProofResult(t, engine, reader); got.SHA256 == "" || got.Error != "" {
		t.Fatalf("original child lost proof across turns: %+v", got)
	}
	for name, want := range map[string]string{"parent.txt": "parent wrote", "child.txt": "child wrote"} {
		if got, err := os.ReadFile(filepath.Join(parent.Workspace, name)); err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v, want %q", name, got, err, want)
		}
	}
}

func TestRunFileProofRefreshesAfterPublicationAndGuardsDeletedParent(t *testing.T) {
	call := providerapi.ToolCall{ID: "create-file", Name: "write", Arguments: `{"path":"Nested/File.txt","content":"before"}`}
	engine, s := newMemoryTestEngine(t, runBinding(fileProofProvider(&call)))
	oldHash := fmt.Sprintf("%x", sha256.Sum256([]byte("before")))
	if got := runFileProofTurn(t, engine, s.ID, call.ID); got.Error != "" || got.SHA256 != oldHash {
		t.Fatalf("create file = %+v", got)
	}
	dir := filepath.Join(s.Workspace, "Nested")
	path := filepath.Join(dir, "File.txt")
	alias := filepath.Join(s.Workspace, "nested", "file.txt")
	if _, err := os.Stat(alias); os.IsNotExist(err) {
		alias = path
	} else if err != nil {
		t.Fatal(err)
	}
	call = providerapi.ToolCall{
		ID: "edit-published-file", Name: "edit",
		Arguments: fmt.Sprintf(`{"path":%q,"old_text":"before","new_text":"after"}`, alias),
	}
	newHash := fmt.Sprintf("%x", sha256.Sum256([]byte("after")))
	if got := runFileProofTurn(t, engine, s.ID, call.ID); got.Error != "" || got.SHA256 != newHash {
		t.Fatalf("edit published file = %+v", got)
	}
	for _, deleted := range []string{path, dir} {
		if err := os.Remove(deleted); err != nil {
			t.Fatal(err)
		}
	}
	call = providerapi.ToolCall{ID: "write-after-deletion", Name: "write", Arguments: `{"path":"Nested/File.txt","content":"unexpected"}`}
	if got := runFileProofTurn(t, engine, s.ID, call.ID); !strings.Contains(got.Error, "deletion conflict") {
		t.Fatalf("write after removing parent = %+v", got)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("deleted parent should stay absent: %v", err)
	}
}

func TestRunFileProofsAreNotRestoredFromHistory(t *testing.T) {
	call := providerapi.ToolCall{ID: "read-before-close", Name: "read", Arguments: `{"path":"file.txt"}`}
	engine, s := newTestEngine(t, runBinding(fileProofProvider(&call)))
	path := filepath.Join(s.Workspace, "file.txt")
	if err := os.WriteFile(path, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	read := runFileProofTurn(t, engine, s.ID, call.ID)
	if read.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("before"))) || read.Error != "" {
		t.Fatalf("persisted read = %+v", read)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := session.Open(filepath.Join(engine.ConfigDir, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	reopened, _ := newTestEngineWithStore(t, runBinding(fileProofProvider(&call)), engine.ConfigDir, store)
	if got := lastFileProofResult(t, reopened, s.ID); got != read {
		t.Fatalf("tool observation lost after reopening: %+v", got)
	}
	call = providerapi.ToolCall{ID: "write-without-proof", Name: "write", Arguments: `{"path":"file.txt","content":"after"}`}
	if got := runFileProofTurn(t, reopened, s.ID, call.ID); !strings.Contains(got.Error, "already exists") {
		t.Fatalf("new Engine reused a historical proof: %+v", got)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "before" {
		t.Fatalf("rejected rewrite changed file to %q: %v", got, err)
	}
	call = providerapi.ToolCall{ID: "write-with-explicit-proof", Name: "write", Arguments: fmt.Sprintf(`{"path":"file.txt","content":"after","expected_sha256":%q}`, read.SHA256)}
	if got := runFileProofTurn(t, reopened, s.ID, call.ID); got.SHA256 == "" || got.Error != "" {
		t.Fatalf("valid explicit proof after restart = %+v", got)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "after" {
		t.Fatalf("file after explicit proof = %q, %v", got, err)
	}
}

func fileProofProvider(call *providerapi.ToolCall) runTestProvider {
	return runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, handle providerapi.StreamHandler) error {
		if req.Messages[len(req.Messages)-1].Role == providerapi.RoleTool {
			return respond(handle, "done")
		}
		return respond(handle, "", *call)
	}}
}

type fileProofResult struct {
	Error  string
	SHA256 string
	TaskID string `json:"task_id"`
}

func runFileProofTurn(t *testing.T, engine *Engine, id, input string) fileProofResult {
	t.Helper()
	if text, err := engine.Run(t.Context(), id, input, RunOptions{}); err != nil || text != "done" {
		t.Fatalf("Run %q = %q, %v", input, text, err)
	}
	return lastFileProofResult(t, engine, id)
}

func lastFileProofResult(t *testing.T, engine *Engine, id string) fileProofResult {
	t.Helper()
	records := sessionRecords(t, engine, id)
	if len(records) < 2 || records[len(records)-2].Message.Role != providerapi.RoleTool {
		t.Fatalf("session %s does not end with a tool result and response: %+v", id, records)
	}
	var result fileProofResult
	if err := json.Unmarshal([]byte(records[len(records)-2].Message.Content), &result); err != nil {
		t.Fatal(err)
	}
	return result
}
