package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func linkDirectory(t *testing.T, target, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		if output, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", path, target).CombinedOutput(); err != nil {
			t.Fatalf("create directory junction: %v: %s", err, output)
		}
	} else if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
}

func TestWorkspaceSingleFlightAliasAndIndependentFactory(t *testing.T) {
	config, parent := t.TempDir(), t.TempDir()
	dirA, dirB := filepath.Join(parent, "a"), filepath.Join(parent, "b")
	removed := filepath.Join(parent, "remove")
	for _, path := range []string{dirA, dirB, removed} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	alias, dangling, file := filepath.Join(parent, "alias"), filepath.Join(parent, "dangling"), filepath.Join(parent, "file")
	linkDirectory(t, dirA, alias)
	linkDirectory(t, removed, dangling)
	if err := os.Remove(removed); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	writeCoreConfig(t, config, "http://127.0.0.1")
	infoA, err := os.Stat(dirA)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		type open struct {
			name     string
			snapshot *providerconfig.Snapshot
			store    string
		}
		opens := make(chan open, 8)
		release := make(chan struct{})
		bCalls := 0
		factoryErr := errors.New("factory failed")
		factory := func(ctx context.Context, config, dir string, options agent.OpenOptions) (workspaceEngine, error) {
			name := filepath.Base(dir)
			if info, err := os.Stat(dir); err == nil && os.SameFile(infoA, info) {
				name = "a"
			}
			opens <- open{name, options.Snapshot, options.SessionDir}
			if name == "a" {
				<-release
			}
			if name == "b" {
				bCalls++
				if bCalls == 1 {
					return nil, factoryErr
				}
			}
			return memoryFactory(ctx, config, dir, options)
		}
		l := newTestListener()
		c := startTestCore(t, config, l, session.NewMemoryTreeLog(), factory)
		for _, path := range []string{"relative", dangling, file} {
			_, err := c.StartTurn(localipc.StartTurnParams{Workspace: path, Input: "valid"})
			requireCode(t, err, "invalid_workspace")
		}
		_, err := c.StartTurn(localipc.StartTurnParams{Workspace: dirA, Input: " \n\t"})
		requireCode(t, err, "invalid_input")
		if len(opens) != 0 {
			t.Fatal("invalid inputs reached the factory")
		}
		type response struct {
			start localipc.StartTurnResult
			err   error
		}
		results := make(chan response, 2)
		for _, dir := range []string{alias, dirA} {
			go func() {
				out, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "open"})
				results <- response{out, err}
			}()
		}
		a := <-opens
		synctest.Wait()
		if a.name != "a" || a.snapshot == nil || a.store != filepath.Join(c.Endpoint().ConfigDir(), "platform", "v2", "native-sessions") || len(opens) != 0 {
			t.Fatalf("first alias assembly = %+v, other opens = %d", a, len(opens))
		}
		peer := connectTest(t, l)
		params := localipc.StartTurnParams{Workspace: dirB, Input: "another"}
		if got := callWire(t, peer, "failed", "start_turn", params); got != (localipc.Error{RequestID: "failed", Code: "engine_error"}) {
			t.Fatalf("failed factory receipt = %#v", got)
		}
		resultWire[localipc.StartTurnResult](t, callWire(t, peer, "retry", "start_turn", params), "retry")
		for range 2 {
			b := <-opens
			if b.name != "b" || b.snapshot != a.snapshot {
				t.Fatalf("workspace B got a different snapshot: %+v", b)
			}
		}
		close(release)
		first, second := <-results, <-results
		if first.err != nil || second.err != nil || first.start.TreeID == second.start.TreeID || len(opens) != 0 {
			t.Fatalf("aliases did not share one assembly: %+v, %+v, other opens %d", first, second, len(opens))
		}
	})
}

