package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
)

const (
	commandApproval    = "item/commandExecution/requestApproval"
	fileApproval       = "item/fileChange/requestApproval"
	mcpApproval        = "mcpServer/elicitation/request"
	userInput          = "item/tool/requestUserInput"
	permissionApproval = "item/permissions/requestApproval"
	requestResolved    = "serverRequest/resolved"

	maxInteractionText = 4 << 10
	maxQuestionAnswer  = 8 << 10
)

var (
	emptyPermissionGrant  = json.RawMessage(`{"permissions":{},"scope":"turn"}`)
	acceptMCPElicitation  = json.RawMessage(`{"action":"accept","content":null,"_meta":null}`)
	declineMCPElicitation = json.RawMessage(`{"action":"decline","content":null,"_meta":null}`)
	errCommandApproval    = errors.New("Codex sent an invalid command approval request")
	errFileApproval       = errors.New("Codex sent an invalid file approval request")
	errMCPApproval        = errors.New("Codex sent an unsupported MCP elicitation request")
	errUserInput          = errors.New("Codex sent an invalid user input request")
	errUnsupportedRequest = errors.New("Codex sent an unsupported server request")
)

type requestItem struct {
	turnRef
	ItemID string `json:"itemId"`
}

type requestIdentity struct {
	method, item, approval string
}

type serverInteraction struct {
	message    rpcMessage
	key        rpcID
	identity   requestIdentity
	approval   driver.ApprovalRequest
	denyAction string
	questions  []nativeQuestion
	task       *driver.TaskWork
	verify     func() bool // evaluates the reader's current item bindings
}

func (h *Handle) interaction(turn *turnProjection, message rpcMessage, key rpcID, tasks driver.TaskHooks) (serverInteraction, error) {
	req := serverInteraction{message: message, key: key, denyAction: "decline"}
	switch message.Method {
	case taskCall:
		return h.taskInteraction(turn, req, tasks)
	case commandApproval, fileApproval, mcpApproval, userInput, permissionApproval:
	default: // includes every other locked ServerRequest method
		return req, errUnsupportedRequest
	}
	var owner requestItem
	if json.Unmarshal(message.Params, &owner) != nil || owner.ThreadID != h.ref || owner.TurnID == "" || owner.TurnID != turn.turnID ||
		(message.Method != mcpApproval && !validItemID(owner.ItemID)) {
		return req, errors.New("Codex server request does not belong to the bound turn or item")
	}
	req.identity = requestIdentity{method: message.Method, item: owner.ItemID}
	item := turn.items[owner.ItemID]
	switch message.Method {
	case commandApproval:
		return h.commandInteraction(req, item)
	case fileApproval:
		return h.fileInteraction(req, item)
	case mcpApproval:
		return h.mcpInteraction(req, turn)
	case userInput:
		questions, err := parseQuestions(message.Params, owner.ItemID)
		req.questions = questions
		return req, err
	default: // an empty permission grant has no host interaction
		req.identity = requestIdentity{}
		return req, nil
	}
}

type commandRequest struct {
	Kind                  string                     `json:"kind"`
	ApprovalID            string                     `json:"approvalId"`
	Environment           string                     `json:"environmentId"`
	Command               string                     `json:"command"`
	Cwd                   string                     `json:"cwd"`
	Network               *json.RawMessage           `json:"networkApprovalContext"`
	NetworkAmendments     []json.RawMessage          `json:"proposedNetworkPolicyAmendments"`
	AdditionalPermissions map[string]json.RawMessage `json:"additionalPermissions"`
	Decisions             []json.RawMessage          `json:"availableDecisions"`
}

func (r commandRequest) allows(decision string) bool {
	for _, raw := range r.Decisions {
		var name string
		if json.Unmarshal(raw, &name) == nil && name == decision {
			return true
		}
	}
	return false
}

func (r commandRequest) addsPermissions() bool {
	for name, value := range r.AdditionalPermissions {
		if (name != "network" && name != "fileSystem") || string(value) != "null" {
			return true
		}
	}
	return false
}

