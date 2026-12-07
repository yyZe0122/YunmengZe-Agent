package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/core/testdata/codexfixture"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/codex"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

type codexTaskFixture struct {
	*codexCase
	program string
}

func newCodexTaskFixture(t *testing.T, turns map[string]codexfixture.HostTurn) codexTaskFixture {
	t.Helper()
	install := newCodexInstall(t)
	f := install.scenario(t, "", "")
	f.setup.HostTurns = turns
	f.setBehavior(t, "")
	return codexTaskFixture{f, install.path}
}

func (f codexTaskFixture) configFor(t *testing.T, url, chat, subagent string, mcp bool) {
	t.Helper()
	writeSelectionConfig(t, f.config, fmt.Sprintf(`{"model":"test/vendor/native","models":{"subagent":%q},"roles":["reviewer"],
		"provider":{"test":{"protocol":"openai-chat","options":{"baseURL":%q},"models":{"vendor/native":{}}},
		"work":{"driver":"codex","executable":%q},"alt":{"driver":"codex","executable":%q}},
		"mcp":{"enabled":%t},"chat":%s}`, subagent, url, f.program, f.program, mcp, chat))
}

func (f codexTaskFixture) open(t *testing.T, log treeLog, hooks worktreeTestHooks) (*Core, *testListener) {
	t.Helper()
	l := newTestListener()
	c, err := start(t.Context(), f.config, startOptions{listen: l.listen, log: log,
		idleFor: time.Hour, codexPolicy: allowFixturePolicy, worktreeTests: hooks})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	f.host = c
	return c, l
}

func (f codexTaskFixture) startOfficial(t *testing.T, c *Core, input string, resume *string) localipc.StartTurnResult {
	t.Helper()
	return f.start(t, c, localipc.StartTurnParams{Workspace: f.work, Input: input, SessionID: resume,
		Driver: new(codex.ID), Model: new("work/vendor/model")})
}

func fixtureTask(id, arguments string) codexfixture.HostCall {
	return codexfixture.HostCall{ID: id, CallID: "item-" + strings.Trim(id, `"`), Arguments: json.RawMessage(arguments)}
}

func taskReply(t *testing.T, row codexfixture.Record) map[string]string {
	t.Helper()
	var response struct {
		ContentItems []struct{ Text string }
	}
	if err := json.Unmarshal([]byte(row.Text), &response); err != nil || len(response.ContentItems) != 1 {
		t.Fatalf("invalid task response: %+v", row)
	}
	var text map[string]string
	if err := json.Unmarshal([]byte(response.ContentItems[0].Text), &text); err != nil {
		t.Fatalf("invalid task response text: %v", err)
	}
	return text
}

func awaitTaskInteraction(t *testing.T, c *Core, run localipc.StartTurnResult, kind string) localipc.InteractionParams {
	t.Helper()
	var params localipc.InteractionParams
	waitCodexFixture(t, func() bool {
		view := taskTreeView(t, c, run.TreeID)
		for _, pending := range view.Pending {
			if pending.Kind == kind {
				params = localipc.InteractionParams{TreeID: run.TreeID, TaskID: pending.TaskID, Kind: kind, ID: pending.ID}
				return true
			}
		}
		if len(view.TreeState) != 0 && !liveTaskState(view.TreeState[0].State) {
			var ends []string
			for _, row := range readCodexTree(t, c.log, run.TreeID) {
				if row.Type == driverOutput && strings.Contains(string(row.Payload), `"type":"task_end"`) {
					ends = append(ends, string(row.Payload))
				}
			}
			t.Fatalf("run finished before %s became pending: %+v (%v)", kind, view.TreeState, ends)
		}
		return false
	})
	return params
}

func waitTaskLease(t *testing.T, c *Core, run localipc.StartTurnResult) {
	t.Helper()
	tree := c.tree(run.TreeID)
	defer c.releaseTree(tree)
	waitCodexFixture(t, func() bool { return tree.lease.Load() == nil })
}

