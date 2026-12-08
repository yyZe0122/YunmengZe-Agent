package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

type wireObject = map[string]any

type fixtureAction struct {
	Frame                                           wireObject
	Init, Signal, Wait                              string
	Reply, Effect                                   string
	Peek, BreakInput, CloseOutput, Descendant, Exit bool
	DescendantWithoutStdout                         bool
}

func scriptedFixture(t *testing.T, actions ...fixtureAction) fixture {
	t.Helper()
	f := newFixture(t, "turn-script")
	data, err := json.Marshal(actions)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(f.workspace, "fixture-interactions.json"), data, 0o600)
	return f
}

func initPolicy() fixtureAction { return fixtureAction{Init: "default"} }

func rootFrame(kind string, fields wireObject) fixtureAction {
	fields["type"], fields["session_id"] = kind, "$root"
	return fixtureAction{Frame: fields}
}

func approval(id, toolID, name string, input wireObject) fixtureAction {
	return fixtureAction{Frame: wireObject{"type": "control_request", "request_id": id, "request": wireObject{
		"subtype": "can_use_tool", "tool_use_id": toolID, "tool_name": name, "input": input,
	}}}
}

func toolUse(id, name string, input wireObject) fixtureAction {
	return rootFrame("assistant", wireObject{"message": wireObject{
		"role": "assistant", "content": []wireObject{{"type": "tool_use", "id": id, "name": name, "input": input}},
	}})
}

func toolResult(id string) fixtureAction {
	return rootFrame("user", wireObject{"message": wireObject{
		"role": "user", "content": []wireObject{{"type": "tool_result", "tool_use_id": id, "content": wireSentinel}},
	}})
}

func finishTurn(reason string) fixtureAction {
	return rootFrame("result", wireObject{
		"subtype": "success", "terminal_reason": reason, "is_error": false, "result": wireSentinel,
		"usage": wireObject{"input_tokens": 1, "output_tokens": 2},
	})
}

func stream(event wireObject) fixtureAction {
	return rootFrame("stream_event", wireObject{"event": event})
}

func deltaFrame(text string) fixtureAction {
	return stream(wireObject{"type": "content_block_delta", "index": 0, "delta": wireObject{"type": "text_delta", "text": text}})
}

func cancelRequest(id string) fixtureAction {
	return fixtureAction{Frame: wireObject{"type": "control_cancel_request", "request_id": id}}
}

func (f fixture) decisions(t *testing.T) []fixtureEvent {
	t.Helper()
	var decisions []fixtureEvent
	for _, event := range f.eventsOf(t, "input:control_response") {
		if event.ResponseSubtype == "success" && event.ResponseID != "fixture-session-start" {
			decisions = append(decisions, event)
		}
		if event.ResponseSubtype == "error" && event.ResponseError != "Invalid control request" {
			t.Errorf("unexpected error response to fixture: %q", event.ResponseError)
		}
	}
	return decisions
}

func checkResponse(t *testing.T, event fixtureEvent, id string, want wireObject) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(event.Reply, &fields); err != nil || event.ResponseID != id {
		t.Fatalf("expected response to %s, got ID %s and decode error %v", id, event.ResponseID, err)
	}
	if _, exists := fields["updatedPermissions"]; exists {
		t.Fatal("native response attempted to update permissions")
	}
	got, ok := inputFingerprint(event.Reply)
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	expected, _ := inputFingerprint(raw)
	if !ok || got != expected {
		t.Fatalf("native response to %s had unexpected fields or input", id)
	}
}

func signalFixture(t *testing.T, f fixture, name string) {
	t.Helper()
	writeTestFile(t, filepath.Join(f.workspace, "fixture-"+name), nil, 0o600)
}

