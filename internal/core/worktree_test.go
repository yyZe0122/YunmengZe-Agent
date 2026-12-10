package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/native"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func worktreeFixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=StarsCode Fixture", "-c", "user.email=fixture@example.invalid", "-c", "core.longpaths=true"}, args...)...)
	cmd.Dir = dir
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_DATE=2020-01-02T03:04:05Z", "GIT_COMMITTER_DATE=2020-01-02T03:04:05Z")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %s in %q: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeWorktreeFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func worktreeFixtureCommit(t *testing.T, dir, subject string, parent ...string) string {
	t.Helper()
	worktreeFixtureGit(t, dir, "add", "-A")
	tree := worktreeFixtureGit(t, dir, "write-tree")
	args := []string{"commit-tree", tree, "-m", subject}
	if len(parent) != 0 {
		args = append(args, "-p", parent[0])
	}
	oid := worktreeFixtureGit(t, dir, args...)
	worktreeFixtureGit(t, dir, "update-ref", "HEAD", oid)
	return oid
}

func worktreeFixtureRepo(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	worktreeFixtureGit(t, dir, "init", "-q", "--template=", "--object-format=sha1", "-b", "fixture")
	for name, contents := range files {
		writeWorktreeFixture(t, filepath.Join(dir, name), contents)
	}
	return worktreeFixtureCommit(t, dir, "fixture base")
}

func worktreeFixtureLog(t *testing.T, config string) *session.TreeLog {
	t.Helper()
	log, err := session.OpenTreeLog(config)
	if err != nil {
		t.Fatal(err)
	}
	return log
}

func startWorktreeFixtureCore(t *testing.T, config string, log treeLog, hook worktreeTestHooks) (*Core, *testListener) {
	t.Helper()
	l := newTestListener()
	c, err := start(t.Context(), config, startOptions{listen: l.listen, log: log, worktreeTests: hook})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, l
}

func worktreeTestDirectories() []string { return nil }

func worktreeProvider(t *testing.T, run func(http.ResponseWriter, *http.Request, selectionWireRequest, string, providerapi.Message)) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req selectionWireRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			t.Errorf("invalid Native provider request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, msg := range slices.Backward(req.Messages) {
			if msg.Role == providerapi.RoleUser {
				run(w, r, req, msg.Content, req.Messages[len(req.Messages)-1])
				return
			}
		}
		t.Error("Native provider request had no user message")
		w.WriteHeader(http.StatusBadRequest)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func worktreeStart(t *testing.T, c *Core, dir, input string, resume *string) localipc.StartTurnResult {
	t.Helper()
	result, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: input, SessionID: resume})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func worktreeFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func worktreePath(config, key string) string {
	return filepath.Join(config, "platform", "v2", "worktrees", key)
}

func worktreeTask(id, args string) providerapi.ToolCall {
	return providerapi.ToolCall{ID: id, Name: "task", Arguments: args}
}

func worktreeTool(name, id, args string) providerapi.ToolCall {
	return providerapi.ToolCall{ID: id, Name: name, Arguments: args}
}

func worktreeResults(t *testing.T, store *session.Store, id string) map[string]string {
	t.Helper()
	rows, err := store.Records(t.Context(), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]string)
	for _, row := range rows {
		if row.Message.Role == providerapi.RoleTool {
			out[row.Message.ToolCallID] = row.Message.Content
		}
	}
	return out
}

func worktreeResultBody(t *testing.T, raw string) map[string]string {
	t.Helper()
	var body map[string]string
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("bad task result %q: %v", raw, err)
	}
	return body
}

func worktreeRows(t *testing.T, log *session.TreeLog, id string) ([]taskAdmissionRecord, []worktreeAllocationRecord) {
	t.Helper()
	var admissions []taskAdmissionRecord
	var allocations []worktreeAllocationRecord
	for _, row := range readTree(t, log, id) {
		record, err := decodeTreeRecord(row)
		if err != nil {
			t.Fatal(err)
		}
		switch value := record.(type) {
		case taskAdmissionRecord:
			admissions = append(admissions, value)
		case worktreeAllocationRecord:
			allocations = append(allocations, value)
		}
	}
	return admissions, allocations
}

