package contextpack

import (
	"encoding/json"
	"strings"

	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

// UnknownToolResult records a missing result from an interrupted tool batch.
func UnknownToolResult(call providerapi.ToolCall) providerapi.Message {
	name := strings.TrimSpace(call.Name)
	if name == "" {
		name = "unknown"
	}
	body, _ := json.Marshal(map[string]string{
		"error":  "orphan_tool_call",
		"status": "outcome_unknown",
		"tool":   name,
		"hint":   "Previous run ended before this tool result was recorded; external side effects are unknown. Verify actual state before retrying.",
	})
	return providerapi.Message{Role: providerapi.RoleTool, ToolCallID: call.ID, Content: string(body)}
}

// RepairToolMessages pairs each tool batch with its results in call order.
// It drops unmatched results and fills missing results at the batch boundary.
// Returns a new view without mutating the input messages or tool calls.
func RepairToolMessages(messages []providerapi.Message) []providerapi.Message {
	if len(messages) == 0 {
		return messages
	}
	out := make([]providerapi.Message, 0, len(messages)+4)
	var calls []providerapi.ToolCall
	results := make(map[string]providerapi.Message)

	flush := func() {
		for _, call := range calls {
			id := strings.TrimSpace(call.ID)
			result, ok := results[id]
			if !ok {
				continue
			}
			if result.Role == "" {
				result = UnknownToolResult(call)
			}
			out = append(out, result)
			delete(results, id)
		}
		calls = nil
	}

	for _, msg := range messages {
		if msg.Role == providerapi.RoleTool {
			id := strings.TrimSpace(msg.ToolCallID)
			if result, ok := results[id]; ok && result.Role == "" {
				results[id] = msg
			}
			continue
		}
		flush()
		if msg.Role == providerapi.RoleAssistant && len(msg.ToolCalls) > 0 {
			msg.ToolCalls = append([]providerapi.ToolCall(nil), msg.ToolCalls...)
			calls = msg.ToolCalls
			for _, call := range calls {
				if id := strings.TrimSpace(call.ID); id != "" {
					results[id] = providerapi.Message{}
				}
			}
		}
		out = append(out, msg)
	}
	flush()
	return out
}
