package agentenv_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/core"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

const (
	fixtureRef    = "  Agent/session/会話🧌  "
	fixtureModel  = "fixture-model"
	fixtureSecret = "private-fixture-file-content"
)

type acpObject = map[string]any

type productionACP struct {
	config, work, blocker string
	log                   *session.TreeLog
}

func newProductionACP(t *testing.T, base, program, duration string) productionACP {
	t.Helper()
	dir, err := os.MkdirTemp(base, "core-")
	if err != nil {
		t.Fatal(err)
	}
	f := productionACP{config: filepath.Join(dir, "config"), work: filepath.Join(dir, "work"), blocker: filepath.Join(dir, "blocker")}
	for _, path := range []string{f.config, f.work, f.blocker} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.configure(t, program, duration, true)
	f.log, err = session.OpenTreeLog(f.config)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f productionACP) configure(t *testing.T, program, duration string, mcp bool) {
	t.Helper()
	official := acpObject{"driver": "acp", "acp_profile": "kimi-code", "executable": program}
	writeACPJSON(t, filepath.Join(f.config, providerconfig.Filename), acpObject{
		"model": "kimi/" + fixtureModel, "provider": acpObject{"kimi": official, "alternate": official},
		"chat": acpObject{"max_duration": duration, "task": acpObject{"max_concurrency": 1}}, "mcp": acpObject{"enabled": mcp},
	})
}

