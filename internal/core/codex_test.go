package core

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

type codexInstall struct{ path, root string }

func newCodexInstall(t *testing.T) codexInstall {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// Real agentenv excludes system temp directories for installations and
	// credential roots. A private, disposable sibling passes that check.
	base, err := os.MkdirTemp(home, "starscode-codex-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(base); err != nil {
			t.Error(err)
		}
	})
	dir, err := pathsecurity.RealPath(base)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	name := fakeCodexName
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, raw, 0o700); err != nil {
		t.Fatal(err)
	}
	return codexInstall{path, dir}
}

type codexCase struct {
	config, work string
	log          *session.TreeLog
	setup        fakeCodexScenario
	host         *Core
}

func (install codexInstall) scenario(t *testing.T, behavior, configFields string) *codexCase {
	t.Helper()
	base, err := os.MkdirTemp(install.root, "case-")
	if err != nil {
		t.Fatal(err)
	}
	f := &codexCase{config: filepath.Join(base, "config"), work: filepath.Join(base, "workspace")}
	for _, dir := range []string{f.config, f.work} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.writeConfig(t, install.path, configFields)
	f.setBehavior(t, behavior)
	f.log, err = session.OpenTreeLog(f.config)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *codexCase) writeConfig(t *testing.T, executable, fields string) {
	t.Helper()
	writeSelectionConfig(t, f.config, fmt.Sprintf(`{"model":"work/vendor/model","provider":{
		"work":{"driver":"codex","executable":%q},"alt":{"driver":"codex","executable":%q}}%s}`, executable, executable, fields))
}

func (f *codexCase) setBehavior(t *testing.T, behavior string) {
	t.Helper()
	f.setup.Config, f.setup.Behavior = f.config, behavior
	raw, err := json.Marshal(f.setup)
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, fakeCodexConfig, string(raw))
}

func (f *codexCase) write(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.work, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *codexCase) core(t *testing.T, log treeLog, policy func(context.Context) error) (*Core, *testListener) {
	t.Helper()
	l := newTestListener()
	c, err := start(t.Context(), f.config, startOptions{
		listen: l.listen, log: log, idleFor: time.Hour, codexPolicy: policy,
		factory: func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
			t.Error("Codex reached the Native engine factory")
			return nil, errors.New("unexpected Native engine")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	f.host = c
	return c, l
}

func allowFixturePolicy(context.Context) error { return nil }

func (f *codexCase) params() localipc.StartTurnParams {
	return localipc.StartTurnParams{Workspace: f.work, Driver: new("codex"), Input: fakeCodexInput}
}

func (f *codexCase) start(t *testing.T, c *Core, params localipc.StartTurnParams) localipc.StartTurnResult {
	t.Helper()
	run, err := c.StartTurn(params)
	if err != nil {
		t.Fatalf("start Codex: %v (fixture trace %v)", err, f.methods(t))
	}
	return run
}

func (f *codexCase) trace(t *testing.T) []fakeCodexRecord {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.work, fakeCodexTrace))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var rows []fakeCodexRecord
	for {
		line, remainder, ok := bytes.Cut(raw, []byte{'\n'})
		if !ok {
			return rows
		}
		var row fakeCodexRecord
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatal(err)
		}
		rows, raw = append(rows, row), remainder
	}
}

func (f *codexCase) methods(t *testing.T) []string {
	t.Helper()
	var methods []string
	for _, row := range f.trace(t) {
		methods = append(methods, row.Method)
	}
	return methods
}