func TestClaudePermissionStrategyOnOpenAndResume(t *testing.T) {
	for _, mode := range []string{"policy-allow", "policy-extra-directory", "policy-missing-deny", "policy-withheld",
		"policy-settings-error", "policy-wrong-id", "policy-wrong-session", "policy-child-response", "policy-replayed-response"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, "")
			h := f.open(t)
			closeTree(t, h)
			f.setMode(t, mode)
			opened, err := f.backend().Open(t.Context(), f.spec(""))
			requireFailure(t, opened, err, errPermissionPolicy, "session binding")
			resumed, err := f.backend().Resume(t.Context(), h.Ref(), f.spec(h.Ref()))
			requireFailure(t, resumed, err, errPermissionPolicy, "session binding")
			f.checkResumeArgument(t, h.Ref())
			f.checkStopped(t, 3, 3)
			if len(f.eventsOf(t, "input:user")) != 0 || len(f.decisions(t)) != 0 {
				t.Fatal("incompatible effective policy reached turn execution")
			}
			for _, event := range f.eventsOf(t, "session") {
				args := event.Args
				if !slices.Contains(args, "--permission-mode") || !slices.Contains(args, "default") ||
					!slices.Contains(args, "--permission-prompt-tool") || !slices.Contains(args, "stdio") ||
					!slices.Contains(args, "--tools") || !slices.Contains(args, "--disallowedTools") ||
					slices.ContainsFunc(args, func(arg string) bool {
						return strings.HasPrefix(arg, "--allowedTools") || strings.Contains(arg, "skip-permissions")
					}) {
					t.Errorf("incorrect permission flags: %v", args)
				}
			}
		})
	}
	t.Run("inactive rule cannot grant permission", func(t *testing.T) {
		f := newFixture(t, "policy-inactive")
		closeTree(t, f.open(t))
	})
}

func TestClaudeRequiresBothBridgeCallbacksBeforeReceipts(t *testing.T) {
	for _, only := range []string{"approval", "question", "neither"} {
		t.Run(only, func(t *testing.T) {
			f := newFixture(t, "turn-hold")
			h := f.bindTurn(t, t.Context(), "", ruleBundle("bound rules"))
			handoff := newHandoff(t)
			opts := driver.TurnOptions{
				Handoff: &handoff, HandoffApplied: func(string) error {
					t.Error("handoff receipt ran without both callbacks")
					return nil
				},
				RulesApplied: func(string) error {
					t.Error("rules receipt ran without both callbacks")
					return nil
				},
			}
			if only == "approval" {
				opts.Approve = func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
					t.Error("unexpected approval")
					return driver.Allow, nil
				}
			}
			if only == "question" {
				opts.Ask = func(context.Context, driver.Question) (string, error) {
					t.Error("unexpected question")
					return "answer", nil
				}
			}
			_, err := h.RunTurn(t.Context(), "input", opts)
			checkTurnError(t, err, driver.ApprovalUnavailable)
			if len(f.eventsOf(t, "input:user")) != 0 || len(f.decisions(t)) != 0 {
				t.Fatal("unauthorized turn wrote to Claude")
			}
		})
	}
}

func TestClaudeChecksReportedTurnPolicyBeforeApproval(t *testing.T) {
	for _, mode := range []string{"turn-init-bypass", "turn-init-agent", "turn-init-mcp", "turn-init-duplicate-tool", "missing", "tool-absent"} {
		t.Run(mode, func(t *testing.T) {
			input := wireObject{"command": wireSentinel}
			name := "Bash"
			actions := []fixtureAction{approval("r", "t", name, input), toolUse("t", name, input)}
			switch mode {
			case "missing":
				actions = append(actions, finishTurn("completed"))
			case "tool-absent":
				actions = append([]fixtureAction{rootFrame("system", wireObject{
					"subtype": "init", "permissionMode": "default", "tools": []string{"Read"},
				})}, actions...)
			default:
				actions = append([]fixtureAction{{Init: mode}}, actions...)
			}
			f := scriptedFixture(t, actions...)
			h := f.open(t)
			_, err := runWithBridge(h, t.Context(), turnInput, noInteractions(t))
			if mode == "missing" {
				checkTurnError(t, err, errUnresolved)
			} else {
				checkTurnError(t, err, errPermissionPolicy)
			}
			if len(f.eventsOf(t, "input:user")) != 1 || len(f.decisions(t)) != 0 {
				t.Fatal("unexpected user or decision count with incompatible turn policy")
			}
		})
	}
}