func codexTaskRecords(t *testing.T, f codexTaskFixture, run localipc.StartTurnResult) ([]taskAdmissionRecord, []outputRecord) {
	t.Helper()
	var admission []taskAdmissionRecord
	var output []outputRecord
	for _, row := range readCodexTree(t, f.log, run.TreeID) {
		record, err := decodeVersionedTreeRecord(row, interactionVersion)
		if err != nil {
			t.Fatal(err)
		}
		switch r := record.(type) {
		case taskAdmissionRecord:
			if r.RunID == run.RunID {
				admission = append(admission, r)
			}
		case outputRecord:
			if r.RunID == run.RunID {
				output = append(output, r)
			}
		}
	}
	return admission, output
}

func taskOutput(records []outputRecord, kind string) []outputRecord {
	var selected []outputRecord
	for _, row := range records {
		if row.Event.Type == kind {
			selected = append(selected, row)
		}
	}
	return selected
}

func TestCodexHostSingleSlotMixedTreeAndResume(t *testing.T) {
	f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{"middle": {
		Calls: []codexfixture.HostCall{fixtureTask(`"child"`, `{"prompt":"leaf","model":"test/vendor/native","kind":"reviewer"}`)},
		Text:  "middle result", Tokens: 11,
	}})
	var middleID atomic.Pointer[string]
	var nativeRequests atomic.Int32
	provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, req selectionWireRequest, input string, last providerapi.Message) {
		nativeRequests.Add(1)
		if req.Model != "vendor/native" {
			t.Errorf("wrong Native wire model: %q", req.Model)
		}
		want := "root rules"
		if strings.HasPrefix(input, "leaf") {
			want = "leaf rules"
		}
		if !strings.Contains(req.Messages[0].Content, want) || hasSchedulerTool(req, "task") == strings.HasPrefix(input, "leaf") {
			t.Errorf("wrong rules or task permission for %s", input)
		}
		if last.Role == providerapi.RoleTool {
			if strings.HasPrefix(input, "leaf") {
				if !strings.Contains(last.Content, "native answer") {
					t.Errorf("Native child missed answer: %q", last.Content)
				}
				writeSelectionReply(w, "leaf result")
				return
			}
			if !strings.Contains(last.Content, "middle result") {
				t.Errorf("Native parent missed Codex result: %q", last.Content)
			}
			writeSelectionReply(w, "root result")
			return
		}
		switch input {
		case "root":
			writeSelectionReply(w, "", worktreeTask("delegate", `{"prompt":"middle"}`))
		case "root again":
			writeSelectionReply(w, "", worktreeTask("continue", fmt.Sprintf(`{"prompt":"middle again","task_id":%q}`, *middleID.Load())))
		case "leaf":
			writeSelectionReply(w, "", worktreeTool("ask_user", "ask", `{"question":"native question"}`))
		case "leaf again":
			if !slices.ContainsFunc(req.Messages, func(m providerapi.Message) bool { return m.Content == "leaf result" }) {
				t.Error("Native continuation did not recover its private history")
			}
			writeSelectionReply(w, "resumed leaf result")
		default:
			t.Errorf("unexpected Native call %q", input)
			writeSelectionReply(w, "unexpected")
		}
	})
	f.configFor(t, provider.URL, schedulerChat(1, 2, 8, 0), "work/vendor/model", true)
	writeCoreRule(t, f.config, "agents/index.json", `{"provider":{"work":"rule-middle"},"role":{"general":"rule-root","reviewer":"rule-leaf"}}`)
	writeCoreRule(t, f.config, "agents/rule-root/AGENTS.md", "root rules")
	writeCoreRule(t, f.config, "agents/rule-middle/AGENTS.md", "middle rules")
	writeCoreRule(t, f.config, "agents/rule-leaf/AGENTS.md", "leaf rules")
	c, l := f.open(t, f.log, worktreeTestHooks{})
	run := worktreeStart(t, c, f.work, "root", nil)
	pending := awaitTaskInteraction(t, c, run, localipc.QuestionKind)
	view := taskTreeView(t, c, run.TreeID)
	if len(view.TreeState) != 3 || countMethod(f.methods(t), "server-reply") != 0 {
		t.Fatalf("Codex returned before its child settled: %+v", view)
	}
	root, middle, leaf := view.TreeState[0], view.TreeState[1], view.TreeState[2]
	if middle.ParentTaskID != root.TaskID || leaf.ParentTaskID != middle.TaskID || pending.TaskID != leaf.TaskID {
		t.Fatalf("invalid mixed tree: %+v", view.TreeState)
	}
	for _, node := range view.TreeState {
		if node.State != waiting {
			t.Fatalf("single-slot yield failed: %+v", view.TreeState)
		}
	}
	peer := versionedPeer(t, l, 4, localipc.HumanInteractions)
	defer peer.Close()
	question := resultWire[localipc.InteractionResult](t, callWire(t, peer, "get", localipc.GetInteraction, pending), "get").Interaction
	if len(question.Lineage) != 3 || question.Lineage[0].TaskID != root.TaskID ||
		question.Lineage[1].TaskID != middle.TaskID || question.Lineage[2].TaskID != leaf.TaskID {
		t.Fatalf("wrong Native question lineage: %+v", question.Lineage)
	}
	method, answer := answerParams(pending, "native answer")
	resultWire[localipc.Empty](t, callWire(t, peer, "answer", method, answer), "answer")
	awaitTurn(t, l, run, completed)
	waitTaskLease(t, c, run)
	admissions, output := codexTaskRecords(t, f, run)
	starts, ends := taskOutput(output, "task_start"), taskOutput(output, "task_end")
	if len(admissions) != 2 || len(starts) != 2 || len(ends) != 2 ||
		admissions[0].Selection.Driver != codex.ID || admissions[0].Selection.Model != "work/vendor/model" ||
		admissions[0].Selection.BackendRef != "" || admissions[0].Selection.Permission != driver.AllEffects ||
		admissions[1].Selection.Permission != driver.MutatingEffects || admissions[1].Selection.Driver != driver.NativeID ||
		starts[0].Event.TaskID != middle.TaskID || !codex.ValidThreadID(starts[0].Selection.BackendRef) ||
		ends[0].Event.TaskID != leaf.TaskID || ends[1].Event.TaskID != middle.TaskID {
		t.Fatalf("wrong mixed lifecycle: %+v / %+v / %+v", admissions, starts, ends)
	}
	assertMixedRuleStarts(t, f, c, run, question.Lineage)
	if body := taskReply(t, codexReplies(t, f.codexCase)[0]); body["task_id"] != leaf.TaskID || body["result"] != "leaf result" {
		t.Fatalf("first dynamic tool result = %+v", body)
	}
	store := nativeV2Store(t, f.config)
	if child, err := store.Get(t.Context(), leaf.TaskID); err != nil || child.ParentID != middle.TaskID || child.Kind != "reviewer" {
		t.Fatalf("private Native child was not bound to Codex's host identity: %+v, %v", child, err)
	}
	if _, err := store.Get(t.Context(), middle.TaskID); err == nil {
		t.Fatal("Codex child acquired a private Native session")
	}
	hotView := taskTreeView(t, c, run.TreeID)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	middleID.Store(&middle.TaskID)
	f.setup.HostTurns["middle again"] = codexfixture.HostTurn{
		Calls: []codexfixture.HostCall{fixtureTask("48", fmt.Sprintf(`{"prompt":"leaf again","task_id":%q}`, leaf.TaskID))},
		Text:  "middle result again", Tokens: 14,
	}
	f.setBehavior(t, "")
	writeCoreRule(t, f.config, "agents/index.json", `{"role":{"reviewer":"rule-leaf"},"model":{"test/vendor/native":"rule-root"}}`)
	cold, listener := f.open(t, f.log, worktreeTestHooks{})
	traceHead := len(f.trace(t))
	if got := taskTreeView(t, cold, run.TreeID); !reflect.DeepEqual(got, hotView) || len(cold.workspaces) != 0 || len(f.trace(t)) != traceHead {
		t.Fatalf("cold mixed query reached a backend: %+v", got)
	}
	resumed := worktreeStart(t, cold, f.work, "root again", &run.TreeID)
	awaitTurn(t, listener, resumed, completed)
	waitTaskLease(t, cold, resumed)
	rows, continuation := codexTaskRecords(t, f, resumed)
	if len(rows) != 2 || rows[0].Op != "resume" || rows[0].TaskID != middle.TaskID ||
		rows[0].Selection.BackendRef != starts[0].Selection.BackendRef || rows[1].Op != "resume" || rows[1].TaskID != leaf.TaskID {
		t.Fatalf("resume did not keep both identities: %+v", rows)
	}
	newStarts := taskOutput(continuation, "task_start")
	if len(newStarts) != 2 || *newStarts[0].AdmissionSeq <= *starts[0].AdmissionSeq || newStarts[0].Rules.Delivery.State != driver.RulesEmpty {
		t.Fatalf("resume failed to record a new start and empty rules: %+v", newStarts)
	}
	trace := f.trace(t)[traceHead:]
	if len(trace) == 0 || nativeRequests.Load() != 7 {
		t.Fatalf("unexpected Native request count %d (Codex %v)", nativeRequests.Load(), trace)
	}
	for _, call := range trace {
		if call.Method == "thread/start" || (call.Method == "thread/resume" &&
			(call.Thread != starts[0].Selection.BackendRef || call.DynamicTools != "")) || (call.Method == "inject" && call.Text != "") {
			t.Fatalf("resume crossed the thread, registration or rule boundary: %+v", call)
		}
	}
	if usage := taskOutput(continuation, "usage"); !slices.ContainsFunc(usage, func(out outputRecord) bool {
		return out.Event.TaskID == middle.TaskID && out.Event.Usage.InputTokens == 3
	}) {
		t.Fatalf("resume did not use committed Codex usage: %+v", usage)
	}
	assertMixedReplayRejectsCorruption(t, f, run, middle.TaskID)
}

