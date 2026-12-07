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
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/core/testdata/codexfixture"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

type handoffCase struct {
	codexTaskFixture
	url      string
	engines  atomic.Int32
	mu       sync.Mutex
	requests []selectionWireRequest
}

type handoffSeedLog struct{ treeLog }

func (l handoffSeedLog) AppendEvent(ctx context.Context, id string, head int64, kind string, payload json.RawMessage) (session.TreeEvent, error) {
	row, err := l.treeLog.AppendEvent(ctx, id, head, kind, payload)
	var rename *os.LinkError
	if head != 0 || row.Seq != 0 || !errors.Is(err, os.ErrPermission) || !errors.As(err, &rename) ||
		rename.Op != "rename" || !strings.HasPrefix(filepath.Base(rename.Old), ".create-") {
		return row, err
	}
	// A refused staging-directory rename never published the seed. Retry
	// fixture setup once. All handoff appends have an established head.
	select {
	case <-ctx.Done():
		return row, ctx.Err()
	case <-time.After(25 * time.Millisecond):
		return l.treeLog.AppendEvent(ctx, id, head, kind, payload)
	}
}

func newHandoffCase(t *testing.T, respond func(http.ResponseWriter, string, providerapi.Message)) *handoffCase {
	t.Helper()
	f := &handoffCase{codexTaskFixture: newCodexTaskFixture(t, map[string]codexfixture.HostTurn{})}
	f.setup.RecordTurnHistory = true
	f.setBehavior(t, "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, input, last := schedulerRequest(t, r)
		f.mu.Lock()
		f.requests = append(f.requests, req)
		f.mu.Unlock()
		if respond != nil {
			respond(w, input, last)
		} else {
			writeSelectionReply(w, "local fixture reply")
		}
	}))
	t.Cleanup(server.Close)
	f.url = server.URL
	f.configure(t, schedulerChat(1, 2, 12, 0))
	return f
}

func (f *handoffCase) configure(t *testing.T, chat string) {
	t.Helper()
	chat = strings.Replace(chat, "{", `{"commands":{"edit":{"template":"Expanded $ARGUMENTS"}},`, 1)
	writeSelectionConfig(t, f.config, fmt.Sprintf(`{"model":"test/vendor/native","provider":{
		"test":{"protocol":"openai-chat","options":{"baseURL":%q},"models":{
			"vendor/native":{},"vendor/new":{},"vendor/narrow":{"contextWindow":384,"maxTokens":16}}},
		"work":{"driver":"codex","executable":%q},"alt":{"driver":"codex","executable":%q}},
		"mcp":{"enabled":true},"chat":%s}`, f.url, f.program, f.program, chat))
}

