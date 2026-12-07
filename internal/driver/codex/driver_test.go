package codex

import (
	"encoding/json"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

func TestCodexAllowedApprovalPolicies(t *testing.T) {
	const granular = `{"granular":{"sandbox_approval":true,"rules":false,"skill_approval":true,"request_permissions":false,"mcp_elicitations":true}}`
	for _, test := range []struct {
		name, wire   string
		allow, error bool
	}{
		{"absent", `null`, true, false},
		{"empty", `[]`, true, false},
		{"mixed", `[` + granular + `,"untrusted"]`, true, false},
		{"only granular", `[` + granular + `]`, false, false},
		{"other strings", `["on-request","never"]`, false, false},
		{"unknown variant", `["untrusted","unknown"]`, false, true},
		{"null member", `["untrusted",null]`, false, true},
		{"incomplete granular", `["untrusted",{"granular":{"rules":false}}]`, false, true},
		{"wrong field type", `[{"granular":{"sandbox_approval":"true","rules":false,"skill_approval":true,"request_permissions":false,"mcp_elicitations":true}}]`, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var policies []json.RawMessage
			if err := json.Unmarshal([]byte(test.wire), &policies); err != nil {
				t.Fatal(err)
			}
			allowed, err := allowsUntrusted(policies)
			if allowed != test.allow || (err != nil) != test.error {
				t.Fatalf("allowsUntrusted = %v, %v", allowed, err)
			}
		})
	}
}

func TestCodexMCPApprovalRechecksBoundItem(t *testing.T) {
	target := mcpTarget{Server: "server", Tool: "tool", Environment: "local"}
	item := &projectedItem{kind: "mcpToolCall", started: true, mcp: target}
	turn := turnProjection{threadID: "thread", turnID: "turn", items: map[string]*projectedItem{"item": item}}
	h := Handle{ref: turn.threadID, permission: driver.MCP}
	req, err := h.interaction(&turn, rpcMessage{Method: mcpApproval, Params: json.RawMessage(`{
		"threadId":"thread","turnId":"turn","environmentId":"local","serverName":"server","mode":"form",
		"requestedSchema":{"type":"object","properties":{}},
		"_meta":{"codex_approval_kind":"mcp_tool_call","tool_name":"tool","codex_requires_user_input":false}
	}`)}, rpcID{}, driver.TaskHooks{})
	if err != nil || req.identity.item != "item" || !req.verify() {
		t.Fatalf("MCP approval did not bind to the live item: %v", err)
	}
	item.mcp.Environment = "other"
	if req.verify() {
		t.Fatal("verified MCP approval after the bound environment changed")
	}
	item.mcp = target
	item.finished = true
	turn.items["replacement"] = &projectedItem{kind: "mcpToolCall", started: true, mcp: target}
	if req.verify() {
		t.Fatal("verified MCP approval against a replacement item after the bound item completed")
	}
}