func TestWorktreeSiblingsUseAdmissionOIDAndPreserveSource(t *testing.T) {
	config, repo := t.TempDir(), t.TempDir()
	base := worktreeFixtureRepo(t, repo, map[string]string{"tracked.txt": "base", "other.txt": "other base"})
	writeWorktreeFixture(t, filepath.Join(repo, "tracked.txt"), "staged dirty")
	worktreeFixtureGit(t, repo, "add", "tracked.txt")
	writeWorktreeFixture(t, filepath.Join(repo, "other.txt"), "unstaged dirty")
	writeWorktreeFixture(t, filepath.Join(repo, "untracked.txt"), "untracked dirty")
	index := worktreeFile(t, filepath.Join(repo, ".git", "index"))
	sourceStatus := worktreeFixtureGit(t, repo, "status", "--short")
	tree := worktreeFixtureGit(t, repo, "rev-parse", base+"^{tree}")
	advanced := worktreeFixtureGit(t, repo, "commit-tree", tree, "-m", "advance HEAD", "-p", base)

	server := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, input string, last providerapi.Message) {
		switch {
		case input == "root" && last.Role == providerapi.RoleUser:
			writeSelectionReply(w, "", worktreeTask("left", `{"prompt":"left","worktree":true,"independent":true}`),
				worktreeTask("right", `{"prompt":"right","worktree":true,"independent":true}`))
		case input != "root" && last.Role == providerapi.RoleUser:
			writeSelectionReply(w, "", worktreeTool("read", "read", `{"path":"tracked.txt"}`))
		default:
			if input != "root" && !strings.Contains(last.Content, `"content":"base"`) {
				t.Errorf("%s read wrong contents: %s", input, last.Content)
			}
			writeSelectionReply(w, input+" finished")
		}
	})
	writeTaskTreeConfig(t, config, server.URL, schedulerChat(2, 3, 10, 32))
	log := worktreeFixtureLog(t, config)
	waiting, advance := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(advance) })
	opts := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
		if typ == taskState && bytes.Contains(raw, []byte(`"state":"waiting"`)) {
			close(waiting)
			<-advance
		}
		return log.AppendEvent(ctx, id, seq, typ, raw)
	}}
	c, l := startWorktreeFixtureCore(t, config, opts, worktreeTestHooks{systemDirectories: worktreeTestDirectories})
	defer release()
	run := worktreeStart(t, c, repo, "root", nil)
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatalf("sibling admissions did not reach the batch: %+v", worktreeResults(t, nativeV2Store(t, config), run.TreeID))
	}
	worktreeFixtureGit(t, repo, "update-ref", "HEAD", advanced, base)
	release()
	awaitTurn(t, l, run, completed)
	admissions, allocations := worktreeRows(t, log, run.TreeID)
	if len(admissions) != 2 || len(allocations) != 2 || allocations[0].Key == allocations[1].Key {
		t.Fatalf("sibling bindings or allocations = %+v / %+v", admissions, allocations)
	}
	store := nativeV2Store(t, config)
	for _, row := range admissions {
		if row.ParentID != run.TreeID || row.Worktree == nil || row.Worktree.BaseCommit != base ||
			row.Worktree.Key != worktreeKey(run.TreeID, row.TaskID) {
			t.Fatalf("unexpected admission: %+v", row)
		}
		path := worktreePath(config, row.Worktree.Key)
		if oid := worktreeFixtureGit(t, path, "rev-parse", "HEAD"); oid != base {
			t.Errorf("worktree checked out %s; expected %s", oid, base)
		}
		if name := worktreeFixtureGit(t, path, "rev-parse", "--abbrev-ref", "HEAD"); name != "HEAD" {
			t.Errorf("worktree attached to a branch: %s", name)
		}
		if _, err := os.Stat(filepath.Join(path, "untracked.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("source untracked file was copied: %v", err)
		}
		child, err := store.Get(t.Context(), row.TaskID)
		real, _ := pathsecurity.RealPath(path)
		if err != nil || child.ParentID != run.TreeID || !sameWorktreePath(child.Workspace, real) {
			t.Errorf("bad Native child workspace: %+v, %v", child, err)
		}
	}
	parents := worktreeResults(t, store, run.TreeID)
	for _, id := range []string{"left", "right"} {
		body := worktreeResultBody(t, parents[id])
		if body["worktree_key"] != worktreeKey(run.TreeID, body["task_id"]) || body["base_commit"] != base || body["error"] != "" {
			t.Errorf("%s did not receive its retained binding: %+v", id, body)
		}
	}
	if head := worktreeFixtureGit(t, repo, "rev-parse", "HEAD"); head != advanced ||
		worktreeFixtureGit(t, repo, "status", "--short") != sourceStatus ||
		worktreeFile(t, filepath.Join(repo, ".git", "index")) != index ||
		worktreeFile(t, filepath.Join(repo, "tracked.txt")) != "staged dirty" ||
		worktreeFile(t, filepath.Join(repo, "other.txt")) != "unstaged dirty" ||
		worktreeFile(t, filepath.Join(repo, "untracked.txt")) != "untracked dirty" {
		t.Fatal("worktree allocation affected the source branch, index, or working copy")
	}
}