func assertMixedRuleStarts(t *testing.T, f codexTaskFixture, c *Core, run localipc.StartTurnResult, lineage []localipc.LineageEntry) {
	t.Helper()
	events := readCodexTree(t, f.log, run.TreeID)
	var after int64
	for i, node := range lineage {
		rows := queryRules(t, c, run, after)
		if len(rows) != 1 || rows[0].TaskID != node.TaskID || rows[0].State != driver.RulesApplied {
			t.Fatalf("rule result at depth %d: %+v", i, rows)
		}
		after = rows[0].StartSeq
		var receipt rulesReceiptRecord
		admissionID := ""
		for _, row := range events {
			if row.Seq == node.AdmissionSeq {
				switch {
				case i == 0 && row.Type == runStarted:
					var start startRecord
					if json.Unmarshal(row.Payload, &start) == nil && start.RunID == run.RunID {
						admissionID = run.TreeID
					}
				case i != 0 && row.Type == taskAdmitted:
					var admitted taskAdmissionRecord
					if json.Unmarshal(row.Payload, &admitted) == nil && admitted.RunID == run.RunID {
						admissionID = admitted.TaskID
					}
				}
			}
			if row.Type == rulesApplied && json.Unmarshal(row.Payload, &receipt) == nil && receipt.RunID == run.RunID && receipt.TaskID == node.TaskID {
				break
			}
		}
		if node.AdmissionSeq <= 0 || admissionID != node.TaskID {
			t.Fatalf("lineage entry %+v points to admission for %q", node, admissionID)
		}
		if receipt.StartSeq != after || receipt.TaskID != node.TaskID || (i != 0 && after <= node.AdmissionSeq) {
			t.Fatalf("rules receipt did not reference the actual start: %+v", receipt)
		}
	}
	var sawInjection bool
	for _, row := range f.trace(t) {
		if row.Method == "inject" {
			sawInjection = strings.Contains(row.Text, "middle rules")
		}
	}
	if !sawInjection {
		t.Fatal("missing Codex child rule injection")
	}
}

