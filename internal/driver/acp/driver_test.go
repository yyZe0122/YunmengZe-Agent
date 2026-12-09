package acp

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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/version"
)

const (
	opaqueRef  = "  agent/会话:+🚀#3  "
	testModel  = "vendor/model"
	wireSecret = "acp-fixture-secret-sentinel"
	loadOnly   = `{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}`
	resumeOnly = `{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{}}}}`
)

type scenario struct {
	Init, Bind, Idle string
	InitializeResult json.RawMessage `json:",omitempty"`
	SessionResult    json.RawMessage `json:",omitempty"`
	Callback         string
	CallbackID       json.RawMessage `json:",omitempty"`
	EarlyRef         string
	HistoryModel     json.RawMessage   `json:",omitempty"`
	HistoryUpdates   []json.RawMessage `json:",omitempty"`
	BindingUpdates   []json.RawMessage `json:",omitempty"`
	IdleUpdates      []json.RawMessage
	Setter           string
	SetNotice        json.RawMessage `json:",omitempty"`
	SetResult        json.RawMessage `json:",omitempty"`
	Turn, Rules      string
	Updates, Tail    []json.RawMessage
	AfterTurn        []json.RawMessage
	PromptResult     json.RawMessage  `json:",omitempty"`
	PermissionSteps  []permissionStep `json:",omitempty"`
}

type permissionStep struct {
	Frames               []json.RawMessage `json:",omitempty"`
	Signal, Gate, Action string
	Read                 int
}

type wireMessage struct {
	JSONRPC, Method string
	ID, Params      json.RawMessage
	Error, Result   json.RawMessage
}

type fixtureEvent struct {
	Kind, Cwd, Detail string
	PID, Child        int
	Message           wireMessage
}

var fixtureBinary string

func TestMain(m *testing.M) { os.Exit(runFixtureTests(m)) }

func runFixtureTests(m *testing.M) (code int) {
	root, err := os.MkdirTemp("", "starscode-acp-")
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
	fixtureBinary = filepath.Join(root, "acpfixture")
	if runtime.GOOS == "windows" {
		fixtureBinary += ".exe"
	}
	build := exec.Command("go", "build", "-o", fixtureBinary, "./testdata/acpfixture")
	build.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local")
	if output, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build acpfixture: %v\n%s", err, output)
		return 1
	}
	return m.Run()
}

type fixture struct {
	configDir, workspace string
	instance, other      providerconfig.OfficialInstance
}

func newFixture(t *testing.T, script scenario) fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{configDir: filepath.Join(root, "config"), workspace: filepath.Join(root, "workspace")}
	for _, path := range []string{f.configDir, f.workspace} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeJSON(t, filepath.Join(f.configDir, providerconfig.Filename), map[string]any{
		"model": "work/" + testModel,
		"provider": map[string]map[string]string{
			"work":  {"driver": ID, "executable": fixtureBinary},
			"other": {"driver": "claude", "executable": fixtureBinary},
		},
	})
	snapshot, err := providerconfig.LoadSnapshot(f.configDir)
	if err != nil {
		t.Fatal(err)
	}
	if f.instance, err = snapshot.OfficialInstance(ID, "work"); err != nil {
		t.Fatal(err)
	}
	if f.other, err = snapshot.OfficialInstance("claude", "other"); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(f.workspace, "scenario.json"), script)
	return f
}

func writeJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeScenario(t *testing.T, f fixture, script scenario) {
	t.Helper()
	if err := os.Remove(filepath.Join(f.workspace, "events.jsonl")); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(f.workspace, "scenario.json"), script)
}

func (f fixture) launch() agentenv.Launch {
	return agentenv.Launch{Path: fixtureBinary, Dir: f.workspace, Env: []string{}}
}

func (f fixture) backend() Driver {
	d := NewDriver(f.instance, f.configDir, false)
	d.prepareLaunch = func(providerconfig.OfficialInstance, string, string, bool) (agentenv.Launch, error) {
		return f.launch(), nil
	}
	return d
}

func (f fixture) spec(ref string) driver.TurnSpec {
	return driver.TurnSpec{Workspace: f.workspace, ModelID: testModel, Selection: driver.Selection{
		Driver: ID, Provider: "work", Model: "work/" + testModel, Role: driver.RoleGeneral,
		RequestedMode: driver.Agent, Mode: driver.Agent, Permission: driver.MutatingEffects, BackendRef: ref,
	}}
}

