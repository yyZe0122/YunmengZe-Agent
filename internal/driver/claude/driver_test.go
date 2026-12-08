package claude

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
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

const (
	testModel    = "vendor/claude-sonnet"
	unknownUUID  = "57bf1070-5d1f-4536-8735-4b480c0d8304"
	wireSentinel = "fixture-protocol-secret-sentinel"
)

var fixtureRoot, fixtureBinary string

func TestMain(m *testing.M) { os.Exit(runFixtureTests(m)) }

func runFixtureTests(m *testing.M) (code int) {
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	root, err := os.MkdirTemp(home, "starscode-claude-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() {
		if err := os.RemoveAll(root); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}()
	fixtureRoot, err = pathsecurity.RealPath(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fixtureBinary = filepath.Join(fixtureRoot, executableName("claudefixture"))
	build := exec.Command("go", "build", "-o", fixtureBinary, "./testdata/claudefixture")
	build.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	if output, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build claudefixture: %v\n%s", err, output)
		return 1
	}
	return m.Run()
}

type fixture struct {
	configDir, workspace, authRoot string
	snapshot                       *providerconfig.Snapshot
	instance                       providerconfig.OfficialInstance
}

type fixtureEvent struct {
	Kind, Executable, Cwd, SessionID, Source   string
	PID                                        int
	Args, EnvKeys                              []string
	AuthRoot, Home, UserProfile, Lang          string
	Leaked, WorkspaceOnPath                    bool
	AppendSystemPrompt                         *string
	SystemPromptSnapshot                       *bool
	UUID, Role, Content, RequestSubtype        string
	RuleReceipt                                string
	ParentToolUseID                            json.RawMessage
	ClientComposed                             bool
	ResponseID, ResponseSubtype, ResponseError string
	Reply                                      json.RawMessage
	SDKMCPServers                              json.RawMessage
	MCPNonblocking                             string
}

func newFixture(t *testing.T, mode string) fixture {
	t.Helper()
	root, err := os.MkdirTemp(fixtureRoot, "case-")
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{configDir: filepath.Join(root, "config"), workspace: filepath.Join(root, "workspace")}
	f.authRoot = filepath.Join(f.configDir, "platform", "v2", "auth", ID, "work")
	for _, dir := range []string{f.configDir, f.workspace} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	config := fmt.Sprintf(`{"model":"work/%s","provider":{
		"work":{"driver":"claude","executable":%s,"env":{"LANG":"C"}},
		"sibling":{"driver":"claude","executable":%s,"env":{"LANG":"fixture-isolation-sentinel-sibling-locale"}},
		"other":{"driver":"codex","executable":%s}
	}}`, testModel, jsonString(fixtureBinary), jsonString(fixtureBinary), jsonString(fixtureBinary))
	writeTestFile(t, filepath.Join(f.configDir, providerconfig.Filename), []byte(config), 0o600)
	writeTestFile(t, filepath.Join(f.configDir, providerconfig.EnvFilename), []byte("ANTHROPIC_API_KEY=fixture-isolation-sentinel-env-file\n"), 0o600)
	f.snapshot, err = providerconfig.LoadSnapshot(f.configDir)
	if err != nil {
		t.Fatal(err)
	}
	f.instance, err = f.snapshot.OfficialInstance(ID, "work")
	if err != nil {
		t.Fatal(err)
	}
	f.setMode(t, mode)
	return f
}

func (f fixture) setMode(t *testing.T, mode string) {
	t.Helper()
	data, err := json.Marshal(map[string]string{"Mode": mode, "AuthRoot": f.authRoot})
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(f.workspace, "fixture-scenario.json"), data, 0o600)
}

func (f fixture) backend() Driver { return NewDriver(f.instance, f.configDir, false) }

