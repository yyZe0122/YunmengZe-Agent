package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func writeSelectionConfig(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, providerconfig.Filename), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func versionedPeer(t *testing.T, l *testListener, minor uint32, capabilities ...string) *localipc.Client {
	t.Helper()
	server, peer := net.Pipe()
	l.incoming <- server
	client, err := localipc.NewClient(peer, localipc.Hello{Major: 1, Minor: minor, Capabilities: capabilities})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func awaitTurn(t *testing.T, l *testListener, result localipc.StartTurnResult, want string) {
	t.Helper()
	peer := connectTest(t, l)
	defer peer.Close()
	if got := subscribeWire(t, peer, "progress", result.TreeID, 0); got.Mode == "snapshot" {
		snapshot := readWire(t, peer).(localipc.Snapshot)
		if state := snapshot.View.TreeState[0].State; !liveTaskState(state) {
			if state != want {
				t.Fatalf("snapshot state = %q, want %q", state, want)
			}
			return
		}
	}
	for {
		event, ok := readWire(t, peer).(localipc.Event)
		if !ok {
			t.Fatal("expected an event for turn completion")
		}
		if event.Event.Type == runFinished {
			var row finishRecord
			if err := json.Unmarshal(event.Event.Payload, &row); err != nil {
				t.Fatal(err)
			}
			if row.RunID == result.RunID {
				if row.State != want {
					t.Fatalf("run state = %q, want %q", row.State, want)
				}
				return
			}
		}
	}
}

type selectionWireRequest struct {
	Model    string
	Messages []providerapi.Message
	Tools    []struct {
		Function struct{ Name string }
	}
}

func writeSelectionReply(w http.ResponseWriter, text string, calls ...providerapi.ToolCall) {
	w.Header().Set("Content-Type", "text/event-stream")
	toolCalls := make([]map[string]any, 0, len(calls))
	for index, call := range calls {
		toolCalls = append(toolCalls, map[string]any{
			"index": index, "id": call.ID, "function": map[string]string{"name": call.Name, "arguments": call.Arguments},
		})
	}
	delta := map[string]any{"content": text}
	finish := "stop"
	if len(calls) != 0 {
		delta["tool_calls"], finish = toolCalls, "tool_calls"
	}
	line, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}}})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", line)
}

