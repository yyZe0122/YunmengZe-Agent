package acp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

type wireObject = map[string]any

func approvalScript(t *testing.T, kimi bool, steps func(fixture) []permissionStep) fixture {
	t.Helper()
	f := newFixture(t, scenario{})
	s := turnScenario("permissions")
	if kimi {
		f = namedKimi(t, f)
		s.SessionResult = bindingResult(opaqueRef, kimiModeOptions(testModel, "mode", "mode", kimiDefaultMode))
	}
	s.PermissionSteps = steps(f)
	writeJSON(t, filepath.Join(f.workspace, "scenario.json"), s)
	return f
}

func wireOptions() []wireObject {
	return []wireObject{
		{"optionId": "approve_always", "name": "Approve for this session", "kind": "allow_always"},
		{"optionId": "reject", "name": "Reject", "kind": "reject_once"},
		{"optionId": "approve_once", "name": "Approve once", "kind": "allow_once"},
	}
}

func wirePermission(id any, ref string, tool wireObject, options any) json.RawMessage {
	return asJSON(wireObject{"jsonrpc": rpcVersion, "id": id, "method": permissionMethod,
		"params": wireObject{"sessionId": ref, "toolCall": tool, "options": options}})
}

func wireUpdate(ref string, update any) json.RawMessage {
	return asJSON(wireObject{"jsonrpc": rpcVersion, "method": "session/update",
		"params": wireObject{"sessionId": ref, "update": update}})
}

func fileCall(id, kind, target string) wireObject {
	return wireObject{"sessionUpdate": "tool_call", "toolCallId": id,
		"kind": kind, "title": "Opening a description containing " + wireSecret, "status": "in_progress",
		"rawInput": wireObject{"path": target, "content": wireSecret}, "rawOutput": wireSecret}
}

func filePermission(id any, tool, action, target string) json.RawMessage {
	return wirePermission(id, opaqueRef, wireObject{"toolCallId": tool, "title": action,
		"locations": []wireObject{{"path": target}}}, wireOptions())
}

func requirePermissionResult(t *testing.T, got wireMessage, id, option string) {
	t.Helper()
	if string(got.ID) != id || got.Method != "" || got.Error != nil || got.Params != nil {
		t.Fatalf("invalid permission response for RPC ID %s: %+v", id, got)
	}
	outcome := wireObject{"outcome": "cancelled"}
	if option != "" {
		outcome = wireObject{"outcome": "selected", "optionId": option}
	}
	requireParams(t, got.Result, wireObject{"outcome": outcome})
}

func permissionFaultReplies(t *testing.T, f fixture) []wireMessage {
	t.Helper()
	methods := []string{"initialize", "session/new", "session/prompt"}
	for _, event := range f.events(t) {
		if event.Kind == "recv" && event.Message.Method == "session/cancel" {
			methods = append(methods, "session/cancel")
			break
		}
	}
	_, replies := f.transcript(t, methods...)
	return replies
}

func TestACPSelectionAndOpaqueRefExports(t *testing.T) {
	s := driver.Selection{Driver: ID, RequestedMode: driver.Agent, Mode: driver.Agent, Permission: driver.MutatingEffects}
	if err := CheckSelection(s); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		edit func(*driver.Selection)
		want error
	}{
		{func(s *driver.Selection) { s.Mode = "other" }, driver.InvalidSelection},
		{func(s *driver.Selection) { s.Mode = driver.Plan }, driver.StrictPlanUnsupported},
		{func(s *driver.Selection) { s.Role = driver.RoleExplore }, driver.StrictPlanUnsupported},
		{func(s *driver.Selection) { s.Permission &^= driver.MCP }, driver.PermissionUnsupported},
		{func(s *driver.Selection) { s.Permission |= driver.Task }, driver.PermissionUnsupported},
	} {
		candidate := s
		tc.edit(&candidate)
		if err := CheckSelection(candidate); !errors.Is(err, tc.want) {
			t.Fatalf("CheckSelection(%+v) = %v, want %v", candidate, err, tc.want)
		}
	}
	if string(LimitedSteps) != "step_limit_unsupported" {
		t.Fatalf("step limit code = %q", LimitedSteps)
	}
	for _, ref := range []string{opaqueRef, " ", strings.Repeat("🚀", maxSessionIDBytes/4)} {
		if !ValidSessionID(ref) {
			t.Fatalf("valid opaque reference rejected, %d bytes", len(ref))
		}
	}
	for _, ref := range []string{"", "ref\x7f", "ref\u0085", "\xff", strings.Repeat("x", maxSessionIDBytes+1)} {
		if ValidSessionID(ref) {
			t.Fatalf("invalid opaque reference accepted, %d bytes", len(ref))
		}
	}
}