func TestWorktreeNestedReposGitEnvironmentAndNativeRules(t *testing.T) {
	config, outer := t.TempDir(), t.TempDir()
	inner := filepath.Join(outer, "public-fixture")
	files := map[string]string{
		"fixture.txt":                        "same commit contents",
		".starscode/AGENTS.md":               "Checked out project rule.",
		".starscode/skills/fixture/SKILL.md": "---\nname: Fixture\ndescription: Project fixture skill\n---\nChecked out skill body.",
	}
	base := worktreeFixtureRepo(t, outer, files)
	if got := worktreeFixtureRepo(t, inner, files); got != base {
		t.Fatalf("fixture must share the same commit: %s / %s", got, base)
	}
	writeWorktreeFixture(t, filepath.Join(outer, ".starscode", "AGENTS.md"), "Outer dirty project rule.")
	writeWorktreeFixture(t, filepath.Join(inner, ".starscode", "AGENTS.md"), "Source dirty project rule.")
	writeCoreRule(t, config, "AGENTS.md", "Fixture global rule.")
	for _, repo := range []string{outer, inner} {
		hook := filepath.Join(repo, ".git", "hooks", "post-checkout")
		writeWorktreeFixture(t, hook, "#!/bin/sh\nprintf 'hook ran' > hook-ran.txt\n")
		if err := os.Chmod(hook, 0700); err != nil {
			t.Fatal(err)
		}
	}
	outerIndex := worktreeFile(t, filepath.Join(outer, ".git", "index"))
	outerList := worktreeFixtureGit(t, outer, "worktree", "list", "--porcelain")
	sentinels := map[string]string{
		"GIT_DIR": filepath.Join(outer, ".git"), "GIT_WORK_TREE": outer, "GIT_COMMON_DIR": filepath.Join(outer, ".git"),
		"GIT_CONFIG_COUNT": "0", "GIT_ASKPASS": "fixture-askpass", "SSH_AUTH_SOCK": "fixture-ssh",
		"OPENAI_API_KEY": "synthetic-fixture-provider-key",
	}
	for key, value := range sentinels {
		t.Setenv(key, value)
	}
	server := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, req selectionWireRequest, input string, last providerapi.Message) {
		switch {
		case input == "root" && last.Role == providerapi.RoleUser:
			writeSelectionReply(w, "", worktreeTask("isolate", `{"prompt":"child","worktree":true}`))
		case input == "child" && last.Role == providerapi.RoleUser:
			stable, dynamic := req.Messages[0].Content, req.Messages[1].Content
			if !strings.Contains(stable, "Fixture global rule.") || !strings.Contains(stable, "Checked out project rule.") ||
				!strings.Contains(stable, "Project fixture skill") || strings.Contains(stable, "dirty project rule") ||
				!strings.Contains(dynamic, string(filepath.Separator)+"worktrees"+string(filepath.Separator)) {
				t.Errorf("Native request was not anchored to the checkout: %s / %s", stable, dynamic)
			}
			writeSelectionReply(w, "", worktreeTool("skill_view", "skill", `{"id":"fixture"}`),
				worktreeTool("write", "write", `{"path":"native.txt","content":"made by Native"}`))
		default:
			writeSelectionReply(w, "done")
		}
	})
	writeTaskTreeConfig(t, config, server.URL, strings.Replace(schedulerChat(1, 3, 10, 32), `"skills":{"enabled":false}`, `"skills":{"enabled":true}`, 1))
	log := worktreeFixtureLog(t, config)
	var commands atomic.Int32
	c, l := startWorktreeFixtureCore(t, config, log, worktreeTestHooks{
		systemDirectories: worktreeTestDirectories,
		command: func(cmd *exec.Cmd) {
			commands.Add(1)
			for _, pair := range cmd.Env {
				key, _, _ := strings.Cut(pair, "=")
				if _, exists := sentinels[key]; exists {
					t.Errorf("host Git inherited %s", key)
				}
			}
		},
	})
	run := worktreeStart(t, c, inner, "root", nil)
	awaitTurn(t, l, run, completed)
	admissions, allocations := worktreeRows(t, log, run.TreeID)
	if len(admissions) != 1 || len(allocations) != 1 || commands.Load() == 0 {
		t.Fatalf("inner checkout did not allocate: %+v / %+v / %d; result %v", admissions, allocations, commands.Load(), worktreeResults(t, nativeV2Store(t, config), run.TreeID))
	}
	b := admissions[0].Worktree
	dir := worktreePath(config, b.Key)
	common, err := pathsecurity.RealPath(filepath.Join(inner, ".git"))
	if err != nil || !sameWorktreePath(common, b.CommonDir) || b.BaseCommit != base {
		t.Fatalf("wrong common directory or OID: %+v, %v", b, err)
	}
	if body := worktreeFile(t, filepath.Join(dir, "native.txt")); body != "made by Native" {
		t.Errorf("Native write = %q", body)
	}
	store := nativeV2Store(t, config)
	if result := worktreeResults(t, store, allocations[0].TaskID)["skill"]; !strings.Contains(result, "Checked out skill body.") {
		t.Errorf("worktree skill result = %s", result)
	}
	for _, path := range []string{filepath.Join(dir, "hook-ran.txt"), filepath.Join(inner, "native.txt"), filepath.Join(outer, "native.txt")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unexpected side effect at %s: %v", path, err)
		}
	}
	if worktreeFixtureGit(t, outer, "worktree", "list", "--porcelain") != outerList ||
		worktreeFile(t, filepath.Join(outer, ".git", "index")) != outerIndex ||
		worktreeFile(t, filepath.Join(outer, ".starscode", "AGENTS.md")) != "Outer dirty project rule." {
		t.Fatal("outer repository was affected")
	}
	if got := worktreeFixtureGit(t, inner, "worktree", "list", "--porcelain"); strings.Count(got, "\nworktree ") != 1 {
		t.Errorf("inner registrations = %s", got)
	}
	rootRules := queryRules(t, c, run, 0)
	for _, receipt := range queryRules(t, c, run, rootRules[0].StartSeq) {
		if receipt.TaskID == allocations[0].TaskID {
			row := readTree(t, log, run.TreeID)[receipt.StartSeq-1]
			var output outputRecord
			if receipt.State != driver.RulesApplied || row.Type != driverOutput || json.Unmarshal(row.Payload, &output) != nil ||
				output.Event.Type != "task_start" || output.AdmissionSeq == nil || *output.AdmissionSeq != allocations[0].AdmissionSeq ||
				receipt.StartSeq <= allocations[0].AdmissionSeq+1 {
				t.Fatalf("incorrect Native worktree rule receipt: %+v / %+v", receipt, row)
			}
			return
		}
	}
	t.Fatal("no Native worktree rule receipt")
}

func activeWorktreeCall(t *testing.T, c *Core, run localipc.StartTurnResult, id string) *scheduledCall {
	t.Helper()
	tree := c.tree(run.TreeID)
	defer c.releaseTree(tree)
	c.mu.Lock()
	defer c.mu.Unlock()
	current := tree.lease.Load()
	if current == nil || current.id != run.RunID || current.calls[id] == nil {
		t.Fatalf("missing active invocation %s / %s", run.RunID, id)
	}
	return current.calls[id]
}

