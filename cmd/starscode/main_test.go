package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/core"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestTUIRejectsNonTerminalBeforePreparingConfig(t *testing.T) {
	for _, args := range [][]string{nil, {"tui"}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "uninitialized")
			t.Setenv("STARSCODE_HOME", home)
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			err = run(t.Context(), args, writer, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "TUI requires an interactive terminal; use starscode run for scripts") {
				t.Fatalf("%v error = %v", args, err)
			}
			if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("TUI touched the config directory: %v", err)
			}
		})
	}
}

func TestTUIRejectsEitherNonTerminalStream(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	for _, test := range []struct {
		name     string
		terminal *os.File
	}{
		{"non-terminal stdin", writer},
		{"non-terminal stdout", os.Stdin},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "uninitialized")
			t.Setenv("STARSCODE_HOME", home)
			err := runTUI(t.Context(), nil, writer, io.Discard, func(file *os.File) bool {
				return file == test.terminal
			}, rejectPersistentCoreCalls(t), nil)
			if err == nil || err.Error() != "TUI requires an interactive terminal; use starscode run for scripts" {
				t.Fatalf("TUI error = %v", err)
			}
			if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("TUI touched the config directory: %v", err)
			}
		})
	}
}

func TestRunAgentRejectsInvalidFlagsBeforePreparingConfig(t *testing.T) {
	const ephemeralConflict = "--ephemeral cannot be used with --session or --continue"
	const emptyID = "--session requires a non-empty session ID"
	const flagID = "--session requires a session ID, not a flag"
	const badMode = "mode must be plan or agent"
	const badModel = "model must use provider/model format"
	const v2ID = "--session requires a v2 tree ID (32 lowercase hexadecimal characters)"
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"run", "--ephemeral", "--session", fixtureTree, "objective"}, ephemeralConflict},
		{[]string{"run", "--ephemeral", "--continue", "objective"}, ephemeralConflict},
		{[]string{"tui", "--ephemeral", "--session", fixtureTree}, ephemeralConflict},
		{[]string{"--ephemeral", "--continue"}, ephemeralConflict},
		{[]string{"run", "--continue", "--session", fixtureTree, "objective"}, "use only one of --session and --continue"},
		{[]string{"run", "--session", "saved", "objective"}, v2ID},
		{[]string{"run", "--session", strings.ToUpper(fixtureTree), "objective"}, v2ID},
		{[]string{"run", "--session", " " + fixtureTree, "objective"}, v2ID},
		{[]string{"run", "--ephemeral", "--session=", "objective"}, emptyID},
		{[]string{"run", "--continue", "--session=", "objective"}, emptyID},
		{[]string{"run", "--session=", "objective"}, emptyID},
		{[]string{"run", "--session", " \t", "objective"}, emptyID},
		{[]string{"run", "--session", "--ephemeral", "objective"}, flagID},
		{[]string{"run", "--session", "--continue", "objective"}, flagID},
		{[]string{"run", "--session", "--ephemeral", "--session=saved", "objective"}, flagID},
		{[]string{"run", "--session=", "--session=saved", "objective"}, emptyID},
		{[]string{"run", "--mode", "--ephemeral", "--mode=agent", "objective"}, badMode},
		{[]string{"run", "--mode=", "--mode=agent", "objective"}, badMode},
		{[]string{"run", "--model", "--ephemeral", "--model=openai/gpt-5", "objective"}, badModel},
		{[]string{"run", "--model", "-bad/model", "objective"}, badModel},
		{[]string{"run", "--model", "invalid-without-slash", "objective"}, badModel},
		{[]string{"run", "--model", "openai/", "objective"}, badModel},
		{[]string{"run", "--model", "/gpt-5", "objective"}, badModel},
		{[]string{"run", "--model=", "objective"}, badModel},
		{[]string{"run", "--driver", "unsupported", "objective"}, "driver must be native, codex, claude or acp"},
		{[]string{"tui", "--driver", "native"}, "flag provided but not defined: -driver"},
		{[]string{"run", "--mode", "plan", " \t"}, "usage: starscode run [flags] objective"},
		{[]string{"tui", "--", "-objective"}, "usage: starscode tui [flags]\nUse starscode run for a command-line objective"},
	} {
		t.Run(fmt.Sprintf("%q", test.args), func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "uninitialized")
			t.Setenv("STARSCODE_HOME", home)
			err := run(t.Context(), test.args, io.Discard, io.Discard)
			if err == nil || err.Error() != test.want {
				t.Fatalf("%v error = %v, want %q", test.args, err, test.want)
			}
			if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid flags touched the config directory: %v", err)
			}
		})
	}
}