func TestACPRequiresApprovalBeforeRuleReceiptOrPrompt(t *testing.T) {
	s := turnScenario("script")
	s.InitializeResult = json.RawMessage(rulesCap)
	f := newFixture(t, s)
	d := f.backend()
	d.fixtureRules.appendNew = true
	spec := f.spec("")
	spec.Rules = rulesBundle("system rules")
	h := bindTestTurn(t, d, spec)
	text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{
		RulesApplied: func(string) error { t.Error("rule receipt without an approval bridge"); return nil },
	})
	assertTurnError(t, text, err, driver.ApprovalUnavailable)
	requireTreeClose(t, h)
	f.requests(t, "initialize", "session/new")
}

func TestACPVerifiedRuleFreeRefOnFreshDriver(t *testing.T) {
	for _, tc := range []struct {
		name, proof, rules string
		accepted           bool
	}{
		{"exact ref", opaqueRef, "", true},
		{"unknown", "", "", false},
		{"trimmed evidence", strings.TrimSpace(opaqueRef), "", false},
		{"nonempty rules", opaqueRef, "new rules", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := turnScenario("script")
			s.SessionResult = bindingResult("", kimiModeOptions(testModel, "mode", "mode", kimiDefaultMode))
			f := namedKimi(t, newFixture(t, s))
			spec := f.spec(opaqueRef)
			if tc.rules != "" {
				spec.Rules = rulesBundle(tc.rules)
			}
			h := bindTestTurn(t, f.backend().WithVerifiedRuleFreeRef(tc.proof), spec)
			if h.Ref() != opaqueRef {
				t.Fatal("resume altered the opaque reference")
			}
			text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{
				Approve:      unexpectedFixtureApproval,
				RulesApplied: func(string) error { t.Error("unexpected rule receipt"); return nil },
			})
			requireTreeClose(t, h)
			if tc.accepted {
				if err != nil {
					t.Fatal(err)
				}
				reqs := f.requests(t, "initialize", "session/resume", "session/prompt")
				assertPromptParams(t, reqs[2], opaqueRef)
			} else {
				assertTurnError(t, text, err, driver.RulesError)
				f.requests(t, "initialize", "session/resume")
			}
		})
	}
}