func TestWorktreeSharedDescendantAndForbiddenEffects(t *testing.T) {
	config, repo, outside := t.TempDir(), t.TempDir(), t.TempDir()
	worktreeFixtureRepo(t, repo, map[string]string{"tracked.txt": "user text"})
	writeWorktreeFixture(t, filepath.Join(outside, "outside.txt"), "private marker")
	ownerStarted := make(chan struct{})
	continueOwner := make(chan struct{})
	release := sync.OnceFunc(func() { close(continueOwner) })
	defer release()
	var mcpTraffic atomic.Int32
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mcpTraffic.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(mcp.Close)
	var ownerPath atomic.Value
	server := worktreeProvider(t, func(w http.ResponseWriter, r *http.Request, req selectionWireRequest, input string, last providerapi.Message) {
		switch {
		case input == "root" && last.Role == providerapi.RoleUser:
			writeSelectionReply(w, "", worktreeTask("owner", `{"prompt":"owner","worktree":true}`))
		case input == "owner" && last.Role == providerapi.RoleUser:
			if hasSchedulerTool(req, "shell") || hasSchedulerTool(req, "mcp_fixture") || !hasSchedulerTool(req, "task") {
				t.Errorf("isolated tool definitions = %+v", req.Tools)
			}
			close(ownerStarted)
			select {
			case <-continueOwner:
			case <-r.Context().Done():
				return
			}
			writeSelectionReply(w, "",
				worktreeTool("write", "owner-write", `{"path":"shared.txt","content":"shared modification"}`),
				worktreeTask("shared", `{"prompt":"shared","kind":"explore"}`),
				worktreeTask("nested", `{"prompt":"must not run","worktree":true}`),
				worktreeTool("shell", "forged-shell", `{"command":"echo no > forbidden.txt"}`),
				worktreeTool("mcp_fixture", "forged-mcp", `{}`),
				worktreeTool("read", "read-git", `{"path":".git","page_only":true}`),
				worktreeTool("read", "read-absolute", fmt.Sprintf(`{"path":%q}`, filepath.Join(ownerPath.Load().(string), "tracked.txt"))),
				worktreeTool("read", "read-traversal", `{"path":"x/../shared.txt"}`),
				worktreeTool("read", "read-link", `{"path":"outside/outside.txt"}`),
				worktreeTool("write", "write-link", `{"path":"outside/unexpected.txt","content":"forbidden"}`),
				worktreeTool("edit", "edit-git", `{"path":".git","old_text":"gitdir","new_text":"bad"}`),
				worktreeTool("glob", "glob-git", `{"path":".git","pattern":"**"}`),
				worktreeTool("grep", "grep-link", `{"path":"outside","pattern":"private marker"}`),
				worktreeTool("glob", "glob-user", `{"pattern":"**","respect_gitignore":false}`),
			)
		case input == "shared" && last.Role == providerapi.RoleUser:
			if hasSchedulerTool(req, "write") || hasSchedulerTool(req, "shell") || hasSchedulerTool(req, "mcp_fixture") {
				t.Errorf("shared explore definitions = %+v", req.Tools)
			}
			writeSelectionReply(w, "", worktreeTool("read", "shared-read", `{"path":"shared.txt"}`))
		case input == "shared":
			if !strings.Contains(last.Content, "shared modification") {
				t.Errorf("shared descendant missed owner write: %s", last.Content)
			}
			writeSelectionReply(w, "shared result")
		case input == "alias" && last.Role == providerapi.RoleUser:
			writeSelectionReply(w, "", worktreeTask("new-tree-nested", `{"prompt":"must not run","worktree":true}`))
		case input == "readonly" && last.Role == providerapi.RoleUser:
			writeSelectionReply(w, "", worktreeTask("readonly-isolated", `{"prompt":"must not run","kind":"explore","worktree":true}`),
				worktreeTask("readonly-shared", `{"prompt":"ordinary explore","kind":"explore","worktree":false}`))
		case input == "must not run":
			t.Error("a forbidden worktree dispatched")
			writeSelectionReply(w, "unexpected")
		default:
			writeSelectionReply(w, "done")
		}
	})
	writeTaskTreeConfig(t, config, server.URL, schedulerChat(1, 4, 16, 64))
	configPath := filepath.Join(config, "agent.json")
	writeWorktreeFixture(t, configPath, strings.Replace(worktreeFile(t, configPath), `"mcp":{"enabled":false}`,
		fmt.Sprintf(`"mcp":{"enabled":true,"servers":{"fixture":{"type":"http","url":%q}}}`, mcp.URL), 1))
	log := worktreeFixtureLog(t, config)
	c, l := startWorktreeFixtureCore(t, config, log, worktreeTestHooks{systemDirectories: worktreeTestDirectories})
	run := worktreeStart(t, c, repo, "root", nil)
	select {
	case <-ownerStarted:
	case <-time.After(10 * time.Second):
		t.Fatalf("owner did not start: %v", worktreeResults(t, nativeV2Store(t, config), run.TreeID))
	}
	_, allocations := worktreeRows(t, log, run.TreeID)
	if len(allocations) != 1 {
		t.Fatalf("owner allocation = %+v", allocations)
	}
	allocation := allocations[0]
	dir := worktreePath(config, allocation.Key)
	ownerPath.Store(dir)
	linkDirectory(t, outside, filepath.Join(dir, "outside"))
	for _, effects := range []driver.Permission{driver.Shell, driver.MCP} {
		spec := taskSpec(driver.NativeID, driver.Agent)
		spec.Permission = &effects
		_, err := c.AdmitChild(activeWorktreeCall(t, c, run, allocation.TaskID).ref, spec)
		taskFailure(t, err, driver.PermissionUnsupported)
	}
	release()
	awaitTurn(t, l, run, completed)
	store := nativeV2Store(t, config)
	results := worktreeResults(t, store, allocation.TaskID)
	shared := worktreeResultBody(t, results["shared"])
	if shared["result"] != "shared result" || shared["worktree_key"] != allocation.Key ||
		!strings.Contains(results["nested"], string(driver.WorktreeNested)) {
		t.Fatalf("bad descendant results: %v", results)
	}
	for _, id := range []string{"forged-shell", "forged-mcp", "read-git", "read-absolute", "read-traversal",
		"read-link", "write-link", "edit-git", "glob-git", "grep-link"} {
		if !strings.Contains(results[id], `"error"`) {
			t.Errorf("%s bypassed isolation: %s", id, results[id])
		}
	}
	if value := results["glob-user"]; !strings.Contains(value, "shared.txt") || strings.Contains(value, `".git"`) || strings.Contains(value, "outside.txt") {
		t.Errorf("glob omitted user content or included protected files: %s", value)
	}
	if mcpTraffic.Load() != 0 || worktreeFile(t, filepath.Join(outside, "outside.txt")) != "private marker" {
		t.Fatal("forged calls produced an external effect")
	}
	for _, path := range []string{filepath.Join(dir, "forbidden.txt"), filepath.Join(outside, "unexpected.txt"), filepath.Join(repo, "shared.txt")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unexpected side effect at %s: %v", path, err)
		}
	}
	if admissions, allocated := worktreeRows(t, log, run.TreeID); len(admissions) != 2 || len(allocated) != 1 {
		t.Fatalf("unexpected nested admission or allocation: %+v / %+v", admissions, allocated)
	}
	readonly := worktreeStart(t, c, repo, "readonly", nil)
	awaitTurn(t, l, readonly, completed)
	readonlyResults := worktreeResults(t, store, readonly.TreeID)
	if !strings.Contains(readonlyResults["readonly-isolated"], string(driver.PermissionUnsupported)) ||
		worktreeResultBody(t, readonlyResults["readonly-shared"])["task_id"] == "" {
		t.Errorf("readonly admission results = %v", readonlyResults)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	linkDirectory(t, dir, alias)
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, workspace := range []string{alias, filepath.Join(alias, "subdir")} {
		other := worktreeStart(t, c, workspace, "alias", nil)
		awaitTurn(t, l, other, completed)
		if got := worktreeResults(t, store, other.TreeID)["new-tree-nested"]; !strings.Contains(got, string(driver.WorktreeNested)) {
			t.Errorf("new tree through %q requested a nested worktree: %s", workspace, got)
		}
	}
}

