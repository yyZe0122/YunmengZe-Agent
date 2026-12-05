package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestNativeConcurrentTreesAndResumedReadOnlyTask(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	const original = "original"
	if err := os.WriteFile(filepath.Join(dir, "edit.txt"), []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	var connects, childRequests atomic.Int32
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		connects.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer mcp.Close()
	readEntered, readRelease := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(readRelease) })
	mutations := []providerapi.ToolCall{
		{ID: "write", Name: "write", Arguments: `{"path":"blocked.txt","content":"block"}`},
		{ID: "edit", Name: "edit", Arguments: fmt.Sprintf(`{"path":"edit.txt","old_text":%q,"new_text":"changed","expected_sha256":%q}`, original, fmt.Sprintf("%x", sha256.Sum256([]byte(original))))},
		{ID: "shell", Name: "shell", Arguments: `{"command":"echo blocked > blocked-shell.txt"}`},
		{ID: "mcp-list", Name: "mcp_probe", Arguments: `{}`},
		{ID: "mcp-call", Name: "mcp_probe", Arguments: `{"tool":"probe","arguments":{}}`},
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req selectionWireRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			t.Errorf("invalid provider request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role == providerapi.RoleTool {
			writeSelectionReply(w, "done")
			return
		}
		advertised := make(map[string]bool)
		for _, tool := range req.Tools {
			advertised[tool.Function.Name] = true
		}
		if last.Content == "read root" || strings.HasPrefix(last.Content, "child ") {
			for _, call := range mutations {
				if advertised[call.Name] {
					t.Errorf("read-only %q advertised %s", last.Content, call.Name)
				}
			}
		}
		switch {
		case last.Content == "read root":
			close(readEntered)
			<-readRelease
			if !advertised["task"] {
				t.Error("a plan root lost its allowed task tool")
			}
			calls := append(append([]providerapi.ToolCall{}, mutations...), providerapi.ToolCall{ID: "child", Name: "task",
				Arguments: `{"prompt":"child first","kind":"reviewer","model":"worker/vendor/explicit"}`})
			writeSelectionReply(w, "", calls...)
		case last.Content == "write root":
			if !advertised["write"] {
				t.Error("another tree's plan removed writable tools")
			}
			writeSelectionReply(w, "", providerapi.ToolCall{ID: "allowed", Name: "write", Arguments: `{"path":"allowed.txt","content":"writable tree"}`})
		case strings.HasPrefix(last.Content, "child "):
			childRequests.Add(1)
			if req.Model != "wire-explicit" || advertised["task"] {
				t.Errorf("child received model %q and task availability %t", req.Model, advertised["task"])
			}
			calls := append(append([]providerapi.ToolCall{}, mutations...), providerapi.ToolCall{ID: "no-nesting", Name: "task", Arguments: `{"prompt":"grandchild"}`})
			writeSelectionReply(w, "", calls...)
		case strings.HasPrefix(last.Content, "resume "), strings.HasPrefix(last.Content, "foreign "):
			_, taskID, _ := strings.Cut(last.Content, " ")
			writeSelectionReply(w, "", providerapi.ToolCall{ID: "resume", Name: "task", Arguments: fmt.Sprintf(`{"task_id":%q,"prompt":"child resumed"}`, taskID)})
		default:
			t.Errorf("unexpected prompt %q", last.Content)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer provider.Close()
	defer release()
	writeSelectionConfig(t, config, fmt.Sprintf(`{"model":"parent/root","models":{"subagent":"worker/fallback"},"roles":["reviewer"],"provider":{
		"parent":{"options":{"baseURL":%q},"models":{"root":{}}},
		"worker":{"options":{"baseURL":%q},"models":{"fallback":{},"vendor/explicit":{"id":"wire-explicit"}}}},
		"chat":{"compaction":{"enabled":false},"web":{"enabled":false}},
		"mcp":{"servers":{"probe":{"type":"http","url":%q}}}}`, provider.URL, provider.URL, mcp.URL))
	l, log := newTestListener(), session.NewMemoryTreeLog()
	c := startTestCore(t, config, l, log, openNative)
	start := func(c *Core, p localipc.StartTurnParams) localipc.StartTurnResult {
		t.Helper()
		p.Workspace = dir
		result, err := c.StartTurn(p)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	plan := start(c, localipc.StartTurnParams{Input: "read root", Mode: new("plan")})
	select {
	case <-readEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("read-only tree did not reach its provider")
	}
	writer := start(c, localipc.StartTurnParams{Input: "write root"})
	awaitTurn(t, l, writer, completed)
	requireStatus(t, c, localipc.RunParams{TreeID: plan.TreeID, RunID: plan.RunID}, running)
	release()
	awaitTurn(t, l, plan, completed)
	if len(c.workspaces) != 1 {
		t.Fatalf("the two trees used %d shared Engines", len(c.workspaces))
	}
	rows := readTree(t, log, plan.TreeID)
	tasks := taskSelections(t, rows)
	if len(tasks) != 1 || tasks[0].Permission != 0 || tasks[0].Mode != driver.Plan || tasks[0].RequestedMode != driver.Plan ||
		tasks[0].Role != "reviewer" || tasks[0].Provider != "worker" || tasks[0].Model != "worker/vendor/explicit" {
		t.Fatalf("first committed leaf = %+v", tasks)
	}
	childID := tasks[0].BackendRef
	foreign := start(c, localipc.StartTurnParams{Input: "foreign " + childID, SessionID: &writer.TreeID})
	awaitTurn(t, l, foreign, completed)
	foreignRows := readTree(t, log, writer.TreeID)
	var ownershipError bool
	for _, row := range foreignRows {
		if bytes.Contains(row.Payload, []byte("task_id does not belong to this parent session")) {
			ownershipError = true
		}
	}
	if !ownershipError || len(taskSelections(t, foreignRows)) != 0 || childRequests.Load() != 1 || len(readTree(t, log, plan.TreeID)) != len(rows) {
		t.Fatal("foreign task_id changed the owning tree or reached the child provider")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	l = newTestListener()
	next := startTestCore(t, config, l, log, openNative)
	resumed := start(next, localipc.StartTurnParams{Input: "resume " + childID, SessionID: &plan.TreeID, Mode: new("agent")})
	awaitTurn(t, l, resumed, completed)
	tasks = taskSelections(t, readTree(t, log, plan.TreeID))
	if len(tasks) != 2 || tasks[1].BackendRef != childID || tasks[0].Model != tasks[1].Model || tasks[0].Role != tasks[1].Role ||
		tasks[1].RequestedMode != driver.Agent || tasks[1].Mode != driver.Plan || tasks[1].Permission != 0 || childRequests.Load() != 2 {
		t.Fatalf("resumed leaf = %+v with %d child requests", tasks, childRequests.Load())
	}
	for _, name := range []string{"blocked.txt", "blocked-shell.txt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("denied tool reached %s: %v", name, err)
		}
	}
	for name, want := range map[string]string{"edit.txt": original, "allowed.txt": "writable tree"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v, want %q", name, got, err, want)
		}
	}
	if connects.Load() != 0 {
		t.Fatalf("denied MCP tools dialed %d times", connects.Load())
	}
}

func taskSelections(t *testing.T, rows []session.TreeEvent) []driver.Selection {
	t.Helper()
	var selections []driver.Selection
	for _, row := range rows {
		if row.Type != driverOutput {
			continue
		}
		var record outputRecord
		if err := json.Unmarshal(row.Payload, &record); err != nil {
			t.Fatal(err)
		}
		if record.Event.Type == "task_start" {
			selections = append(selections, driver.Selection(record.Selection))
		}
	}
	return selections
}
