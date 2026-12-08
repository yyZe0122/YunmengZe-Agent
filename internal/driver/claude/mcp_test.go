package claude

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

func openTaskFixture(t *testing.T, f fixture, ref string, rules driver.RuleBundle) *Handle {
	t.Helper()
	spec := f.spec(ref)
	spec.Selection.Permission, spec.TaskRegistered, spec.Rules = driver.AllEffects, ref != "", rules
	var h driver.Handle
	var err error
	if ref == "" {
		h, err = f.backend().Open(t.Context(), spec)
	} else {
		h, err = f.backend().Resume(t.Context(), ref, spec)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	return h.(*Handle)
}

func withTaskRule(t *testing.T, f fixture, mode, behavior, rule string, inactive bool) {
	t.Helper()
	scenario, err := json.Marshal(wireObject{
		"Mode": mode, "AuthRoot": f.authRoot,
		"TaskRule": wireObject{"behavior": behavior, "rule": rule, "notInEffect": inactive},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(f.workspace, "fixture-scenario.json"), scenario, 0o600)
}

func noTaskDispatch(t *testing.T) driver.TurnOptions {
	t.Helper()
	opts := noInteractions(t)
	opts.Tasks.Dispatch = func(context.Context, []driver.TaskWork) ([]driver.TaskResult, error) {
		t.Error("unexpected host task dispatch")
		return []driver.TaskResult{{Err: driver.PermissionUnsupported}}, nil
	}
	return opts
}

func mcpFrame(requestID, method string, rpcID any, params wireObject) fixtureAction {
	message := wireObject{"jsonrpc": "2.0", "method": method, "id": rpcID, "params": params}
	return fixtureAction{Frame: wireObject{
		"type": "control_request", "request_id": requestID, "request": wireObject{
			"subtype": "mcp_message", "server_name": "starscode", "message": message,
		},
	}}
}

func mcpMessage(action fixtureAction) wireObject {
	return action.Frame["request"].(wireObject)["message"].(wireObject)
}

func callTask(requestID string, rpcID any, toolID string, args any) fixtureAction {
	return mcpFrame(requestID, "tools/call", rpcID, wireObject{
		"name": "task", "arguments": args, "_meta": wireObject{"claudecode/toolUseId": toolID},
	})
}

type observedMCPReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *mcpError       `json:"error"`
}

func (f fixture) controlReplyPayload(t *testing.T, outerID string) map[string]json.RawMessage {
	t.Helper()
	var replies []fixtureEvent
	for _, item := range f.eventsOf(t, "input:control_response") {
		if item.ResponseID == outerID {
			replies = append(replies, item)
		}
	}
	if len(replies) != 1 || replies[0].ResponseSubtype != "success" {
		t.Fatalf("found %d responses for %s, want one success envelope", len(replies), outerID)
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(replies[0].Reply, &envelope) != nil || envelope == nil {
		t.Fatalf("wrong control response payload for %s", outerID)
	}
	return envelope
}

func (f fixture) mcpReply(t *testing.T, outerID, innerID string) observedMCPReply {
	t.Helper()
	envelope := f.controlReplyPayload(t, outerID)
	var reply observedMCPReply
	if len(envelope) != 1 ||
		json.Unmarshal(envelope["mcp_response"], &reply) != nil || reply.JSONRPC != "2.0" || string(reply.ID) != innerID {
		t.Fatalf("wrong MCP response envelope or JSON-RPC ID for %s", outerID)
	}
	return reply
}

func (f fixture) taskReply(t *testing.T, outerID, innerID, code string) map[string]string {
	t.Helper()
	reply := f.mcpReply(t, outerID, innerID)
	var result struct {
		Content []struct{ Type, Text string }
		IsError *bool `json:"isError"`
	}
	var data map[string]string
	if reply.Error != nil || json.Unmarshal(reply.Result, &result) != nil || len(result.Content) != 1 ||
		result.Content[0].Type != "text" || json.Unmarshal([]byte(result.Content[0].Text), &data) != nil ||
		result.IsError == nil || *result.IsError != (code != "") || data["error"] != code {
		t.Fatalf("unexpected tool result or error code for %s, want %q", outerID, code)
	}
	return data
}

func TestClaudeHostTaskRegistrationAndFrozenResume(t *testing.T) {
	t.Setenv("MCP_CONNECTION_NONBLOCKING", "fixture-isolation-sentinel-mcp")
	for _, registered := range []bool{false, true} {
		t.Run(map[bool]string{false: "leaf", true: "host"}[registered], func(t *testing.T) {
			f := newFixture(t, "turn-normal")
			opts := noTaskDispatch(t)
			var ref string
			for range 2 {
				var h *Handle
				if registered {
					h = openTaskFixture(t, f, ref, driver.RuleBundle{})
				} else {
					h = f.bindTurn(t, t.Context(), ref, driver.RuleBundle{})
				}
				if got, err := runWithBridge(h, t.Context(), turnInput, opts); err != nil || got != "收到" {
					t.Fatalf("registered=%t text=%q error=%v", registered, got, err)
				}
				if slices.Contains(*h.initTools.Load(), hostTaskTool) != registered {
					t.Fatal("reported tool list disagrees with the registration")
				}
				ref = h.Ref()
				closeTree(t, h)
			}
			spec := f.spec(ref)
			spec.TaskRegistered = registered
			if !registered {
				spec.Selection.Permission = driver.AllEffects
			}
			h, err := f.backend().Resume(t.Context(), ref, spec)
			requireFailure(t, h, err, driver.PermissionUnsupported, "permission_unsupported")
			if len(f.eventsOf(t, "probe")) != 2 || len(f.eventsOf(t, "session")) != 2 {
				t.Fatal("registration mismatch reached process launch")
			}
			for i, item := range f.eventsOf(t, "session") {
				sessionArg := []string{"--session-id=" + ref, "--resume=" + ref}[i]
				want := wantSessionArgs(sessionArg)
				if registered {
					want[slices.Index(want, "--disallowedTools")+1] = "Agent,Task,Workflow,SendMessage"
					want = append([]string{"--mcp-config", taskMCPConfig}, want...)
				}
				if !slices.Equal(want, item.Args) || item.Leaked || (item.MCPNonblocking == "0") != registered ||
					slices.Contains(item.EnvKeys, "MCP_CONNECTION_NONBLOCKING") != registered {
					t.Fatal("session argv or restricted environment does not match the selected tier")
				}
			}
			for _, item := range f.eventsOf(t, "initialize") {
				want := ""
				if registered {
					want = `["starscode"]`
				}
				if string(item.SDKMCPServers) != want {
					t.Fatalf("initialize sdkMcpServers = %s", item.SDKMCPServers)
				}
			}
			for _, item := range f.eventsOf(t, "probe") {
				if item.MCPNonblocking != "" || item.Leaked {
					t.Fatal("SDK MCP environment reached the version probe")
				}
			}
		})
	}
}

func TestClaudeHostTaskRejectsIncompatiblePolicy(t *testing.T) {
	for _, tc := range []struct{ behavior, rule string }{
		{"deny", "mcp__*"}, {"deny", "mcp__starscode"}, {"deny", "mcp__starscode__*"},
		{"deny", hostTaskTool}, {"deny", hostTaskTool + "(worktree:true)"}, {"allow", hostTaskTool},
	} {
		t.Run(tc.behavior+" "+tc.rule, func(t *testing.T) {
			f := newFixture(t, "turn-normal")
			withTaskRule(t, f, "turn-normal", tc.behavior, tc.rule, false)
			spec := f.spec("")
			spec.Selection.Permission = driver.AllEffects
			h, err := f.backend().Open(t.Context(), spec)
			requireFailure(t, h, err, errPermissionPolicy, "session binding")
			if len(f.eventsOf(t, "input:user")) != 0 {
				t.Fatal("incompatible startup policy reached user delivery")
			}
		})
	}
	for _, mode := range []string{"task-extra-server", "task-duplicate-server", "task-other-source", "task-other-name",
		"task-pending", "task-missing-server", "task-missing-tool", "task-other-tool", "task-duplicate-tool", "turn-init-agent"} {
		t.Run(mode, func(t *testing.T) {
			args := wireObject{"prompt": wireSentinel}
			f := scriptedFixture(t, fixtureAction{Init: mode}, toolUse("tool", hostTaskTool, args), callTask("call", 7, "tool", args))
			h := openTaskFixture(t, f, "", driver.RuleBundle{})
			_, err := runWithBridge(h, t.Context(), turnInput, noTaskDispatch(t))
			checkTurnError(t, err, errPermissionPolicy)
			checkNoNativeResponses(t, f, "call")
		})
	}
}

func TestClaudeHostTaskDiscoveryDuringBindingAndPolicyQuery(t *testing.T) {
	f := newFixture(t, "turn-task-discovery")
	h := openTaskFixture(t, f, "", driver.RuleBundle{})
	init := f.mcpReply(t, "binding-mcp", "9007199254740993")
	var negotiated struct {
		ProtocolVersion string
		ServerInfo      map[string]string
		Capabilities    map[string]json.RawMessage
	}
	if init.Error != nil || json.Unmarshal(init.Result, &negotiated) != nil || negotiated.ProtocolVersion != "2025-06-18" ||
		negotiated.ServerInfo["name"] != "starscode" || negotiated.ServerInfo["version"] == "" || string(negotiated.Capabilities["tools"]) != "{}" {
		t.Fatal("missing MCP version negotiation or tool capabilities")
	}
	if ack := f.controlReplyPayload(t, "policy-mcp-notification"); len(ack) != 0 {
		t.Fatal("notification acknowledgment included an inner response")
	}
	list := f.mcpReply(t, "policy-mcp-list", `"9007199254740993"`)
	var tools struct {
		Tools []struct {
			Name        string
			Meta        map[string]bool `json:"_meta"`
			InputSchema struct {
				Type                 string
				Required             []string
				AdditionalProperties *bool
				Properties           map[string]json.RawMessage
			}
		}
	}
	if list.Error != nil || json.Unmarshal(list.Result, &tools) != nil || len(tools.Tools) != 1 {
		t.Fatal("expected one discovered MCP tool")
	}
	tool, schema := tools.Tools[0], tools.Tools[0].InputSchema
	if tool.Name != "task" || !tool.Meta["anthropic/alwaysLoad"] || schema.Type != "object" ||
		!slices.Equal(schema.Required, []string{"prompt"}) || schema.AdditionalProperties == nil || *schema.AdditionalProperties ||
		len(schema.Properties) != 6 {
		t.Fatal("unexpected task discovery schema")
	}
	for _, name := range []string{"prompt", "kind", "model", "task_id", "independent", "worktree"} {
		if schema.Properties[name] == nil {
			t.Errorf("schema omits %s", name)
		}
	}
	if len(f.eventsOf(t, "input:user")) != 0 {
		t.Fatal("discovery wrote a user frame")
	}
	if _, err := runWithBridge(h, t.Context(), turnInput, noTaskDispatch(t)); err != nil {
		t.Fatal(err)
	}
	closeTree(t, h)

	f = newFixture(t, "turn-task-idle-discovery")
	h = openTaskFixture(t, f, "", driver.RuleBundle{})
	f.waitEvent(t, "idle_discovery_done")
	f.mcpReply(t, "idle-mcp", "2")
	if len(f.eventsOf(t, "input:user")) != 0 {
		t.Fatal("idle discovery wrote a user frame")
	}
	closeTree(t, h)
}

func TestClaudeHostTaskExecutionRequiresTurnAndReceipts(t *testing.T) {
	t.Run("startup", func(t *testing.T) {
		f := newFixture(t, "task-before-binding")
		spec := f.spec("")
		spec.Selection.Permission = driver.AllEffects
		h, err := f.backend().Open(t.Context(), spec)
		requireFailure(t, h, err, errControlRequest, "session binding")
		checkNoNativeResponses(t, f, "early-call")
	})
	t.Run("rules receipt", func(t *testing.T) {
		f := newFixture(t, "task-before-user")
		h := openTaskFixture(t, f, "", ruleBundle("bound rules"))
		opts := noTaskDispatch(t)
		opts.RulesApplied = func(string) error {
			signalFixture(t, f, "early-task")
			select {
			case <-h.streamFailed:
				return nil
			case <-time.After(startupWait):
				return context.DeadlineExceeded
			}
		}
		_, err := runWithBridge(h, t.Context(), turnInput, opts)
		checkTurnError(t, err, errControlRequest)
		if len(f.eventsOf(t, "input:user")) != 0 {
			t.Fatal("early task reached user delivery")
		}
		checkNoNativeResponses(t, f, "early-call")
	})
	t.Run("missing dispatch", func(t *testing.T) {
		f := newFixture(t, "turn-normal")
		h := openTaskFixture(t, f, "", ruleBundle("bound rules"))
		opts := noInteractions(t)
		handoff := newHandoff(t)
		opts.Handoff = &handoff
		opts.RulesApplied = func(string) error { t.Error("unexpected rules receipt"); return nil }
		opts.HandoffApplied = func(string) error { t.Error("unexpected handoff receipt"); return nil }
		_, err := runWithBridge(h, t.Context(), turnInput, opts)
		checkTurnError(t, err, driver.PermissionUnsupported)
		if len(f.eventsOf(t, "input:user")) != 0 {
			t.Fatal("missing dispatch hook reached user delivery")
		}
	})
	t.Run("late init", func(t *testing.T) {
		args := wireObject{"prompt": wireSentinel}
		f := scriptedFixture(t, toolUse("tool", hostTaskTool, args), callTask("call", 7, "tool", args),
			initPolicy(), fixtureAction{Reply: "call"}, toolResult("tool"), finishTurn("completed"))
		h := openTaskFixture(t, f, "", driver.RuleBundle{})
		if _, err := runWithBridge(h, t.Context(), turnInput, noTaskDispatch(t)); err != nil {
			t.Fatal(err)
		}
		closeTree(t, h)
		f.taskReply(t, "call", "7", "permission_unsupported")
	})
	t.Run("uncommitted handoff", func(t *testing.T) {
		args := wireObject{"prompt": wireSentinel}
		f := scriptedFixture(t, initPolicy(), toolUse("tool", hostTaskTool, args), callTask("call", 7, "tool", args),
			fixtureAction{Signal: "handoff_supplied_call"})
		h := openTaskFixture(t, f, "", driver.RuleBundle{})
		opts := noTaskDispatch(t)
		handoff := newHandoff(t)
		opts.Handoff = &handoff
		opts.HandoffApplied = func(string) error {
			f.waitEvent(t, "handoff_supplied_call")
			return context.Canceled
		}
		_, err := runWithBridge(h, t.Context(), turnInput, opts)
		checkTurnError(t, err, context.Canceled)
		checkNoNativeResponses(t, f, "call")
	})
	t.Run("call before successful handoff receipt", func(t *testing.T) {
		early, late := wireObject{"prompt": "early"}, wireObject{"prompt": "late"}
		f := scriptedFixture(t, initPolicy(), fixtureAction{Wait: "handoff-receipt"},
			toolUse("early", hostTaskTool, early), callTask("early", 1, "early", early), initPolicy(),
			fixtureAction{Reply: "early"}, toolResult("early"), toolUse("late", hostTaskTool, late),
			callTask("late", 2, "late", late), fixtureAction{Reply: "late"}, toolResult("late"), finishTurn("completed"))
		h := openTaskFixture(t, f, "", driver.RuleBundle{})
		opts := noInteractions(t)
		handoff := newHandoff(t)
		opts.Handoff = &handoff
		opts.HandoffApplied = func(string) error {
			if err := waitForFixturePolicy(h, nil); err != nil {
				return err
			}
			policy := h.initTools.Load()
			signalFixture(t, f, "handoff-receipt")
			// This second policy frame follows the early call on stdout.
			return waitForFixturePolicy(h, policy)
		}
		var prompts []string
		opts.Tasks.Dispatch = func(_ context.Context, work []driver.TaskWork) ([]driver.TaskResult, error) {
			prompts = append(prompts, work[0].Prompt)
			return []driver.TaskResult{taskOutput("child", "done")}, nil
		}
		if _, err := runWithBridge(h, t.Context(), turnInput, opts); err != nil {
			t.Fatal(err)
		}
		closeTree(t, h)
		if !slices.Equal(prompts, []string{"late"}) {
			t.Errorf("dispatched prompts = %v, want only the call received after the receipt", prompts)
		}
		f.taskReply(t, "early", "1", "permission_unsupported")
		f.taskReply(t, "late", "2", "")
	})
}

func TestClaudeHostTaskUnknownMethodAndInvalidRPC(t *testing.T) {
	initialized := mcpFrame("initialized", "notifications/initialized", nil, nil)
	delete(mcpMessage(initialized), "id")
	unknown := mcpFrame("unknown", "unknown/"+wireSentinel, "request", nil)
	malformed := mcpFrame("invalid", "tools/call", wireObject{"bad": wireSentinel}, nil)
	fractional := mcpFrame("fractional", "tools/list", json.RawMessage("1.5"), nil)
	f := scriptedFixture(t, initPolicy(), initialized, fixtureAction{Reply: "initialized"}, unknown, fixtureAction{Reply: "unknown"},
		malformed, fixtureAction{Reply: "invalid"}, fractional, fixtureAction{Reply: "fractional"}, finishTurn("completed"))
	h := openTaskFixture(t, f, "", driver.RuleBundle{})
	if _, err := runWithBridge(h, t.Context(), turnInput, noTaskDispatch(t)); err != nil {
		t.Fatal(err)
	}
	closeTree(t, h)
	if ack := f.controlReplyPayload(t, "initialized"); len(ack) != 0 {
		t.Fatal("in-turn notification acknowledgment included an inner response")
	}
	for _, tc := range []struct {
		outer, inner string
		code         int
	}{{"unknown", `"request"`, -32601}, {"invalid", "null", -32600}, {"fractional", "null", -32600}} {
		reply := f.mcpReply(t, tc.outer, tc.inner)
		if reply.Error == nil || reply.Error.Code != tc.code || strings.Contains(reply.Error.Message, wireSentinel) || reply.Result != nil {
			t.Fatal("malformed or unsupported message did not receive a fixed protocol error")
		}
	}
}

func TestClaudeHostTaskPreservesAndDeduplicatesIntegerRPCIDs(t *testing.T) {
	for _, tc := range []struct{ number, duplicate string }{
		{"1e2", "100"},
		{"1.0e2", "100"},
		{"1e100000000000000000000", "10e99999999999999999999"},
	} {
		t.Run(tc.number, func(t *testing.T) {
			f := scriptedFixture(t, initPolicy(),
				mcpFrame("number", "tools/list", json.RawMessage(tc.number), nil), fixtureAction{Reply: "number"},
				mcpFrame("string", "tools/list", tc.duplicate, nil), fixtureAction{Reply: "string"},
				mcpFrame("duplicate", "tools/list", json.RawMessage(tc.duplicate), nil))
			h := openTaskFixture(t, f, "", driver.RuleBundle{})
			_, err := runWithBridge(h, t.Context(), turnInput, noTaskDispatch(t))
			checkTurnError(t, err, errControlRequest)
			for _, tc := range []struct{ outer, inner string }{{"number", tc.number}, {"string", jsonString(tc.duplicate)}} {
				if reply := f.mcpReply(t, tc.outer, tc.inner); reply.Error != nil || reply.Result == nil {
					t.Fatalf("valid ID %s did not get a discovery result", tc.inner)
				}
			}
			checkNoNativeResponses(t, f, "duplicate")
		})
	}
}