func (f productionACP) start(t *testing.T) *core.Core {
	t.Helper()
	c, err := core.Start(t.Context(), f.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	return c
}

func (f productionACP) params(tree *string) localipc.StartTurnParams {
	return localipc.StartTurnParams{Workspace: f.work, Input: "offline fixture prompt", SessionID: tree, Driver: new("acp"), Model: new("kimi/" + fixtureModel)}
}

func writeACPFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeACPJSON(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	writeACPFile(t, path, string(raw))
}

func fixtureScenario(turn string) acpObject {
	return acpObject{"Turn": turn, "SessionResult": acpObject{
		"sessionId": fixtureRef, "modes": acpObject{"currentModeId": "default"},
		"configOptions": []acpObject{{"id": "model", "type": "select", "category": "model", "name": "Model",
			"currentValue": fixtureModel, "options": []acpObject{{"value": fixtureModel, "name": "Fixture model"}}}},
	}}
}

func acpUpdate(update acpObject) acpObject {
	return acpObject{"jsonrpc": "2.0", "method": "session/update", "params": acpObject{"sessionId": fixtureRef, "update": update}}
}

func acpText(text string) acpObject {
	return acpObject{"sessionUpdate": "agent_message_chunk", "content": acpObject{"type": "text", "text": text}}
}

func requestFixtureApproval() acpObject {
	return acpObject{"Frames": []acpObject{
		acpUpdate(acpText("before approval")),
		acpUpdate(acpObject{"sessionUpdate": "tool_call", "toolCallId": "20:write-1", "title": "Write file", "kind": "edit", "status": "in_progress",
			"rawInput": acpObject{"path": "fixture.txt", "content": fixtureSecret}}),
		{"jsonrpc": "2.0", "method": "session/request_permission", "id": "approval-rpc-1", "params": acpObject{
			"sessionId": fixtureRef, "toolCall": acpObject{"toolCallId": "20:write-1", "title": "Write", "locations": []acpObject{{"path": "fixture.txt"}}},
			"options": []acpObject{
				{"optionId": "approve_always", "name": "Always", "kind": "allow_always"},
				{"optionId": "reject", "name": "Deny", "kind": "reject_once"},
				{"optionId": "approve_once", "name": "Allow once", "kind": "allow_once"},
			},
		}},
	}}
}

var acpIPCCaps = []string{"tree", localipc.TurnSelection, localipc.TurnRules, localipc.TurnDeadline, localipc.HumanInteractions}

func acpPeer(t *testing.T, c *core.Core, minor uint32, caps []string) (*localipc.Client, net.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	conn, err := endpoint.Dial(ctx, c.Endpoint())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	peer, err := localipc.NewClient(conn, localipc.Hello{Major: localipc.ProtocolMajor, Minor: minor, Capabilities: caps})
	if err != nil {
		t.Fatal(err)
	}
	return peer, conn
}

func readACPIPC(t *testing.T, peer *localipc.Client) localipc.Frame {
	t.Helper()
	frame, err := peer.Read()
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func callACPIPC(t *testing.T, peer *localipc.Client, id, method string, params any) localipc.Frame {
	t.Helper()
	if err := peer.Send(id, method, params); err != nil {
		t.Fatal(err)
	}
	return readACPIPC(t, peer)
}

func acpResult[T any](t *testing.T, frame localipc.Frame, id string) T {
	t.Helper()
	result, ok := frame.(localipc.Result)
	if !ok || result.RequestID != id {
		t.Fatalf("IPC result for %s = %+v", id, frame)
	}
	value, ok := result.Value.(T)
	if !ok {
		t.Fatalf("IPC result for %s has value %+v", id, result.Value)
	}
	return value
}

func acpIPCError(t *testing.T, frame localipc.Frame, id, code string) localipc.Error {
	t.Helper()
	got, ok := frame.(localipc.Error)
	if !ok || got.RequestID != id || got.Code != code {
		t.Fatalf("IPC error for %s = %+v, want %s", id, frame, code)
	}
	return got
}

func acpWait(t *testing.T, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func acpJournal(t *testing.T, log *session.TreeLog, id string) []session.TreeEvent {
	t.Helper()
	replay, err := log.OpenReplay(t.Context(), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Close()
	rows, err := replay.Next(t.Context(), 64)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func acpRecord[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var record T
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

func (f productionACP) pending(t *testing.T, run localipc.StartTurnResult) localipc.InteractionParams {
	t.Helper()
	var params localipc.InteractionParams
	acpWait(t, "committed approval", func() bool {
		for _, row := range acpJournal(t, f.log, run.TreeID) {
			if row.Type == "interaction.requested" {
				params = localipc.InteractionParams{TreeID: run.TreeID, TaskID: run.TreeID,
					Kind: localipc.ApprovalKind, ID: strconv.FormatInt(row.Seq, 10)}
				return true
			}
			if row.Type == "run.finished" {
				t.Fatalf("ACP finished before requesting approval: %s", row.Payload)
			}
		}
		return false
	})
	return params
}

type acpFinish struct {
	RunID       string          `json:"run_id"`
	State       string          `json:"state"`
	Reclaim     string          `json:"reclaim_scope"`
	ReclaimErr  string          `json:"reclaim_error"`
	Interrupted bool            `json:"backend_interrupted"`
	Usage       json.RawMessage `json:"usage"`
	Error       string          `json:"error"`
}

func (f productionACP) finish(t *testing.T, peer *localipc.Client, run localipc.StartTurnResult, state string) acpFinish {
	t.Helper()
	acpWait(t, "terminal run", func() bool {
		got := acpResult[localipc.StatusResult](t, callACPIPC(t, peer, "status", "status", localipc.RunParams(run)), "status").State
		if got == "running" {
			return false
		}
		if got != state {
			rows := acpJournal(t, f.log, run.TreeID)
			t.Fatalf("run ended %q, want %q: %s", got, state, rows[len(rows)-1].Payload)
		}
		return true
	})
	for _, row := range slices.Backward(acpJournal(t, f.log, run.TreeID)) {
		if row.Type == "run.finished" {
			finish := acpRecord[acpFinish](t, row.Payload)
			if finish.RunID != run.RunID {
				continue
			}
			if finish.State != state || finish.Reclaim != proctree.Tree || finish.ReclaimErr != "" || finish.Usage != nil {
				t.Fatalf("unexpected ACP terminal evidence: %+v", finish)
			}
			return finish
		}
	}
	t.Fatal("missing confirmed ACP terminal row")
	return acpFinish{}
}

type fixtureMessage struct {
	Method             string
	ID, Params, Result json.RawMessage
}

type fixtureTrace struct {
	Kind, Detail string
	Message      fixtureMessage
}

func acpTrace(t *testing.T, workspace string) []fixtureTrace {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(workspace, "events.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var result []fixtureTrace
	for {
		line, rest, complete := bytes.Cut(raw, []byte{'\n'})
		if !complete {
			return result
		}
		trace := acpRecord[fixtureTrace](t, line)
		if trace.Kind == "fixture-error" {
			t.Fatalf("ACP fixture fault: %s", trace.Detail)
		}
		result = append(result, trace)
		raw = rest
	}
}

func acpFixtureMethods(trace []fixtureTrace) []string {
	var result []string
	for _, event := range trace {
		if event.Kind == "recv" && event.Message.Method != "" {
			result = append(result, event.Message.Method)
		}
	}
	return result
}

func acpPermissionReplies(trace []fixtureTrace) []fixtureMessage {
	var result []fixtureMessage
	for _, event := range trace {
		if event.Kind == "recv" && string(event.Message.ID) == `"approval-rpc-1"` {
			result = append(result, event.Message)
		}
	}
	return result
}

func assertApprovalVersionGate(t *testing.T, c *core.Core, params localipc.InteractionParams, answer localipc.ApprovalParams) {
	t.Helper()
	for _, minor := range []uint32{3, 4} {
		var caps []string
		if minor == 3 {
			caps = []string{localipc.HumanInteractions}
		}
		peer, conn := acpPeer(t, c, minor, caps)
		for _, request := range []localipc.Request{
			{RequestID: "detail", Method: localipc.GetInteraction, Params: params},
			{RequestID: "answer", Method: "answer_approval", Params: answer},
		} {
			request.InstanceID = c.InstanceID()
			if err := localipc.WriteFrame(conn, request); err != nil {
				t.Fatal(err)
			}
			acpIPCError(t, readACPIPC(t, peer), request.RequestID, "unsupported_command")
		}
		_ = peer.Close()
	}
}

func testACPApprovalIPC(t *testing.T, base, program string, timeout bool) {
	duration := "2s"
	if timeout {
		duration = "30s"
	}
	f := newProductionACP(t, base, program, duration)
	scenario := fixtureScenario("permissions")
	output := acpObject{"Frames": []acpObject{acpUpdate(acpText(" then buffered output"))}, "Signal": "tail-written"}
	queuedOutput := acpObject{"Frames": []acpObject{acpUpdate(acpText(" and queued output"))}, "Signal": "queued-tail-written"}
	after := acpObject{"Read": 1, "Action": "end_turn"}
	if timeout {
		after = acpObject{"Read": 2, "Action": "cancelled"}
	}
	scenario["PermissionSteps"] = []acpObject{requestFixtureApproval(), {"Gate": "tail"}, output,
		{"Gate": "queued"}, queuedOutput, after}
	writeACPJSON(t, filepath.Join(f.work, "scenario.json"), scenario)
	writeACPJSON(t, filepath.Join(f.blocker, "scenario.json"), fixtureScenario("gated"))
	c := f.start(t)
	a, _ := acpPeer(t, c, 4, acpIPCCaps)
	begin := f.params(nil)
	if timeout {
		begin.TimeoutMS = new(5000)
	}
	run := acpResult[localipc.StartTurnResult](t, callACPIPC(t, a, "start-a", "start_turn", begin), "start-a")
	pending := f.pending(t, run)
	_ = a.Close()

	if !timeout {
		// This disconnected wait exceeds the first call's execution budget.
		// Its human wait must pause that budget.
		time.Sleep(2100 * time.Millisecond)
	}
	b, _ := acpPeer(t, c, 4, acpIPCCaps)
	detail := acpResult[localipc.InteractionResult](t, callACPIPC(t, b, "takeover", localipc.GetInteraction, pending), "takeover").Interaction
	lineage := []localipc.LineageEntry{{TaskID: run.TreeID, AdmissionSeq: 1}}
	if detail.RunID != run.RunID || detail.Effects == nil || *detail.Effects != uint8(driver.FileWrite) ||
		!slices.Equal(detail.Lineage, lineage) || !strings.Contains(detail.Summary, "fixture.txt") ||
		strings.Contains(detail.Summary, fixtureSecret) {
		t.Fatalf("wrong approval after disconnect: %+v", detail)
	}
	allow := localipc.ApprovalParams{TreeID: run.TreeID, TaskID: run.TreeID, ApprovalID: pending.ID, Decision: "allow"}
	deny := allow
	deny.Decision = "deny"
	if !timeout {
		assertApprovalVersionGate(t, c, pending, deny)
	}

	blockerParams := f.params(nil)
	blockerParams.Workspace = f.blocker
	blocker := acpResult[localipc.StartTurnResult](t, callACPIPC(t, b, "start-b", "start_turn", blockerParams), "start-b")
	acpWait(t, "turn B prompt on the only slot", func() bool {
		return slices.Contains(acpFixtureMethods(acpTrace(t, f.blocker)), "session/prompt")
	})
	writeACPFile(t, filepath.Join(f.work, "permission-gate-tail"), "send while awaiting approval")
	acpWait(t, "buffered fixture output", func() bool {
		return slices.ContainsFunc(acpTrace(t, f.work), func(e fixtureTrace) bool { return e.Kind == "tail-written" })
	})

	a, _ = acpPeer(t, c, 4, acpIPCCaps)
	if err := a.Send("allow", "answer_approval", allow); err != nil {
		t.Fatal(err)
	}
	if err := b.Send("deny", "answer_approval", deny); err != nil {
		t.Fatal(err)
	}
	left, right := readACPIPC(t, a), readACPIPC(t, b)
	winner, won, changed, option := "allow", allow, deny, "approve_once"
	if _, ok := right.(localipc.Result); ok {
		acpIPCError(t, left, "allow", "interaction_not_pending")
		acpResult[localipc.Empty](t, right, "deny")
		winner, won, changed, option = "deny", deny, allow, "reject"
	} else {
		acpIPCError(t, right, "deny", "interaction_not_pending")
		acpResult[localipc.Empty](t, left, "allow")
	}
	acpResult[localipc.Empty](t, callACPIPC(t, b, winner, "answer_approval", won), winner)
	acpIPCError(t, callACPIPC(t, b, winner, "answer_approval", changed), winner, "request_id_conflict")
	writeACPFile(t, filepath.Join(f.work, "permission-gate-queued"), "send after the ledger records a decision")
	acpWait(t, "output while the answered call is queued", func() bool {
		return slices.ContainsFunc(acpTrace(t, f.work), func(e fixtureTrace) bool { return e.Kind == "queued-tail-written" })
	})

	queued := acpJournal(t, f.log, run.TreeID)
	if queued[len(queued)-1].Type != "interaction.answered" || len(acpPermissionReplies(acpTrace(t, f.work))) != 0 ||
		slices.ContainsFunc(queued, func(row session.TreeEvent) bool {
			return bytes.Contains(row.Payload, []byte("then buffered output")) || bytes.Contains(row.Payload, []byte("and queued output"))
		}) {
		t.Fatal("turn A published its decision or buffered output while turn B owned the slot")
	}

	wantOutcome, wantOption := "selected", option
	if timeout {
		finish := f.finish(t, b, run, "cancelled")
		if finish.Interrupted || !strings.Contains(finish.Error, "deadline exceeded") ||
			!slices.Contains(acpFixtureMethods(acpTrace(t, f.work)), "session/cancel") {
			t.Fatalf("absolute timeout did not take precedence: %+v", finish)
		}
		if got := acpResult[localipc.StatusResult](t, callACPIPC(t, b, "b-status", "status", localipc.RunParams(blocker)), "b-status"); got.State != "running" {
			t.Fatalf("turn A deadline also stopped turn B: %+v", got)
		}
		wantOutcome, wantOption = "cancelled", ""
	}
	writeACPFile(t, filepath.Join(f.blocker, "exit-gate"), "release B")
	f.finish(t, b, blocker, "completed")
	if !timeout {
		f.finish(t, b, run, "completed")
	}
	replies := acpPermissionReplies(acpTrace(t, f.work))
	if len(replies) != 1 {
		t.Fatalf("ACP got %d replies, want exactly one", len(replies))
	}
	reply := acpRecord[struct {
		Outcome struct{ Outcome, OptionID string }
	}](t, replies[0].Result)
	if reply.Outcome.Outcome != wantOutcome || reply.Outcome.OptionID != wantOption {
		t.Fatalf("ACP reply = %s, want %s %s", replies[0].Result, wantOutcome, wantOption)
	}
	var projected string
	var requests, answers int
	rows := acpJournal(t, f.log, run.TreeID)
	for _, row := range rows {
		if bytes.Contains(row.Payload, []byte(fixtureSecret)) {
			t.Fatal("raw approval data entered the ACP journal")
		}
		switch row.Type {
		case "interaction.requested":
			requests++
		case "interaction.answered":
			answers++
		case "driver.event":
			event := acpRecord[struct{ Event driver.Event }](t, row.Payload).Event
			if event.Type == "delta" {
				projected += event.Text
			}
		}
	}
	wantText := "before approval"
	if !timeout {
		wantText += " then buffered output and queued output"
	}
	if requests != 1 || answers != 1 || projected != wantText {
		t.Fatalf("ledger requests=%d answers=%d, output %q, want %q", requests, answers, projected, wantText)
	}
}

func requireACPRule(t *testing.T, peer *localipc.Client, run localipc.StartTurnResult, state string) {
	t.Helper()
	p := localipc.TurnRulesParams{TreeID: run.TreeID, RunID: run.RunID}
	rules := acpResult[localipc.TurnRulesResult](t, callACPIPC(t, peer, "rules", localipc.TurnRules, p), "rules")
	if len(rules) != 1 || rules[0].State != state || rules[0].TaskID != run.TreeID {
		t.Fatalf("recorded rules = %+v, want %s", rules, state)
	}
	got := acpRecord[driver.RuleSummary](t, rules[0].Rules)
	if got.Delivery != (driver.RuleDelivery{Method: driver.DriverInput, State: state}) || (got.Bytes == 0) != (state == driver.RulesEmpty) {
		t.Fatalf("recorded initial delivery = %+v", got)
	}
}

func testACPRuleOrigins(t *testing.T, base, program string) {
	f := newProductionACP(t, base, program, "30s")
	scenario := fixtureScenario("script")
	scenario["Updates"] = []acpObject{{"sessionUpdate": "usage_update", "used": 32, "size": 128}}
	scenarioPath := filepath.Join(f.work, "scenario.json")
	writeACPJSON(t, scenarioPath, scenario)
	hot := f.start(t)
	peer, _ := acpPeer(t, hot, 4, acpIPCCaps)
	first := acpResult[localipc.StartTurnResult](t, callACPIPC(t, peer, "initial", "start_turn", f.params(nil)), "initial")
	f.finish(t, peer, first, "completed")
	requireACPRule(t, peer, first, driver.RulesEmpty)

	again := f.params(&first.TreeID)
	for _, tc := range []struct {
		name, code string
		change     func(*localipc.StartTurnParams)
	}{
		{"model", "binding_mismatch", func(p *localipc.StartTurnParams) { p.Model = new("kimi/other") }},
		{"instance", "binding_mismatch", func(p *localipc.StartTurnParams) { p.Model = new("alternate/" + fixtureModel) }},
		{"provider-only", "binding_mismatch", func(p *localipc.StartTurnParams) { p.Provider = new("alternate") }},
		{"workspace", "workspace_mismatch", func(p *localipc.StartTurnParams) { p.Workspace = f.blocker }},
	} {
		p := again
		tc.change(&p)
		acpIPCError(t, callACPIPC(t, peer, tc.name, "start_turn", p), tc.name, tc.code)
	}
	want := []string{"initialize", "session/new", "session/prompt"}
	if methods := acpFixtureMethods(acpTrace(t, f.work)); !slices.Equal(methods, want) || len(acpTrace(t, f.blocker)) != 0 {
		t.Fatalf("binding rejection started an Agent: %v", methods)
	}
	second := acpResult[localipc.StartTurnResult](t, callACPIPC(t, peer, "hot-resume", "start_turn", again), "hot-resume")
	f.finish(t, peer, second, "completed")
	if err := hot.Close(); err != nil {
		t.Fatal(err)
	}

	f.configure(t, program, "30s", false)
	limited := f.start(t)
	peer, _ = acpPeer(t, limited, 4, acpIPCCaps)
	before := acpTrace(t, f.work)
	acpIPCError(t, callACPIPC(t, peer, "mask", "start_turn", again), "mask", "permission_unsupported")
	if len(acpTrace(t, f.work)) != len(before) {
		t.Fatal("changed permissions started an Agent")
	}
	if err := limited.Close(); err != nil {
		t.Fatal(err)
	}
	f.configure(t, program, "30s", true)

	cold := f.start(t)
	peer, _ = acpPeer(t, cold, 4, acpIPCCaps)
	requireACPRule(t, peer, second, driver.RulesEmpty)
	if len(acpTrace(t, f.work)) != len(before) {
		t.Fatal("cold rule query launched an Agent")
	}
	third := acpResult[localipc.StartTurnResult](t, callACPIPC(t, peer, "cold-resume", "start_turn", again), "cold-resume")
	f.finish(t, peer, third, "completed")
	requireACPRule(t, peer, third, driver.RulesEmpty)
	if first.TreeID != second.TreeID || second.TreeID != third.TreeID || first.RunID == second.RunID || second.RunID == third.RunID {
		t.Fatalf("unexpected continuation IDs: %v %v %v", first, second, third)
	}
	rows := acpJournal(t, f.log, first.TreeID)
	var starts int
	for _, row := range rows {
		switch row.Type {
		case "run.started":
			record := acpRecord[struct {
				Selection driver.Selection
				Profile   struct{ Name, Version string } `json:"acp_profile"`
			}](t, row.Payload)
			if record.Selection.BackendRef != fixtureRef || record.Profile.Name != "kimi-code" || record.Profile.Version != "2.9.1" {
				t.Fatalf("lost opaque reference or sealed profile: %+v", record)
			}
			starts++
		case "driver.event":
			if e := acpRecord[struct{ Event driver.Event }](t, row.Payload).Event; e.Type == "usage" || e.Usage != nil {
				t.Fatalf("ACP window usage was recorded as billable usage: %+v", e)
			}
		}
	}
	want = append(want, "initialize", "session/resume", "session/prompt", "initialize", "session/resume", "session/prompt")
	wire := acpTrace(t, f.work)
	if methods := acpFixtureMethods(wire); starts != 3 || !slices.Equal(methods, want) {
		t.Fatalf("ACP wire methods = %v, start rows=%d", methods, starts)
	}
	for _, event := range wire {
		switch event.Message.Method {
		case "session/new", "session/resume":
			p := acpRecord[struct {
				SessionID string
				MCP       json.RawMessage `json:"mcpServers"`
				Rules     json.RawMessage `json:"systemPrompt"`
			}](t, event.Message.Params)
			if string(p.MCP) != "[]" || p.Rules != nil ||
				(event.Message.Method == "session/new" && p.SessionID != "") ||
				(event.Message.Method == "session/resume" && p.SessionID != fixtureRef) {
				t.Fatalf("unexpected ACP binding parameters: %s", event.Message.Params)
			}
		}
	}

	scenario["Bind"] = "unknown"
	writeACPJSON(t, scenarioPath, scenario)
	acpIPCError(t, callACPIPC(t, peer, "unknown", "start_turn", again), "unknown", "unknown_session")
	if len(acpJournal(t, f.log, first.TreeID)) != len(rows) ||
		!slices.Equal(acpFixtureMethods(acpTrace(t, f.work)), append(want, "initialize", "session/resume")) {
		t.Fatal("an unknown reference reached the prompt or added a start row")
	}

	delete(scenario, "Bind")
	writeACPJSON(t, scenarioPath, scenario)
	global := filepath.Join(f.config, "AGENTS.md")
	writeACPFile(t, global, "These global system rules require verified delivery.")
	withRules := acpResult[localipc.StartTurnResult](t, callACPIPC(t, peer, "nonempty", "start_turn", f.params(nil)), "nonempty")
	if finish := f.finish(t, peer, withRules, "failed"); !strings.Contains(finish.Error, "no verified system prompt delivery path") {
		t.Fatalf("unexpected nonempty rules failure: %+v", finish)
	}
	requireACPRule(t, peer, withRules, driver.RulesPrepared)
	dirty := acpResult[localipc.StartTurnResult](t, callACPIPC(t, peer, "resume-with-rules", "start_turn", again), "resume-with-rules")
	f.finish(t, peer, dirty, "failed")
	requireACPRule(t, peer, dirty, driver.RulesPrepared)
	if err := cold.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(global); err != nil {
		t.Fatal(err)
	}
	latest := f.start(t)
	peer, _ = acpPeer(t, latest, 4, acpIPCCaps)
	for _, tc := range []struct{ id, tree string }{
		{"nonempty-first-start", withRules.TreeID}, {"nonempty-continuation", first.TreeID}, {"repeat-empty-after-failure", first.TreeID},
	} {
		beforeMethods := acpFixtureMethods(acpTrace(t, f.work))
		next := acpResult[localipc.StartTurnResult](t, callACPIPC(t, peer, tc.id, "start_turn", f.params(&tc.tree)), tc.id)
		if finish := f.finish(t, peer, next, "failed"); !strings.Contains(finish.Error, "rule provenance is unknown") {
			t.Fatalf("%s lost nonempty history when restarting: %+v", tc.id, finish)
		}
		requireACPRule(t, peer, next, driver.RulesEmpty)
		if got := acpFixtureMethods(acpTrace(t, f.work)); !slices.Equal(got, append(beforeMethods, "initialize", "session/resume")) {
			t.Fatalf("%s reached a prompt with unverified rule origin: %v", tc.id, got)
		}
	}
}

func testACPPrepareRefusals(t *testing.T, base, program string) {
	f := newProductionACP(t, base, program, "30s")
	snapshot, err := providerconfig.LoadSnapshot(f.config)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := snapshot.OfficialInstance("acp", "kimi")
	if err != nil {
		t.Fatal(err)
	}
	launch, err := agentenv.Prepare(instance, f.config, f.work, false)
	if err != nil {
		t.Fatal(err)
	}
	c := f.start(t)
	peer, _ := acpPeer(t, c, 4, acpIPCCaps)
	for _, tc := range []struct{ name, path, detail string }{
		{"instance-mcp", filepath.Join(launch.AuthDir, "mcp.json"), "external entry mcp.json is present"},
		{"workspace-mcp", filepath.Join(f.work, ".mcp.json"), "external entry .mcp.json is present"},
	} {
		writeACPFile(t, tc.path, fixtureSecret)
		frame := callACPIPC(t, peer, tc.name, "start_turn", f.params(nil))
		acpIPCError(t, frame, tc.name, "config_error")
		res, err := c.StartTurn(f.params(nil))
		if res != (localipc.StartTurnResult{}) || err == nil || !strings.Contains(err.Error(), tc.detail) ||
			strings.Contains(err.Error(), fixtureSecret) {
			t.Fatalf("unexpected preflight result: %+v, %v", res, err)
		}
		if data, err := os.ReadFile(tc.path); err != nil || string(data) != fixtureSecret {
			t.Fatalf("preflight changed %s: %v", tc.name, err)
		}
		if err := os.Remove(tc.path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(f.config, "platform", "v2", "trees")); !errors.Is(err, os.ErrNotExist) || len(acpTrace(t, f.work)) != 0 {
		t.Fatalf("failing preflight created a tree or started the fixture: %v", err)
	}
}

func testACPBackendInterruption(t *testing.T, base, program string) {
	f := newProductionACP(t, base, program, "30s")
	scenario := fixtureScenario("permissions")
	scenario["PermissionSteps"] = []acpObject{requestFixtureApproval(), {"Gate": "interrupt", "Action": "cancelled"}}
	writeACPJSON(t, filepath.Join(f.work, "scenario.json"), scenario)
	c := f.start(t)
	peer, _ := acpPeer(t, c, 4, acpIPCCaps)
	run := acpResult[localipc.StartTurnResult](t, callACPIPC(t, peer, "start", "start_turn", f.params(nil)), "start")
	pending := f.pending(t, run)
	writeACPFile(t, filepath.Join(f.work, "permission-gate-interrupt"), "independent backend cancellation")
	finish := f.finish(t, peer, run, "cancelled")
	if !finish.Interrupted || !strings.Contains(finish.Error, "ACP Agent interrupted the turn") {
		t.Fatalf("missing backend interruption evidence: %+v", finish)
	}
	acpIPCError(t, callACPIPC(t, peer, "ended", localipc.GetInteraction, pending), "ended", "interaction_not_pending")
	rows := acpJournal(t, f.log, run.TreeID)
	if !slices.ContainsFunc(rows, func(row session.TreeEvent) bool {
		return row.Type == "task.cancel_requested" && acpRecord[struct{ Reason string }](t, row.Payload).Reason == "backend_interrupted"
	}) || len(acpPermissionReplies(acpTrace(t, f.work))) != 0 {
		t.Fatal("backend interruption failed to retire the pending interaction")
	}
}

func testACPOldPending(t *testing.T, base, program string) {
	f := newProductionACP(t, base, program, "30s")
	scenario := fixtureScenario("permissions")
	scenario["PermissionSteps"] = []acpObject{requestFixtureApproval(), {"Read": 2, "Action": "cancelled"}}
	writeACPJSON(t, filepath.Join(f.work, "scenario.json"), scenario)
	hot := f.start(t)
	peer, _ := acpPeer(t, hot, 4, acpIPCCaps)
	run := acpResult[localipc.StartTurnResult](t, callACPIPC(t, peer, "start", "start_turn", f.params(nil)), "start")
	pending := f.pending(t, run)
	rows := acpJournal(t, f.log, run.TreeID)
	old := newProductionACP(t, base, program, "30s")
	for _, row := range rows {
		if _, err := old.log.AppendEvent(t.Context(), run.TreeID, row.Seq-1, row.Type, row.Payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := hot.Close(); err != nil {
		t.Fatal(err)
	}

	before := acpTrace(t, f.work)
	cold := old.start(t)
	peer, conn := acpPeer(t, cold, 4, acpIPCCaps)
	requireACPRule(t, peer, run, driver.RulesEmpty)
	if _, err := peer.Subscribe("old-tree", run.TreeID, 0); err != nil {
		t.Fatal(err)
	}
	boundary := acpResult[localipc.SubscribeResult](t, readACPIPC(t, peer), "old-tree")
	frame := readACPIPC(t, peer)
	view, ok := frame.(localipc.Snapshot)
	if boundary.Mode != "snapshot" || !ok || len(view.View.Pending) != 1 || view.View.Pending[0].ID != pending.ID ||
		view.View.TreeState[0].State != "waiting" {
		t.Fatalf("cold snapshot lost the old pending request: %+v %+v", boundary, frame)
	}
	p := localipc.ApprovalParams{TreeID: run.TreeID, TaskID: run.TreeID, ApprovalID: pending.ID, Decision: "allow"}
	if err := localipc.WriteFrame(conn, localipc.Request{InstanceID: hot.InstanceID(), RequestID: "stale", Method: "answer_approval", Params: p}); err != nil {
		t.Fatal(err)
	}
	acpIPCError(t, readACPIPC(t, peer), "stale", "instance_changed")
	acpIPCError(t, callACPIPC(t, peer, "old-detail", localipc.GetInteraction, pending), "old-detail", "run_unresolved")
	acpIPCError(t, callACPIPC(t, peer, "old-answer", "answer_approval", p), "old-answer", "run_unresolved")
	if len(acpJournal(t, old.log, run.TreeID)) != len(rows) || len(acpTrace(t, f.work)) != len(before) {
		t.Fatal("cold query or answer started a backend or consumed a stale item")
	}
}

func TestACPCoreProduction(t *testing.T) {
	base, program := agentenv.BuildACPProductionFixture(t)
	t.Run("IPC takeover and slot reacquisition", func(t *testing.T) { testACPApprovalIPC(t, base, program, false) })
	t.Run("IPC answered while queued reaches absolute timeout", func(t *testing.T) { testACPApprovalIPC(t, base, program, true) })
	t.Run("hot and cold rule provenance and opaque reference", func(t *testing.T) { testACPRuleOrigins(t, base, program) })
	t.Run("agentenv preflight has zero start rows", func(t *testing.T) { testACPPrepareRefusals(t, base, program) })
	t.Run("independent backend interruption", func(t *testing.T) { testACPBackendInterruption(t, base, program) })
	t.Run("old generation pending item cannot be consumed", func(t *testing.T) { testACPOldPending(t, base, program) })
}