func TestParseAgentOptions(t *testing.T) {
	for _, test := range []struct {
		name    string
		command string
		args    []string
		want    agentRunOptions
	}{
		{
			name: "inherit saved mode",
			args: []string{"--session", fixtureTree, "objective"},
			want: agentRunOptions{mode: session.Agent, sessionID: fixtureTree, objective: "objective"},
		},
		{
			name: "explicit default mode overrides saved mode",
			args: []string{"--mode", "agent", "--session", fixtureTree, "objective"},
			want: agentRunOptions{mode: session.Agent, explicitMode: true, sessionID: fixtureTree, objective: "objective"},
		},
		{
			name: "repeated strings use the last value",
			args: []string{"--mode", "plan", "--mode", "agent", "--session", fixtureTree, "--session", fixtureRun, "--model", "a/b", "--model", " c/d/e ", "objective"},
			want: agentRunOptions{mode: session.Agent, explicitMode: true, sessionID: fixtureRun, modelRef: "c/d/e", objective: "objective"},
		},
		{
			name:    "TUI clears model override",
			command: "tui",
			args:    []string{"--model", "a/b", "--model="},
			want:    agentRunOptions{mode: session.Agent},
		},
		{
			name: "false ephemeral allows a saved session",
			args: []string{"--ephemeral", "--ephemeral=false", "--session", fixtureTree, "objective"},
			want: agentRunOptions{mode: session.Agent, sessionID: fixtureTree, objective: "objective"},
		},
		{
			name: "dash-prefixed objective after delimiter",
			args: []string{"--", "-objective", "--ephemeral"},
			want: agentRunOptions{mode: session.Agent, objective: "-objective --ephemeral"},
		},
		{
			name: "flags after the objective remain positional",
			args: []string{"objective", "--ephemeral"},
			want: agentRunOptions{mode: session.Agent, objective: "objective --ephemeral"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := test.command
			if command == "" {
				command = "run"
			}
			got, err := parseAgentOptions(command, test.args, io.Discard)
			if err != nil || got != test.want {
				t.Fatalf("parseAgentOptions(%q) = %+v, %v; want %+v", test.args, got, err, test.want)
			}
		})
	}
}

func TestWithTUILoggingRestoresLoggers(t *testing.T) {
	for _, ephemeral := range []bool{false, true} {
		t.Run(fmt.Sprintf("ephemeral=%t", ephemeral), func(t *testing.T) {
			t.Setenv("TEA_TRACE", "")
			t.Setenv("TEA_DEBUG", "")
			dir := t.TempDir()
			previous := slog.Default()
			previousOutput, previousFlags := log.Writer(), log.Flags()
			t.Cleanup(func() {
				slog.SetDefault(previous)
				log.SetOutput(previousOutput)
				log.SetFlags(previousFlags)
			})
			var output bytes.Buffer
			flags := log.Ldate | log.Lshortfile
			log.SetOutput(&output)
			log.SetFlags(flags)
			stopped := errors.New("TUI stopped")
			err := withTUILogging(dir, ephemeral, func() error {
				log.Print("standard TUI log")
				slog.Info("structured TUI log")
				return stopped
			})
			if !errors.Is(err, stopped) {
				t.Fatalf("TUI error = %v", err)
			}
			if slog.Default() != previous || log.Writer() != &output || log.Flags() != flags {
				t.Fatalf("loggers were not restored: slog = %p, writer = %T, flags = %d", slog.Default(), log.Writer(), log.Flags())
			}
			if output.Len() != 0 {
				t.Fatalf("previous logger received TUI logs: %q", &output)
			}
			path := filepath.Join(dir, "starscode.log")
			if ephemeral {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("ephemeral TUI touched starscode.log: %v", err)
				}
			} else {
				contents, err := os.ReadFile(path)
				if err != nil || !bytes.Contains(contents, []byte("standard TUI log")) || !bytes.Contains(contents, []byte("structured TUI log")) {
					t.Fatalf("reading TUI log: %q, %v", contents, err)
				}
			}
		})
	}
}