func TestNativeSelectionBindingAndColdContinuation(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	type observation struct {
		instance, auth, header string
		request                selectionWireRequest
	}
	observed := make(chan observation, 16)
	provider := func(instance string) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var request selectionWireRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			observed <- observation{instance, r.Header.Get("Authorization"), r.Header.Get("X-Test"), request}
			writeSelectionReply(w, "answer")
		}))
		t.Cleanup(server.Close)
		return server
	}
	defaultProvider, router := provider("default"), provider("router")
	writeSelectionConfig(t, config, fmt.Sprintf(`{
		"model":"default/chat","roles":["reviewer"],"provider":{
		"default":{"options":{"baseURL":%q,"apiKey":"test-default","headers":{"X-Test":"hidden-default-header"}},"models":{"chat":{"id":"wire-default"}}},
		"router":{"options":{"baseURL":%q,"apiKey":"test-router","headers":{"X-Test":"hidden-router-header"}},"models":{"vendor/chat":{"id":"wire-router"}}},
		"pass":{"options":{"baseURL":%q}}},"chat":{"compaction":{"enabled":false},"task":{"enabled":false}}}`, defaultProvider.URL, router.URL, router.URL))
	log := session.NewMemoryTreeLog()
	l := newTestListener()
	c := startTestCore(t, config, l, log, openNative)
	chosenPeer := versionedPeer(t, l, 1, localipc.TurnSelection)
	oldPeer := versionedPeer(t, l, 0, "tree")
	start := func(l *testListener, peer *localipc.Client, id string, p localipc.StartTurnParams, instance, wireID, mode, role string) localipc.StartTurnResult {
		t.Helper()
		result := resultWire[localipc.StartTurnResult](t, callWire(t, peer, id, "start_turn", p), id)
		awaitTurn(t, l, result, completed)
		select {
		case got := <-observed:
			msg := got.request.Messages[1].Content
			if got.instance != instance || got.request.Model != wireID || !strings.Contains(msg, "Mode: "+mode+".") || !strings.Contains(msg, "Role: "+role+".") {
				t.Fatalf("provider observation = %+v", got)
			}
			if instance == "default" || wireID == "wire-router" {
				if got.auth != "Bearer test-"+instance || got.header != "hidden-"+instance+"-header" {
					t.Fatalf("wrong credentials for provider fixture: %+v", got)
				}
			}
		default:
			t.Fatal("turn completed without its selected provider request")
		}
		return result
	}
	old := start(l, oldPeer, "old", localipc.StartTurnParams{Workspace: dir, Input: "legacy fields only"}, "default", "wire-default", "agent", "general")
	start(l, oldPeer, "old-again", localipc.StartTurnParams{Workspace: dir, Input: "legacy continue", SessionID: &old.TreeID}, "default", "wire-default", "agent", "general")
	first := start(l, chosenPeer, "chosen", localipc.StartTurnParams{
		Workspace: dir, Input: "inspect", Model: new("router/vendor/chat"), Provider: new("router"), Role: new("reviewer"), Mode: new("plan"),
	}, "router", "wire-router", "plan", "reviewer")
	resume := localipc.StartTurnParams{Workspace: dir, Input: "continue", SessionID: &first.TreeID}
	before := readTree(t, log, first.TreeID)
	for _, tc := range []struct {
		params localipc.StartTurnParams
		code   localipc.CommandError
	}{
		{localipc.StartTurnParams{Driver: new("other")}, "binding_mismatch"},
		{localipc.StartTurnParams{Role: new("general")}, "binding_mismatch"},
		{localipc.StartTurnParams{Provider: new("default")}, "invalid_selection"},
	} {
		p := tc.params
		p.Workspace, p.Input, p.SessionID = resume.Workspace, resume.Input, resume.SessionID
		_, err := c.StartTurn(p)
		requireCode(t, err, tc.code)
	}
	if after := readTree(t, log, first.TreeID); len(after) != len(before) || len(observed) != 0 {
		t.Fatalf("rejected bindings changed the tree or dispatched requests: head=%d, requests=%d", len(after), len(observed))
	}
	providerOnly := resume
	providerOnly.Provider = new("router")
	start(l, chosenPeer, "inherited-plan", providerOnly, "router", "wire-router", "plan", "reviewer")
	switchModel := resume
	switchModel.Model, switchModel.Provider, switchModel.Mode = new("default/chat"), new("default"), new("agent")
	start(l, chosenPeer, "switch", switchModel, "default", "wire-default", "agent", "reviewer")
	start(l, oldPeer, "inherited-agent", resume, "default", "wire-default", "agent", "reviewer")
	start(l, chosenPeer, "empty-catalog", localipc.StartTurnParams{Workspace: dir, Input: "pass through", Model: new("pass/vendor/chat")}, "router", "vendor/chat", "agent", "general")
	explore := start(l, chosenPeer, "explore", localipc.StartTurnParams{Workspace: dir, Input: "explore", Role: new("explore"), Mode: new("agent")}, "default", "wire-default", "plan", "explore")
	start(l, chosenPeer, "explore-again", localipc.StartTurnParams{Workspace: dir, Input: "explore again", SessionID: &explore.TreeID, Mode: new("agent")}, "default", "wire-default", "plan", "explore")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	l = newTestListener()
	next := startTestCore(t, config, l, log, openNative)
	cold := versionedPeer(t, l, 1, localipc.TurnSelection)
	requireStatus(t, next, localipc.RunParams{TreeID: first.TreeID, RunID: first.RunID}, completed)
	start(l, cold, "cold", resume, "default", "wire-default", "agent", "reviewer")
	var records []driver.Selection
	for _, row := range readTree(t, log, first.TreeID) {
		if !strings.HasSuffix(row.At, "Z") {
			t.Fatalf("non-UTC event timestamp: %q", row.At)
		}
		if _, err := time.Parse(time.RFC3339Nano, row.At); err != nil {
			t.Fatal(err)
		}
		if row.Type != runStarted {
			continue
		}
		if bytes.Contains(row.Payload, []byte("test-router")) || bytes.Contains(row.Payload, []byte("hidden-")) || bytes.Contains(row.Payload, []byte("wire-")) {
			t.Fatalf("selection record leaked provider configuration: %s", row.Payload)
		}
		var start startRecord
		if err := json.Unmarshal(row.Payload, &start); err != nil {
			t.Fatal(err)
		}
		records = append(records, driver.Selection(start.Selection))
	}
	if len(records) != 5 {
		t.Fatalf("selections = %+v", records)
	}
	for i, record := range records {
		wantRef, wantProvider, wantMode, wantPermission := "router/vendor/chat", "router", driver.Plan, driver.Permission(0)
		if i >= 2 {
			wantRef, wantProvider, wantMode, wantPermission = "default/chat", "default", driver.Agent, driver.MutatingEffects
		}
		if record != (driver.Selection{Driver: driver.NativeID, Model: wantRef, Provider: wantProvider, Role: "reviewer", RequestedMode: wantMode, Mode: wantMode, Permission: wantPermission, BackendRef: first.TreeID}) {
			t.Fatalf("selection %d = %+v", i, record)
		}
	}
}