func TestCodexHostThirdLevelApprovalSingleConsumption(t *testing.T) {
	f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{
		"middle":  {Calls: []codexfixture.HostCall{fixtureTask(`"leaf"`, `{"prompt":"approve"}`)}, Text: "delegated"},
		"approve": {Behavior: "approval"},
	})
	provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, _ string, last providerapi.Message) {
		if last.Role == providerapi.RoleUser {
			writeSelectionReply(w, "", worktreeTask("delegate", `{"prompt":"middle"}`))
			return
		}
		writeSelectionReply(w, "done")
	})
	f.configFor(t, provider.URL, schedulerChat(1, 2, 6, 0), "work/vendor/model", true)
	c, l := f.open(t, f.log, worktreeTestHooks{})
	a := versionedPeer(t, l, 4, localipc.HumanInteractions)
	run := resultWire[localipc.StartTurnResult](t, callWire(t, a, "start", "start_turn", localipc.StartTurnParams{
		Workspace: f.work, Input: "root",
	}), "start")
	p := awaitTaskInteraction(t, c, run, localipc.ApprovalKind)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	b := versionedPeer(t, l, 4, localipc.HumanInteractions)
	defer b.Close()
	detail := resultWire[localipc.InteractionResult](t, callWire(t, b, "lookup", localipc.GetInteraction, p), "lookup").Interaction
	if len(detail.Lineage) != 3 || detail.Lineage[0].TaskID != run.TreeID || detail.Lineage[2].TaskID != p.TaskID ||
		p.TaskID == run.TreeID || detail.Effects == nil || driver.Permission(*detail.Effects) != driver.Shell {
		t.Fatalf("third-level approval resolved to the wrong invocation: %+v", detail)
	}
	method, answer := answerParams(p, "allow")
	resultWire[localipc.Empty](t, callWire(t, b, "approved", method, answer), "approved")
	if got := callWire(t, b, "again", method, answer); got != (localipc.Error{RequestID: "again", Code: "interaction_not_pending"}) {
		t.Fatalf("approval was consumed twice: %+v", got)
	}
	awaitTurn(t, l, run, completed)
	waitTaskLease(t, c, run)
	admissions, output := codexTaskRecords(t, f, run)
	starts := taskOutput(output, "task_start")
	if len(admissions) != 2 || len(starts) != 2 || len(taskOutput(output, "task_end")) != 2 ||
		starts[0].Selection.BackendRef == starts[1].Selection.BackendRef || starts[0].Selection.Permission != driver.AllEffects ||
		starts[1].Selection.Permission != driver.MutatingEffects || admissions[1].ParentID != detail.Lineage[1].TaskID ||
		admissions[1].ParentSeq != detail.Lineage[1].AdmissionSeq || *starts[1].AdmissionSeq != detail.Lineage[2].AdmissionSeq {
		t.Fatalf("third-level approval lineage disagrees with commits: %+v / %+v", admissions, starts)
	}
	var registrations []bool
	for _, row := range f.trace(t) {
		if row.Method == "thread/start" {
			registrations = append(registrations, row.DynamicTools != "")
		}
	}
	if !slices.Equal(registrations, []bool{true, false}) || countMethod(f.methods(t), "effect") != 1 {
		t.Fatalf("wrong depth-sensitive registration or approval count: %+v", f.trace(t))
	}
}