func (f fixture) open(t *testing.T, ctx context.Context) *Handle {
	t.Helper()
	h, err := f.backend().Open(ctx, f.spec(""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	return h.(*Handle)
}

func (f fixture) events(t *testing.T) []fixtureEvent {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.workspace, "events.jsonl"))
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
		var event fixtureEvent
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatalf("invalid fixture receipt: %v", err)
		}
		events = append(events, event)
		data = rest
	}
}

func (f fixture) transcript(t *testing.T, wantMethods ...string) (requests, replies []wireMessage) {
	t.Helper()
	var methods []string
	var starts int
	for _, event := range f.events(t) {
		switch event.Kind {
		case "start":
			starts++
		case "fixture-error":
			t.Fatalf("fixture error: %s", event.Detail)
		case "recv":
			m := event.Message
			if m.JSONRPC != rpcVersion {
				t.Errorf("fixture received JSON-RPC version %q", m.JSONRPC)
			}
			if m.Method != "" {
				methods = append(methods, m.Method)
				requests = append(requests, m)
			} else {
				replies = append(replies, m)
			}
		}
	}
	if starts != 1 || !slices.Equal(methods, wantMethods) {
		t.Fatalf("fixture starts = %d, host methods = %v, want 1 start and %v", starts, methods, wantMethods)
	}
	seen := make(map[int64]bool, len(requests))
	for _, m := range requests {
		if m.Method == "session/cancel" {
			if m.ID != nil {
				t.Errorf("session/cancel must be a notification, received ID %s", m.ID)
			}
			continue
		}
		id, err := strconv.ParseInt(string(m.ID), 10, 64)
		if err != nil || id <= 0 || id > maxRequestID || seen[id] {
			t.Errorf("%s ID = %s, want a fresh positive JSON-safe integer", m.Method, m.ID)
		}
		seen[id] = true
	}
	return requests, replies
}

func (f fixture) requests(t *testing.T, methods ...string) []wireMessage {
	t.Helper()
	requests, replies := f.transcript(t, methods...)
	if len(replies) != 0 {
		t.Fatalf("unexpected replies to the Agent: %d", len(replies))
	}
	return requests
}

func requireFailure(t *testing.T, h driver.Handle, err, want error, message string) {
	t.Helper()
	if h != nil {
		_ = h.Close(context.Background())
		t.Errorf("binding returned a handle on failure")
	}
	if err == nil || (want != nil && !errors.Is(err, want)) || !strings.Contains(err.Error(), message) ||
		strings.Contains(err.Error(), wireSecret) || strings.Contains(err.Error(), "Sign in with") ||
		strings.Contains(err.Error(), `{"jsonrpc"`) {
		t.Fatalf("binding error = %v, want %v %q with no raw Agent output", err, want, message)
	}
}

func requireTreeClose(t *testing.T, h *Handle) {
	t.Helper()
	if err := h.Close(context.Background()); err != nil || h.ReclaimScope() != proctree.Tree {
		t.Fatalf("Close = %v, scope = %s, want a confirmed tree", err, h.ReclaimScope())
	}
}

func TestDescribe(t *testing.T) {
	caps := (Driver{}).Describe()
	if !slices.Equal(caps.Modes, []driver.Mode{driver.Agent}) || caps.Effects != driver.MutatingEffects ||
		caps.StrictPlan || !caps.NeedsApprovalBridge || caps.HostTasks || !caps.NativeResume || caps.SupportsHandoff {
		t.Fatalf("capabilities = %+v", caps)
	}
}

