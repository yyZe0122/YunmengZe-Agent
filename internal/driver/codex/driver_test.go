package codex

import (
	"encoding/json"
	"testing"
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