func TestExploreRootKeepsFirstPermissionAcrossCoreGenerations(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	var denials atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req selectionWireRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			t.Errorf("invalid provider request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		last := req.Messages[len(req.Messages)-1]
		switch {
		case last.Role == providerapi.RoleTool:
			if !strings.Contains(last.Content, "task is unavailable under the turn's permissions") {
				t.Errorf("unexpected task tool result: %s", last.Content)
			} else {
				denials.Add(1)
			}
		case last.Content == "resume explore":
			for _, tool := range req.Tools {
				if tool.Function.Name == "task" {
					t.Error("resumed explore root advertised task")
				}
			}
			writeSelectionReply(w, "", providerapi.ToolCall{
				ID: fmt.Sprintf("task-%d", len(req.Messages)), Name: "task", Arguments: `{"prompt":"unexpected child"}`,
			})
			return
		case last.Content == "unexpected child":
			t.Error("denied task reached the child provider")
		}
		writeSelectionReply(w, "done")
	}))
	defer provider.Close()
	writeConfig := func(taskEnabled bool) {
		writeSelectionConfig(t, config, fmt.Sprintf(`{"model":"test/model","provider":{"test":{"options":{"baseURL":%q}}},
			"chat":{"task":{"enabled":%t},"compaction":{"enabled":false}}}`, provider.URL, taskEnabled))
	}
	writeConfig(false)
	l, log := newTestListener(), session.NewMemoryTreeLog()
	c := startTestCore(t, config, l, log, openNative)
	first, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "first explore", Role: new(driver.RoleExplore)})
	if err != nil {
		t.Fatal(err)
	}
	awaitTurn(t, l, first, completed)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	writeConfig(true)
	l = newTestListener()
	next := startTestCore(t, config, l, log, openNative)
	for _, mode := range []*string{nil, new(string(driver.Agent))} {
		resumed, err := next.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "resume explore", SessionID: &first.TreeID, Mode: mode})
		if err != nil {
			t.Fatal(err)
		}
		awaitTurn(t, l, resumed, completed)
	}
	rows := readTree(t, log, first.TreeID)
	starts := 0
	for _, row := range rows {
		if row.Type != runStarted {
			continue
		}
		var start startRecord
		if err := json.Unmarshal(row.Payload, &start); err != nil {
			t.Fatal(err)
		}
		if start.Selection.Permission != 0 {
			t.Fatalf("explore permission on run %s = %v, want 0", start.RunID, start.Selection.Permission)
		}
		starts++
	}
	if tasks := taskSelections(t, rows); starts != 3 || denials.Load() != 2 || len(tasks) != 0 {
		t.Fatalf("starts = %d, denied direct task calls = %d, committed tasks = %+v", starts, denials.Load(), tasks)
	}
}