func TestWithTUILoggingTeaDiagnosticsLifetime(t *testing.T) {
	keys := []string{"TEA_TRACE", "TEA_DEBUG"}
	values := map[string]string{"TEA_TRACE": "trace.log", "TEA_DEBUG": "true"}
	for _, test := range []struct {
		name      string
		ephemeral bool
		values    map[string]string
	}{
		{"ephemeral with both set", true, values},
		{"ephemeral with empty and unset", true, map[string]string{"TEA_TRACE": ""}},
		{"persistent with both set", false, values},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, key := range keys {
				value, exists := test.values[key]
				t.Setenv(key, value)
				if !exists {
					if err := os.Unsetenv(key); err != nil {
						t.Fatal(err)
					}
				}
			}
			err := withTUILogging(t.TempDir(), test.ephemeral, func() error {
				for _, key := range keys {
					want, wantExists := test.values[key]
					if test.ephemeral {
						want, wantExists = "", false
					}
					if got, exists := os.LookupEnv(key); got != want || exists != wantExists {
						t.Errorf("%s during TUI = %q, %t; want %q, %t", key, got, exists, want, wantExists)
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range keys {
				want, wantExists := test.values[key]
				if test.ephemeral {
					want, wantExists = "", false
				}
				if got, exists := os.LookupEnv(key); got != want || exists != wantExists {
					t.Errorf("%s after TUI = %q, %t; want %q, %t", key, got, exists, want, wantExists)
				}
			}
		})
	}
}

func TestRunRequiresExistingConfig(t *testing.T) {
	for _, args := range [][]string{
		{"run", "objective"}, {"run", "--ephemeral", "objective"},
		{"attach", fixtureTree, fixtureRun}, {"cancel", fixtureTree, fixtureRun},
	} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "uninitialized")
			t.Setenv("STARSCODE_HOME", home)
			err := run(t.Context(), args, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "starscode config validate") ||
				(!strings.Contains(err.Error(), home) && !strings.Contains(err.Error(), fmt.Sprintf("%q", home))) {
				t.Fatalf("missing config error = %v", err)
			}
			if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("run touched the missing config directory: %v", err)
			}
		})
	}
}