func TestWorktreeLinkedSourceAndLongManagedAlias(t *testing.T) {
	config, repo := t.TempDir(), t.TempDir()
	base := worktreeFixtureRepo(t, repo, map[string]string{"tracked.txt": "linked parent base"})
	linked := filepath.Join(t.TempDir(), worktreeKey(session.NewID(), session.NewID()))
	worktreeFixtureGit(t, repo, "worktree", "add", "--detach", linked, base)
	server := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, input string, last providerapi.Message) {
		if input == "root" && last.Role == providerapi.RoleUser {
			writeSelectionReply(w, "", worktreeTask("linked-child", `{"prompt":"child","worktree":true}`))
			return
		}
		writeSelectionReply(w, "done")
	})
	writeTaskTreeConfig(t, config, server.URL, schedulerChat(1, 3, 8, 32))
	log := worktreeFixtureLog(t, config)
	var gitCalls atomic.Int32
	c, l := startWorktreeFixtureCore(t, config, log, worktreeTestHooks{
		systemDirectories: worktreeTestDirectories,
		command:           func(*exec.Cmd) { gitCalls.Add(1) },
	})
	run := worktreeStart(t, c, windowsExtendedWorktreeAlias(linked), "root", nil)
	awaitTurn(t, l, run, completed)
	admissions, allocations := worktreeRows(t, log, run.TreeID)
	if len(admissions) != 1 || len(allocations) != 1 || allocations[0].OID != base ||
		!sameWorktreePath(admissions[0].Worktree.CommonDir, filepath.Join(repo, ".git")) {
		t.Fatalf("linked source allocation failed: %+v / %+v / %v", admissions, allocations, worktreeResults(t, nativeV2Store(t, config), run.TreeID))
	}
	component := strings.Repeat("longpath", 10)
	descendant := filepath.Join(worktreePath(config, allocations[0].Key), component, component, component)
	if err := os.MkdirAll(descendant, 0700); err != nil {
		t.Fatal(err)
	}
	count := gitCalls.Load()
	other := worktreeStart(t, c, windowsExtendedWorktreeAlias(descendant), "root", nil)
	awaitTurn(t, l, other, completed)
	result := worktreeResults(t, nativeV2Store(t, config), other.TreeID)["linked-child"]
	if !strings.Contains(result, string(driver.WorktreeNested)) || gitCalls.Load() != count {
		t.Fatalf("long managed path escaped identity check: %s, Git calls %d -> %d", result, count, gitCalls.Load())
	}
	t.Run("different config", func(t *testing.T) {
		managed := worktreePath(config, allocations[0].Key)
		alias := filepath.Join(t.TempDir(), "managed-alias")
		linkDirectory(t, managed, alias)
		secondConfig := t.TempDir()
		writeTaskTreeConfig(t, secondConfig, server.URL, schedulerChat(1, 3, 8, 32))
		secondLog := worktreeFixtureLog(t, secondConfig)
		secondCore, secondListener := startWorktreeFixtureCore(t, secondConfig, secondLog, worktreeTestHooks{
			systemDirectories: worktreeTestDirectories,
			command:           func(*exec.Cmd) { gitCalls.Add(1) },
		})
		store := nativeV2Store(t, secondConfig)
		for _, location := range []string{managed, alias, windowsExtendedWorktreeAlias(descendant)} {
			other := worktreeStart(t, secondCore, location, "root", nil)
			awaitTurn(t, secondListener, other, completed)
			got := worktreeResults(t, store, other.TreeID)["linked-child"]
			admitted, allocated := worktreeRows(t, secondLog, other.TreeID)
			if !strings.Contains(got, string(driver.WorktreeNested)) || len(admitted) != 0 || len(allocated) != 0 {
				t.Errorf("different config admitted a worktree from %q: %s / %+v / %+v", location, got, admitted, allocated)
			}
		}
		if gitCalls.Load() != count {
			t.Fatal("nested requests reached Git")
		}
		if status := worktreeFixtureGit(t, managed, "status", "--porcelain", "--untracked-files=all"); status != "" {
			t.Errorf("managed checkout gained files: %s", status)
		}
	})
}