func TestWorkspaceReopensRenamedDirectory(t *testing.T) {
	config, parent := t.TempDir(), t.TempDir()
	a, b := filepath.Join(parent, "a"), filepath.Join(parent, "b")
	if err := os.Mkdir(a, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a, "marker"), []byte("original directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		type execution struct {
			root   session.Session
			marker string
			err    error
		}
		type closing struct {
			path string
			at   time.Time
		}
		var opens []string
		executed := make(chan execution, 2)
		closed := make(chan closing, 2)
		log := session.NewMemoryTreeLog()
		c := startTestCore(t, config, newTestListener(), log, func(_ context.Context, _, path string, _ agent.OpenOptions) (workspaceEngine, error) {
			opens = append(opens, path)
			e := &testEngine{dir: path, store: session.NewMemory()}
			e.run = func(ctx context.Context, req driver.TurnRequest, _ driver.TurnOptions) (string, error) {
				root, err := e.GetSession(ctx, req.SessionID)
				if err != nil {
					executed <- execution{err: err}
					return "", err
				}
				marker, err := os.ReadFile(filepath.Join(root.Workspace, "marker"))
				executed <- execution{root: root, marker: string(marker), err: err}
				return "", err
			}
			e.close = func(d time.Time) error {
				closed <- closing{path: path, at: d}
				return e.store.Close()
			}
			return e, nil
		})
		startIn := func(path, want string) string {
			t.Helper()
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.StartTurn(localipc.StartTurnParams{Workspace: path, Input: "read marker"})
			if err != nil {
				t.Fatal(err)
			}
			run := <-executed
			if run.err != nil || run.root.ID != got.TreeID || run.root.Workspace != resolved || run.marker != want {
				t.Fatalf("Driver in %q = %+v", resolved, run)
			}
			synctest.Wait()
			requireStatus(t, c, localipc.RunParams{TreeID: got.TreeID, RunID: got.RunID}, completed)
			rows := readTree(t, log, got.TreeID)
			var record startRecord
			if len(rows) != 3 || rows[0].Type != runStarted || json.Unmarshal(rows[0].Payload, &record) != nil ||
				record.Workspace != resolved || record.RunID != got.RunID {
				t.Fatalf("rows for %q = %+v, record = %+v", resolved, rows, record)
			}
			return resolved
		}
		wantA := startIn(a, "original directory")
		if err := os.Rename(a, b); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(a, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(a, "marker"), []byte("replacement directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		wantB := startIn(b, "original directory")
		if !slices.Equal(opens, []string{wantA, wantB}) {
			t.Fatalf("Engine factory paths = %v, want %q and %q", opens, wantA, wantB)
		}
		d := time.Now().Add(3 * time.Second)
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		if len(closed) != 2 {
			t.Fatalf("closed %d Engines, want 2", len(closed))
		}
		seen := map[string]time.Time{}
		for range 2 {
			got := <-closed
			seen[got.path] = got.at
		}
		if seen[wantA] != d || seen[wantB] != d {
			t.Fatalf("Engine close deadlines = %v, want %v for both", seen, d)
		}
	})
}

func TestContinuationRejectsRecreatedWorkspace(t *testing.T) {
	config, parent := t.TempDir(), t.TempDir()
	a, b := filepath.Join(parent, "a"), filepath.Join(parent, "b")
	if err := os.Mkdir(a, 0o700); err != nil {
		t.Fatal(err)
	}
	path, _, workspaceID, err := resolveWorkspace(a)
	if err != nil {
		t.Fatal(err)
	}
	writeCoreConfig(t, config, "http://127.0.0.1")
	log, err := session.OpenTreeLog(config)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var opens, executions atomic.Int32
		factory := func(_ context.Context, _, dir string, options agent.OpenOptions) (workspaceEngine, error) {
			opens.Add(1)
			store, err := session.Open(options.SessionDir)
			if err != nil {
				return nil, err
			}
			return &testEngine{dir: dir, store: store, run: func(context.Context, driver.TurnRequest, driver.TurnOptions) (string, error) {
				executions.Add(1)
				return "", nil
			}}, nil
		}
		first := startTestCore(t, config, newTestListener(), log, factory)
		start, err := first.StartTurn(localipc.StartTurnParams{Workspace: a, Input: "original"})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		requireStatus(t, first, localipc.RunParams{TreeID: start.TreeID, RunID: start.RunID}, completed)
		rows := readTree(t, log, start.TreeID)
		var record startRecord
		if len(rows) != 3 || json.Unmarshal(rows[0].Payload, &record) != nil || record.Workspace != path || record.WorkspaceID != workspaceID {
			t.Fatalf("persisted workspace binding = %+v, rows = %+v", record, rows)
		}
		if err := os.Rename(a, b); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(a, 0o700); err != nil {
			t.Fatal(err)
		}

		reject := func(c *Core) {
			t.Helper()
			for _, dir := range []string{a, b} {
				result, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, SessionID: &start.TreeID, Input: "resume"})
				requireCode(t, err, errWorkspaceMismatch)
				if result != (localipc.StartTurnResult{}) {
					t.Fatalf("generation %s resumed the original session in %q: %+v", c.InstanceID(), dir, result)
				}
			}
			synctest.Wait()
			if got := readTree(t, log, start.TreeID); len(got) != len(rows) || opens.Load() != 1 || executions.Load() != 1 {
				t.Fatalf("generation %s advanced the old tree: rows=%d opens=%d runs=%d", c.InstanceID(), len(got), opens.Load(), executions.Load())
			}
		}
		reject(first)
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		reject(startTestCore(t, config, newTestListener(), log, factory))
	})
}