func (h *Handle) commandInteraction(req serverInteraction, item *projectedItem) (serverInteraction, error) {
	var p commandRequest
	if h.permission&driver.Shell == 0 || json.Unmarshal(req.message.Params, &p) != nil ||
		(p.Kind != "command" && p.Kind != "writeStdin") || p.Network != nil || len(p.NetworkAmendments) != 0 ||
		p.addsPermissions() || (p.Environment != "" && p.Environment != "local") ||
		!p.allows("accept") || strings.TrimSpace(p.Command) == "" ||
		(p.ApprovalID != "" && !validItemID(p.ApprovalID)) ||
		item == nil || item.kind != "commandExecution" || !item.started || item.finished {
		return req, errCommandApproval
	}
	if !p.allows("decline") {
		if !p.allows("cancel") {
			return req, errCommandApproval
		}
		req.denyAction = "cancel"
	}
	cwd, relative, ok := h.workspacePath(p.Cwd, true)
	if !ok {
		return req, errCommandApproval
	}
	summary := "Run command in " + strconv.Quote(relative)
	terminal := item.terminal
	if p.Kind == "writeStdin" {
		// The locked backend shlex-joins write_stdin, --session-id, the
		// original process ID and the input as one final argument.
		pid, err := strconv.ParseInt(terminal.processID, 10, 32)
		if p.ApprovalID == "" || err != nil || pid <= 0 ||
			!strings.HasPrefix(p.Command, "write_stdin --session-id "+terminal.processID+" ") {
			return req, errCommandApproval
		}
		summary = "Send input to the existing terminal in " + strconv.Quote(relative)
	}
	if len(summary) > maxInteractionText {
		return req, errCommandApproval
	}
	req.identity.approval = p.ApprovalID
	req.approval = driver.ApprovalRequest{Effects: driver.Shell, Summary: summary}
	req.verify = func() bool {
		if item.finished || item.terminal != terminal {
			return false
		}
		current, _, ok := h.workspacePath(p.Cwd, true)
		if !ok || !samePath(current, cwd) {
			return false
		}
		if p.Kind == "writeStdin" {
			original, _, ok := h.workspacePath(terminal.cwd, true)
			return ok && samePath(original, cwd)
		}
		if p.ApprovalID == "" {
			original, _, ok := h.workspacePath(terminal.cwd, true)
			return ok && samePath(original, cwd)
		}
		return true
	}
	return req, nil
}

type fileChange struct {
	Path string `json:"path"`
	Kind struct {
		Type string  `json:"type"`
		Move *string `json:"move_path"`
	} `json:"kind"`
}

func (h *Handle) fileInteraction(req serverInteraction, item *projectedItem) (serverInteraction, error) {
	var p struct {
		GrantRoot string `json:"grantRoot"`
	}
	if h.permission&driver.FileWrite == 0 || json.Unmarshal(req.message.Params, &p) != nil || p.GrantRoot != "" ||
		item == nil || item.kind != "fileChange" || !item.started || item.finished {
		return req, errFileApproval
	}
	targets, summary, ok := h.fileTargets(item.changes)
	if !ok {
		return req, errFileApproval
	}
	req.approval = driver.ApprovalRequest{Effects: driver.FileWrite, Summary: summary}
	req.verify = func() bool {
		now, _, ok := h.fileTargets(item.changes)
		return !item.finished && ok && slices.Equal(now, targets)
	}
	return req, nil
}

type fileTarget struct{ operation, path, destination string }

func (h *Handle) fileTargets(changes []fileChange) ([]fileTarget, string, bool) {
	var summary strings.Builder
	targets := make([]fileTarget, 0, len(changes))
	for _, change := range changes {
		path, relative, ok := h.workspacePath(change.Path, false)
		if !ok || relative == "." {
			return nil, "", false
		}
		target := fileTarget{operation: change.Kind.Type, path: path}
		label := ""
		switch change.Kind.Type {
		case "add", "delete", "update":
			if change.Kind.Move == nil {
				label = change.Kind.Type + " " + strconv.Quote(relative)
				break
			}
			if change.Kind.Type != "update" {
				return nil, "", false
			}
			destination, to, ok := h.workspacePath(*change.Kind.Move, false)
			if !ok || to == "." {
				return nil, "", false
			}
			target.destination = destination
			label = "move " + strconv.Quote(relative) + " to " + strconv.Quote(to)
		default:
			return nil, "", false
		}
		if summary.Len() != 0 {
			summary.WriteByte('\n')
		}
		if summary.Len()+len(label) > maxInteractionText {
			return nil, "", false
		}
		summary.WriteString(label)
		targets = append(targets, target)
	}
	return targets, summary.String(), len(targets) != 0
}

func (h *Handle) workspacePath(path string, absolute bool) (resolved, relative string, ok bool) {
	if strings.TrimSpace(path) == "" {
		return "", "", false
	}
	if !filepath.IsAbs(path) {
		if absolute || filepath.VolumeName(path) != "" || os.IsPathSeparator(path[0]) {
			return "", "", false
		}
		// Preserve dot-dot components until after the resolver expands links.
		path = h.workspace + string(filepath.Separator) + path
	}
	if !pathsecurity.Contains(h.workspace, path) {
		return "", "", false
	}
	resolved, err := pathsecurity.ResolveExisting(path)
	if err != nil || !pathsecurity.Contains(h.workspace, resolved) {
		return "", "", false
	}
	relative, err = filepath.Rel(h.workspace, resolved)
	return resolved, relative, err == nil
}

type mcpTarget struct {
	Server      string `json:"server"`
	Tool        string `json:"tool"`
	Environment string `json:"environmentId"`
}

