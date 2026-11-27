package contextpack

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func TestRepairToolMessagesInjectsMissingResults(t *testing.T) {
	in := []providerapi.Message{
		{Role: providerapi.RoleUser, Content: "hi"},
		{Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{
			{ID: "c1", Name: "fs_read", Arguments: `{}`},
		}},
		// missing tool result
		{Role: providerapi.RoleUser, Content: "next"},
	}
	out := RepairToolMessages(in)
	if len(out) != 4 || out[2].Role != providerapi.RoleTool || out[2].ToolCallID != "c1" || out[3].Role != providerapi.RoleUser {
		t.Fatalf("unexpected message order: %+v", out)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(out[2].Content), &body); err != nil {
		t.Fatal(err)
	}
	if body["error"] != "orphan_tool_call" || body["status"] != "outcome_unknown" || body["tool"] != "fs_read" ||
		!strings.Contains(body["hint"], "external side effects are unknown") || !strings.Contains(body["hint"], "Verify actual state before retrying") {
		t.Fatalf("content = %q", out[2].Content)
	}
}

func TestRepairToolMessagesDropsOrphanResults(t *testing.T) {
	in := []providerapi.Message{
		{Role: providerapi.RoleTool, ToolCallID: "ghost", Content: "nope"},
		{Role: providerapi.RoleUser, Content: "u"},
	}
	out := RepairToolMessages(in)
	for _, m := range out {
		if m.Role == providerapi.RoleTool {
			t.Fatalf("orphan result should be dropped: %+v", out)
		}
	}
}