func TestClaudeNativeReadWriteAndShellDecisions(t *testing.T) {
	cases := []struct {
		name   string
		effect driver.Permission
		input  wireObject
	}{
		{"Read", 0, wireObject{"file_path": "example.txt", "offset": 1}},
		{"Glob", 0, wireObject{"pattern": "*.txt", "path": "."}},
		{"Grep", 0, wireObject{"pattern": wireSentinel}},
		{"Write", driver.FileWrite, wireObject{"file_path": "example.txt", "content": wireSentinel}},
		{"Edit", driver.FileWrite, wireObject{"file_path": "example.txt", "old_string": wireSentinel, "new_string": "replacement"}},
		{"NotebookEdit", driver.FileWrite, wireObject{"notebook_path": "example.ipynb", "new_source": wireSentinel}},
		{"Bash", driver.Shell, wireObject{"command": wireSentinel, "description": wireSentinel, "run_in_background": false}},
	}
	if runtime.GOOS == "windows" {
		cases = append(cases, struct {
			name   string
			effect driver.Permission
			input  wireObject
		}{"PowerShell", driver.Shell, wireObject{"command": wireSentinel}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allow := approval("r1", "t1", tc.name, tc.input)
			request := allow.Frame["request"].(wireObject)
			request["title"], request["description"] = wireSentinel, wireSentinel
			request["permission_suggestions"] = []wireObject{
				{"type": "addRules", "destination": "userSettings", "behavior": "allow", "rules": []wireObject{{"toolName": tc.name}}},
			}
			f := scriptedFixture(t,
				allow, initPolicy(), toolUse("t1", tc.name, tc.input),
				fixtureAction{Reply: "r1", Effect: "allowed"}, toolResult("t1"),
				toolUse("t2", tc.name, tc.input), approval("r2", "t2", tc.name, tc.input),
				fixtureAction{Reply: "r2", Effect: "denied"}, toolResult("t2"), finishTurn("completed"),
			)
			var approvals []driver.ApprovalRequest
			var output []driver.Event
			opts := noInteractions(t)
			opts.Emit = func(event driver.Event) { output = append(output, event) }
			opts.Approve = func(_ context.Context, req driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				approvals = append(approvals, req)
				if len(approvals) == 1 {
					return driver.Allow, nil
				}
				return driver.Deny, nil
			}
			h := f.open(t)
			text, err := runWithBridge(h, t.Context(), turnInput, opts)
			if err != nil || text != "" || len(approvals) != 2 {
				t.Fatalf("turn decisions = %d, result = %q, error = %v", len(approvals), text, err)
			}
			closeTree(t, h)
			for _, req := range approvals {
				if req.Effects != tc.effect || len(req.Summary) > 4<<10 || !strings.Contains(req.Summary, tc.name) ||
					strings.Contains(req.Summary, f.workspace) || strings.Contains(req.Summary, wireSentinel) {
					t.Errorf("invalid public summary: %+v", req)
				}
			}
			got := f.decisions(t)
			if len(got) != 2 {
				t.Fatalf("native decision writes = %d", len(got))
			}
			checkResponse(t, got[0], "r1", wireObject{"behavior": "allow", "updatedInput": tc.input})
			checkResponse(t, got[1], "r2", wireObject{"behavior": "deny", "message": "User denied this operation"})
			data, err := os.ReadFile(filepath.Join(f.workspace, "fixture-effect-allowed"))
			if err != nil || string(data) != "executed\n" {
				t.Fatalf("allowed sentinel was not executed exactly once: %v, %q", err, data)
			}
			if _, err := os.Stat(filepath.Join(f.workspace, "fixture-effect-denied")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("denied effect reached the fixture sentinel")
			}
			checkRedacted(t, output, wireSentinel)
		})
	}
}