func TestAdmissionMakesNoLaunchPreparation(t *testing.T) {
	f := newFixture(t, scenario{})
	for _, tc := range []struct {
		name   string
		edit   func(*Driver, *driver.TurnSpec)
		resume bool
		ref    string
		want   error
	}{
		{name: "ephemeral", edit: func(d *Driver, _ *driver.TurnSpec) { d.ephemeral = true }, want: providerconfig.ConfigError},
		{name: "other instance driver", edit: func(d *Driver, _ *driver.TurnSpec) { d.instance = f.other }, want: driver.BindingMismatch},
		{name: "empty instance", edit: func(d *Driver, _ *driver.TurnSpec) { d.instance = providerconfig.OfficialInstance{} }, want: driver.BindingMismatch},
		{name: "illegal instance selection", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Provider = "../work" }, want: driver.BindingMismatch},
		{name: "other selection driver", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Driver = "claude" }, want: driver.BindingMismatch},
		{name: "empty model", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Model = "" }, want: driver.BindingMismatch},
		{name: "missing model segment", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Model = "work/" }, want: driver.BindingMismatch},
		{name: "missing model delimiter", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Model = "work" }, want: driver.BindingMismatch},
		{name: "model prefix mismatch", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Model = "other/" + testModel }, want: driver.BindingMismatch},
		{name: "malformed model ID", edit: func(_ *Driver, s *driver.TurnSpec) {
			s.ModelID = "vendor/\nmodel"
			s.Selection.Model = "work/" + s.ModelID
		}, want: driver.BindingMismatch},
		{name: "wire model mismatch", edit: func(_ *Driver, s *driver.TurnSpec) { s.ModelID = "model" }, want: driver.BindingMismatch},
		{name: "Open with ref", ref: opaqueRef, want: driver.BindingMismatch},
		{name: "Resume without ref", resume: true, want: driver.BindingMismatch},
		{name: "Resume control byte", resume: true, ref: "ref\x00suffix", want: driver.BindingMismatch},
		{name: "Resume invalid UTF-8", resume: true, ref: "\xff", want: driver.BindingMismatch},
		{name: "Resume oversized ref", resume: true, ref: strings.Repeat("x", maxSessionIDBytes+1), want: driver.BindingMismatch},
		{name: "Resume different ref", resume: true, ref: opaqueRef, edit: func(_ *Driver, s *driver.TurnSpec) {
			s.Selection.BackendRef = "different"
		}, want: driver.BindingMismatch},
		{name: "strict plan requested", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.RequestedMode = driver.Plan }, want: driver.StrictPlanUnsupported},
		{name: "strict plan effective", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Mode = driver.Plan }, want: driver.StrictPlanUnsupported},
		{name: "read-only role", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Role = driver.RoleExplore }, want: driver.StrictPlanUnsupported},
		{name: "unrecognized mode", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Mode = "other" }, want: driver.InvalidSelection},
		{name: "read-only permission", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Permission = 0 }, want: driver.PermissionUnsupported},
		{name: "narrowed permission", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Permission = driver.FileWrite }, want: driver.PermissionUnsupported},
		{name: "task permission", edit: func(_ *Driver, s *driver.TurnSpec) { s.Selection.Permission |= driver.Task }, want: driver.PermissionUnsupported},
		{name: "registered task", edit: func(_ *Driver, s *driver.TurnSpec) { s.TaskRegistered = true }, want: driver.PermissionUnsupported},
		{name: "relative cwd", edit: func(_ *Driver, s *driver.TurnSpec) { s.Workspace = "relative" }, want: errWorkspace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, spec := f.backend(), f.spec(tc.ref)
			spec.Workspace = filepath.Join(f.workspace, "never-created")
			d.prepareLaunch = func(providerconfig.OfficialInstance, string, string, bool) (agentenv.Launch, error) {
				t.Fatal("invalid binding reached launch preparation")
				return agentenv.Launch{}, nil
			}
			if tc.edit != nil {
				tc.edit(&d, &spec)
			}
			if tc.resume {
				h, err := d.Resume(t.Context(), tc.ref, spec)
				requireFailure(t, h, err, tc.want, "")
			} else {
				h, err := d.Open(t.Context(), spec)
				requireFailure(t, h, err, tc.want, "")
			}
		})
	}
	if events := f.events(t); len(events) != 0 {
		t.Fatalf("preflight spawned a process: %+v", events)
	}
}

func TestDefaultLaunchRejectsUnmappedACPBeforeDirectoryAccess(t *testing.T) {
	f := newFixture(t, scenario{})
	missing := filepath.Join(f.configDir, "unavailable-config")
	d := NewDriver(f.instance, missing, false)
	spec := f.spec("")
	spec.Workspace = filepath.Join(f.workspace, "unavailable-workspace")
	h, err := d.Open(t.Context(), spec)
	requireFailure(t, h, err, providerconfig.ConfigError, "ACP has no verified authentication directory mapping")
	for _, path := range []string{missing, spec.Workspace, filepath.Join(f.configDir, "platform")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("default ACP preparation touched %s: %v", path, err)
		}
	}
	if len(f.events(t)) != 0 {
		t.Fatal("default ACP launch spawned a fixture")
	}
}