func TestRunEphemeralWithReadOnlyConfig(t *testing.T) {
	home, workspace := configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected provider request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"temporary answer"}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`)
	})
	path := filepath.Join(home, "agent.json")
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	persistent := startPersistentRunTestCore(t, home)
	var out, errOut bytes.Buffer
	if err := runTurnCommand(t.Context(), "run", []string{"--ephemeral", "--mode", "plan", "objective"}, &out, &errOut, rejectPersistentCoreCalls(t).open); err != nil {
		t.Fatalf("run = %v, stderr = %q", err, errOut.String())
	}
	if out.String() != "temporary answer\n" {
		t.Fatalf("stdout = %q", out.String())
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "agent.json" {
		t.Fatalf("ephemeral run changed the config directory: %v", entries)
	}
	if contents, err := os.ReadFile(path); err != nil || !bytes.Equal(contents, config) {
		t.Fatalf("reading original config after run: %q, %v", contents, err)
	}
	id := runReceipt(t, errOut.String())
	if _, err := persistent.Status(id); err == nil || !strings.Contains(err.Error(), "not_found") {
		t.Fatalf("persistent Core recognized the ephemeral turn: %v", err)
	}
	if entries, err := os.ReadDir(workspace); err != nil || len(entries) != 0 {
		t.Fatalf("ephemeral run changed the workspace: %v, %v", entries, err)
	}
}

func TestRunTurnOutputAndResume(t *testing.T) {
	var calls atomic.Int32
	home, workspace := configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Model != "saved" {
			t.Errorf("provider request = %+v, %v", request, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch step := calls.Add(1); step {
		case 1, 5:
			writeRunTestStream(w, `{"content":"root starts ","tool_calls":[{"index":0,"id":"child","function":{"name":"task","arguments":"{\"prompt\":\"inspect\"}"}}]}`, "tool_calls")
		case 2, 6:
			writeRunTestStream(w, `{"content":"child starts ","tool_calls":[{"index":0,"id":"write","function":{"name":"write","arguments":"{\"path\":\"denied.txt\",\"content\":\"denied\"}"}}]}`, "tool_calls")
		case 3, 7:
			writeRunTestStream(w, `{"content":"child response"}`, "stop")
		case 4, 8:
			writeRunTestStream(w, `{"content":"root finishes"}`, "stop")
		default:
			t.Errorf("unexpected provider call %d", step)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	startPersistentRunTestCore(t, home)
	skill := filepath.Join(workspace, ".starscode", "skills", "invalid", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skill), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skill, []byte("missing header\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	skillPath, err := filepath.EvalSymlinks(skill)
	if err != nil {
		t.Fatal(err)
	}
	info := "Skill skipped: " + skillPath + ": invalid skill: missing frontmatter"

	var out, errOut bytes.Buffer
	ctx := t.Context()
	if err := run(ctx, []string{"run", "--json", "--mode", "plan", "--model", "test/saved", "first objective"}, &out, &errOut); err != nil {
		t.Fatalf("JSON turn = %v, stderr = %q", err, errOut.String())
	}
	events := readRunJSONLines(t, out.String())
	const taskStart = 6
	if len(events) <= taskStart {
		t.Fatalf("JSON turn output ended before task_start: %s", out.String())
	}
	id, _ := events[0]["id"].(string)
	first := runReceipt(t, errOut.String())
	childID, _ := events[taskStart]["task_id"].(string)
	if id != first.TreeID || childID == "" || id == childID {
		t.Fatalf("session ID = %q, child task ID = %q", id, childID)
	}
	usage := map[string]any{
		"input_tokens": float64(5), "output_tokens": float64(3), "total_tokens": float64(10),
		"cache_read_tokens": float64(2), "cost": map[string]any{"currency": "", "micros": float64(0)},
	}
	wantEvents := []map[string]any{
		{"type": "session", "id": id},
		{"type": "info", "text": info},
		{"type": "delta", "text": "root starts "},
		{"type": "usage", "usage": usage},
		{"type": "assistant_end"},
		{"type": "tool_start", "tool": "task", "text": `{"prompt":"inspect"}`},
		{"type": "task_start", "task_id": childID, "text": "general"},
		{"type": "info", "task_id": childID, "text": info},
		{"type": "delta", "task_id": childID, "text": "child starts "},
		{"type": "usage", "task_id": childID, "usage": usage},
		{"type": "assistant_end", "task_id": childID},
		{"type": "tool_start", "task_id": childID, "tool": "write", "text": `{"path":"denied.txt","content":"denied"}`},
		{"type": "tool_end", "task_id": childID, "tool": "write", "text": `{"error":"write is unavailable in plan mode"}`},
		{"type": "delta", "task_id": childID, "text": "child response"},
		{"type": "usage", "task_id": childID, "usage": usage},
		{"type": "assistant_end", "task_id": childID},
		{"type": "task_end", "task_id": childID, "text": "completed", "state": "completed"},
		{"type": "tool_end", "tool": "task", "text": fmt.Sprintf(`{"result":"child response","task_id":%q}`, childID)},
		{"type": "delta", "text": "root finishes"},
		{"type": "usage", "usage": usage},
		{"type": "assistant_end"},
		{"type": "done", "session_id": id},
	}
	if len(events) != len(wantEvents) {
		t.Fatalf("JSON turn output has %d lines, want %d: %s", len(events), len(wantEvents), out.String())
	}
	for i, want := range wantEvents {
		if !reflect.DeepEqual(events[i], want) {
			t.Fatalf("JSON output line %d = %#v, want %#v", i+1, events[i], want)
		}
	}

	out.Reset()
	errOut.Reset()
	if err := run(ctx, []string{"run", "--continue", "second objective"}, &out, &errOut); err != nil || out.String() != "root starts root finishes\n" {
		t.Fatalf("resumed text turn = %v, stdout = %q, stderr = %q", err, out.String(), errOut.String())
	}
	second := runReceipt(t, errOut.String())
	if second.TreeID != first.TreeID || second.RunID == first.RunID {
		t.Fatalf("second turn = %+v, first turn = %+v", second, first)
	}
	_, diagnostics, _ := strings.Cut(errOut.String(), "\n")
	if want := info + "\n[task]\n" + info + "\n[write]\n"; diagnostics != want {
		t.Fatalf("text stderr = %q, want %q", errOut.String(), want)
	}
	if count := calls.Load(); count != 8 {
		t.Fatalf("two turns made %d requests, want 8", count)
	}
	if _, err := os.Stat(filepath.Join(workspace, "denied.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child plan write reached the filesystem: %v", err)
	}
	store, err := session.Open(filepath.Join(home, "platform", "v2", "native-sessions"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	items, err := store.List(ctx, workspace)
	if err != nil || len(items) != 1 || items[0].ID != id || items[0].Mode != session.Plan || items[0].Model != "test/saved" {
		t.Fatalf("sessions after resume = %+v, %v", items, err)
	}
	records, err := store.Records(ctx, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	var objectives []string
	for _, record := range records {
		if record.Message.Role == "user" {
			objectives = append(objectives, record.Message.Content)
		}
	}
	if !reflect.DeepEqual(objectives, []string{"first objective", "second objective"}) {
		t.Fatalf("saved user inputs = %q", objectives)
	}
	if _, err := os.Stat(filepath.Join(home, "sessions")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("CLI touched the old Store: %v", err)
	}
}

func TestRunTurnJSONReportsProviderFailure(t *testing.T) {
	const message = "fixture rejected input"
	configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"error":{"message":%q}}`, message)
	})
	var out bytes.Buffer
	err := run(t.Context(), []string{"run", "--json", "--ephemeral", "objective"}, &out, io.Discard)
	const wantError = "turn failed (Core supplied no error details)"
	if err == nil || err.Error() != wantError {
		t.Fatalf("run error = %v, want %q", err, wantError)
	}
	events := readRunJSONLines(t, out.String())
	if len(events) != 2 {
		t.Fatalf("failed JSON turn has %d lines, want 2: %s", len(events), out.String())
	}
	id, _ := events[0]["id"].(string)
	want := []map[string]any{
		{"type": "session", "id": id},
		{"type": "done", "session_id": id, "error": wantError},
	}
	if id == "" || !reflect.DeepEqual(events, want) {
		t.Fatalf("failed JSON turn output = %s, want %#v", out.String(), want)
	}
}