func TestClaudeRejectsUnownedAndUnsupportedToolRequests(t *testing.T) {
	for _, mode := range []string{"wrong session", "wrong inner session", "parent", "agent", "inner agent", "wrong name", "changed input",
		"child tool", "historical tool", "wrong prompt owner", "forged ID", "disabled agent", "disabled task", "disabled workflow",
		"disabled messaging", "fake MCP", "native interface", "invalid ID", "unknown control"} {
		t.Run(mode, func(t *testing.T) {
			input := wireObject{"command": wireSentinel}
			call, req := toolUse("tool", "Bash", input), approval("r", "tool", "Bash", input)
			request := req.Frame["request"].(wireObject)
			switch mode {
			case "wrong session":
				req.Frame["session_id"] = unknownUUID
			case "wrong inner session":
				request["session_id"] = unknownUUID
			case "parent":
				req.Frame["parent_tool_use_id"] = "parent"
			case "agent":
				req.Frame["agent_id"] = "agent"
			case "inner agent":
				request["agent_id"] = "agent"
			case "wrong name":
				request["tool_name"] = "Read"
			case "changed input":
				request["input"] = wireObject{"command": wireSentinel + "extra"}
			case "child tool":
				call.Frame["parent_tool_use_id"] = "child"
			case "historical tool":
				call.Frame["isReplay"] = true
			case "wrong prompt owner":
				call.Frame["user_message_uuid"] = unknownUUID
			case "forged ID":
				request["tool_use_id"] = "never_observed"
			case "disabled agent":
				request["tool_name"] = "Agent"
			case "disabled task":
				request["tool_name"] = "Task"
			case "disabled workflow":
				request["tool_name"] = "Workflow"
			case "disabled messaging":
				request["tool_name"] = "SendMessage"
			case "fake MCP":
				request["tool_name"] = "mcp__starscode__task"
			case "native interface":
				request["requires_user_interaction"] = true
			case "invalid ID":
				req.Frame["request_id"] = ""
			case "unknown control":
				request["subtype"] = "unknown"
			}
			f := scriptedFixture(t, initPolicy(), call, req, finishTurn("completed"))
			h := f.open(t)
			_, err := runWithBridge(h, t.Context(), turnInput, noInteractions(t))
			checkTurnError(t, err, nil)
			if len(f.decisions(t)) != 0 {
				t.Fatal("unowned request received a native decision")
			}
		})
	}
}

func TestClaudeRejectsRepeatedAndFinishedTools(t *testing.T) {
	for _, mode := range []string{"request ID", "tool ID", "ended tool", "unanswered duplicate"} {
		t.Run(mode, func(t *testing.T) {
			input := wireObject{"command": wireSentinel}
			first := approval("r1", "tool", "Bash", input)
			second := approval("r2", "tool", "Bash", input)
			actions := []fixtureAction{initPolicy(), toolUse("tool", "Bash", input)}
			want := 1
			switch mode {
			case "request ID":
				actions = append(actions, first, fixtureAction{Reply: "r1"}, toolUse("other", "Bash", input))
				second = approval("r1", "other", "Bash", input)
			case "tool ID":
				actions = append(actions, first, fixtureAction{Reply: "r1"})
			case "ended tool":
				actions = append(actions, toolResult("tool"))
				want = 0
			case "unanswered duplicate":
				actions = []fixtureAction{initPolicy(), first}
				second = first
				want = 0
			}
			f := scriptedFixture(t, append(actions, second, finishTurn("completed"))...)
			opts := noInteractions(t)
			var calls atomic.Int32
			opts.Approve = func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				calls.Add(1)
				return driver.Allow, nil
			}
			h := f.open(t)
			_, err := runWithBridge(h, t.Context(), turnInput, opts)
			checkTurnError(t, err, nil)
			if int(calls.Load()) != want || len(f.decisions(t)) != want {
				t.Fatalf("repeated request caused %d callbacks and %d native decisions, want %d", calls.Load(), len(f.decisions(t)), want)
			}
		})
	}
}

func TestClaudeStreamedToolMustMatchCompleteInput(t *testing.T) {
	for _, mode := range []string{"match", "numeric spelling", "wrong ID", "wrong name", "wrong input", "wrong start input"} {
		t.Run(mode, func(t *testing.T) {
			requested := wireObject{"file_path": "file", "content": wireSentinel}
			name := "Write"
			first, last := `{"file_path": "file",`, `"content": "`+wireSentinel+`"}`
			if mode == "numeric spelling" {
				requested = wireObject{"command": wireSentinel, "timeout": 10000}
				name = "Bash"
				first, last = `{"timeout": 1e4,`, `"command": "`+wireSentinel+`"}`
			}
			startInput := wireObject{}
			if mode == "wrong start input" {
				startInput = wireObject{"file_path": "different", "content": wireSentinel}
			}
			start := stream(wireObject{"type": "content_block_start", "index": 2, "content_block": wireObject{
				"type": "tool_use", "id": "tool", "name": name, "input": startInput,
			}})
			// Supply identical content with different member order and chunk boundaries.
			part := func(value string) fixtureAction {
				return stream(wireObject{"type": "content_block_delta", "index": 2,
					"delta": wireObject{"type": "input_json_delta", "partial_json": value}})
			}
			tool, fullName, complete := "tool", name, requested
			switch mode {
			case "wrong ID":
				tool = "impostor"
			case "wrong name":
				fullName = "Edit"
			case "wrong input":
				complete = wireObject{"file_path": "distinct", "content": wireSentinel}
			}
			actions := []fixtureAction{
				initPolicy(), start, approval("r", "tool", name, requested),
				part(first), part(last),
				stream(wireObject{"type": "content_block_stop", "index": 2}), toolUse(tool, fullName, complete),
			}
			opts := noInteractions(t)
			match := mode == "match" || mode == "numeric spelling"
			if match {
				actions = append(actions, fixtureAction{Reply: "r"}, toolResult("tool"))
				opts.Approve = func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
					return driver.Allow, nil
				}
			}
			f := scriptedFixture(t, append(actions, finishTurn("completed"))...)
			h := f.open(t)
			_, err := runWithBridge(h, t.Context(), turnInput, opts)
			if match {
				if err != nil || len(f.decisions(t)) != 1 {
					t.Fatalf("consistent streamed input did not receive one decision: %v", err)
				}
				closeTree(t, h)
			} else {
				checkTurnError(t, err, errToolOwnership)
				if len(f.decisions(t)) != 0 {
					t.Fatal("inconsistent streaming input received a decision")
				}
			}
		})
	}
}