func (f *handoffCase) open(t *testing.T, log treeLog) (*Core, *testListener, *localipc.Client) {
	t.Helper()
	l := newTestListener()
	c, err := start(t.Context(), f.config, startOptions{
		listen: l.listen, log: handoffSeedLog{log}, idleFor: time.Hour, codexPolicy: allowFixturePolicy,
		factory: func(ctx context.Context, config, dir string, opts agent.OpenOptions) (workspaceEngine, error) {
			f.engines.Add(1)
			return openNative(ctx, config, dir, opts)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, l, handoffPeer(t, l)
}

func handoffPeer(t *testing.T, l *testListener) *localipc.Client {
	t.Helper()
	return versionedPeer(t, l, 5, "tree", localipc.TurnSelection, localipc.TurnHandoff, localipc.TurnDeadline, localipc.HumanInteractions)
}

func handoffStart(t *testing.T, peer *localipc.Client, id string, p localipc.StartTurnParams) localipc.StartTurnResult {
	t.Helper()
	return resultWire[localipc.StartTurnResult](t, callWire(t, peer, id, "start_turn", p), id)
}

func handoffPrepare(t *testing.T, peer *localipc.Client, p localipc.PrepareHandoffParams) localipc.PrepareHandoffResult {
	t.Helper()
	return resultWire[localipc.PrepareHandoffResult](t, callWire(t, peer, "prepare", localipc.PrepareHandoff, p), "prepare")
}

func handoffQueryRun(t *testing.T, peer *localipc.Client, run localipc.StartTurnResult) *localipc.TurnHandoffRecord {
	t.Helper()
	return resultWire[localipc.TurnHandoffResult](t, callWire(t, peer, "query", localipc.GetTurnHandoff, localipc.RunParams(run)), "query").Handoff
}

func confirmedHandoff(p localipc.PrepareHandoffParams, confirmation localipc.PrepareHandoffResult, input string) localipc.StartTurnParams {
	return localipc.StartTurnParams{Workspace: p.Workspace, SessionID: &p.TreeID, Driver: &p.Driver, Model: &p.Model,
		Provider: p.Provider, Mode: p.Mode, Input: input, Handoff: &localipc.HandoffConfirmation{
			Confirmed: true, BaseSeq: confirmation.BaseSeq, Body: confirmation.Body, ConfirmationSHA256: confirmation.ConfirmationSHA256,
		}}
}

func (f *handoffCase) switchParams(treeID, target, model string, body *string) localipc.PrepareHandoffParams {
	return localipc.PrepareHandoffParams{Workspace: f.work, TreeID: treeID, Driver: target, Model: model, Body: body}
}

func (f *handoffCase) nativeParams(input string, treeID *string) localipc.StartTurnParams {
	return localipc.StartTurnParams{Workspace: f.work, Input: input, SessionID: treeID}
}

func handoffFinish(t *testing.T, c *Core, l *testListener, run localipc.StartTurnResult, state string) {
	t.Helper()
	peer := connectTest(t, l)
	defer peer.Close()
	params := localipc.RunParams(run)
	waitCodexFixture(t, func() bool {
		reply := callWire(t, peer, "status", "status", params)
		if failure, ok := reply.(localipc.Error); ok {
			_, detail := c.Status(params)
			t.Fatalf("await run %s: %v (%v)", run.RunID, failure, detail)
		}
		got := resultWire[localipc.StatusResult](t, reply, "status").State
		if got == running {
			return false
		}
		if got != state {
			t.Fatalf("run %s ended in %s, want %s", run.RunID, got, state)
		}
		return true
	})
	waitTaskLease(t, c, run)
}

func handoffWireError(t *testing.T, frame localipc.Frame, id, code string) localipc.Error {
	t.Helper()
	failure, ok := frame.(localipc.Error)
	if !ok || failure.RequestID != id || failure.Code != code {
		t.Fatalf("reply for %s = %#v, want %s", id, frame, code)
	}
	return failure
}

func (f *handoffCase) requestsSeen() []selectionWireRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *handoffCase) officialHistory(t *testing.T, selection localipc.HandoffSelection) []string {
	t.Helper()
	path := filepath.Join(f.config, "platform", "v2", "auth", "codex", selection.Provider, ".fixture-thread-"+selection.BackendRef+".history")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var inputs []string
	for line := range bytes.Lines(raw) {
		var record codexfixture.Record
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, record.Text)
	}
	return inputs
}

func handoffMessage(body, input string) string {
	return fmt.Sprintf("User-confirmed handoff summary (%d UTF-8 bytes):\n%s\n\nCurrent request:\n%s", len(body), body, input)
}

const handoffSentinel = "HANDOFF_PRIVATE_BODY_9B5C"

func maxHandoffBody() string {
	prefix := "/not-a-command " + handoffSentinel + " 中文\t<>&\"\\\r\n\x01\u2028 "
	return prefix + strings.Repeat("<", driver.MaxHandoffBytes-len(prefix))
}

func TestHandoffRoundTripAcrossBackendsAndInstances(t *testing.T) {
	f := newHandoffCase(t, func(w http.ResponseWriter, input string, last providerapi.Message) {
		if input == "original Native" && last.Content == input {
			writeSelectionReply(w, strings.Repeat("已提交的可见回复", 450))
			return
		}
		writeSelectionReply(w, "visible fixture reply")
	})
	writeCoreRule(t, f.config, "AGENTS.md", "Independent developer rules for the receiver.")
	c, l, peer := f.open(t, f.log)
	first := handoffStart(t, peer, "native", f.nativeParams("original Native", nil))
	handoffFinish(t, c, l, first, completed)
	if handoffQueryRun(t, peer, first) != nil {
		t.Fatal("ordinary turn has a handoff record")
	}
	body := maxHandoffBody()
	target := f.switchParams(first.TreeID, "codex", "work/vendor/first", nil)
	draft := handoffPrepare(t, peer, target)
	if draft != handoffPrepare(t, peer, target) || !strings.Contains(draft.Body, "[Reply excerpt truncated]") ||
		!strings.Contains(draft.Body, "Previous turn status: completed\nPrevious turn model: test/vendor/native") {
		t.Fatalf("unexpected deterministic draft: %q", draft.Body)
	}
	if len(f.trace(t)) != 0 || len(f.requestsSeen()) != 1 || int64(len(readTree(t, f.log, first.TreeID))) != draft.BaseSeq ||
		len(taskTreeView(t, c, first.TreeID).Pending) != 0 {
		t.Fatal("preparation started a backend, added an event or created pending work")
	}
	target.Body = &body
	f.setBehavior(t, "handoff-early-output")
	var attempts []localipc.StartTurnResult
	var official []localipc.HandoffSelection
	var wantHistory [][]string
	maxIPC := 0
	refs := map[string]bool{first.TreeID: true}
	for i, model := range []string{"work/vendor/first", "work/vendor/second", "alt/vendor/third"} {
		target.Model = model
		confirmation := handoffPrepare(t, peer, target)
		input := fmt.Sprintf("Codex request %d", i)
		id := fmt.Sprintf("switch-%d", i)
		params := confirmedHandoff(target, confirmation, input)
		if confirmation.Body != body || confirmation.Bytes != driver.MaxHandoffBytes || confirmation.Target.BackendRef != "" ||
			confirmation.Target.Role != "general" || confirmation.Target.Mode != "agent" || confirmation.ConfirmationSHA256 == draft.ConfirmationSHA256 {
			t.Fatal("preparation changed the edited body or the target identity")
		}
		for _, frame := range []localipc.Frame{
			localipc.Request{InstanceID: c.instance, RequestID: id, Method: "start_turn", Params: params},
			localipc.Result{RequestID: "prepare", Value: confirmation},
		} {
			encoded, err := localipc.EncodeFrame(frame)
			if err != nil || len(encoded)-4 > localipc.MaxPayloadBytes {
				t.Fatalf("encoded IPC frame = %d bytes, %v", len(encoded), err)
			}
			maxIPC = max(maxIPC, len(encoded)-4)
		}
		run := handoffStart(t, peer, id, params)
		handoffFinish(t, c, l, run, completed)
		record := handoffQueryRun(t, peer, run)
		if run.TreeID != first.TreeID || record == nil || record.State != localipc.HandoffApplied ||
			record.SHA256 != confirmation.SHA256 || record.ConfirmationSHA256 != confirmation.ConfirmationSHA256 ||
			record.Source != confirmation.Source || record.Target != record.Effective.Selection || refs[record.Target.BackendRef] {
			t.Fatalf("incorrect applied target: %+v", record)
		}
		refs[record.Target.BackendRef] = true
		attempts, official = append(attempts, run), append(official, record.Target)
		wantHistory = append(wantHistory, []string{handoffMessage(body, input)})
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	before, engines := len(f.trace(t)), f.engines.Load()
	c, l, peer = f.open(t, f.log)
	for _, attempt := range attempts {
		if got := handoffQueryRun(t, peer, attempt); got == nil || got.State != localipc.HandoffApplied {
			t.Fatalf("cold delivery = %+v", got)
		}
	}
	if len(f.trace(t)) != before || f.engines.Load() != engines {
		t.Fatal("cold queries opened a backend")
	}
	resume := handoffStart(t, peer, "codex-resume", f.nativeParams("continue Codex", &first.TreeID))
	handoffFinish(t, c, l, resume, completed)
	wantHistory[2] = append(wantHistory[2], "continue Codex")
	if countMethod(f.methods(t), "thread/start") != 3 || countMethod(f.methods(t), "thread/resume") != 1 {
		t.Fatalf("incorrect backend binding calls: %v", f.methods(t))
	}
	for i, selection := range official {
		if got := f.officialHistory(t, selection); !slices.Equal(got, wantHistory[i]) {
			t.Fatalf("Codex history %d has %d entries or changed its input", i, len(got))
		}
	}
	target = f.switchParams(first.TreeID, "native", "test/vendor/new", &body)
	confirmation := handoffPrepare(t, peer, target)
	back := handoffStart(t, peer, "back-native", confirmedHandoff(target, confirmation, "/edit 中文指令"))
	handoffFinish(t, c, l, back, completed)
	last := handoffQueryRun(t, peer, back)
	if back.TreeID != first.TreeID || last == nil || last.State != localipc.HandoffApplied ||
		last.Target.Driver != driver.NativeID || refs[last.Effective.Selection.BackendRef] {
		t.Fatalf("did not switch to a new Native private root: %+v", last)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c, l, peer = f.open(t, f.log)
	resume = handoffStart(t, peer, "native-resume", f.nativeParams("continue Native", &first.TreeID))
	handoffFinish(t, c, l, resume, completed)
	requests := f.requestsSeen()
	joined := handoffMessage(body, "Expanded 中文指令")
	if len(requests) != 3 || requests[1].Model != "vendor/new" ||
		!slices.Equal(userMessages(requests[1]), []string{joined}) ||
		!slices.Equal(userMessages(requests[2]), []string{joined, "continue Native"}) {
		t.Fatal("Native did not send one verbatim combined user message and replay it from the new history")
	}
	store := nativeV2Store(t, f.config)
	for ref, want := range map[string][]string{first.TreeID: {"original Native"}, last.Target.BackendRef: {joined, "continue Native"}} {
		records, err := store.Records(t.Context(), ref, 0)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, record := range records {
			if record.Message.Role == providerapi.RoleUser {
				got = append(got, record.Message.Content)
			}
		}
		if !slices.Equal(want, got) {
			t.Fatalf("private root %s user records = %d; want %d exact records", ref, len(got), len(want))
		}
	}
	subscriber := handoffPeer(t, l)
	if boundary := subscribeWire(t, subscriber, "stale", first.TreeID, draft.BaseSeq); boundary.Mode != "snapshot" {
		t.Fatal("the old cursor should precede the cold subscription window")
	}
	snapshot := readWire(t, subscriber)
	encoded, err := localipc.EncodeFrame(snapshot)
	if err != nil || bytes.Contains(encoded, []byte(handoffSentinel)) {
		t.Fatal("snapshot leaked the handoff body or failed to encode")
	}
	if r := handoffQueryRun(t, peer, attempts[0]); r == nil || r.State != localipc.HandoffApplied {
		t.Fatal("handoff metadata was evicted along with the subscription window")
	}
	maxRPC := 0
	for _, row := range f.trace(t) {
		if row.Method == "turn/start" {
			if row.WireBytes <= 0 || row.WireBytes > 1<<20 {
				t.Fatalf("actual stdio line including LF = %d bytes", row.WireBytes)
			}
			maxRPC = max(maxRPC, row.WireBytes)
		}
	}
	t.Logf("largest observed JSONL line %d bytes, handoff IPC payload %d bytes, Codex stdin line %d bytes",
		assertHandoffJSONL(t, f, first.TreeID), maxIPC, maxRPC)
}

func userMessages(request selectionWireRequest) []string {
	var inputs []string
	for _, message := range request.Messages {
		if message.Role == providerapi.RoleUser {
			inputs = append(inputs, message.Content)
		}
	}
	return inputs
}

func assertHandoffJSONL(t *testing.T, f *handoffCase, treeID string) int {
	t.Helper()
	log, err := os.ReadFile(filepath.Join(f.config, "platform", "v2", "trees", treeID, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	maxLine := 0
	for line := range bytes.Lines(log) {
		if len(line) > 256<<10 || !bytes.HasSuffix(line, []byte{'\n'}) || bytes.Contains(line, []byte(handoffSentinel)) {
			t.Fatalf("invalid or private JSONL line of %d bytes", len(line))
		}
		maxLine = max(maxLine, len(line))
	}
	return maxLine
}