func (f fixture) spec(ref string) driver.TurnSpec {
	return driver.TurnSpec{Workspace: f.workspace, ModelID: testModel, Selection: driver.Selection{
		Driver: ID, Provider: "work", Model: "work/" + testModel, Role: driver.RoleGeneral,
		RequestedMode: driver.Agent, Mode: driver.Agent, Permission: driver.MutatingEffects, BackendRef: ref,
	}}
}

func (f fixture) open(t *testing.T) *Handle {
	t.Helper()
	h, err := f.backend().Open(t.Context(), f.spec(""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	return h.(*Handle)
}

func (f fixture) events(t *testing.T) []fixtureEvent {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.workspace, "fixture-events.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var events []fixtureEvent
	for {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		if !complete {
			return events
		}
		var item fixtureEvent
		if err := json.Unmarshal(line, &item); err != nil {
			t.Fatalf("invalid fixture receipt: %v", err)
		}
		events = append(events, item)
		data = rest
	}
}

func (f fixture) checkStopped(t *testing.T, probes, sessions int) {
	t.Helper()
	for _, item := range f.events(t) {
		switch item.Kind {
		case "probe":
			probes--
		case "session":
			sessions--
		case "descendant":
		case "input:control_request", "input:control_response", "initialize", "callback_ack", "stdin_closed", "unknown_session", "write_blocked", "malformed_written":
			continue
		default:
			t.Errorf("unexpected fixture event %q", item.Kind)
			continue
		}
		gone, err := processExited(item.PID)
		if err != nil || !gone {
			t.Errorf("%s PID %d still active or unconfirmed: %v", item.Kind, item.PID, err)
		}
	}
	if probes != 0 || sessions != 0 {
		t.Errorf("missing probe receipts: %d, missing session receipts: %d", probes, sessions)
	}
}

func TestAdmissionBeforeLaunch(t *testing.T) {
	f := newFixture(t, "")
	other, err := f.snapshot.OfficialInstance(providerconfig.CodexDriver, "other")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		edit   func(*Driver, *driver.TurnSpec)
		resume bool
		ref    string
		want   error
	}{
		{name: "ephemeral", edit: func(d *Driver, _ *driver.TurnSpec) { d.ephemeral = true }, want: providerconfig.ConfigError},
		{name: "wrong instance driver", edit: func(d *Driver, _ *driver.TurnSpec) { d.instance = other }, want: driver.BindingMismatch},
		{name: "missing instance", edit: func(d *Driver, _ *driver.TurnSpec) { d.instance = providerconfig.OfficialInstance{} }, want: driver.BindingMismatch},
		{name: "illegal instance ID", edit: func(_ *Driver, s *driver.TurnSpec) {
			s.Selection.Provider, s.Selection.Model = "../work", "../work/model"
		}, want: driver.BindingMismatch},
		{name: "wrong selection driver", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Driver = "codex" }, want: driver.BindingMismatch},
		{name: "wrong provider", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Provider = "sibling" }, want: driver.BindingMismatch},
		{name: "malformed model reference", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Model = "work/" }, want: driver.BindingMismatch},
		{name: "wire model mismatch", edit: func(_ *Driver, s *driver.TurnSpec) { s.ModelID = "other" }, want: driver.BindingMismatch},
		{name: "control character in model", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Model, s.ModelID = "work/x\x00y", "x\x00y" }, want: driver.BindingMismatch},
		{name: "flag as model", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Model, s.ModelID = "work/--continue", "--continue" }, want: driver.BindingMismatch},
		{name: "open with ref", ref: unknownUUID, want: driver.BindingMismatch},
		{name: "resume without ref", resume: true, want: driver.BindingMismatch},
		{name: "resume with invalid ref", resume: true, ref: "anything", want: driver.BindingMismatch},
		{name: "resume with noncanonical ref", resume: true, ref: strings.ToUpper(unknownUUID), want: driver.BindingMismatch},
		{name: "resume without committed match", resume: true, ref: unknownUUID, edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.BackendRef = "" }, want: driver.BindingMismatch},
		{name: "strict plan", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.RequestedMode = driver.Plan }, want: driver.StrictPlanUnsupported},
		{name: "effective plan", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Mode = driver.Plan }, want: driver.StrictPlanUnsupported},
		{name: "explore", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Role = driver.RoleExplore }, want: driver.StrictPlanUnsupported},
		{name: "unsupported mode", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Mode = "auto" }, want: driver.InvalidSelection},
		{name: "missing permissions", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Permission = driver.Shell }, want: driver.PermissionUnsupported},
		{name: "excess permissions", edit: func(_ *Driver, s *driver.TurnSpec) {
			s.Selection.Permission = driver.AllEffects | (driver.Task << 1)
		}, want: driver.PermissionUnsupported},
		{name: "registered task tool", edit: func(_ *Driver, s *driver.TurnSpec) { s.TaskRegistered = true }, want: driver.PermissionUnsupported},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, spec := f.backend(), f.spec(tt.ref)
			if tt.edit != nil {
				tt.edit(&d, &spec)
			}
			var h driver.Handle
			var err error
			if tt.resume {
				h, err = d.Resume(t.Context(), tt.ref, spec)
			} else {
				h, err = d.Open(t.Context(), spec)
			}
			requireFailure(t, h, err, tt.want, "")
		})
	}
	if _, err := os.Stat(filepath.Join(f.configDir, "platform")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid admission reached auth assembly: %v", err)
	}
	if len(f.events(t)) != 0 {
		t.Fatal("invalid admission launched the fixture")
	}
}