func TestSelectionRejectionsBeforeSessionOrModelRequest(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	var requests, starts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writeSelectionReply(w, "unexpected")
	}))
	defer server.Close()
	writeSelectionConfig(t, config, fmt.Sprintf(`{"model":"test/chat","provider":{
		"test":{"options":{"baseURL":%q},"models":{"chat":{}}},
		"locked":{"options":{"baseURL":%q,"apiKey":"{file:key-that-is-absent}"}},
		"invalid":{"options":{"baseURL":"invalid-url"}}}}`, server.URL, server.URL))
	log := session.NewMemoryTreeLog()
	hook := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
		starts.Add(1)
		return log.AppendEvent(ctx, id, seq, typ, raw)
	}}
	l := newTestListener()
	_ = startTestCore(t, config, l, hook, openNative)
	peer := versionedPeer(t, l, 1, localipc.TurnSelection)
	for i, tc := range []struct {
		p    localipc.StartTurnParams
		code string
	}{
		{localipc.StartTurnParams{Driver: new("missing")}, "unknown_driver"},
		{localipc.StartTurnParams{Model: new("missing/chat")}, "unknown_provider"},
		{localipc.StartTurnParams{Model: new("test/chat/unknown")}, "unknown_model"},
		{localipc.StartTurnParams{Model: new("locked/vendor/chat")}, "model_unavailable"},
		{localipc.StartTurnParams{Model: new("invalid/chat")}, "model_unavailable"},
		{localipc.StartTurnParams{Role: new("reviewer")}, "unknown_role"},
		{localipc.StartTurnParams{Role: new("web")}, "invalid_selection"},
		{localipc.StartTurnParams{Driver: new("")}, "invalid_selection"},
		{localipc.StartTurnParams{Provider: new("")}, "invalid_selection"},
		{localipc.StartTurnParams{Model: new("")}, "invalid_selection"},
		{localipc.StartTurnParams{Mode: new("")}, "invalid_selection"},
		{localipc.StartTurnParams{Role: new("")}, "invalid_selection"},
		{localipc.StartTurnParams{Model: new("chat")}, "invalid_selection"},
		{localipc.StartTurnParams{Model: new("test/ ")}, "invalid_selection"},
		{localipc.StartTurnParams{Model: new("test/chat"), Provider: new("locked")}, "invalid_selection"},
		{localipc.StartTurnParams{Mode: new("Agent")}, "invalid_selection"},
	} {
		tc.p.Workspace, tc.p.Input = dir, "reject me"
		id := fmt.Sprintf("invalid-%d", i)
		if got := callWire(t, peer, id, "start_turn", tc.p); got != (localipc.Error{Code: tc.code, RequestID: id}) {
			t.Fatalf("request %d = %#v, want %s", i, got, tc.code)
		}
	}
	if requests.Load() != 0 || starts.Load() != 0 {
		t.Fatalf("invalid selection started %d runs and %d requests", starts.Load(), requests.Load())
	}
	if _, err := os.Stat(filepath.Join(config, "platform", "v2", "native-sessions")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid selection created a Native backend session: %v", err)
	}
}

func TestInvalidTaskRoleDeclarationsAreConfigErrors(t *testing.T) {
	for _, roles := range []string{`["reviewer","reviewer"]`, `["general"]`, `["explore"]`, `["web"]`, `["Reviewer"]`, `["reviewer "]`, `[null]`, `null`, `"reviewer"`} {
		t.Run(roles, func(t *testing.T) {
			config, dir := t.TempDir(), t.TempDir()
			writeSelectionConfig(t, config, `{"model":"test/chat","provider":{"test":{"options":{"baseURL":"http://127.0.0.1"}}},"roles":`+roles+`}`)
			c := startTestCore(t, config, newTestListener(), session.NewMemoryTreeLog(), func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
				t.Error("invalid roles reached the Engine factory")
				return nil, errors.New("unexpected factory call")
			})
			_, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "reject invalid configuration"})
			requireCode(t, err, "config_error")
		})
	}
}