func TestKimiSingleUsePermissionWireAndSummary(t *testing.T) {
	for _, tc := range []struct {
		name, kind, id string
		effects        driver.Permission
		decision       driver.ApprovalDecision
	}{
		{"Read", "read", "1", 0, driver.Allow},
		{"Glob", "read", `"1"`, 0, driver.Deny},
		{"Grep", "read", `"\u0032"`, 0, driver.Allow},
		{"Write", "edit", "2", driver.FileWrite, driver.Deny},
		{"Edit", "edit", "3", driver.FileWrite, driver.Allow},
		{"Bash", "execute", `"bash/3"`, driver.Shell, driver.Allow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const tool = "20:tool-call"
			target := "目标 文件.txt"
			f := approvalScript(t, true, func(f fixture) []permissionStep {
				call := fileCall(tool, tc.kind, target)
				permission := wireObject{"title": tc.name, "toolCallId": tool, "_meta": wireObject{"secret": wireSecret}}
				if tc.name == "Bash" {
					target = "build"
					command := "printf '%s' " + wireSecret
					call["rawInput"] = wireObject{"command": command, "cwd": target}
					permission["content"] = []wireObject{
						permissionBlock(command), permissionBlock("Working directory\n" + filepath.Join(f.workspace, target)),
						permissionBlock("Requesting approval to " + wireSecret),
					}
				} else {
					absolute := filepath.Join(f.workspace, target)
					permission["locations"] = []wireObject{{"path": absolute}}
					if tc.effects == driver.FileWrite {
						oldText := any(wireSecret)
						if tc.name == "Write" {
							oldText = nil
							call["content"] = []wireObject{{"type": "diff", "path": absolute, "newText": wireSecret}}
						}
						permission["content"] = []wireObject{{"type": "diff", "path": absolute, "oldText": oldText, "newText": wireSecret}}
					}
				}
				return []permissionStep{
					{Frames: []json.RawMessage{wireUpdate(opaqueRef, call), wirePermission(json.RawMessage(tc.id), opaqueRef, permission, wireOptions())}, Read: 1},
					{Frames: []json.RawMessage{wireUpdate(opaqueRef, messageChunk("agent_message_chunk", "continued"))}, Action: "end_turn"},
				}
			})
			h := f.open(t, t.Context())
			var events eventLog
			var calls atomic.Int32
			text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Emit: events.emit,
				Approve: func(_ context.Context, approval driver.ApprovalRequest) (driver.ApprovalDecision, error) {
					calls.Add(1)
					want := driver.ApprovalRequest{Effects: tc.effects, Summary: tc.name + " " + filepath.Join(f.workspace, target)}
					if approval != want || !utf8.ValidString(approval.Summary) || len(approval.Summary) > maxApprovalSummary {
						t.Errorf("approval summary = %+v, want %+v", approval, want)
					}
					return tc.decision, nil
				}, // Ask is intentionally omitted.
			})
			if err != nil || text != "continued" || calls.Load() != 1 || strings.Contains(string(asJSON(events.snapshot())), wireSecret) {
				t.Fatalf("turn = %q, %v, approvals %d, events %+v", text, err, calls.Load(), events.snapshot())
			}
			requireTreeClose(t, h)
			_, replies := f.transcript(t, "initialize", "session/new", "session/prompt")
			if len(replies) != 1 {
				t.Fatalf("received %d permission replies, want 1", len(replies))
			}
			option := "approve_once"
			if tc.decision == driver.Deny {
				option = "reject"
			}
			requirePermissionResult(t, replies[0], tc.id, option)
		})
	}
}

func permissionBlock(text string) wireObject {
	return wireObject{"type": "content", "content": wireObject{"type": "text", "text": text}}
}

func TestGenericACPPermissionMayUseDifferentSingleUseIDs(t *testing.T) {
	f := approvalScript(t, false, func(fixture) []permissionStep {
		tool := fileCall("read/tool", "read", "notes.txt")
		tool["title"] = "Read"
		options := []wireObject{
			{"optionId": "save approval", "name": "Remember approval", "kind": "allow_always"},
			{"optionId": "save refusal", "name": "Remember refusal", "kind": "reject_always"},
			{"optionId": "choose A", "name": "Continue", "kind": "allow_once"},
			{"optionId": "choose B", "name": "Stop", "kind": "reject_once"},
		}
		return []permissionStep{{Frames: []json.RawMessage{
			wireUpdate(opaqueRef, tool), wirePermission(-20, opaqueRef, wireObject{"toolCallId": "read/tool"}, options),
		}, Read: 1, Action: "end_turn"}}
	})
	h := f.open(t, t.Context())
	_, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{
		Approve: func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
			return driver.Allow, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	requireTreeClose(t, h)
	_, replies := f.transcript(t, "initialize", "session/new", "session/prompt")
	if len(replies) != 1 {
		t.Fatalf("permission replies = %d, want 1", len(replies))
	}
	requirePermissionResult(t, replies[0], "-20", "choose A")
}

func TestGenericACPPermissionTitleUsesLiveAction(t *testing.T) {
	for _, tc := range []struct {
		name  string
		title any
		allow bool
	}{
		{"description", "Read workspace file", true},
		{"null title", nil, true},
		{"conflicting read action", "Glob", false},
		{"not a string", 1, false},
		{"control character", "Read workspace\nfile", false},
		{"question fallback", "AskUserQuestion", false},
		{"plan review", "ExitPlanMode", false},
		{"terminal", "Terminal", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const tool = "read/tool"
			f := approvalScript(t, false, func(fixture) []permissionStep {
				return []permissionStep{{Frames: []json.RawMessage{
					readCall(tool),
					wireUpdate(opaqueRef, wireObject{"sessionUpdate": "tool_call_update", "toolCallId": tool, "title": "Read"}),
					wirePermission(31, opaqueRef, wireObject{"toolCallId": tool, "title": tc.title}, wireOptions()),
				}, Read: 1, Action: "end_turn"}}
			})
			h := f.open(t, t.Context())
			if !tc.allow {
				assertNoApproval(t, h, errPermission)
				requireClientRejection(t, permissionFaultReplies(t, f), "31")
				return
			}
			var calls atomic.Int32
			_, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: func(_ context.Context, req driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				calls.Add(1)
				want := driver.ApprovalRequest{Summary: "Read " + filepath.Join(f.workspace, "notes.txt")}
				if req != want {
					t.Errorf("approval request = %+v, want %+v", req, want)
				}
				return driver.Allow, nil
			}})
			if err != nil || calls.Load() != 1 {
				t.Fatalf("RunTurn = %v, approvals = %d", err, calls.Load())
			}
			requireTreeClose(t, h)
			_, replies := f.transcript(t, "initialize", "session/new", "session/prompt")
			if len(replies) != 1 {
				t.Fatalf("permission replies = %d, want 1", len(replies))
			}
			requirePermissionResult(t, replies[0], "31", "approve_once")
		})
	}
}