func TestCapabilitiesAndSelection(t *testing.T) {
	caps := (Driver{}).Describe()
	if !slices.Equal(caps.Modes, []driver.Mode{driver.Agent}) || caps.Effects != driver.AllEffects ||
		!caps.HostTasks || caps.StrictPlan || !caps.NativeResume || !caps.NeedsApprovalBridge || !caps.SupportsHandoff {
		t.Fatalf("unexpected Claude Code capabilities: %+v", caps)
	}
	selection := driver.Selection{Driver: ID, Role: driver.RoleGeneral, RequestedMode: driver.Agent, Mode: driver.Agent}
	for permission := driver.Permission(0); permission <= driver.AllEffects+1; permission++ {
		selection.Permission = permission
		var want error = driver.PermissionUnsupported
		if permission == driver.MutatingEffects || permission == driver.AllEffects {
			want = nil
		}
		if err := CheckSelection(selection); err != want {
			t.Fatalf("mask %04b = %v, want %v", permission, err, want)
		}
	}
}

func TestLaunchIsolationAndArguments(t *testing.T) {
	f := newFixture(t, "normalized-cwd")
	sibling, err := f.snapshot.OfficialInstance(ID, "sibling")
	if err != nil {
		t.Fatal(err)
	}
	launch, err := agentenv.Prepare(sibling, f.configDir, f.workspace, false)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(launch.AuthDir, ".credentials.json"), []byte(`{"secret":"fixture-isolation-sentinel-sibling-file"}`), 0o600)
	t.Setenv("CLAUDE_CONFIG_DIR", launch.AuthDir)
	t.Setenv("ANTHROPIC_API_KEY", "fixture-isolation-sentinel-host")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "fixture-isolation-sentinel-host-token")
	t.Setenv("HTTPS_PROXY", "fixture-isolation-sentinel-host-proxy")
	t.Setenv("LANG", "fixture-isolation-sentinel-host-locale")
	image, err := os.ReadFile(fixtureBinary)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(f.workspace, executableName("claude")), image, 0o700)
	if err := os.Mkdir(filepath.Join(f.workspace, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".claude/settings.json", ".mcp.json", "CLAUDE.md", "AGENTS.md"} {
		writeTestFile(t, filepath.Join(f.workspace, name), []byte("fixture-isolation-sentinel-workspace"), 0o600)
	}
	h := f.open(t)
	closeTree(t, h)
	f.checkStopped(t, 1, 1)
	if _, err := os.Lstat(filepath.Join(f.authRoot, ".credentials.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target auth root has unexpected credentials: %v", err)
	}

	wantKeys := []string{"HOME", "USERPROFILE", "CLAUDE_CONFIG_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME",
		"XDG_STATE_HOME", "XDG_RUNTIME_DIR", "APPDATA", "LOCALAPPDATA", "TMPDIR", "TEMP", "TMP", "PATH", "LANG"}
	if runtime.GOOS == "windows" {
		wantKeys = append(wantKeys, "SYSTEMROOT", "COMSPEC", "PATHEXT")
	}
	slices.Sort(wantKeys)
	for _, item := range f.events(t) {
		if item.Kind != "session" && item.Kind != "probe" {
			continue
		}
		if !sameWorkspace(item.Executable, fixtureBinary) || !sameWorkspace(item.Cwd, f.workspace) ||
			!sameWorkspace(item.AuthRoot, f.authRoot) || !sameWorkspace(item.Home, f.authRoot) ||
			!sameWorkspace(item.UserProfile, f.authRoot) || item.Lang != "C" || item.Leaked || item.WorkspaceOnPath {
			t.Fatalf("%s ran outside its isolated installation, workspace or environment", item.Kind)
		}
		slices.Sort(item.EnvKeys)
		if !slices.Equal(item.EnvKeys, wantKeys) {
			t.Errorf("%s environment keys = %v, want %v", item.Kind, item.EnvKeys, wantKeys)
		}
		wantArgs := []string{"--version"}
		if item.Kind == "session" {
			wantArgs = wantSessionArgs("--session-id=" + h.Ref())
		}
		if !slices.Equal(item.Args, wantArgs) {
			t.Errorf("%s args = %v, want %v", item.Kind, item.Args, wantArgs)
		}
	}
}