func readRunJSONLines(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	events := make([]map[string]any, len(lines))
	for i, line := range lines {
		if err := json.Unmarshal([]byte(line), &events[i]); err != nil {
			t.Fatalf("JSON output line %d = %q, %v", i+1, line, err)
		}
	}
	return events
}

func configureRunTestProvider(t *testing.T, handler http.HandlerFunc) (home, workspace string) {
	t.Helper()
	home, workspace = t.TempDir(), t.TempDir()
	t.Setenv("STARSCODE_HOME", home)
	t.Chdir(workspace)
	listener := &runProviderListener{connections: make(chan net.Conn), done: make(chan struct{})}
	server := &http.Server{Handler: handler}
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		_ = server.Serve(listener)
	}()
	previous := http.DefaultTransport
	transport := previous.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = listener.dial
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = previous
		_ = server.Close()
		<-serverDone
	})
	const config = `{"model":"test/default","provider":{"test":{"options":{"baseURL":"http://fixture.invalid/v1"}}},"chat":{"web":{"enabled":false}},"mcp":{"enabled":false}}`
	if err := os.WriteFile(filepath.Join(home, "agent.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return home, workspace
}

type runProviderListener struct {
	connections chan net.Conn
	done        chan struct{}
}

func (l *runProviderListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.connections:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *runProviderListener) Close() error {
	close(l.done)
	return nil
}

func (l *runProviderListener) Addr() net.Addr { return &net.UnixAddr{Name: "fixture", Net: "unix"} }

func (l *runProviderListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	server, client := net.Pipe()
	select {
	case l.connections <- server:
		return client, nil
	case <-ctx.Done():
		_ = server.Close()
		_ = client.Close()
		return nil, ctx.Err()
	case <-l.done:
		_ = server.Close()
		_ = client.Close()
		return nil, net.ErrClosed
	}
}

func startPersistentRunTestCore(t *testing.T, home string) *core.Core {
	t.Helper()
	server, err := core.Start(t.Context(), home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
	return server
}

func writeRunTestStream(w http.ResponseWriter, delta, finish string) {
	const usage = `{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10,"prompt_tokens_details":{"cached_tokens":2}}`
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":%q}],\"usage\":%s}\n\ndata: [DONE]\n\n", delta, finish, usage)
}

type failingRunWriter struct {
	allow int
	calls int
	err   error
}

func (w *failingRunWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls > w.allow {
		return 0, w.err
	}
	return len(p), nil
}

func TestConfigValidateSkipsSessionStore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("STARSCODE_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "agent.json"), []byte(`{"model":"test/model","provider":{"test":{"options":{"baseURL":"http://127.0.0.1"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "sessions"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if err := run(t.Context(), []string{"config", "validate"}, &out, &errOut); err != nil || out.String() != "configuration valid for enabled features\n" || errOut.Len() != 0 {
		t.Fatalf("config validate = %q, %q, %v", out.String(), errOut.String(), err)
	}
}

