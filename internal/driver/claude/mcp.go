package claude

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/version"
)

const (
	hostMCPServer = "starscode"
	hostTaskTool  = "mcp__" + hostMCPServer + "__task"
	taskMCPConfig = `{"mcpServers":{"starscode":{"type":"sdk","name":"starscode","timeout":600000}}}`
	mcpToolsCall  = "tools/call"
)

var taskMCPTools = json.RawMessage(`{"tools":[{"name":"task",
"description":"Delegate separable work to a StarsCode child. Set model to a full provider/model reference or omit it for the default. Use the returned task_id to continue that child.",
"inputSchema":{"type":"object","required":["prompt"],"additionalProperties":false,"properties":{
"prompt":{"type":"string","minLength":1,"pattern":"\\S"},"kind":{"type":"string"},"model":{"type":"string"},
"task_id":{"type":"string"},"independent":{"type":"boolean"},"worktree":{"type":"boolean"}}},
"_meta":{"anthropic/alwaysLoad":true}}]}`)

type reportedMCPServer struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Status string `json:"status"`
}

func (s reportedMCPServer) isHost() bool { return s.Name == hostMCPServer && s.Source == "sdk" }

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
	invalid bool
}

// Decode the control envelope before routing it to binding, discovery or the turn.
func (h *Handle) decodeMCP(frame streamFrame) (*mcpRequest, string, error) {
	var envelope struct {
		Subtype         string          `json:"subtype"`
		Server          string          `json:"server_name"`
		Message         json.RawMessage `json:"message"`
		SessionID       *string         `json:"session_id"`
		ParentToolUseID *string         `json:"parent_tool_use_id"`
		AgentID         *string         `json:"agent_id"`
	}
	err := json.Unmarshal(frame.Request, &envelope)
	if envelope.Subtype != "mcp_message" {
		return nil, "", nil
	}
	if err != nil || !h.taskRegistered || !frame.rootControl(h.ref) || !controlID.MatchString(frame.RequestID) ||
		envelope.Server != hostMCPServer || envelope.ParentToolUseID != nil || envelope.AgentID != nil ||
		(envelope.SessionID != nil && *envelope.SessionID != h.ref) {
		return nil, "", errControlRequest
	}
	var request mcpRequest
	decodeErr := json.Unmarshal(envelope.Message, &request)
	key := mcpIDKey(request.ID)
	notification := request.Method == "notifications/initialized"
	request.invalid = decodeErr != nil || request.JSONRPC != "2.0" || request.Method == "" ||
		request.Result != nil || request.Error != nil ||
		(notification && request.ID != nil) || (!notification && key == "")
	if request.invalid && key == "" {
		request.ID = json.RawMessage("null")
	}
	return &request, key, nil
}

// Use a typed key for deduplication and keep the original raw ID for the reply.
func mcpIDKey(id json.RawMessage) string {
	number := strings.Trim(string(id), " \t\r\n")
	if number == "" {
		return ""
	}
	if number[0] == '"' {
		var value string
		if json.Unmarshal(id, &value) == nil {
			return "s:" + value
		}
		return ""
	}
	if (number[0] != '-' && (number[0] < '0' || number[0] > '9')) || !json.Valid(id) {
		return ""
	}
	var exponent string
	if i := strings.IndexAny(number, "eE"); i >= 0 {
		number, exponent = number[:i], number[i+1:]
	}
	unsigned, negative := strings.CutPrefix(number, "-")
	whole, fraction, _ := strings.Cut(unsigned, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return "n:0"
	}
	coefficient := strings.TrimRight(digits, "0")
	var scale big.Int
	if exponent != "" {
		scale.SetString(exponent, 10)
	}
	scale.Add(&scale, big.NewInt(int64(len(digits)-len(coefficient)-len(fraction))))
	if scale.Sign() < 0 {
		return ""
	}
	if negative {
		coefficient = "-" + coefficient
	}
	// Keep the power of ten compact even when the exponent is large.
	return "n:" + coefficient + "e" + scale.String()
}

type mcpReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpError       `json:"error,omitempty"`
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (r *mcpRequest) discoveryResponse(requestID string) any {
	reply := mcpReply{JSONRPC: "2.0", ID: r.ID}
	if r.invalid {
		reply.Error = &mcpError{-32600, "Invalid Request"}
		return mcpResponse(requestID, reply)
	}
	switch r.Method {
	case "initialize":
		var params struct {
			Version string `json:"protocolVersion"`
		}
		if json.Unmarshal(r.Params, &params) != nil || params.Version == "" {
			reply.Error = &mcpError{-32602, "Invalid params"}
			break
		}
		switch params.Version {
		case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
		default:
			params.Version = "2025-11-25"
		}
		reply.Result = map[string]any{
			"protocolVersion": params.Version,
			"serverInfo":      map[string]string{"name": hostMCPServer, "version": version.Version},
			"capabilities":    map[string]any{"tools": struct{}{}},
		}
	case "tools/list":
		reply.Result = taskMCPTools
	case "notifications/initialized":
		return controlResponse(requestID, struct{}{})
	case mcpToolsCall:
		return nil
	default:
		reply.Error = &mcpError{-32601, "Method not found"}
	}
	return mcpResponse(requestID, reply)
}

func mcpResponse(id string, reply mcpReply) any {
	return controlResponse(id, map[string]mcpReply{"mcp_response": reply})
}

func (h *Handle) replyBeforeTurn(ctx context.Context, frame streamFrame) error {
	reply := frame.mcp.discoveryResponse(frame.RequestID)
	if reply == nil {
		return errControlRequest
	}
	return h.send(ctx, reply, false)
}