func TestClaudeRejectsUnverifiableTargetsAndShellModes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input wireObject
	}{
		{"Write", wireObject{"file_path": "../outside", "content": wireSentinel}},
		{"Edit", wireObject{"old_string": wireSentinel}},
		{"NotebookEdit", wireObject{"notebook_path": "..", "new_source": wireSentinel}},
		{"Read", wireObject{"file_path": "../outside"}},
		{"Glob", wireObject{"pattern": "../*.txt"}},
		{"Grep", wireObject{"path": "../outside", "pattern": wireSentinel}},
		{"Bash", wireObject{"command": " "}},
		{"Bash", wireObject{"command": wireSentinel, "run_in_background": true}},
		{"Bash", wireObject{"command": wireSentinel, "dangerouslyDisableSandbox": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := scriptedFixture(t, initPolicy(), toolUse("tool", tc.name, tc.input), approval("r", "tool", tc.name, tc.input))
			_, err := runWithBridge(f.open(t), t.Context(), turnInput, noInteractions(t))
			checkTurnError(t, err, nil)
			if len(f.decisions(t)) != 0 {
				t.Fatal("unverifiable input received a native decision")
			}
		})
	}
}

func TestClaudeRechecksPathBeforeBothDecisions(t *testing.T) {
	for _, decision := range []driver.ApprovalDecision{driver.Allow, driver.Deny} {
		t.Run(string(decision), func(t *testing.T) {
			input := wireObject{"file_path": "link/file", "content": wireSentinel}
			f := scriptedFixture(t, initPolicy(), toolUse("tool", "Write", input), approval("r", "tool", "Write", input))
			link := filepath.Join(f.workspace, "link")
			before, after := filepath.Join(f.workspace, "before"), filepath.Join(f.workspace, "after")
			if decision == driver.Deny {
				after = filepath.Join(f.configDir, "after")
			}
			for _, path := range []string{before, after} {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(path, "file"), nil, 0o600)
			}
			if err := fixtureDirectoryLink(before, link); err != nil {
				t.Fatal(err)
			}
			var checked atomic.Bool
			opts := noInteractions(t)
			opts.Approve = func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				checked.Store(true)
				if err := os.Remove(link); err != nil {
					return "", err
				}
				if err := fixtureDirectoryLink(after, link); err != nil {
					return "", err
				}
				return decision, nil
			}
			_, err := runWithBridge(f.open(t), t.Context(), turnInput, opts)
			checkTurnError(t, err, errApprovalTarget)
			if !checked.Load() || len(f.decisions(t)) != 0 {
				t.Fatal("expected a displayed approval with no decision after its target changed")
			}
		})
	}
}

func noInteractions(t *testing.T) driver.TurnOptions {
	return driver.TurnOptions{
		Approve: func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
			t.Error("unexpected approval ledger entry")
			return driver.Allow, nil
		},
		Ask: func(context.Context, driver.Question) (string, error) {
			t.Error("unexpected question ledger entry")
			return "unexpected", nil
		},
	}
}

func checkRedacted(t *testing.T, events []driver.Event, secrets ...string) {
	t.Helper()
	raw, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range secrets {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatal("public events contain private tool or question data")
		}
	}
}