func TestVersionProbeRejectsUnexpectedOutput(t *testing.T) {
	for _, mode := range []string{"probe-version", "probe-malformed", "probe-oversized"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, mode)
			h, err := f.backend().Open(t.Context(), f.spec(""))
			requireFailure(t, h, err, providerconfig.ConfigError, "version probe")
			f.checkStopped(t, 1, 0)
		})
	}
}

func TestRequiresInitializeAndSessionStart(t *testing.T) {
	for _, tt := range []struct{ mode, errorText string }{
		{"init-version", "initialize version"}, {"init-no-version", "initialize version"},
		{"init-request-id", "initialize response"}, {"init-error", "initialize response"},
		{"missing-binding", "deadline exceeded"}, {"wrong-cwd", "SessionStart identity"}, {"wrong-source", "SessionStart identity"},
		{"wrong-uuid", "SessionStart identity"}, {"wrong-hook", "unexpected Claude Code control request"},
		{"early-result", "result before session binding"}, {"tool-request", "unexpected Claude Code control request"},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			f := newFixture(t, tt.mode)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			h, err := f.backend().Open(ctx, f.spec(""))
			requireFailure(t, h, err, nil, tt.errorText)
			f.checkStopped(t, 1, 1)
			for _, event := range f.events(t) {
				if event.Kind == "input:control_response" {
					t.Error("invalid startup received a control response")
				}
			}
		})
	}
}

func TestOpenCloseAndResumeEmptySession(t *testing.T) {
	for _, mode := range []string{"callback-first", "transient"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, mode)
			h := f.open(t)
			ref := h.Ref()
			if !sessionIDPattern.MatchString(ref) || ref[14] != '4' {
				t.Fatalf("Open ref = %q, want canonical UUIDv4", ref)
			}
			closeTree(t, h)
			file := filepath.Join(f.authRoot, "fixture-sessions", ref)
			data, err := os.ReadFile(file)
			resumed, resumeErr := f.backend().Resume(t.Context(), ref, f.spec(ref))
			if mode == "transient" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("transient session was persisted: %v", err)
				}
				requireFailure(t, resumed, resumeErr, nil, "result before session binding")
			} else {
				if resumeErr != nil {
					t.Fatalf("Resume: %v", resumeErr)
				}
				closeTree(t, resumed.(*Handle))
				if err != nil || string(data) != ref || resumed.Ref() != ref {
					t.Fatalf("fixture persisted or resumed a different session: %v", err)
				}
			}
			f.checkStopped(t, 2, 2)
			f.checkResumeArgument(t, ref)
		})
	}
}