func TestVerifiedWorkspace(t *testing.T) {
	f := newFixture(t, scenario{})
	d := f.backend()
	spec := f.spec("")
	spec.Workspace = f.configDir
	h, err := d.Open(t.Context(), spec)
	requireFailure(t, h, err, errWorkspace, "")
	if len(f.events(t)) != 0 {
		t.Fatal("mismatched working directory spawned a fixture")
	}
}

func TestInitializeAndOpenWire(t *testing.T) {
	f := newFixture(t, scenario{InitializeResult: json.RawMessage(`{
		"protocolVersion":1,
		"agentCapabilities":{
			"loadSession":true,
			"promptCapabilities":{"image":true,"audio":false,"embeddedContext":true,"_meta":null},
			"mcpCapabilities":{"http":false,"sse":true,"_meta":{}},
			"auth":{"terminal":false,"logout":{"_meta":null}},
			"sessionCapabilities":{"resume":null,"list":{"_meta":{}},"close":null,"systemPrompt":{"mode":{"override":{}}}},
			"_meta":{"vendor":[{"future":1e500}]}, "vendorExtension":[true,null]
		},
		"authMethods":[{"id":"browser","name":"Fixture Login","description":"` + wireSecret + `"}]
	}`)})
	h := f.open(t, t.Context())
	if h.Ref() != opaqueRef {
		t.Fatalf("Ref = %q, want %q", h.Ref(), opaqueRef)
	}
	requireTreeClose(t, h)
	if h.Ref() != opaqueRef {
		t.Fatal("Close changed the opaque ref")
	}
	reqs := f.requests(t, "initialize", "session/new")
	requireParams(t, reqs[0].Params, map[string]any{
		"protocolVersion": 1, "clientInfo": map[string]string{"name": "starscode", "title": "StarsCode", "version": version.Version},
		"clientCapabilities": map[string]any{},
	})
	requireParams(t, reqs[1].Params, map[string]any{"cwd": f.workspace, "mcpServers": []string{}})
	f.checkExited(t)
}

func requireParams(t *testing.T, raw json.RawMessage, want any) {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("params are invalid: %v", err)
	}
	got, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var expectedObject map[string]any
	if err := json.Unmarshal(expected, &expectedObject); err != nil {
		t.Fatal(err)
	}
	expected, err = json.Marshal(expectedObject)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, expected) {
		t.Fatalf("params = %s, want %s", got, expected)
	}
}

func TestInitializeRejectsIncompatibleVersionAndCapabilities(t *testing.T) {
	for _, tc := range []struct{ name, result, want string }{
		{"version two", `{"protocolVersion":2,"agentCapabilities":{}}`, "unsupported protocol version"},
		{"version zero", `{"protocolVersion":0,"agentCapabilities":{}}`, "unsupported protocol version"},
		{"version text", `{"protocolVersion":"1","agentCapabilities":{}}`, "invalid initialize result"},
		{"version missing", `{"agentCapabilities":{"loadSession":true}}`, "invalid initialize result"},
		{"version null", `{"protocolVersion":null,"agentCapabilities":{"loadSession":true}}`, "invalid initialize result"},
		{"capabilities array", `{"protocolVersion":1,"agentCapabilities":[]}`, "invalid agent capabilities"},
		{"capabilities null", `{"protocolVersion":1,"agentCapabilities":null}`, "invalid agent capabilities"},
		{"invalid load flag", `{"protocolVersion":1,"agentCapabilities":{"loadSession":"true"}}`, "invalid agent capabilities"},
		{"invalid session capabilities", `{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":true}}`, "invalid agent capabilities"},
		{"invalid resume flag", `{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"resume":true}}}`, "invalid agent capabilities"},
		{"invalid resume metadata", `{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{"_meta":"invalid"}}}}`, "invalid agent capabilities"},
		{"duplicate load flag", `{"protocolVersion":1,"agentCapabilities":{"loadSession":false,"loadSession":true}}`, errInvalidFrame.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, scenario{InitializeResult: json.RawMessage(tc.result)})
			h, err := f.backend().Open(t.Context(), f.spec(""))
			requireFailure(t, h, err, nil, tc.want)
			f.requests(t, "initialize")
			f.checkExited(t)
		})
	}
}