func TestWorkspaceDiscardsFactoryResultAfterRename(t *testing.T) {
	config, parent := t.TempDir(), t.TempDir()
	a, b := filepath.Join(parent, "a"), filepath.Join(parent, "b")
	makeWorkspace := func(path, marker string) {
		t.Helper()
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "marker"), []byte(marker), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	makeWorkspace(a, "original")
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		var opens atomic.Int32
		reclaimed := make(chan time.Time, 1)
		type execution struct {
			tree, marker string
			err          error
		}
		runs := make(chan execution, 4)
		c := startTestCore(t, config, newTestListener(), session.NewMemoryTreeLog(), func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			e := &testEngine{dir: dir, store: session.NewMemory()}
			if opens.Add(1) == 1 {
				close(entered)
				<-release
				e.close = func(deadline time.Time) error {
					reclaimed <- deadline
					return e.store.Close()
				}
			}
			e.run = func(_ context.Context, req driver.TurnRequest, _ driver.TurnOptions) (string, error) {
				data, err := os.ReadFile(filepath.Join(dir, "marker"))
				runs <- execution{tree: req.SessionID, marker: string(data), err: err}
				return "", err
			}
			return e, nil
		})
		type response struct {
			start localipc.StartTurnResult
			err   error
		}
		startIn := func(dir string) response {
			got, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "read marker"})
			return response{got, err}
		}
		first, moved := make(chan response, 1), make(chan response, 1)
		go func() { first <- startIn(a) }()
		<-entered
		if err := os.Rename(a, b); err != nil {
			t.Fatal(err)
		}
		makeWorkspace(a, "replacement")
		go func() { moved <- startIn(b) }()
		synctest.Wait()
		if opens.Load() != 1 || len(moved) != 0 {
			t.Fatal("renamed directory did not wait for the original assembly")
		}
		replacement := startIn(a)
		if replacement.err != nil {
			t.Fatal(replacement.err)
		}
		deadline := time.Now().Add(closeGrace)
		unblock()
		if got := <-first; !errors.Is(got.err, errInvalidWorkspace) || got.start != (localipc.StartTurnResult{}) {
			t.Fatalf("assembly for the replaced path = %+v", got)
		}
		select {
		case got := <-reclaimed:
			if got != deadline {
				t.Fatalf("discarded Engine deadline = %v, want %v", got, deadline)
			}
		default:
			t.Fatal("discarded Engine was still open when the request returned")
		}
		relocated := <-moved
		if relocated.err != nil {
			t.Fatal(relocated.err)
		}
		synctest.Wait()
		if opens.Load() != 3 || len(runs) != 2 || len(c.workspaces) != 2 {
			t.Fatalf("factory calls=%d, Driver calls=%d, cache entries=%d", opens.Load(), len(runs), len(c.workspaces))
		}
		want := map[string]string{replacement.start.TreeID: "replacement", relocated.start.TreeID: "original"}
		for range 2 {
			got := <-runs
			if got.err != nil || got.marker != want[got.tree] {
				t.Fatalf("Driver read from a wrong directory: %+v", got)
			}
			delete(want, got.tree)
		}
	})
}