func (h *Handle) mcpInteraction(req serverInteraction, turn *turnProjection) (serverInteraction, error) {
	var p struct {
		Server      string `json:"serverName"`
		Environment string `json:"environmentId"`
		Mode        string `json:"mode"`
		URL         string `json:"url"`
		Elicitation string `json:"elicitationId"`
		Schema      struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		} `json:"requestedSchema"`
		Meta struct {
			Kind         string          `json:"codex_approval_kind"`
			Tool         string          `json:"tool_name"`
			RequiresText json.RawMessage `json:"codex_requires_user_input"`
		} `json:"_meta"`
	}
	if h.permission&driver.MCP == 0 || json.Unmarshal(req.message.Params, &p) != nil ||
		p.Mode != "form" || p.URL != "" || p.Elicitation != "" ||
		p.Schema.Type != "object" || len(p.Schema.Properties) != 0 || len(p.Schema.Required) != 0 ||
		p.Meta.Kind != "mcp_tool_call" || (p.Meta.RequiresText != nil && string(p.Meta.RequiresText) != "false") ||
		!validItemID(p.Server) || !validItemID(p.Meta.Tool) {
		return req, errMCPApproval
	}
	target := mcpTarget{Server: p.Server, Tool: p.Meta.Tool, Environment: p.Environment}
	id := turn.activeMCPItemID(target)
	if id == "" {
		return req, errMCPApproval
	}
	req.identity = requestIdentity{method: mcpApproval, item: id}
	req.approval = driver.ApprovalRequest{
		Effects: driver.MCP,
		Summary: "Call MCP tool " + strconv.Quote(target.Tool) + " on server " + strconv.Quote(target.Server),
	}
	req.verify = func() bool { return turn.activeMCPItemID(target) == id }
	return req, nil
}

func (turn *turnProjection) activeMCPItemID(target mcpTarget) string {
	// Elicitation requests have no item ID. The target must select a single
	// active item so the decision can stay bound to it through the reply.
	var id string
	for itemID, item := range turn.items {
		if item.kind == "mcpToolCall" && item.started && !item.finished && item.mcp == target {
			if id != "" {
				return ""
			}
			id = itemID
		}
	}
	return id
}

type nativeQuestion struct {
	id       string
	question driver.Question
}

func parseQuestions(raw json.RawMessage, itemID string) ([]nativeQuestion, error) {
	var p struct {
		Questions []struct {
			ID, Question      string
			IsOther, IsSecret bool
			Options           []struct{ Label, Description string }
		} `json:"questions"`
	}
	if json.Unmarshal(raw, &p) != nil || reservedQuestionID(itemID) || len(p.Questions) < 1 || len(p.Questions) > 3 {
		return nil, errUserInput
	}
	seen := make(map[string]bool, len(p.Questions))
	out := make([]nativeQuestion, 0, len(p.Questions))
	for _, question := range p.Questions {
		if strings.TrimSpace(question.ID) == "" || len(question.ID) > maxInteractionText || seen[question.ID] ||
			reservedQuestionID(question.ID) || strings.TrimSpace(question.Question) == "" ||
			len(question.Question) > maxInteractionText || question.IsSecret ||
			len(question.Options) > 12 || (len(question.Options) != 0 && !question.IsOther) {
			return nil, errUserInput
		}
		seen[question.ID] = true
		q := nativeQuestion{id: question.ID, question: driver.Question{Question: question.Question}}
		for _, option := range question.Options {
			if strings.TrimSpace(option.Label) == "" || len(option.Label) > 512 || len(option.Description) > 512 {
				return nil, errUserInput
			}
			q.question.Options = append(q.question.Options, option.Label)
			if option.Description != "" {
				line := "\n" + option.Label + " — " + option.Description
				if len(q.question.Question)+len(line) <= maxInteractionText {
					q.question.Question += line
				}
			}
		}
		out = append(out, q)
	}
	return out, nil
}

func reservedQuestionID(id string) bool {
	return id == "mcp_tool_call_approval" || strings.HasPrefix(id, "mcp_tool_call_approval_") || id == "skill_mcp_dependency_install"
}

type rpcResult struct {
	ID     json.RawMessage `json:"id"`
	Result any             `json:"result"`
}

func (r serverInteraction) answer(ctx context.Context, opts driver.TurnOptions) (any, error) {
	switch r.message.Method {
	case taskCall:
		return r.answerTask(ctx, opts.Tasks)
	case permissionApproval:
		return emptyPermissionGrant, nil
	case userInput:
		type userAnswer struct {
			Answers []string `json:"answers"`
		}
		answers := make(map[string]userAnswer, len(r.questions))
		for _, q := range r.questions {
			if err := workError(ctx); err != nil {
				return nil, err
			}
			answer, err := opts.Ask(ctx, q.question)
			if err != nil {
				return nil, err
			}
			if answer == "" || len(answer) > maxQuestionAnswer || !utf8.ValidString(answer) {
				return nil, errors.New("Codex received an invalid answer from the approval bridge")
			}
			answers[q.id] = userAnswer{Answers: []string{answer}}
		}
		return map[string]any{"answers": answers}, nil
	default:
		decision, err := opts.Approve(ctx, r.approval)
		if err != nil {
			return nil, err
		}
		action := r.denyAction
		switch decision {
		case driver.Allow:
			action = "accept"
		case driver.Deny:
		default:
			return nil, errors.New("Codex received an invalid decision from the approval bridge")
		}
		if r.message.Method == mcpApproval {
			if action == "accept" {
				return acceptMCPElicitation, nil
			}
			return declineMCPElicitation, nil
		}
		return map[string]string{"decision": action}, nil
	}
}