func TestInitializeRejectsMalformedCapabilityFields(t *testing.T) {
	for _, tc := range []struct{ name, fields string }{
		{"mcp http", `"mcpCapabilities":{"http":"yes"}`},
		{"mcp sse", `"mcpCapabilities":{"sse":null}`},
		{"prompt image", `"promptCapabilities":{"image":1}`},
		{"prompt audio", `"promptCapabilities":{"audio":[]}`},
		{"embedded context", `"promptCapabilities":{"embeddedContext":"true"}`},
		{"group metadata", `"promptCapabilities":{"_meta":[]}`},
		{"logout metadata", `"auth":{"logout":{"_meta":false}}`},
		{"list", `"sessionCapabilities":{"list":[]}`},
		{"close metadata", `"sessionCapabilities":{"close":{"_meta":"invalid"}}`},
		{"system prompt mode", `"sessionCapabilities":{"systemPrompt":{"mode":{"override":true}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := json.RawMessage(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true,` + tc.fields + `}}`)
			f := newFixture(t, scenario{InitializeResult: result})
			h, err := f.backend().Open(t.Context(), f.spec(""))
			requireFailure(t, h, err, nil, "invalid agent capabilities")
			f.requests(t, "initialize")
			f.checkExited(t)
		})
	}
	t.Run("extension fields outside stable v1 schema", func(t *testing.T) {
		result := json.RawMessage(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"auth":{"terminal":"true"},"sessionCapabilities":{"fork":true}}}`)
		f := newFixture(t, scenario{InitializeResult: result})
		h := f.open(t, t.Context())
		requireTreeClose(t, h)
		f.requests(t, "initialize", "session/new")
		f.checkExited(t)
	})
}

func TestAuthenticationAndRPCFailuresAreRedacted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		script  scenario
		want    error
		stage   string
		methods []string
	}{
		{"initialize", scenario{Init: "auth"}, ErrAuthRequired, "initialize", []string{"initialize"}},
		{"reply then exit", scenario{Init: "auth-exit"}, ErrAuthRequired, "initialize", []string{"initialize"}},
		{"new session", scenario{Bind: "auth"}, ErrAuthRequired, "session/new", []string{"initialize", "session/new"}},
		{"other JSON-RPC error", scenario{Init: "refused"}, nil, "initialize", []string{"initialize"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.script)
			h, err := f.backend().Open(t.Context(), f.spec(""))
			requireFailure(t, h, err, tc.want, `ACP instance "work" `+tc.stage)
			f.requests(t, tc.methods...)
			f.checkExited(t)
		})
	}
}

func TestNamedProfileAuthenticationDiagnostic(t *testing.T) {
	f := newFixture(t, scenario{Bind: "auth"})
	writeJSON(t, filepath.Join(f.configDir, providerconfig.Filename), map[string]any{
		"model": "work/" + testModel,
		"provider": map[string]map[string]string{
			"work": {"driver": ID, "executable": fixtureBinary, "acp_profile": "kimi-code"},
		},
	})
	snapshot, err := providerconfig.LoadSnapshot(f.configDir)
	if err != nil {
		t.Fatal(err)
	}
	if f.instance, err = snapshot.OfficialInstance(ID, "work"); err != nil {
		t.Fatal(err)
	}
	h, err := f.backend().Open(t.Context(), f.spec(""))
	requireFailure(t, h, err, ErrAuthRequired, "kimi-code-acp-login")
	var diagnostic agentenv.ACPAuthDiagnostic
	if !errors.As(err, &diagnostic) || diagnostic.Code != "auth_required" || diagnostic.InstanceID != "work" ||
		diagnostic.Profile != "kimi-code" || diagnostic.Version != "2.9.1" || diagnostic.Guide != "kimi-code-acp-login" ||
		strings.Contains(err.Error(), f.workspace) || strings.Contains(err.Error(), fixtureBinary) {
		t.Fatalf("expected redacted named-profile authentication diagnostic, got %v", err)
	}
	f.requests(t, "initialize", "session/new")
	f.checkExited(t)
}

func TestOpenChecksOpaqueSessionResult(t *testing.T) {
	for _, tc := range []struct {
		name, result, want string
	}{
		{"boundary length", `{"sessionId":"` + strings.Repeat("x", maxSessionIDBytes) + `"}`, strings.Repeat("x", maxSessionIDBytes)},
		{"Unicode and escaped slash", `{"sessionId":"a\/\ud83d\ude80\ufffd "}`, "a/🚀� "},
		{"empty", `{"sessionId":""}`, ""},
		{"control", `{"sessionId":"abc\u0085"}`, ""},
		{"oversized", `{"sessionId":"` + strings.Repeat("x", maxSessionIDBytes+1) + `"}`, ""},
		{"unpaired surrogate", `{"sessionId":"abc\ud800"}`, ""},
		{"non-string", `{"sessionId":123}`, ""},
		{"missing", `{}`, ""},
		{"null result", `null`, ""},
		{"array result", `[]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, scenario{SessionResult: json.RawMessage(tc.result)})
			h, err := f.backend().Open(t.Context(), f.spec(""))
			if tc.want == "" {
				requireFailure(t, h, err, nil, "invalid session binding result")
			} else {
				if err != nil || h.Ref() != tc.want {
					t.Fatalf("Open did not preserve the session ID: %v", err)
				}
				requireTreeClose(t, h.(*Handle))
			}
			f.requests(t, "initialize", "session/new")
			f.checkExited(t)
		})
	}
	t.Run("duplicate session ID", func(t *testing.T) {
		f := newFixture(t, scenario{SessionResult: json.RawMessage(`{"sessionId":"one","sessionId":"two"}`)})
		h, err := f.backend().Open(t.Context(), f.spec(""))
		requireFailure(t, h, err, errInvalidFrame, "session/new")
		f.requests(t, "initialize", "session/new")
		f.checkExited(t)
	})
}

