package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/modelcatalog"
	"github.com/yyZe0122/starscode/v2/internal/tui"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestEphemeralTUIEnablesNativeQuestionsWithoutOpeningPersistentCore(t *testing.T) {
	const activeOutput = "active Native output"
	var expectAsk atomic.Bool
	expectAsk.Store(true)
	var answers atomic.Int32
	aborted := make(chan struct{})
	home, workspace := configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []providerapi.Message
			Tools    []struct{ Function struct{ Name string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) == 0 {
			t.Errorf("invalid Native request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		askTools := 0
		for _, tool := range body.Tools {
			if tool.Function.Name == "ask_user" {
				askTools++
			}
		}
		ask := expectAsk.Load()
		if ask && askTools != 1 || !ask && askTools != 0 {
			t.Errorf("ask_user registered %d times with TUI enabled = %t", askTools, ask)
		}
		var user string
		for _, msg := range slices.Backward(body.Messages) {
			if msg.Role == providerapi.RoleUser {
				user = msg.Content
				break
			}
		}
		if user == "hold active" {
			flushProviderDelta(w, activeOutput)
			<-r.Context().Done()
			close(aborted)
			return
		}
		last := body.Messages[len(body.Messages)-1]
		if ask && (user == "root" || user == "grandchild") {
			if last.Role != providerapi.RoleTool {
				writeTUIFixtureTool(w, "ask_user", "ask-"+user, fmt.Sprintf(`{"question":%q}`, user+" question"))
				return
			}
			if last.ToolCallID == "ask-"+user {
				if last.Content != "answer for "+user {
					t.Errorf("provider received %q for %s", last.Content, user)
				}
				answers.Add(1)
			}
		}
		switch {
		case user == "root" && last.ToolCallID != "branch-task":
			writeTUIFixtureTool(w, "task", "branch-task", `{"prompt":"branch"}`)
		case user == "branch" && last.Role != providerapi.RoleTool:
			writeTUIFixtureTool(w, "task", "grandchild-task", `{"prompt":"grandchild"}`)
		default:
			writeRunTestStream(w, `{"content":"done"}`, "stop")
		}
	})
	const config = `{"model":"test/default","provider":{"test":{"options":{"baseURL":"http://fixture.invalid/v1"}}},
		"chat":{"task":{"max_depth":3,"max_concurrency":2},"web":{"enabled":false},"compaction":{"enabled":false}},
		"mcp":{"enabled":false}}`
	path := filepath.Join(home, "agent.json")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(home, modelcatalog.CacheDirName)
	if err := os.Mkdir(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(cacheDir, modelcatalog.CacheFilename)
	if err := os.WriteFile(cache, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	persistent := startPersistentRunTestCore(t, home)
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TEA_TRACE", filepath.Join(workspace, "trace.log"))
	t.Setenv("TEA_DEBUG", "true")
	previous, prevLogOut, prevLogFlags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(prevLogOut)
		log.SetFlags(prevLogFlags)
	})
	var defaultLogs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&defaultLogs, nil)))

	checkFiles := func() {
		t.Helper()
		for dir, entries := range map[string][]string{home: {"agent.json", modelcatalog.CacheDirName}, cacheDir: {modelcatalog.CacheFilename}, workspace: nil} {
			files, err := os.ReadDir(dir)
			var names []string
			for _, file := range files {
				names = append(names, file.Name())
			}
			if err != nil || !slices.Equal(names, entries) {
				t.Fatalf("temporary execution changed %q: %v, %v", dir, names, err)
			}
		}
		for file, contents := range map[string]string{path: config, cache: "{"} {
			if got, err := os.ReadFile(file); err != nil || string(got) != contents {
				t.Fatalf("temporary execution modified %q: %v", file, err)
			}
		}
	}

	ctx := fixtureTurnContext(t)
	connector := rejectPersistentCoreCalls(t)
	reader, keyboard := fixtureTUIInput(t)
	terminal := &ephemeralTUITerminal{changed: make(chan struct{}, 1)}
	var diagnostics bytes.Buffer
	var tempClient *coreclient.Client
	render := func(ctx context.Context, cfg tui.CoreConfig) (tui.CoreExit, error) {
		if cfg.Persistent || cfg.Redial != nil || cfg.Workspace != workspace || cfg.Client.Negotiated().InstanceID == persistent.InstanceID() {
			return tui.CoreExit{}, fmt.Errorf("temporary TUI connected outside its in-memory Core: %+v", cfg)
		}
		for _, key := range []string{"TEA_TRACE", "TEA_DEBUG"} {
			if _, exists := os.LookupEnv(key); exists {
				return tui.CoreExit{}, fmt.Errorf("%s was present at TUI startup", key)
			}
		}
		tempClient = cfg.Client
		cfg.Input, cfg.Output = reader, terminal
		exit, err := tui.RunCore(ctx, cfg)
		if exit != (tui.CoreExit{}) {
			t.Errorf("temporary RunCore returned a takeover identity: %+v", exit)
		}
		return exit, err
	}
	done := make(chan error, 1)
	go func() {
		defer close(done)
		defer reader.Close()
		done <- fixtureTUICommand(ctx, []string{"tui", "--ephemeral"}, &diagnostics, connector, render)
	}()
	t.Cleanup(func() {
		_ = reader.Close()
		<-done
	})
	sendKeys := func(keys string) {
		t.Helper()
		if _, err := io.WriteString(keyboard, keys); err != nil {
			t.Fatalf("send TUI input %q: %v", keys, err)
		}
	}
	terminal.waitFor(t, ctx, done, ansi.SetModeAltScreenSaveCursor)
	// The input pipe supplies the terminal's character dimensions before typing.
	sendKeys(ansi.WindowOp(8, 24, 80) + "root\r")
	terminal.waitFor(t, ctx, done, "root question")
	sendKeys("answer for root\r")
	terminal.waitFor(t, ctx, done, "grandchild question")
	checkFiles()
	sendKeys("answer for grandchild\r")
	terminal.waitFor(t, ctx, done, "completed")

	list, err := tempClient.ListRoots(ctx, localipc.ListRootsParams{Workspace: workspace})
	if err != nil || len(list.Roots) != 1 {
		t.Fatalf("temporary TUI list = %+v, %v", list, err)
	}
	target := localipc.RootViewParams{Workspace: workspace, TreeID: list.Roots[0].RootID}
	finished, err := tempClient.RootView(ctx, target)
	if err != nil || finished.RootView.State != "completed" || len(finished.RootView.TreeState) != 3 || answers.Load() != 2 {
		t.Fatalf("temporary question round = %+v, %v, answers = %d", finished.RootView, err, answers.Load())
	}

	sendKeys("hold active\r")
	terminal.waitFor(t, ctx, done, activeOutput)
	view, err := tempClient.RootView(ctx, target)
	if err != nil || view.RootView.State != "running" || view.RootView.RunID == finished.RootView.RunID {
		t.Fatalf("temporary TUI did not reach a known active turn: %+v, %v", view.RootView, err)
	}
	active := localipc.RunParams{TreeID: view.RootView.TreeID, RunID: view.RootView.RunID}
	checkFiles()
	sendKeys("\x03")
	if err := waitForTurnExit(t, done); err != nil {
		t.Fatalf("temporary TUI exit: %v", err)
	}
	if screen := terminal.String(); !strings.Contains(screen, ansi.ResetModeAltScreenSaveCursor) {
		t.Fatalf("temporary TUI did not restore the alternate screen: %q", screen)
	}
	if diagnostics.Len() != 0 || defaultLogs.Len() != 0 || answers.Load() != 2 {
		t.Fatalf("temporary TUI diagnostics = %q, default logs = %q, answers = %d", &diagnostics, &defaultLogs, answers.Load())
	}
	select {
	case <-aborted:
	case <-ctx.Done():
		t.Fatal("Native request survived temporary TUI close")
	}
	if _, _, err := tempClient.Status(ctx, active); err == nil {
		t.Fatal("temporary TUI left the client open")
	}
	if _, err := persistent.Status(active); err == nil || err.Error() != "not_found" {
		t.Fatalf("persistent Core saw the temporary TUI turn: %v", err)
	}
	checkFiles()

	expectAsk.Store(false)
	var stdout bytes.Buffer
	if err := runTurnCommand(ctx, "run", []string{"--ephemeral", "root"}, &stdout, &diagnostics, connector.open); err != nil ||
		stdout.String() != "done\n" || answers.Load() != 2 {
		t.Fatalf("temporary CLI = %v, stdout = %q, diagnostics = %q, answers = %d", err, &stdout, &diagnostics, answers.Load())
	}
	if strings.Contains(diagnostics.String(), "starscode attach ") || strings.Contains(diagnostics.String(), "starscode cancel ") {
		t.Fatalf("temporary CLI returned takeover commands: %q", &diagnostics)
	}
	checkFiles()
}

func writeTUIFixtureTool(w http.ResponseWriter, name, id, args string) {
	delta := fmt.Sprintf(`{"tool_calls":[{"index":0,"id":%q,"function":{"name":%q,"arguments":%q}}]}`, id, name, args)
	writeRunTestStream(w, delta, "tool_calls")
}

type ephemeralTUITerminal struct {
	mu      sync.Mutex
	output  bytes.Buffer
	changed chan struct{}
}

func (o *ephemeralTUITerminal) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n, err := o.output.Write(p)
	select {
	case o.changed <- struct{}{}:
	default:
	}
	return n, err
}

func (o *ephemeralTUITerminal) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.output.String()
}

func (o *ephemeralTUITerminal) waitFor(t *testing.T, ctx context.Context, done <-chan error, want string) {
	t.Helper()
	for {
		output := o.String()
		if strings.Contains(output, want) || strings.Contains(ansi.Strip(output), want) {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("TUI exited while waiting for %q: %v\n%q", want, err, o.String())
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %q in TUI output: %q", want, o.String())
		case <-o.changed:
		}
	}
}
