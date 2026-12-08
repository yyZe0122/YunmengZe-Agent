package claude

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
)

const (
	maxInteractionText = 4 << 10
	maxAnswerBytes     = 8 << 10
)

var (
	controlID         = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)
	errControlRequest = errors.New("Claude Code sent an invalid or unsupported control request")
	errToolOwnership  = errors.New("Claude Code control request does not match an active root tool call")
	errApprovalTarget = errors.New("Claude Code approval target could not be verified")
	errQuestionGroup  = errors.New("Claude Code sent an unsupported question group")
)

type toolRequest struct {
	requestID   string
	toolID      string
	name        string
	input       json.RawMessage
	fingerprint [sha256.Size]byte
}

type interactionJob struct {
	toolRequest
	approval          driver.ApprovalRequest
	paths             []checkedPath
	questions         []questionItem
	originalQuestions json.RawMessage
	task              *taskInvocation
	mcpID             json.RawMessage
	reply             any
	deadline          time.Time
	bytes             int
}

func (h *Handle) parseToolRequest(frame streamFrame) (toolRequest, error) {
	var request struct {
		Subtype              string          `json:"subtype"`
		SessionID            *string         `json:"session_id"`
		ParentToolUseID      *string         `json:"parent_tool_use_id"`
		AgentID              *string         `json:"agent_id"`
		ToolID               string          `json:"tool_use_id"`
		Tool                 string          `json:"tool_name"`
		Input                json.RawMessage `json:"input"`
		RequiresUI           bool            `json:"requires_user_interaction"`
		DefaultToNo          bool            `json:"default_to_no"`
		Reason               string          `json:"decision_reason_type"`
		ClassifierApprovable *bool           `json:"classifier_approvable"`
		MCP                  json.RawMessage `json:"mcp_server"`
	}
	if !frame.rootControl(h.ref) || !controlID.MatchString(frame.RequestID) ||
		json.Unmarshal(frame.Request, &request) != nil || request.AgentID != nil || request.ParentToolUseID != nil ||
		(request.SessionID != nil && *request.SessionID != h.ref) {
		return toolRequest{}, errControlRequest
	}
	var rejected toolRequest
	if frame.SessionID != nil || controlID.MatchString(request.ToolID) {
		rejected.requestID = frame.RequestID
	}
	if request.Subtype != "can_use_tool" || !controlID.MatchString(request.ToolID) || !allowedTool(request.Tool, h.taskRegistered) ||
		(request.RequiresUI && request.Tool != "AskUserQuestion" && request.Tool != hostTaskTool) || request.DefaultToNo ||
		(request.ClassifierApprovable != nil && !*request.ClassifierApprovable) {
		return rejected, errControlRequest
	}
	if request.Tool == hostTaskTool {
		var server reportedMCPServer
		if json.Unmarshal(request.MCP, &server) != nil || !server.isHost() || !frame.belongsToUser(h.turnUser.Load().UUID) {
			return rejected, errControlRequest
		}
	} else if request.MCP != nil {
		return rejected, errControlRequest
	}
	switch request.Reason {
	case "asyncAgent", "sandboxOverride", "classifier", "safetyCheck":
		return rejected, errControlRequest
	}
	fingerprint, ok := inputFingerprint(request.Input)
	if !ok {
		return rejected, errControlRequest
	}
	return toolRequest{
		requestID: frame.RequestID, toolID: request.ToolID, name: request.Tool,
		input: request.Input, fingerprint: fingerprint,
	}, nil
}

func inputFingerprint(raw []byte) ([sha256.Size]byte, bool) {
	var input map[string]any
	// The CLI's JSON parser normalizes number spellings before it emits the
	// complete block and control request. Reassemble streamed input the same way.
	if json.Unmarshal(raw, &input) != nil || input == nil {
		return [sha256.Size]byte{}, false
	}
	canonical, err := json.Marshal(input)
	return sha256.Sum256(canonical), err == nil
}