func TestGenericACPRejectsMultipleOptionsOfEitherSingleUseKind(t *testing.T) {
	for _, kind := range []string{"allow_once", "reject_once"} {
		t.Run(kind, func(t *testing.T) {
			options := append(wireOptions(), wireObject{"optionId": "additional", "name": "Additional choice", "kind": kind})
			if _, _, valid := permissionOptions(asJSON(options), false); valid {
				t.Fatalf("accepted multiple %s options with distinct IDs", kind)
			}
		})
	}
}

func TestPermissionRejectsConflictingDiffEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"different original text", "oldText", wireSecret + "/different old"},
		{"different proposed text", "newText", wireSecret + "/different new"},
		{"invalid original text", "oldText", []string{wireSecret}},
		{"invalid proposed text", "newText", wireObject{"body": wireSecret}},
		{"missing proposed text", "newText", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const tool, path = "20:edit", "notes.txt"
			f := approvalScript(t, true, func(fixture) []permissionStep {
				call := fileCall(tool, "edit", path)
				call["content"] = []wireObject{{"type": "diff", "path": path, "oldText": wireSecret + "/old", "newText": wireSecret + "/new"}}
				diff := wireObject{"type": "diff", "path": path, "oldText": wireSecret + "/old", "newText": wireSecret + "/new"}
				if tc.value == nil {
					delete(diff, tc.field)
				} else {
					diff[tc.field] = tc.value
				}
				permission := wireObject{"toolCallId": tool, "title": "Edit", "content": []wireObject{diff}}
				return []permissionStep{{Frames: []json.RawMessage{
					wireUpdate(opaqueRef, call), wirePermission(49, opaqueRef, permission, wireOptions()),
				}, Read: 1, Action: "end_turn"}}
			})
			h := f.open(t, t.Context())
			var events eventLog
			text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{
				Emit: events.emit,
				Approve: func(_ context.Context, req driver.ApprovalRequest) (driver.ApprovalDecision, error) {
					if strings.Contains(req.Summary, wireSecret) {
						t.Error("approval summary leaked diff text")
					}
					t.Error("conflicting diff opened an approval")
					return driver.Allow, nil
				},
			})
			assertTurnError(t, text, err, errPermission)
			requireTreeClose(t, h)
			replies := permissionFaultReplies(t, f)
			requireClientRejection(t, replies, "49")
			if strings.Contains(string(asJSON(events.snapshot())), wireSecret) || strings.Contains(string(asJSON(replies)), wireSecret) {
				t.Fatal("diff text escaped to emitted events or wire responses")
			}
		})
	}
}

func TestDiffEvidenceUsesDecodedText(t *testing.T) {
	left, _ := decodeObject(json.RawMessage(`{"content":[{"type":"diff","path":"notes.txt","newText":"line 1\nline 2"}]}`))
	right, _ := decodeObject(json.RawMessage(`{"content":[{"type":"diff","path":"notes.txt","oldText":null,"newText":"line 1\u000aline 2"}]}`))
	empty, _ := decodeObject(json.RawMessage(`{"content":[{"type":"diff","path":"notes.txt","oldText":"","newText":"line 1\nline 2"}]}`))
	workspace := t.TempDir()
	first, second := readToolEvidence(left, workspace, false), readToolEvidence(right, workspace, true)
	first.merge(second)
	if first.invalid {
		t.Fatal("identical decoded diff text with omitted and null oldText did not match")
	}
	third := readToolEvidence(empty, workspace, true)
	if third.invalid {
		t.Fatal("empty oldText is valid diff evidence")
	}
	second.merge(third)
	if !second.invalid {
		t.Fatal("null oldText matched empty oldText")
	}
}