func waitCodexFixture(t *testing.T, condition func() bool) {
	t.Helper()
	until := time.Now().Add(8 * time.Second)
	for !condition() {
		if time.Now().After(until) {
			t.Fatal("Codex fixture did not reach its expected state")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *codexCase) awaitMethod(t *testing.T, method string) {
	t.Helper()
	waitCodexFixture(t, func() bool { return slices.Contains(f.methods(t), method) })
}

func readCodexTree(t *testing.T, log treeLog, treeID string) []session.TreeEvent {
	t.Helper()
	replay, err := log.OpenReplay(t.Context(), treeID, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Close()
	var events []session.TreeEvent
	for {
		page, err := replay.Next(t.Context(), 64)
		if err != nil && err != io.EOF {
			t.Fatal(err)
		}
		events = append(events, page...)
		if len(page) == 0 || err == io.EOF {
			return events
		}
	}
}

func (f *codexCase) finish(t *testing.T, run localipc.StartTurnResult, state string) finishRecord {
	t.Helper()
	var got finishRecord
	waitCodexFixture(t, func() bool {
		for _, row := range readCodexTree(t, f.log, run.TreeID) {
			if row.Type == runFinished {
				var finish finishRecord
				if err := json.Unmarshal(row.Payload, &finish); err != nil {
					t.Fatal(err)
				}
				if finish.RunID == run.RunID {
					got = finish
					return true
				}
			}
		}
		return false
	})
	if got.State != state || got.ReclaimScope != proctree.Tree || got.ReclaimError != "" {
		t.Fatalf("finish = %+v, want state %s and confirmed tree reclamation (fixture %v)", got, state, f.methods(t))
	}
	tree := f.host.tree(run.TreeID)
	defer f.host.releaseTree(tree)
	waitCodexFixture(t, func() bool { return tree.lease.Load() == nil })
	return got
}

func TestCodexStartupAndAdmission(t *testing.T) {
	install := newCodexInstall(t)
	for _, test := range []struct {
		name, fields, behavior string
		change                 func(*localipc.StartTurnParams)
		policy                 string
		unreadablePolicy       bool
		memory, badProgram     bool
		code, detail           string
		probes, launches       int
	}{
		{name: "ephemeral", memory: true, code: "config_error", detail: "ephemeral"},
		{name: "missing instance", change: func(p *localipc.StartTurnParams) { p.Model = new("missing/vendor/model") }, code: "config_error", detail: "official instance"},
		{name: "wrong program", badProgram: true, code: "config_error", detail: "executable"},
		{name: "unknown version", behavior: "unknown-version", code: "config_error", detail: "0.171.0", probes: 1},
		{name: "keyring required", policy: "cli_auth_credentials_store = 'keyring'", code: "config_error", detail: "cli_auth_credentials_store must be file", probes: 1},
		{name: "MCP keyring required", policy: "mcp_oauth_credentials_store = 'keyring'", code: "config_error", detail: "mcp_oauth_credentials_store must be file", probes: 1},
		{name: "unreadable policy", unreadablePolicy: true, code: "config_error", detail: "cannot read a regular policy file", probes: 1},
		{name: "illegal policy table", policy: "[network] trailing-text", code: "config_error", detail: "cannot parse managed TOML policy", probes: 1},
		{name: "empty policy value", policy: "allowed_sandbox_modes =", code: "config_error", detail: "cannot parse managed TOML policy", probes: 1},
		{name: "handshake version", behavior: "bad-handshake-version", code: "engine_error", detail: "unexpected build", probes: 1, launches: 1},
		{name: "handshake home", behavior: "bad-handshake-home", code: "engine_error", detail: "or home", probes: 1, launches: 1},
		{name: "effective config", behavior: "bad-config", code: "engine_error", detail: "effective configuration", probes: 1, launches: 1},
		{name: "requirements", behavior: "bad-requirements", code: "engine_error", detail: "managed requirements", probes: 1, launches: 1},
		{name: "finite steps", fields: `,"chat":{"max_iterations":1}`, code: "step_limit_unsupported", detail: "step_limit_unsupported"},
		{name: "plan", change: func(p *localipc.StartTurnParams) { p.Mode = new("plan") }, code: "strict_plan_unsupported", detail: "strict_plan_unsupported"},
		{name: "explore", change: func(p *localipc.StartTurnParams) { p.Role = new("explore") }, code: "strict_plan_unsupported", detail: "strict_plan_unsupported"},
		{name: "MCP disabled", fields: `,"mcp":{"enabled":false}`, code: "permission_unsupported", detail: "permission_unsupported"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := install.scenario(t, test.behavior, test.fields)
			if test.badProgram {
				invalid := filepath.Join(filepath.Dir(f.work), "codex-invalid.exe")
				if err := os.WriteFile(invalid, []byte("invalid program"), 0o700); err != nil {
					t.Fatal(err)
				}
				f.writeConfig(t, invalid, test.fields)
			}
			log := f.log
			if test.memory {
				log = session.NewMemoryTreeLog()
			}
			policy := allowFixturePolicy
			if test.policy != "" || test.unreadablePolicy {
				const name = "fixture-requirements.toml"
				path := filepath.Join(f.work, name)
				if test.unreadablePolicy {
					if err := os.Mkdir(path, 0o700); err != nil {
						t.Fatal(err)
					}
				} else {
					f.write(t, name, test.policy)
				}
				policy = func(ctx context.Context) error {
					return agentenv.CheckCodexPolicyFile(ctx, func() (string, error) { return path, nil })
				}
			}
			c, _ := f.core(t, log, policy)
			params := f.params()
			if test.change != nil {
				test.change(&params)
			}
			result, err := c.StartTurn(params)
			requireCode(t, err, localipc.CommandError(test.code))
			if result != (localipc.StartTurnResult{}) || !strings.Contains(err.Error(), test.detail) {
				t.Fatalf("admission = %+v, %v", result, err)
			}
			methods := f.methods(t)
			if countMethod(methods, "version") != test.probes || countMethod(methods, "launch") != test.launches ||
				countMethod(methods, "eof") != test.launches || slices.Contains(methods, "thread/start") {
				t.Fatalf("startup trace = %v", methods)
			}
			if test.probes == 0 {
				if _, err := os.Lstat(filepath.Join(f.config, "platform", "v2", "auth")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("pre-probe refusal changed the auth directory: %v", err)
				}
			}
		})
	}
}

func TestCodexManagedApprovalPolicyUnion(t *testing.T) {
	install := newCodexInstall(t)
	for _, test := range []struct{ behavior, rejection string }{
		{"approval-list-mixed", ""},
		{"approval-list-empty", ""},
		{"approval-list-granular", "managed requirements conflict"},
		{"approval-list-other", "managed requirements conflict"},
		{"approval-list-malformed", "invalid Codex granular approval policy"},
	} {
		t.Run(test.behavior, func(t *testing.T) {
			f := install.scenario(t, test.behavior, "")
			c, _ := f.core(t, f.log, allowFixturePolicy)
			run, err := c.StartTurn(f.params())
			if test.rejection == "" {
				if err != nil {
					t.Fatal(err)
				}
				f.finish(t, run, completed)
				return
			}
			requireCode(t, err, "engine_error")
			methods := f.methods(t)
			if !strings.Contains(err.Error(), test.rejection) || slices.Contains(methods, "thread/start") ||
				countMethod(methods, "launch") != 1 || countMethod(methods, "eof") != 1 {
				t.Fatalf("managed approval policy = %v, trace %v", err, methods)
			}
		})
	}
}

func countMethod(methods []string, method string) int {
	count := 0
	for _, candidate := range methods {
		if candidate == method {
			count++
		}
	}
	return count
}

func TestCodexIsolatedThreadBindingAndRestart(t *testing.T) {
	f := newCodexInstall(t).scenario(t, "", "")
	t.Setenv("STARSCODE_FIXTURE_SECRET", "host-only-secret")
	t.Setenv("OPENAI_API_KEY", "host-only-key")
	c, _ := f.core(t, f.log, allowFixturePolicy)
	first := f.start(t, c, f.params())
	f.finish(t, first, completed)
	otherParams := f.params()
	otherParams.Model = new("alt/acme/nested/model")
	second := f.start(t, c, otherParams)
	f.finish(t, second, completed)
	if first.TreeID == second.TreeID || first.TreeID == fakeCodexThread || second.TreeID == fakeCodexThreadAlt {
		t.Fatalf("invalid Core tree IDs: %v, %v", first, second)
	}
	for _, instance := range []string{"work", "alt"} {
		credential := filepath.Join(f.config, "platform", "v2", "auth", "codex", instance, "auth.json")
		if err := os.WriteFile(credential, []byte("synthetic-"+instance), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	params := f.params()
	params.SessionID = &first.TreeID
	params.Driver = nil
	warm := f.start(t, c, params)
	f.finish(t, warm, completed)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	before := len(f.trace(t))
	c, _ = f.core(t, f.log, allowFixturePolicy)
	view, err := c.Status(localipc.RunParams{TreeID: warm.TreeID, RunID: warm.RunID})
	if err != nil || view.State != completed || len(f.trace(t)) != before {
		t.Fatalf("cold status = %+v, %v, fixture trace = %v", view, err, f.methods(t))
	}
	cold := f.start(t, c, params)
	f.finish(t, cold, completed)
	for _, entry := range []struct {
		treeID, instance, model, ref string
	}{
		{first.TreeID, "work", "work/vendor/model", fakeCodexThread},
		{second.TreeID, "alt", "alt/acme/nested/model", fakeCodexThreadAlt},
	} {
		for _, row := range readCodexTree(t, f.log, entry.treeID) {
			if row.Type != runStarted {
				continue
			}
			var start startRecord
			if err := json.Unmarshal(row.Payload, &start); err != nil {
				t.Fatal(err)
			}
			s := start.Selection
			if s.Driver != "codex" || s.Model != entry.model || s.Provider != entry.instance || s.BackendRef != entry.ref ||
				s.Permission != driver.MutatingEffects || start.Budget.LimitedSteps {
				t.Fatalf("binding = %+v, budget = %+v", s, start.Budget)
			}
		}
	}
	wantStart := []fakeCodexRecord{
		{Method: "thread/start", Instance: "work", Model: "vendor/model"},
		{Method: "thread/start", Instance: "alt", Model: "acme/nested/model"},
	}
	var starts []fakeCodexRecord
	for _, row := range f.trace(t) {
		if row.Method == "thread/start" {
			starts = append(starts, row)
		}
		if row.Method == "thread/resume" && (row.Instance != "work" || row.Thread != fakeCodexThread) {
			t.Fatalf("unexpected resume: %+v", row)
		}
	}
	if !slices.Equal(starts, wantStart) || countMethod(f.methods(t), "thread/resume") != 2 {
		t.Fatalf("thread trace = %v (starts %v)", f.methods(t), starts)
	}

	persisted := filepath.Join(f.config, "platform", "v2", "auth", "codex", "work", ".fixture-thread")
	for _, behavior := range []string{"wrong-id", "busy", "wrong-model", "wrong-policy", "deleted"} {
		t.Run(behavior, func(t *testing.T) {
			f.setBehavior(t, behavior)
			if behavior == "deleted" {
				if err := os.Remove(persisted); err != nil {
					t.Fatal(err)
				}
			}
			before := len(f.methods(t))
			_, err := c.StartTurn(params)
			requireCode(t, err, "engine_error")
			methods := f.methods(t)[before:]
			if countMethod(methods, "thread/resume") != 1 || countMethod(methods, "eof") != 1 ||
				slices.Contains(methods, "thread/start") || slices.Contains(methods, "turn/start") {
				t.Fatalf("failed resume trace = %v", methods)
			}
		})
	}
	before = len(f.methods(t))
	params.Model = new("alt/acme/nested/model")
	_, err = c.StartTurn(params)
	requireCode(t, err, "binding_mismatch")
	if len(f.methods(t)) != before {
		t.Fatal("a different instance reached the backend")
	}
}

func TestCodexStreamIPCAndColdReplay(t *testing.T) {
	f := newCodexInstall(t).scenario(t, "events", "")
	c, l := f.core(t, f.log, allowFixturePolicy)
	params := f.params()
	params.Input = "第一轮 \"输入\"\n"
	wantInputs := []string{params.Input}
	run := f.start(t, c, params)
	captured := captureCodexRun(t, l, run, func() { f.write(t, ".allow-events", "go") })
	assertCodexProjection(t, captured, false)
	f.finish(t, run, completed)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	log, err := session.OpenTreeLog(f.config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.work, ".allow-events")); err != nil {
		t.Fatal(err)
	}
	c, l = f.core(t, log, allowFixturePolicy)
	params.SessionID = &run.TreeID
	params.Input = "第二轮 \\ 继续 😀"
	wantInputs = append(wantInputs, params.Input)
	second := f.start(t, c, params)
	secondCaptured := captureCodexRun(t, l, second, func() { f.write(t, ".allow-events", "go") })
	assertCodexProjection(t, secondCaptured, true)
	f.finish(t, second, completed)
	var inputs []string
	for _, row := range f.trace(t) {
		if row.Method == "turn/start" {
			inputs = append(inputs, row.Text)
		}
	}
	if !slices.Equal(inputs, wantInputs) {
		t.Fatalf("backend received input %q, want %q", inputs, wantInputs)
	}
	encoded, err := os.ReadFile(filepath.Join(f.config, "platform", "v2", "trees", run.TreeID, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for len(encoded) > 0 {
		line, rest, ok := bytes.Cut(encoded, []byte{'\n'})
		if !ok || len(line)+1 > 256<<10 || !json.Valid(line) || !utf8.Valid(line) {
			t.Fatalf("invalid serialized v2 line with %d bytes including newline", len(line)+1)
		}
		if bytes.Contains(line, []byte(fakeCodexPrivateRPC)) || bytes.Contains(line, []byte(fakeCodexStderr)) ||
			bytes.Contains(line, []byte(fakeCodexImagePath)) {
			t.Fatal("raw protocol detail, stderr or image path was stored in the v2 log")
		}
		encoded = rest
	}
	before := len(f.methods(t))
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	cold, coldListener := f.core(t, log, allowFixturePolicy)
	requireStatus(t, cold, localipc.RunParams{TreeID: second.TreeID, RunID: second.RunID}, completed)
	events := readCodexTree(t, log, run.TreeID)
	outputs := codexOutputs(t, events)
	if !reflect.DeepEqual(captured, outputs[run.RunID]) || !reflect.DeepEqual(secondCaptured, outputs[second.RunID]) {
		t.Fatal("live IPC driver events differ from the committed replay")
	}
	assertCodexProjection(t, outputs[run.RunID], false)
	assertCodexProjection(t, outputs[second.RunID], true)
	wire := connectCodexTest(t, coldListener)
	if r := subscribeWire(t, wire, "cold", run.TreeID, 0); r.Mode != "snapshot" {
		t.Fatalf("cold subscription mode = %s", r.Mode)
	}
	view := readWire(t, wire).(localipc.Snapshot).View
	if view.TreeState[0].State != completed || view.Seq != events[len(events)-1].Seq || len(view.PartialText) != 1 ||
		!view.PartialText[0].Truncated || !strings.HasPrefix(fakeCodexText(), view.PartialText[0].Text) {
		t.Fatalf("unexpected cold projection state: seq %d, nodes %v", view.Seq, view.TreeState)
	}
	for _, started := range []localipc.StartTurnResult{run, second} {
		rows := queryRules(t, cold, started, 0)
		if len(rows) != 1 || rows[0].State != driver.RulesEmpty {
			t.Fatalf("cold rules state = %v", rows)
		}
	}
	if len(f.methods(t)) != before {
		t.Fatal("cold replay started Codex")
	}
}

func TestCodexResumeUsageSnapshotAdvancesBaseline(t *testing.T) {
	install := newCodexInstall(t)
	for _, stage := range []string{"before-response", "after-response"} {
		t.Run(stage, func(t *testing.T) {
			f := install.scenario(t, "events", "")
			f.write(t, ".allow-events", "go")
			c, _ := f.core(t, f.log, allowFixturePolicy)
			params := f.params()
			first := f.start(t, c, params)
			f.finish(t, first, completed)

			f.setup.UsageReplay = stage
			f.setBehavior(t, "events")
			params.SessionID = &first.TreeID
			second := f.start(t, c, params)
			f.finish(t, second, completed)
			outputs := codexOutputs(t, readCodexTree(t, f.log, second.TreeID))
			assertCodexProjection(t, outputs[first.RunID], false)
			assertCodexProjection(t, outputs[second.RunID], true)
		})
	}
}

func codexOutputs(t *testing.T, events []session.TreeEvent) map[string][]outputRecord {
	t.Helper()
	out := make(map[string][]outputRecord)
	for _, row := range events {
		if row.Type == driverOutput {
			var output outputRecord
			if err := json.Unmarshal(row.Payload, &output); err != nil {
				t.Fatal(err)
			}
			out[output.RunID] = append(out[output.RunID], output)
		}
	}
	return out
}

func connectCodexTest(t *testing.T, listener *testListener) *localipc.Client {
	t.Helper()
	server, peer := net.Pipe()
	if err := peer.SetDeadline(time.Now().Add(12 * time.Second)); err != nil {
		t.Fatal(err)
	}
	listener.incoming <- server
	return connectWire(t, peer)
}

func captureCodexRun(t *testing.T, listener *testListener, run localipc.StartTurnResult, release func()) []outputRecord {
	t.Helper()
	wire := connectCodexTest(t, listener)
	defer wire.Close()
	switch r := subscribeWire(t, wire, "codex", run.TreeID, 0); r.Mode {
	case "snapshot":
		_ = readWire(t, wire).(localipc.Snapshot)
	case "replay":
	default:
		t.Fatalf("initial subscription mode = %s", r.Mode)
	}
	release()
	var out []outputRecord
	for {
		frame := readWire(t, wire).(localipc.Event)
		raw, err := localipc.EncodeFrame(frame)
		if err != nil || binary.BigEndian.Uint32(raw[:4]) > 1<<20 {
			t.Fatalf("IPC frame does not fit: %v", err)
		}
		if bytes.Contains(raw, []byte(fakeCodexPrivateRPC)) || bytes.Contains(raw, []byte(fakeCodexStderr)) ||
			bytes.Contains(raw, []byte(fakeCodexImagePath)) {
			t.Fatal("raw protocol detail, stderr or image path reached IPC")
		}
		switch frame.Event.Type {
		case driverOutput:
			var output outputRecord
			if err := json.Unmarshal(frame.Event.Payload, &output); err != nil {
				t.Fatal(err)
			}
			out = append(out, output)
		case runFinished:
			return out
		}
	}
}

func assertCodexProjection(t *testing.T, outputs []outputRecord, resumed bool) {
	t.Helper()
	var text, thinking strings.Builder
	var usage []providerapi.Usage
	var tools []string
	for _, row := range outputs {
		e := row.Event
		if !utf8.ValidString(e.Text) {
			t.Fatal("event split a UTF-8 rune")
		}
		switch e.Type {
		case "delta":
			text.WriteString(e.Text)
		case "thinking":
			thinking.WriteString(e.Text)
		case "usage":
			usage = append(usage, *e.Usage)
		case "tool_start", "tool_progress", "tool_end":
			tools = append(tools, e.Type+"/"+e.Tool+"/"+e.Text)
		}
	}
	if text.String() != fakeCodexText() || thinking.String() != "outline done" {
		t.Fatalf("wrong projected text or summary: %d bytes, summary %q", text.Len(), thinking.String())
	}
	want := []providerapi.Usage{
		{InputTokens: 7, OutputTokens: 3, TotalTokens: 13, CacheReadTokens: 2, CacheWriteTokens: 1},
		{InputTokens: 9, OutputTokens: 3, TotalTokens: 15, CacheReadTokens: 2, CacheWriteTokens: 1},
	}
	if resumed {
		want = []providerapi.Usage{
			{InputTokens: 11, OutputTokens: 5, TotalTokens: 22, CacheReadTokens: 4, CacheWriteTokens: 2},
			{InputTokens: 5, OutputTokens: 2, TotalTokens: 9, CacheReadTokens: 1, CacheWriteTokens: 1},
		}
	}
	if !slices.Equal(usage, want) {
		t.Fatalf("usage = %+v, want %+v", usage, want)
	}
	if !slices.Equal(tools, []string{
		"tool_start/shell/", "tool_progress/shell/output", "tool_end/shell/completed",
		"tool_start/view_image/", "tool_end/view_image/",
	}) {
		t.Fatalf("tool lifecycle = %v", tools)
	}
}