func windowsExtendedWorktreeAlias(path string) string {
	if runtime.GOOS != "windows" {
		return path
	}
	return `\\?\` + strings.ToLower(path[:1]) + path[1:]
}

func TestWorktreeAdmissionRejectsInvalidSourcesAndRoots(t *testing.T) {
	repo, unborn, bare, nonGit := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	worktreeFixtureRepo(t, repo, map[string]string{"subdir/fixture.txt": "original"})
	worktreeFixtureGit(t, unborn, "init", "-q", "--template=")
	worktreeFixtureGit(t, bare, "init", "-q", "--bare", "--template=")
	foreign := filepath.Join(repo, "foreign")
	writeWorktreeFixture(t, filepath.Join(foreign, ".git"), "gitdir: ../.git\n")
	var children atomic.Int32
	server := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, input string, last providerapi.Message) {
		if input == "root" && last.Role == providerapi.RoleUser {
			writeSelectionReply(w, "", worktreeTask("isolate", `{"prompt":"never","worktree":true}`))
		} else {
			if input == "never" {
				children.Add(1)
			}
			writeSelectionReply(w, "done")
		}
	})
	for _, test := range []struct {
		name, source, message string
		code                  localipc.CommandError
		root                  string
	}{
		{"not git", nonGit, ".git entry", errWorktreeRepository, ""},
		{"unborn", unborn, "HEAD", errWorktreeBase, ""},
		{"bare", bare, ".git entry", errWorktreeRepository, ""},
		{"subdirectory", filepath.Join(repo, "subdir"), ".git entry", errWorktreeRepository, ""},
		{"outer pointer", foreign, "backlink", errWorktreeRepository, ""},
		{"redirected root", repo, "directory", errWorktreeRoot, "redirected"},
		{"config in repository", repo, "working tree", errWorktreeRoot, "in repository"},
		{"config in Git directory", repo, "administration", errWorktreeRoot, "in the Git directory"},
		{"system temp", repo, "system desktop or temporary", errWorktreeRoot, "system"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := t.TempDir()
			hooks := worktreeTestHooks{systemDirectories: worktreeTestDirectories}
			switch test.root {
			case "redirected":
				path := worktreePath(config, "")
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				linkDirectory(t, t.TempDir(), path)
			case "in repository":
				config = filepath.Join(repo, "nested-config")
			case "in the Git directory":
				config = filepath.Join(bare, "nested-config")
			case "system":
				hooks.systemDirectories = nil
			}
			if err := os.MkdirAll(config, 0700); err != nil {
				t.Fatal(err)
			}
			writeTaskTreeConfig(t, config, server.URL, schedulerChat(1, 3, 8, 32))
			log := worktreeFixtureLog(t, config)
			c, l := startWorktreeFixtureCore(t, config, log, hooks)
			run := worktreeStart(t, c, test.source, "root", nil)
			awaitTurn(t, l, run, completed)
			store := nativeV2Store(t, config)
			result := worktreeResults(t, store, run.TreeID)["isolate"]
			if !strings.Contains(result, string(test.code)) || !strings.Contains(result, test.message) {
				t.Errorf("admission result = %s", result)
			}
			admissions, allocations := worktreeRows(t, log, run.TreeID)
			sessions, err := os.ReadDir(filepath.Join(config, "platform", "v2", "native-sessions"))
			entries, rootErr := os.ReadDir(worktreePath(config, ""))
			if len(admissions)+len(allocations)+len(entries) != 0 || rootErr != nil && !errors.Is(rootErr, os.ErrNotExist) ||
				len(sessions) != 1 || err != nil {
				t.Fatalf("failed admission left children or worktrees: %v / %v / %v / %v", admissions, allocations, sessions, err)
			}
		})
	}
	if children.Load() != 0 || strings.Count(worktreeFixtureGit(t, repo, "worktree", "list", "--porcelain"), "\nworktree ") != 0 {
		t.Fatal("a rejected request reached Git allocation or Native execution")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	actualDesktop, err := pathsecurity.ResolveExisting(filepath.Join(home, "Desktop"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	blocked, err := pathsecurity.SystemDirectories()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkWorktreeRootLocation(filepath.Join(actualDesktop, "worktree-location-check"), blocked); err == nil ||
		!strings.Contains(err.Error(), "system desktop or temporary") {
		t.Fatalf("actual system desktop guard: %v", err)
	}
}

func TestWorktreeEphemeralAndUnhostedNativeRejectAtTheTool(t *testing.T) {
	for _, ephemeral := range []bool{true, false} {
		t.Run(fmt.Sprint(ephemeral), func(t *testing.T) {
			config, repo := t.TempDir(), t.TempDir()
			worktreeFixtureRepo(t, repo, map[string]string{"fixture.txt": "fixture"})
			var children atomic.Int32
			server := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, input string, last providerapi.Message) {
				switch {
				case input == "root" && last.Role == providerapi.RoleUser:
					writeSelectionReply(w, "", worktreeTask("isolated", `{"prompt":"never","worktree":true}`),
						worktreeTask("ordinary", `{"prompt":"shared"}`))
				case input == "root":
					writeSelectionReply(w, "root done")
				default:
					if input != "shared" {
						t.Errorf("unexpected child input %q", input)
					}
					children.Add(1)
					writeSelectionReply(w, "shared done")
				}
			})
			writeTaskTreeConfig(t, config, server.URL, schedulerChat(1, 3, 8, 32))
			sessionDir := filepath.Join(config, "native-sessions")
			engine, err := agent.Open(t.Context(), config, repo, agent.OpenOptions{Ephemeral: ephemeral, SessionDir: sessionDir})
			if err != nil {
				t.Fatal(err)
			}
			defer engine.Close()
			item, err := engine.NewSession(t.Context(), session.Agent, "")
			if err != nil {
				t.Fatal(err)
			}
			runner, err := native.NewTurnRunner(engine)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := runner.RunTurn(t.Context(), driver.TurnRequest{Input: "root", SessionID: item.ID}, driver.TurnOptions{}); err != nil || got != "root done" {
				t.Fatalf("direct Native turn = %q, %v", got, err)
			}
			records, err := engine.SessionRecords(t.Context(), item.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(records) != 5 || !strings.Contains(records[2].Message.Content, string(driver.WorktreeRequiresHost)) ||
				!strings.Contains(records[3].Message.Content, "shared done") || children.Load() != 1 {
				t.Fatalf("direct task results = %+v / children %d", records, children.Load())
			}
			if _, err := os.Stat(filepath.Join(config, "platform")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unhosted run created platform files: %v", err)
			}
			if _, err := os.Stat(filepath.Join(config, "sessions")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unhosted run touched the legacy sessions directory: %v", err)
			}
			if ephemeral {
				if _, err := os.Stat(sessionDir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("ephemeral run created session files: %v", err)
				}
			}
			if list := worktreeFixtureGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "\nworktree ") {
				t.Fatalf("unhosted Git registration: %s", list)
			}
		})
	}
}

func TestWorktreeResumeRetainsResultsAndRejectsRebinding(t *testing.T) {
	config, repo, otherRepo := t.TempDir(), t.TempDir(), t.TempDir()
	base := worktreeFixtureRepo(t, repo, map[string]string{"baseline.txt": "source base"})
	worktreeFixtureRepo(t, otherRepo, map[string]string{"baseline.txt": "other repo"})
	var childID atomic.Value
	var childRequests atomic.Int32
	server := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, input string, last providerapi.Message) {
		if last.Role != providerapi.RoleUser {
			writeSelectionReply(w, "done")
			return
		}
		switch input {
		case "first":
			writeSelectionReply(w, "", worktreeTask("first-allocation", `{"prompt":"produce","worktree":true}`))
		case "produce":
			childRequests.Add(1)
			writeSelectionReply(w, "", worktreeTool("write", "produce", `{"path":"retained.txt","content":"first turn work"}`))
		case "consume":
			childRequests.Add(1)
			writeSelectionReply(w, "", worktreeTool("read", "retained-read", `{"path":"retained.txt"}`),
				worktreeTool("read", "dirty-read", `{"path":"dirty.txt"}`))
		case "continue":
			args := fmt.Sprintf(`{"prompt":"consume","task_id":%q,"independent":true}`, childID.Load().(string))
			writeSelectionReply(w, "", worktreeTask("continue-one", args), worktreeTask("continue-two", args))
		case "flip":
			writeSelectionReply(w, "", worktreeTask("flip", fmt.Sprintf(`{"prompt":"never","task_id":%q,"worktree":false}`, childID.Load().(string))))
		case "retry":
			writeSelectionReply(w, "", worktreeTask("retry", fmt.Sprintf(`{"prompt":"never","task_id":%q}`, childID.Load().(string))))
		default:
			t.Errorf("unexpected execution for input %q", input)
			writeSelectionReply(w, "unexpected")
		}
	})
	writeTaskTreeConfig(t, config, server.URL, schedulerChat(2, 3, 12, 32))
	log := worktreeFixtureLog(t, config)
	hooks := worktreeTestHooks{systemDirectories: worktreeTestDirectories}
	c, l := startWorktreeFixtureCore(t, config, log, hooks)
	first := worktreeStart(t, c, repo, "first", nil)
	awaitTurn(t, l, first, completed)
	_, allocated := worktreeRows(t, log, first.TreeID)
	if len(allocated) != 1 {
		t.Fatalf("resume fixture failed to allocate: %v", worktreeResults(t, nativeV2Store(t, config), first.TreeID))
	}
	original := allocated[0]
	childID.Store(original.TaskID)
	dir := worktreePath(config, original.Key)
	advanced := worktreeFixtureCommit(t, dir, "retained child commit", base)
	writeWorktreeFixture(t, filepath.Join(dir, "dirty.txt"), "uncommitted follow-up")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c, l = startWorktreeFixtureCore(t, config, log, hooks)
	continued := worktreeStart(t, c, repo, "continue", &first.TreeID)
	awaitTurn(t, l, continued, completed)
	store := nativeV2Store(t, config)
	results := worktreeResults(t, store, first.TreeID)
	ok := worktreeResultBody(t, results["continue-one"])
	if ok["task_id"] != original.TaskID || ok["worktree_key"] != original.Key || ok["base_commit"] != base ||
		ok["error"] != "" || !strings.Contains(results["continue-two"], string(driver.TaskParentMismatch)) || childRequests.Load() != 2 {
		t.Fatalf("continuation race results = %+v, actual child requests %d", results, childRequests.Load())
	}
	observed := worktreeResults(t, store, original.TaskID)
	if !strings.Contains(observed["retained-read"], "first turn work") ||
		!strings.Contains(observed["dirty-read"], "uncommitted follow-up") {
		t.Fatalf("continuation could not read retained results: %+v", observed)
	}
	assertRejected := func(input string, tree *string, want string) {
		t.Helper()
		run := worktreeStart(t, c, repo, input, tree)
		awaitTurn(t, l, run, completed)
		result := worktreeResults(t, store, run.TreeID)[input]
		if !strings.Contains(result, want) {
			t.Errorf("retry [%s] = %s; want %q", input, result, want)
		}
	}
	assertRejected("flip", &first.TreeID, string(driver.WorktreeBindingMismatch))
	assertRejected("retry", nil, string(driver.TaskParentMismatch))

	worktreeFixtureGit(t, dir, "update-ref", "refs/heads/fixture-attached", advanced)
	worktreeFixtureGit(t, dir, "symbolic-ref", "HEAD", "refs/heads/fixture-attached")
	assertRejected("retry", &first.TreeID, "must remain detached")
	tree := worktreeFixtureGit(t, dir, "rev-parse", advanced+"^{tree}")
	unrelated := worktreeFixtureGit(t, dir, "commit-tree", tree, "-m", "unrelated commit")
	worktreeFixtureGit(t, dir, "update-ref", "--no-deref", "HEAD", unrelated)
	assertRejected("retry", &first.TreeID, "outside the fixed base")
	worktreeFixtureGit(t, dir, "update-ref", "--no-deref", "HEAD", advanced)

	entry := filepath.Join(dir, ".git")
	gitfile := worktreeFile(t, entry)
	writeWorktreeFixture(t, entry, "gitdir: "+filepath.ToSlash(filepath.Join(otherRepo, ".git"))+"\n")
	assertRejected("retry", &first.TreeID, "registration identity changed")
	if got := worktreeFile(t, filepath.Join(otherRepo, "baseline.txt")); got != "other repo" {
		t.Fatal("the unrelated repository was affected")
	}
	writeWorktreeFixture(t, entry, gitfile)
	originalDir := filepath.Join(filepath.Dir(dir), "temporarily-moved")
	if err := os.Rename(dir, originalDir); err != nil {
		t.Fatal(err)
	}
	assertRejected("retry", &first.TreeID, string(errWorktreeLost))
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing worktree was recreated: %v", err)
	}
	writeWorktreeFixture(t, filepath.Join(dir, "replacement.txt"), "keep this directory")
	assertRejected("retry", &first.TreeID, "directory identity changed")
	if worktreeFile(t, filepath.Join(dir, "replacement.txt")) != "keep this directory" ||
		worktreeFile(t, filepath.Join(originalDir, "dirty.txt")) != "uncommitted follow-up" {
		t.Fatal("replacement or original worktree was overwritten")
	}
	if err := os.Rename(dir, filepath.Join(filepath.Dir(dir), "replacement-backup")); err != nil {
		t.Fatal(err)
	}
	linkDirectory(t, otherRepo, dir)
	assertRejected("retry", &first.TreeID, string(errWorktreeLost))
	records, retained := worktreeRows(t, log, first.TreeID)
	viewTree := c.tree(first.TreeID)
	viewTree.mu.Lock()
	count := len(viewTree.state.nodes)
	viewTree.mu.Unlock()
	c.releaseTree(viewTree)
	if len(records) != 2 || len(retained) != 1 || retained[0] != original || count != 2 || childRequests.Load() != 2 {
		t.Fatalf("retries changed allocations or dispatched the child: %d admissions, %d allocations, %d nodes, %d requests", len(records), len(retained), count, childRequests.Load())
	}
}

func TestWorktreeReftableAcceptsDetachedAndRejectsAttachedHEAD(t *testing.T) {
	help, _ := exec.Command("git", "init", "-h").CombinedOutput()
	if !bytes.Contains(help, []byte("--ref-format")) {
		t.Skip("local Git does not support selecting the ref storage format")
	}
	config, repo := t.TempDir(), t.TempDir()
	worktreeFixtureGit(t, repo, "init", "-q", "--template=", "--ref-format=reftable", "-b", "fixture")
	if got := worktreeFixtureGit(t, repo, "rev-parse", "--show-ref-format"); got != "reftable" {
		t.Fatalf("fixture ref format = %q", got)
	}
	writeWorktreeFixture(t, filepath.Join(repo, "tracked.txt"), "base")
	base := worktreeFixtureCommit(t, repo, "reftable base")
	var failSymbolicRef bool
	c, _ := startWorktreeFixtureCore(t, config, worktreeFixtureLog(t, config), worktreeTestHooks{
		systemDirectories: worktreeTestDirectories,
		command: func(cmd *exec.Cmd) {
			if i := slices.Index(cmd.Args, "symbolic-ref"); i >= 0 && failSymbolicRef {
				cmd.Args = slices.Insert(cmd.Args, i+1, "--invalid-fixture-option")
			}
		},
	})
	checkout, err := c.inspectGitCheckout(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	root, err := c.worktreeRoot()
	if err != nil {
		t.Fatal(err)
	}
	binding := worktreeBinding{
		Key: worktreeKey(session.NewID(), session.NewID()), BaseCommit: base,
		RepoRoot: repo, RepoID: checkout.repoID, CommonDir: checkout.commonDir, CommonID: checkout.commonID,
	}
	dir := filepath.Join(root, binding.Key)
	worktreeFixtureGit(t, repo, "worktree", "add", "--detach", dir, base)
	_, id, err := directGitDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, regID, err := directGitDirectory(filepath.Join(binding.CommonDir, "worktrees", binding.Key))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.checkWorktreeCheckout(t.Context(), binding, dir, id, regID); err != nil || got != base {
		t.Fatalf("detached reftable checkout = %q, %v", got, err)
	}
	node := taskNode{worktree: binding, retained: worktreeAllocationRecord{
		AdmissionSeq: 1, Key: binding.Key, OID: base, DirectoryID: id, RegistrationID: regID,
	}}
	advanced := worktreeFixtureCommit(t, dir, "detached follow-up", base)
	if got, err := c.verifyRetainedWorktree(t.Context(), node); err != nil || got != dir {
		t.Fatalf("detached reftable resume = %q, %v", got, err)
	}
	failSymbolicRef = true
	if _, err := c.verifyRetainedWorktree(t.Context(), node); !errors.Is(err, errWorktreeLost) || !strings.Contains(err.Error(), "check detached Git HEAD") {
		t.Fatalf("Git symbolic-ref failure = %v", err)
	}
	failSymbolicRef = false
	worktreeFixtureGit(t, dir, "update-ref", "refs/heads/attached", advanced)
	worktreeFixtureGit(t, dir, "symbolic-ref", "HEAD", "refs/heads/attached")
	if _, err := c.verifyRetainedWorktree(t.Context(), node); !errors.Is(err, errWorktreeLost) || !strings.Contains(err.Error(), "must remain detached") {
		t.Fatalf("attached reftable resume = %v", err)
	}
}