func TestCoreRegistersCodexAndKeepsNativeDefault(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	writeSelectionConfig(t, config, `{"model":"work/chat","provider":{"work":{"driver":"codex","executable":"codex"}}}`)
	c := startTestCore(t, config, newTestListener(), session.NewMemoryTreeLog(), func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
		t.Error("official provider reached the Native Engine factory")
		return nil, errors.New("unexpected factory call")
	})
	wantDrivers := []string{driver.NativeID, providerconfig.CodexDriver, providerconfig.ClaudeDriver, providerconfig.ACPDriver}
	if len(c.drivers) != len(wantDrivers) {
		t.Fatalf("unexpected production drivers: %v", c.drivers)
	}
	for _, id := range wantDrivers {
		if _, ok := c.drivers[id]; !ok {
			t.Fatalf("missing production driver %q", id)
		}
	}
	p := localipc.StartTurnParams{Workspace: workspace, Input: "run", Driver: new("codex")}
	_, err := c.StartTurn(p)
	requireCode(t, err, "config_error") // the test Core has a memory-only log
	p.Driver = nil
	_, err = c.StartTurn(p)
	requireCode(t, err, "config_error")
	if _, err := os.Lstat(filepath.Join(config, "platform", "v2", "auth")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected request accessed the authentication filesystem: %v", err)
	}
}

type countingDriver struct {
	caps              driver.Capabilities
	open, resume, run atomic.Int32
	close             atomic.Int32
}

func (d *countingDriver) Describe() driver.Capabilities { return d.caps }

func (d *countingDriver) Open(context.Context, driver.TurnSpec) (driver.Handle, error) {
	d.open.Add(1)
	return countingHandle{backend: d, ref: "opaque-session"}, nil
}

func (d *countingDriver) Resume(_ context.Context, ref string, _ driver.TurnSpec) (driver.Handle, error) {
	d.resume.Add(1)
	return countingHandle{backend: d, ref: ref}, nil
}

type countingHandle struct {
	backend *countingDriver
	ref     string
}

func (h countingHandle) Ref() string { return h.ref }

func (h countingHandle) RunTurn(context.Context, string, driver.TurnOptions) (string, error) {
	h.backend.run.Add(1)
	return "done", nil
}

func (h countingHandle) Close(context.Context) error { h.backend.close.Add(1); return nil }