func TestKimiRejectsInvalidPermissionMapping(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(wireObject, *[]wireObject)
	}{
		{"swapped ID and kind", func(_ wireObject, o *[]wireObject) {
			(*o)[1]["kind"], (*o)[2]["kind"] = (*o)[2]["kind"], (*o)[1]["kind"]
		}},
		{"missing reject once", func(_ wireObject, o *[]wireObject) { *o = []wireObject{(*o)[0], (*o)[2]} }},
		{"duplicate ID", func(_ wireObject, o *[]wireObject) { *o = append(*o, (*o)[0]) }},
		{"multiple allow once", func(_ wireObject, o *[]wireObject) {
			*o = append(*o, wireObject{"optionId": "more", "name": wireSecret, "kind": "allow_once"})
		}},
		{"missing name", func(_ wireObject, o *[]wireObject) { delete((*o)[1], "name") }},
		{"wrong option field type", func(_ wireObject, o *[]wireObject) { (*o)[1]["name"] = 1 }},
		{"missing toolCallId", func(tool wireObject, _ *[]wireObject) { delete(tool, "toolCallId") }},
		{"null title", func(tool wireObject, _ *[]wireObject) { tool["title"] = nil }},
		{"question fallback with plausible kinds", func(tool wireObject, o *[]wireObject) {
			tool["title"] = "AskUserQuestion"
			*o = []wireObject{{"optionId": "q0_opt_0", "name": wireSecret, "kind": "allow_once"}, {"optionId": "q0_skip", "name": "Skip", "kind": "reject_once"}}
		}},
		{"question masquerading with standard options", func(tool wireObject, _ *[]wireObject) { tool["title"] = "AskUserQuestion" }},
		{"plan review", func(tool wireObject, o *[]wireObject) {
			tool["title"] = "ExitPlanMode"
			*o = []wireObject{{"optionId": "plan_approve", "name": "Approve", "kind": "allow_once"}, {"optionId": "plan_revise", "name": "Revise", "kind": "reject_once"}}
		}},
		{"unknown tool", func(tool wireObject, _ *[]wireObject) { tool["title"] = "Terminal" }},
		{"conflicting target", func(tool wireObject, _ *[]wireObject) { tool["locations"] = []wireObject{{"path": "different.txt"}} }},
		{"conflicting raw input", func(tool wireObject, _ *[]wireObject) {
			tool["rawInput"] = wireObject{"path": "notes.txt", "content": "different"}
		}},
		{"unrepresentable target", func(tool wireObject, _ *[]wireObject) {
			tool["locations"] = []wireObject{{"path": "notes.txt\n" + wireSecret}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := approvalScript(t, true, func(fixture) []permissionStep {
				tool := wireObject{"toolCallId": "2:read", "title": "Read"}
				options := wireOptions()
				tc.edit(tool, &options)
				return []permissionStep{{Frames: []json.RawMessage{
					wireUpdate(opaqueRef, fileCall("2:read", "read", "notes.txt")), wirePermission(9, opaqueRef, tool, options),
				}}}
			})
			h := f.open(t, t.Context())
			assertNoApproval(t, h, errPermission)
			requireClientRejection(t, permissionFaultReplies(t, f), "9")
		})
	}
}

func assertNoApproval(t *testing.T, h *Handle, want error) {
	t.Helper()
	text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{
		Approve: func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
			t.Error("unexpected approval ledger callback")
			return driver.Allow, nil
		},
		Ask: func(context.Context, driver.Question) (string, error) {
			t.Error("unexpected question ledger callback")
			return "", nil
		},
	})
	assertTurnError(t, text, err, want)
	requireTreeClose(t, h)
}

func (f fixture) releasePermissionGate(t *testing.T, gate string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.workspace, "permission-gate-"+gate), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}
