package claude

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"slices"
	"strings"
)

const (
	permissionMode       = "default"
	permissionRulesID    = "permission-rules-1"
	disallowedDelegation = "Agent,Task,Workflow,SendMessage"
	disallowedTools      = disallowedDelegation + ",mcp__*"
)

var errPermissionPolicy = errors.New("Claude Code reported an incompatible permission policy")

var builtinTools = []string{"Bash", "Write", "Edit", "NotebookEdit", "Read", "Glob", "Grep", "AskUserQuestion"}

func launchTools() string {
	names := strings.Join(builtinTools, ",")
	if runtime.GOOS == "windows" {
		return names + ",PowerShell"
	}
	return names
}

func allowedTool(name string, taskRegistered bool) bool {
	return slices.Contains(builtinTools, name) || (name == "PowerShell" && runtime.GOOS == "windows") ||
		(taskRegistered && name == hostTaskTool)
}

func (h *Handle) checkPermissionRules(ctx context.Context, frames <-chan streamFrame) error {
	if err := h.send(ctx, map[string]any{
		"type": "control_request", "request_id": permissionRulesID,
		"request": map[string]string{"subtype": "list_permission_rules"},
	}, false); err != nil {
		return err
	}
	for {
		frame, err := h.next(ctx, frames)
		if err != nil {
			return err
		}
		switch frame.Type {
		case "system", "keep_alive":
			continue
		case "control_request":
			if frame.mcp == nil {
				return errPermissionPolicy
			}
			if err := h.replyBeforeTurn(ctx, frame); err != nil {
				return err
			}
		case "control_response":
			if !frame.rootControl(h.ref) {
				return errPermissionPolicy
			}
			return h.verifyPermissionRules(frame.Response)
		default:
			return errors.New("unexpected Claude Code frame during permission policy verification")
		}
	}
}

func (h *Handle) verifyPermissionRules(raw json.RawMessage) error {
	var reply struct {
		Subtype  string `json:"subtype"`
		ID       string `json:"request_id"`
		Response struct {
			State struct {
				Rules []struct {
					Behavior    string `json:"behavior"`
					Rule        string `json:"rule"`
					NotInEffect bool   `json:"notInEffect"`
				} `json:"rules"`
				Directories []struct {
					Path string `json:"path"`
				} `json:"workspaceDirectories"`
				Cwd         string            `json:"originalCwd"`
				ManagedOnly *bool             `json:"managedOnly"`
				Withheld    bool              `json:"withheld"`
				Errors      []json.RawMessage `json:"errors"`
			} `json:"state"`
		} `json:"response"`
	}
	if json.Unmarshal(raw, &reply) != nil || reply.Subtype != "success" || reply.ID != permissionRulesID {
		return errPermissionPolicy
	}
	state := reply.Response.State
	if state.Rules == nil || state.Directories == nil || state.ManagedOnly == nil || state.Withheld ||
		len(state.Errors) != 0 || !sameWorkspace(state.Cwd, h.workspace) {
		return errPermissionPolicy
	}
	for _, dir := range state.Directories {
		if !sameWorkspace(dir.Path, h.workspace) {
			return errPermissionPolicy
		}
	}
	denied := make(map[string]bool)
	var taskAsk bool
	for _, rule := range state.Rules {
		if rule.Rule == "" {
			return errPermissionPolicy
		}
		switch rule.Behavior {
		case "allow":
			// A rule marked inactive by managed policy confers no grant.
			if !rule.NotInEffect || !*state.ManagedOnly {
				return errPermissionPolicy
			}
		case "deny":
			if !rule.NotInEffect {
				if h.taskRegistered && coversHostTask(rule.Rule) {
					return errPermissionPolicy
				}
				denied[rule.Rule] = true
			}
		case "ask":
			taskAsk = taskAsk || (!rule.NotInEffect && coversHostTask(rule.Rule))
		default:
			return errPermissionPolicy
		}
	}
	// Task is the legacy spelling of Agent; the CLI can normalize the alias.
	if (!denied["Agent"] && !denied["Task"]) || !denied["Workflow"] || !denied["SendMessage"] ||
		(!h.taskRegistered && !denied["mcp__*"]) {
		return errPermissionPolicy
	}
	h.taskApprovalRequired = taskAsk
	return nil
}

func coversHostTask(rule string) bool {
	tool, _, _ := strings.Cut(rule, "(")
	switch strings.TrimSpace(tool) {
	case "*", "mcp__*", "mcp__" + hostMCPServer, "mcp__" + hostMCPServer + "__*", hostTaskTool:
		return true
	default:
		return false
	}
}

type reportedTools []string

func (h *Handle) observePolicy(frame streamFrame) error {
	if frame.Type != "system" || !frame.rootOf(h.ref) || frame.IsReplay {
		return nil
	}
	switch frame.Subtype {
	case "status":
		if frame.PermissionMode != "" && frame.PermissionMode != permissionMode {
			return errPermissionPolicy
		}
	case "init":
		if frame.PermissionMode != permissionMode || len(frame.Tools) == 0 || !h.verifyMCPServers(frame.MCPServers) ||
			(frame.Cwd != "" && !sameWorkspace(frame.Cwd, h.workspace)) {
			return errPermissionPolicy
		}
		names := reportedTools(frame.Tools)
		slices.Sort(names)
		for i, name := range names {
			if !allowedTool(name, h.taskRegistered) || (i != 0 && names[i-1] == name) {
				return errPermissionPolicy
			}
		}
		if h.taskRegistered && !slices.Contains(names, hostTaskTool) {
			return errPermissionPolicy
		}
		if previous := h.initTools.Load(); previous != nil && !slices.Equal(*previous, names) {
			return errPermissionPolicy
		}
		h.initTools.Store(&names)
	}
	return nil
}

func (h *Handle) verifyMCPServers(servers []json.RawMessage) bool {
	if !h.taskRegistered {
		return servers != nil && len(servers) == 0
	}
	if len(servers) != 1 {
		return false
	}
	var server reportedMCPServer
	return json.Unmarshal(servers[0], &server) == nil && server.isHost() && server.Status == "connected"
}