func (h *Handle) prepareInteraction(job interactionJob) (interactionJob, error) {
	request := job.toolRequest
	if request.name == hostTaskTool {
		job.approval = driver.ApprovalRequest{Effects: driver.Task, Summary: "Delegate a StarsCode task"}
		return job, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(request.input, &fields) != nil {
		return job, errControlRequest
	}
	var target string
	var effects driver.Permission
	switch request.name {
	case "AskUserQuestion":
		var err error
		job.questions, err = parseQuestions(fields)
		job.originalQuestions = fields["questions"]
		return job, err
	case "Bash", "PowerShell":
		if _, ok := inputString(fields["command"]); !ok ||
			!disabledFlag(fields["run_in_background"]) || !disabledFlag(fields["dangerouslyDisableSandbox"]) {
			return job, errControlRequest
		}
		target, effects = ".", driver.Shell
	case "Write", "Edit", "NotebookEdit", "Read":
		field := "file_path"
		if request.name == "NotebookEdit" {
			field = "notebook_path"
		}
		if request.name != "Read" {
			effects = driver.FileWrite
		}
		var ok bool
		if target, ok = inputString(fields[field]); !ok {
			return job, errApprovalTarget
		}
	case "Glob", "Grep":
		pattern, ok := inputString(fields["pattern"])
		if !ok {
			return job, errControlRequest
		}
		target = "."
		if raw, exists := fields["path"]; exists {
			if target, ok = inputString(raw); !ok {
				return job, errApprovalTarget
			}
		}
		if request.name == "Glob" {
			prefix, ok := globPrefix(pattern)
			if !ok {
				return job, errApprovalTarget
			}
			if prefix != "" {
				path, _, ok := h.checkPath(target + string(filepath.Separator) + prefix)
				if !ok {
					return job, errApprovalTarget
				}
				job.paths = append(job.paths, path)
			}
		}
	}
	path, relative, ok := h.checkPath(target)
	if !ok || (relative == "." && (effects == driver.FileWrite || request.name == "Read")) {
		return job, errApprovalTarget
	}
	summary := request.name + " " + strconv.Quote(relative)
	if effects == driver.Shell {
		summary = "Run " + request.name + " for workspace " + strconv.Quote(filepath.Base(h.workspace))
	}
	if len(summary) > maxInteractionText {
		return job, errApprovalTarget
	}
	job.approval = driver.ApprovalRequest{Effects: effects, Summary: summary}
	job.paths = append(job.paths, path)
	return job, nil
}

func inputString(raw json.RawMessage) (string, bool) {
	var value string
	ok := json.Unmarshal(raw, &value) == nil && strings.TrimSpace(value) != ""
	return value, ok
}

func disabledFlag(value json.RawMessage) bool { return value == nil || string(value) == "false" }

// Glob's literal prefix can name a directory independently of the path field.
func globPrefix(pattern string) (string, bool) {
	if filepath.IsAbs(pattern) || strings.ContainsAny(pattern, `\:`) || strings.HasPrefix(pattern, "/") {
		return "", false
	}
	parts := strings.Split(pattern, "/")
	for _, part := range parts {
		if part == ".." || strings.ContainsAny(part, "{}()") && strings.Contains(part, "..") {
			return "", false
		}
	}
	for i, part := range parts {
		if strings.ContainsAny(part, "*?[{(") {
			return strings.Join(parts[:i], "/"), true
		}
	}
	return pattern, true
}

type checkedPath struct{ original, resolved string }

func (h *Handle) checkPath(path string) (checkedPath, string, bool) {
	if !filepath.IsAbs(path) {
		if filepath.VolumeName(path) != "" || os.IsPathSeparator(path[0]) {
			return checkedPath{}, "", false
		}
		// Resolve links before collapsing any parent components.
		path = h.workspace + string(filepath.Separator) + path
	}
	if !pathsecurity.Contains(h.workspace, path) {
		return checkedPath{}, "", false
	}
	resolved, err := pathsecurity.ResolveExisting(path)
	if err != nil || !pathsecurity.Contains(h.workspace, resolved) {
		return checkedPath{}, "", false
	}
	relative, err := filepath.Rel(h.workspace, resolved)
	return checkedPath{path, resolved}, relative, err == nil
}

func (h *Handle) verifyTargets(job interactionJob) bool {
	for _, path := range job.paths {
		now, _, ok := h.checkPath(path.original)
		if !ok || !sameWorkspace(now.resolved, path.resolved) {
			return false
		}
	}
	return true
}

type questionItem struct {
	key    string
	detail driver.Question
}

func parseQuestions(fields map[string]json.RawMessage) ([]questionItem, error) {
	var group []map[string]json.RawMessage
	if len(fields) != 1 || json.Unmarshal(fields["questions"], &group) != nil || len(group) < 1 || len(group) > 4 {
		return nil, errQuestionGroup
	}
	seen := make(map[string]bool, len(group))
	result := make([]questionItem, 0, len(group))
	for _, q := range group {
		prompt, valid := inputString(q["question"])
		header, validHeader := optionalDetail(q["header"])
		var options []map[string]json.RawMessage
		if !valid || !validHeader || string(q["multiSelect"]) != "false" || utf8.RuneCountInString(header) > 12 ||
			json.Unmarshal(q["options"], &options) != nil || len(options) < 2 || len(options) > 4 {
			return nil, errQuestionGroup
		}
		key := strings.TrimSpace(prompt)
		delete(q, "question")
		delete(q, "header")
		delete(q, "multiSelect")
		delete(q, "options")
		if len(q) != 0 || seen[key] {
			return nil, errQuestionGroup
		}
		seen[key] = true
		detail := driver.Question{Question: prompt}
		if header != "" {
			detail.Question = header + "\n" + detail.Question
		}
		labels := make(map[string]bool, len(options))
		for _, option := range options {
			label, valid := inputString(option["label"])
			description, validDescription := optionalDetail(option["description"])
			delete(option, "label")
			delete(option, "description")
			key := strings.TrimSpace(label)
			if !valid || !validDescription || len(option) != 0 || len(label) > 512 || labels[key] {
				return nil, errQuestionGroup
			}
			labels[key] = true
			detail.Options = append(detail.Options, label)
			if description != "" {
				detail.Question += "\n" + label + " — " + description
			}
		}
		if len(detail.Question) > maxInteractionText {
			return nil, errQuestionGroup
		}
		result = append(result, questionItem{key: prompt, detail: detail})
	}
	return result, nil
}

func optionalDetail(raw json.RawMessage) (string, bool) {
	if raw == nil {
		return "", true
	}
	var value string
	ok := raw[0] == '"' && json.Unmarshal(raw, &value) == nil
	return value, ok
}

func controlResponse(id string, payload any) any {
	return map[string]any{
		"type":     "control_response",
		"response": map[string]any{"subtype": "success", "request_id": id, "response": payload},
	}
}

func controlError(id string) any {
	return map[string]any{
		"type":     "control_response",
		"response": map[string]string{"subtype": "error", "request_id": id, "error": "Invalid control request"},
	}
}