func TestCoreBindsLiteralConfigDirectory(t *testing.T) {
	const key = "STARSCODE_TEST_CORE_LITERAL_CONFIG"
	for _, sibling := range []string{"with_plain_sibling", "literal_only"} {
		t.Run(sibling, func(t *testing.T) {
			t.Setenv(key, "")
			parent := t.TempDir()
			literalDir := func(name string) string {
				t.Helper()
				path := filepath.Join(parent, name)
				if runtime.GOOS == "windows" {
					path = `\\?\` + path
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.RemoveAll(path); err != nil {
						t.Error(err)
					}
				})
				return path
			}
			writeConfig := func(dir, host, env string) {
				t.Helper()
				writeSelectionConfig(t, dir, fmt.Sprintf(`{"model":"test/model","provider":{"test":{"protocol":"openai-chat",
					"options":{"baseURL":%q,"apiKey":"{env:%s}"},"models":{"model":{}}}},
					"chat":{"skills":{"enabled":false},"task":{"enabled":false},"web":{"enabled":false},"compaction":{"enabled":false}},
					"mcp":{"enabled":false}}`, host, key))
				if err := os.WriteFile(filepath.Join(dir, providerconfig.EnvFilename), []byte(key+"="+env+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			plain := filepath.Join(parent, "cfg")
			if sibling == "with_plain_sibling" {
				writeConfig(literalDir("cfg"), "http://127.0.0.1:1", "plain")
			}
			literal := literalDir("cfg ")
			writeConfig(literal, "http://127.0.0.1:2", "literal")
			workspace := literalDir("work ")
			synctest.Test(t, func(t *testing.T) {
				var opened *agent.Engine
				c := startTestCore(t, literal, newTestListener(), nil, func(ctx context.Context, config, dir string, options agent.OpenOptions) (workspaceEngine, error) {
					var err error
					opened, err = agent.Open(ctx, config, dir, options)
					return quietEngine{opened}, err
				})
				info, configID, err := directoryInfo(literal)
				if err != nil {
					t.Fatal(err)
				}
				if !workspaceMatches(c.Endpoint().ConfigDir(), info, configID) {
					t.Fatalf("Core resolved %q away from %q", c.Endpoint().ConfigDir(), literal)
				}
				got, err := c.StartTurn(localipc.StartTurnParams{Workspace: workspace, Input: "open"})
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				requireStatus(t, c, localipc.RunParams{TreeID: got.TreeID, RunID: got.RunID}, completed)
				wantWorkspace, _, _, err := resolveWorkspace(workspace)
				if err != nil {
					t.Fatal(err)
				}
				if opened == nil || opened.ConfigDir != c.Endpoint().ConfigDir() || opened.Workspace != wantWorkspace || os.Getenv(key) != "" {
					t.Fatalf("Engine literal directory binding failed, env=%q", os.Getenv(key))
				}
				resolved, err := c.snapshot.Resolve(c.snapshot.Main)
				if err != nil || resolved.BaseURL != "http://127.0.0.1:2" || resolved.APIKey != "literal" {
					t.Fatalf("Core resolved provider = %+v, %v", resolved, err)
				}
				item, err := opened.GetSession(t.Context(), got.TreeID)
				if err != nil || item.Workspace != wantWorkspace {
					t.Fatalf("Native session workspace = %q, %v", item.Workspace, err)
				}
				boundary := filepath.Join(literal, "platform", "v2", "trees", got.TreeID, "commit.json")
				if _, err := os.Stat(boundary); err != nil {
					t.Fatalf("literal tree log: %v", err)
				}
				if _, err := os.Stat(filepath.Join(plain, "platform")); !os.IsNotExist(err) {
					t.Fatalf("tree log accessed the plain sibling: %v", err)
				}
			})
		})
	}
}

func TestWorkspaceRejectsInvalidCredentialsAndDoesNotWriteTemplates(t *testing.T) {
	dir, config := t.TempDir(), t.TempDir()
	raw := []byte(`{"model":"test/model","provider":{"test":{"protocol":"openai-chat",
		"options":{"apiKey":"{file:missing-key}","baseURL":"http://127.0.0.1"},"models":{"model":{}}}}}`)
	path := filepath.Join(config, providerconfig.Filename)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	c := startTestCore(t, config, newTestListener(), session.NewMemoryTreeLog(), func(ctx context.Context, config, dir string, options agent.OpenOptions) (workspaceEngine, error) {
		calls.Add(1)
		return memoryFactory(ctx, config, dir, options)
	})
	params := localipc.StartTurnParams{Workspace: dir, Input: "hello"}
	_, err := c.StartTurn(params)
	requireCode(t, err, "config_error")
	entries, err := os.ReadDir(config)
	if err != nil || len(entries) != 1 || entries[0].Name() != providerconfig.Filename || calls.Load() != 0 {
		t.Fatalf("invalid credentials touched config or opened an Engine: %v, %v, %d", entries, err, calls.Load())
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("config bytes changed: %q, %v", got, err)
	}
	writeCoreConfig(t, config, "http://127.0.0.1")
	if _, err := c.StartTurn(params); err != nil || calls.Load() != 1 {
		t.Fatalf("fixed configuration did not allow retry: %v, opens=%d", err, calls.Load())
	}
}

func TestLateWorkspaceFactoryResultIsClosed(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		l := newTestListener()
		entered, release := make(chan struct{}), make(chan struct{})
		reclaimed := make(chan time.Time, 1)
		c := startTestCore(t, config, l, session.NewMemoryTreeLog(), func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			close(entered)
			<-release
			return &testEngine{dir: dir, store: session.NewMemory(), close: func(d time.Time) error {
				reclaimed <- d
				return nil
			}}, nil
		})
		result := make(chan error, 1)
		go func() {
			_, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "open"})
			result <- err
		}()
		<-entered
		time.Sleep(wantIdle + time.Second)
		requireServing(t, c)
		deadline := time.Now().Add(closeGrace)
		closed := make(chan error, 1)
		go func() { closed <- c.Close() }()
		<-l.closed
		if err := <-closed; !errors.Is(err, context.DeadlineExceeded) || time.Now() != deadline {
			t.Fatalf("blocked assembly Close = %v at %v", err, time.Now())
		}
		close(release)
		requireCode(t, <-result, errClosing)
		if got := <-reclaimed; got != deadline || len(c.workspaces) != 0 {
			t.Fatalf("late Engine close deadline = %v, cached=%d", got, len(c.workspaces))
		}
	})
}