func TestResumeCapabilitySelection(t *testing.T) {
	for _, tc := range []struct{ name, init, method string }{
		{"resume only", resumeOnly, "session/resume"},
		{"load only", loadOnly, "session/load"},
		{"both", `{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"resume":{}}}}`, "session/resume"},
		{"neither", `{"protocolVersion":1,"agentCapabilities":{}}`, ""},
		{"omitted uses defaults", `{"protocolVersion":1}`, ""},
		{"null resume permits load", `{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"resume":null}}}`, "session/load"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := scenario{InitializeResult: json.RawMessage(tc.init)}
			if tc.method == "" {
				for _, resume := range []bool{false, true} {
					f := newFixture(t, script)
					var h driver.Handle
					var err error
					if resume {
						h, err = f.backend().Resume(t.Context(), opaqueRef, f.spec(opaqueRef))
					} else {
						h, err = f.backend().Open(t.Context(), f.spec(""))
					}
					requireFailure(t, h, err, driver.ResumeUnsupported, "resume_unsupported")
					f.requests(t, "initialize")
					f.checkExited(t)
				}
				return
			}
			f := newFixture(t, script)
			h, err := f.backend().Resume(t.Context(), opaqueRef, f.spec(opaqueRef))
			if err != nil || h.Ref() != opaqueRef {
				t.Fatalf("Resume failed: %v", err)
			}
			requireTreeClose(t, h.(*Handle))
			reqs := f.requests(t, "initialize", tc.method)
			requireParams(t, reqs[1].Params, map[string]any{"sessionId": opaqueRef, "cwd": f.workspace, "mcpServers": []string{}})
			f.checkExited(t)
		})
	}
}

func TestResumeFailuresNeverOpenANewSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		script  scenario
		want    error
		message string
	}{
		{"unknown", scenario{Bind: "unknown"}, ErrUnknownSession, "session/resume"},
		{"auth", scenario{Bind: "auth"}, ErrAuthRequired, "session/resume"},
		{"EOF", scenario{Bind: "eof"}, errStdoutEOF, ""},
		{"timeout", scenario{Bind: "stall"}, context.DeadlineExceeded, ""},
		{"null result", scenario{SessionResult: json.RawMessage(`null`)}, nil, "invalid session binding result"},
		{"wrong returned session", scenario{SessionResult: json.RawMessage(`{"sessionId":"other"}`)}, nil, "invalid session binding result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.script)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			h, err := f.backend().Resume(ctx, opaqueRef, f.spec(opaqueRef))
			requireFailure(t, h, err, tc.want, tc.message)
			f.requests(t, "initialize", "session/resume")
			f.checkExited(t)
		})
	}
}
