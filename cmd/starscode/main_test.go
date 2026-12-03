package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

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
			err := runAgent(t.Context(), "tui", nil, writer, io.Discard, func(file *os.File) bool {
				return file == test.terminal
			})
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
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"run", "--ephemeral", "--session", "saved", "objective"}, ephemeralConflict},
		{[]string{"run", "--ephemeral", "--continue", "objective"}, ephemeralConflict},
		{[]string{"tui", "--ephemeral", "--session", "saved"}, ephemeralConflict},
		{[]string{"--ephemeral", "--continue"}, ephemeralConflict},
		{[]string{"run", "--continue", "--session", "saved", "objective"}, "use only one of --session and --continue"},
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
		{[]string{"run", "--mode", "plan", " \t"}, "usage: starscode run [flags] objective"},
		{[]string{"tui", "--", "-objective"}, "use starscode run for a command-line objective"},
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
		name string
		args []string
		want agentRunOptions
	}{
		{
			name: "inherit saved mode",
			args: []string{"--session", "saved", "objective"},
			want: agentRunOptions{mode: session.Agent, sessionID: "saved", objective: "objective"},
		},
		{
			name: "explicit default mode overrides saved mode",
			args: []string{"--mode", "agent", "--session", "saved", "objective"},
			want: agentRunOptions{mode: session.Agent, explicitMode: true, sessionID: "saved", objective: "objective"},
		},
		{
			name: "repeated strings use the last value",
			args: []string{"--mode", "plan", "--mode", "agent", "--session", "a", "--session", " b ", "--model", "a/b", "--model", " c/d/e ", "objective"},
			want: agentRunOptions{mode: session.Agent, explicitMode: true, sessionID: "b", modelRef: "c/d/e", objective: "objective"},
		},
		{
			name: "clear model override",
			args: []string{"--model", "a/b", "--model=", "objective"},
			want: agentRunOptions{mode: session.Agent, objective: "objective"},
		},
		{
			name: "false ephemeral allows a saved session",
			args: []string{"--ephemeral", "--ephemeral=false", "--session", "saved", "objective"},
			want: agentRunOptions{mode: session.Agent, sessionID: "saved", objective: "objective"},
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
			got, err := parseAgentOptions("run", test.args, io.Discard)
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

func TestRunEphemeralRequiresExistingConfig(t *testing.T) {
	home := filepath.Join(t.TempDir(), "uninitialized")
	t.Setenv("STARSCODE_HOME", home)
	err := run(t.Context(), []string{"run", "--ephemeral", "objective"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "provider config not found") || !strings.Contains(err.Error(), home) {
		t.Fatalf("missing config error = %v", err)
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ephemeral run touched the missing config directory: %v", err)
	}
}

func TestRunEphemeralWithReadOnlyConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("STARSCODE_HOME", home)
	t.Chdir(t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected provider request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"temporary answer"}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`)
	}))
	t.Cleanup(server.Close)
	config := fmt.Sprintf(`{"model":"test/model","provider":{"test":{"options":{"baseURL":%q}}}}`, server.URL+"/v1")
	path := filepath.Join(home, "agent.json")
	if err := os.WriteFile(path, []byte(config), 0o400); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if err := run(t.Context(), []string{"run", "--ephemeral", "--mode", "plan", "objective"}, &out, &errOut); err != nil {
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
	if contents, err := os.ReadFile(path); err != nil || string(contents) != config {
		t.Fatalf("reading original config after run: %q, %v", contents, err)
	}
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
