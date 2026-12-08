package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

const (
	initializeID     = "initialize-1"
	sessionStartHook = "session-start"
)

type streamFrame struct {
	Type            string            `json:"type"`
	RequestID       string            `json:"request_id"`
	Request         json.RawMessage   `json:"request"`
	Response        json.RawMessage   `json:"response"`
	SessionID       *string           `json:"session_id"`
	ParentToolUseID *string           `json:"parent_tool_use_id"`
	AgentID         *string           `json:"agent_id"`
	UUID            string            `json:"uuid"`
	UserUUID        string            `json:"user_message_uuid"`
	UserUUIDs       []string          `json:"user_message_uuids"`
	IsReplay        bool              `json:"isReplay"`
	Message         json.RawMessage   `json:"message"`
	Event           json.RawMessage   `json:"event"`
	Subtype         string            `json:"subtype"`
	IsError         *bool             `json:"is_error"`
	TerminalReason  string            `json:"terminal_reason"`
	Usage           json.RawMessage   `json:"usage"`
	PermissionMode  string            `json:"permissionMode"`
	Tools           []string          `json:"tools"`
	MCPServers      []json.RawMessage `json:"mcp_servers"`
	Cwd             string            `json:"cwd"`
	mcp             *mcpRequest
	taskPolicyReady bool
	handoffReady    bool
	receivedAt      time.Time
	bytes           int
}

func (f streamFrame) rootOf(ref string) bool {
	return f.SessionID != nil && *f.SessionID == ref && f.ParentToolUseID == nil && f.AgentID == nil
}

func (f streamFrame) rootControl(ref string) bool {
	return !f.IsReplay && f.ParentToolUseID == nil && f.AgentID == nil && (f.SessionID == nil || *f.SessionID == ref)
}

func (f streamFrame) belongsToUser(uuid string) bool {
	if len(f.UserUUIDs) != 0 {
		return slices.Contains(f.UserUUIDs, uuid)
	}
	return f.UserUUID == "" || f.UserUUID == uuid
}

type initializeResponse struct {
	Subtype   string `json:"subtype"`
	RequestID string `json:"request_id"`
	Response  struct {
		Version string `json:"claude_code_version"`
	} `json:"response"`
}

type hookCallback struct {
	Subtype    string `json:"subtype"`
	CallbackID string `json:"callback_id"`
	Input      struct {
		Event     string `json:"hook_event_name"`
		SessionID string `json:"session_id"`
		Cwd       string `json:"cwd"`
		Source    string `json:"source"`
	} `json:"input"`
}

func bindSession(work, startup context.Context, cmd *exec.Cmd, ref, cwd, source string, rules driver.RuleBundle, taskRegistered bool) (*Handle, error) {
	p, err := startManaged(cmd)
	if err != nil {
		return nil, err
	}
	h := newHandle(work, p, ref)
	h.workspace, h.rules, h.resuming = cwd, rules, source == "resume"
	h.taskRegistered = taskRegistered
	frames, bound := make(chan streamFrame), make(chan struct{})
	go h.readStdout(frames, bound)
	if err := h.initialize(startup, frames, cwd, source); err != nil {
		if cause := workError(work); cause != nil {
			err = cause
		}
		cleanup, cancel := failureCleanup(startup)
		defer cancel()
		return nil, errors.Join(fmt.Errorf("Claude Code session binding: %w", err), h.shutdown(cleanup))
	}
	close(bound)
	return h, nil
}

func (h *Handle) initialize(ctx context.Context, frames <-chan streamFrame, cwd, source string) error {
	initialize := map[string]any{
		"subtype": "initialize", "appendSystemPrompt": h.rules.Text, "systemPromptSnapshot": false,
		"hooks": map[string][]map[string]any{
			"SessionStart": {{"hookCallbackIds": []string{sessionStartHook}}},
		},
	}
	if h.taskRegistered {
		initialize["sdkMcpServers"] = []string{hostMCPServer}
	}
	request := map[string]any{
		"type": "control_request", "request_id": initializeID, "request": initialize,
	}
	if err := h.send(ctx, request, false); err != nil {
		return err
	}
	var initialized, identified bool
	for !initialized || !identified {
		frame, err := h.next(ctx, frames)
		if err != nil {
			return err
		}
		switch frame.Type {
		case "control_response":
			var reply initializeResponse
			if initialized || !frame.rootControl(h.ref) || json.Unmarshal(frame.Response, &reply) != nil ||
				reply.RequestID != initializeID || reply.Subtype != "success" {
				return errors.New("invalid or rejected Claude Code initialize response")
			}
			if reply.Response.Version != PinnedVersion {
				return errors.New("Claude Code initialize version must be " + PinnedVersion)
			}
			initialized = true
		case "control_request":
			if frame.mcp != nil {
				if err := h.replyBeforeTurn(ctx, frame); err != nil {
					return err
				}
				continue
			}
			var hook hookCallback
			if identified || !frame.rootControl(h.ref) || frame.RequestID == "" || json.Unmarshal(frame.Request, &hook) != nil ||
				hook.Subtype != "hook_callback" || hook.CallbackID != sessionStartHook || hook.Input.Event != "SessionStart" {
				return errors.New("unexpected Claude Code control request during binding")
			}
			if hook.Input.SessionID != h.ref || !sameWorkspace(hook.Input.Cwd, cwd) || hook.Input.Source != source {
				return errors.New("Claude Code SessionStart identity disagrees with the requested binding")
			}
			// Acknowledge the identity callback with no added context or user input.
			if err := h.send(ctx, map[string]any{
				"type": "control_response",
				"response": map[string]any{
					"subtype": "success", "request_id": frame.RequestID, "response": struct{}{},
				},
			}, false); err != nil {
				return err
			}
			identified = true
		case "system", "keep_alive":
			// Lifecycle notices are not evidence of a binding.
		case "result":
			return errors.New("unexpected Claude Code result before session binding")
		default:
			return errors.New("unexpected Claude Code frame during binding")
		}
	}
	return h.checkPermissionRules(ctx, frames)
}

func sameWorkspace(reported, expected string) bool {
	// The process starts in the canonical directory from agentenv. Compare
	// cleaned native path spellings without opening a peer-supplied path.
	rel, err := filepath.Rel(expected, reported)
	return err == nil && filepath.IsAbs(reported) && rel == "."
}