func TestResumeRejectsUnknownOrChangedBinding(t *testing.T) {
	f := newFixture(t, "")
	h, err := f.backend().Resume(t.Context(), unknownUUID, f.spec(unknownUUID))
	requireFailure(t, h, err, nil, "result before session binding")
	if kinds := f.events(t); !slices.ContainsFunc(kinds, func(item fixtureEvent) bool { return item.Kind == "unknown_session" }) {
		t.Fatal("fixture did not reject the unknown session")
	}
	f.checkResumeArgument(t, unknownUUID)
	if _, err := os.Stat(filepath.Join(f.authRoot, "fixture-sessions")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unknown resume created a session: %v", err)
	}
	opened := f.open(t)
	closeTree(t, opened)
	for _, mode := range []string{"wrong-uuid", "wrong-source"} {
		t.Run(mode, func(t *testing.T) {
			f.setMode(t, mode)
			h, err := f.backend().Resume(t.Context(), opened.Ref(), f.spec(opened.Ref()))
			requireFailure(t, h, err, nil, "SessionStart identity")
			f.checkResumeArgument(t, opened.Ref())
		})
	}
	f.checkStopped(t, 4, 4)
}

func (f fixture) checkResumeArgument(t *testing.T, ref string) {
	t.Helper()
	for _, item := range slices.Backward(f.events(t)) {
		if item.Kind != "session" {
			continue
		}
		if want := wantSessionArgs("--resume=" + ref); !slices.Equal(item.Args, want) {
			t.Errorf("Resume args = %v, want %v", item.Args, want)
		}
		return
	}
	t.Fatal("missing resume launch receipt")
}

func wantSessionArgs(sessionArg string) []string {
	tools := "Bash,Write,Edit,NotebookEdit,Read,Glob,Grep,AskUserQuestion"
	if runtime.GOOS == "windows" {
		tools += ",PowerShell"
	}
	return []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--include-partial-messages", "--replay-user-messages", "--setting-sources=", "--strict-mcp-config",
		"--permission-mode", "default", "--permission-prompt-tool", "stdio",
		"--tools", tools, "--disallowedTools", "Agent,Task,Workflow,SendMessage,mcp__*",
		"--model", testModel, sessionArg}
}

func requireFailure(t *testing.T, h driver.Handle, err, cause error, detail string) {
	t.Helper()
	if h != nil {
		_ = h.Close(context.Background())
		t.Error("failed launch returned a handle")
	}
	if err == nil || cause != nil && !errors.Is(err, cause) || !strings.Contains(err.Error(), detail) {
		t.Fatalf("launch error = %v, want %v and %q", err, cause, detail)
	}
	var cleanup *proctree.CleanupError
	if strings.Contains(err.Error(), wireSentinel) || errors.As(err, &cleanup) {
		t.Fatalf("launch returned unsafe output or incomplete reclamation: %v", err)
	}
}

func closeTree(t *testing.T, h *Handle) {
	t.Helper()
	if err := h.Close(t.Context()); err != nil || h.ReclaimScope() != proctree.Tree {
		t.Fatalf("Close: scope %q, error %v", h.ReclaimScope(), err)
	}
}

func jsonString(s string) string {
	data, _ := json.Marshal(s)
	return string(data)
}

func executableName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func writeTestFile(t *testing.T, name string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(name, data, mode); err != nil {
		t.Fatal(err)
	}
}