func TestOfflineSessionCommands(t *testing.T) {
	home := filepath.Join(t.TempDir(), "uninitialized")
	t.Setenv("STARSCODE_HOME", home)
	ctx := t.Context()
	warning := "warning: \"starscode db check\" is deprecated; use \"starscode sessions check\"\n"
	for _, test := range []struct {
		args   []string
		stdout string
		stderr string
	}{
		{[]string{"sessions"}, "[]\n", ""},
		{[]string{"sessions", "check"}, "sessions OK\n", ""},
		{[]string{"db", "check"}, "sessions OK\n", warning},
	} {
		var out, errOut bytes.Buffer
		err := run(ctx, test.args, &out, &errOut)
		if err != nil || out.String() != test.stdout || errOut.String() != test.stderr {
			t.Fatalf("%v = %q, %q, %v", test.args, out.String(), errOut.String(), err)
		}
	}

	var out, errOut bytes.Buffer
	if err := run(ctx, []string{"paths"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var paths map[string]string
	want := map[string]string{"config": home, "sessions": filepath.Join(home, "sessions"), "workspace": cwd}
	if err := json.Unmarshal(out.Bytes(), &paths); err != nil || !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %v, %v, want %v", paths, err, want)
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("offline commands touched the config directory: %v", err)
	}
}

func TestSessionsListIncludesCurrentWorkspaceRoots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("STARSCODE_HOME", home)
	ctx := t.Context()
	store, err := session.Open(filepath.Join(home, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	workspace, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, err := store.Create(ctx, session.Session{Workspace: workspace, Title: "current", Model: "test/model", Mode: session.Plan})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []session.Session{
		{Workspace: filepath.Join(home, "other")},
		{Workspace: workspace, ParentID: root.ID},
	} {
		if _, err := store.Create(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	var out, errOut bytes.Buffer
	if err := run(ctx, []string{"sessions"}, &out, &errOut); err != nil || errOut.Len() != 0 {
		t.Fatalf("sessions = %v, %q", err, errOut.String())
	}
	var items []session.Session
	if err := json.Unmarshal(out.Bytes(), &items); err != nil || !reflect.DeepEqual(items, []session.Session{root}) {
		t.Fatalf("sessions = %s, %v", out.String(), err)
	}
}