func TestDriverCapabilityRejectionsBeforeBackendLifecycle(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	log := session.NewMemoryTreeLog()
	weak := &countingDriver{caps: driver.Capabilities{Modes: []driver.Mode{driver.Agent, driver.Plan}, Effects: driver.AllEffects}}
	approval := &countingDriver{caps: driver.Capabilities{Modes: []driver.Mode{driver.Agent}, Effects: driver.AllEffects, NeedsApprovalBridge: true}}
	noEffects := &countingDriver{caps: driver.Capabilities{Modes: []driver.Mode{driver.Agent}, Effects: driver.FileWrite}}
	l := newTestListener()
	c, err := start(t.Context(), config, startOptions{listen: l.listen, log: log, drivers: []driverRegistration{{"weak", weak}, {"approval", approval}, {"no_effects", noEffects}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	c.bindInteractions = nil
	for _, tc := range []struct {
		p    localipc.StartTurnParams
		code localipc.CommandError
	}{
		{localipc.StartTurnParams{Driver: new("weak"), Mode: new("plan")}, "strict_plan_unsupported"},
		{localipc.StartTurnParams{Driver: new("weak"), Role: new("explore"), Mode: new("agent")}, "strict_plan_unsupported"},
		{localipc.StartTurnParams{Driver: new("approval")}, "approval_unavailable"},
		{localipc.StartTurnParams{Driver: new("no_effects")}, "permission_unsupported"},
	} {
		tc.p.Workspace, tc.p.Input = dir, "must not dispatch"
		_, err := c.StartTurn(tc.p)
		requireCode(t, err, tc.code)
	}
	_, err = (driver.Selection{Driver: "weak", Role: driver.RoleGeneral, RequestedMode: driver.Agent}).Admit(weak.Describe(), driver.Admission{Ancestor: driver.Task, Requested: driver.MutatingEffects})
	if !errors.Is(err, driver.StrictPlanUnsupported) {
		t.Fatalf("weak Driver admitted a leaf from a read-only ancestor: %v", err)
	}
	path, _, workspaceID, err := resolveWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	treeID, runID := session.NewID(), session.NewID()
	selection := driver.Selection{Driver: "weak", Provider: "test", Model: "test/model", Role: driver.RoleGeneral, RequestedMode: driver.Agent,
		Mode: driver.Agent, Permission: driver.FileWrite | driver.Shell, BackendRef: "opaque-session"}
	appendSelectionTestRow(t, log, treeID, 0, runStarted, startRecord{RunID: runID, InstanceID: session.NewID(), Workspace: path, WorkspaceID: workspaceID, Selection: selectionRecord(selection)})
	appendSelectionTestRow(t, log, treeID, 1, runFinished, finishRecord{RunID: runID, State: completed})
	_, err = c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "resume", SessionID: &treeID})
	requireCode(t, err, "resume_unsupported")
	if rows := readTree(t, log, treeID); len(rows) != 2 {
		t.Fatalf("failed resume appended rows: %+v", rows)
	}
	for _, d := range []*countingDriver{weak, approval, noEffects} {
		if d.open.Load()+d.resume.Load()+d.run.Load()+d.close.Load() != 0 {
			t.Fatalf("inadmissible Driver entered its lifecycle: %+v", d)
		}
	}
}

func appendSelectionTestRow(t *testing.T, log *session.TreeLog, id string, seq int64, typ string, record any) {
	t.Helper()
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.AppendEvent(t.Context(), id, seq, typ, raw); err != nil {
		t.Fatal(err)
	}
}

func TestDriverRegistrationRejectsDuplicateIDs(t *testing.T) {
	d := &countingDriver{}
	for _, entries := range [][]driverRegistration{{{driver.NativeID, d}}, {{"test", d}, {"test", d}}} {
		if got, err := registerDrivers(entries); got != nil || err == nil || !strings.Contains(err.Error(), "duplicate driver") {
			t.Fatalf("duplicate driver registration = %v, %v", got, err)
		}
	}
}

func TestDriverHandleClosesOnceAcrossStartCommitOutcomes(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	for _, test := range []string{"normal", "unconfirmed", "shutdown"} {
		t.Run(test, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := &countingDriver{caps: driver.Capabilities{Modes: []driver.Mode{driver.Agent}, Effects: driver.AllEffects, NativeResume: true}}
				l, log := newTestListener(), session.NewMemoryTreeLog()
				appending, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				hook := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
					if typ == runStarted && test == "unconfirmed" {
						return session.TreeEvent{Seq: seq + 1, Type: typ, Payload: raw, At: "2026-01-01T00:00:00Z"}, session.ErrTreeCommitUnknown
					}
					row, err := log.AppendEvent(ctx, id, seq, typ, raw)
					if typ == runStarted && test == "shutdown" {
						close(appending)
						<-release
					}
					return row, err
				}}
				c, err := start(t.Context(), config, startOptions{listen: l.listen, log: hook, drivers: []driverRegistration{{"test", d}}})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = c.Close() })
				request := localipc.StartTurnParams{Workspace: dir, Input: test, Driver: new("test")}
				if test == "shutdown" {
					started := make(chan error, 1)
					go func() { _, err := c.StartTurn(request); started <- err }()
					<-appending
					closed := make(chan error, 1)
					go func() { closed <- c.Close() }()
					<-l.closed
					unblock()
					if err := errors.Join(<-started, <-closed); err != nil {
						t.Fatal(err)
					}
				} else {
					result, err := c.StartTurn(request)
					synctest.Wait()
					if test == "unconfirmed" {
						requireCode(t, err, errStorage)
					} else {
						if err != nil {
							t.Fatal(err)
						}
						requireStatus(t, c, localipc.RunParams{TreeID: result.TreeID, RunID: result.RunID}, completed)
						request.SessionID = &result.TreeID
						if _, err := c.StartTurn(request); err != nil {
							t.Fatal(err)
						}
						synctest.Wait()
					}
				}
				wantRun, wantClose, wantResume := int32(0), int32(1), int32(0)
				if test == "normal" {
					wantRun, wantClose, wantResume = 2, 2, 1
				}
				if d.open.Load() != 1 || d.resume.Load() != wantResume || d.run.Load() != wantRun || d.close.Load() != wantClose {
					t.Fatalf("handle ownership counts: open=%d resume=%d run=%d close=%d", d.open.Load(), d.resume.Load(), d.run.Load(), d.close.Load())
				}
			})
		})
	}
}
