package acp

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

const (
	permissionMethod     = "session/request_permission"
	maxPendingApprovals  = 256
	maxApprovalSummary   = 4 << 10
	approvalEvidenceWait = time.Second
)

var (
	errPermission       = errors.New("invalid or unowned ACP permission request")
	errPendingApprovals = errors.New("ACP pending permission request limit exceeded")
	errUnresolved       = errors.New("ACP prompt ended with a pending permission request")
	errApprovalBridge   = errors.New("ACP approval bridge failed")
)

type permissionRequest struct {
	id              json.RawMessage
	toolID          string
	allowID, denyID string
	evidence        toolEvidence
	by              time.Time
	presented       driver.ApprovalRequest
}

type permissionReply struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  struct {
		Outcome struct {
			Kind     string `json:"outcome"`
			OptionID string `json:"optionId,omitempty"`
		} `json:"outcome"`
	} `json:"result"`
}

func permissionResult(id json.RawMessage, option string) permissionReply {
	reply := permissionReply{Version: rpcVersion, ID: id}
	reply.Result.Outcome.Kind = "cancelled"
	if option != "" {
		reply.Result.Outcome.Kind, reply.Result.Outcome.OptionID = "selected", option
	}
	return reply
}

// The key is for deduplication only. The response uses the original wire ID.
func inboundRPCKey(m rpcMessage) (string, bool) {
	switch {
	case m.id == nil:
		return "", false
	case string(m.id) == "null":
		// Unsupported operations can echo null in an error. An approval
		// needs a string or integer ID to identify its decision.
		return "null", m.method != permissionMethod
	case hasToken(m.id, '"'):
		id, valid := readString(m.id)
		return "s" + id, valid
	default:
		return "n" + strconv.FormatInt(m.numberID, 10), true
	}
}

func permissionFields(m rpcMessage, ref string) (map[string]json.RawMessage, bool) {
	fields, ok := decodeObject(m.params)
	id, valid := readSessionID(fields["sessionId"])
	return fields, !m.badParams && ok && valid && id == ref
}

func readPermission(m rpcMessage, ref, workspace string, kimi bool) (*permissionRequest, error) {
	fields, ok := permissionFields(m, ref)
	tool, valid := decodeObject(fields["toolCall"])
	id, hasID := readString(tool["toolCallId"])
	allow, deny, hasOptions := permissionOptions(fields["options"], kimi)
	if !ok || !valid || !hasID || !permissionToken(id) || !hasOptions {
		return nil, errPermission
	}
	status, _ := readString(tool["status"])
	if status != "pending" && status != "in_progress" && !absentOrNull(tool["status"]) {
		return nil, errPermission
	}
	name, named := readString(tool["title"])
	_, _, known := approvalAction(name)
	if (!named && !absentOrNull(tool["title"])) || strings.ContainsFunc(name, unicode.IsControl) ||
		forbiddenApprovalAction(name) || (kimi && !known) {
		return nil, errPermission
	}
	evidence := readToolEvidence(tool, workspace, true)
	if kimi && name == "Bash" {
		evidence.merge(kimiShellDisplay(tool["content"], workspace))
	}
	if evidence.invalid {
		return nil, errPermission
	}
	return &permissionRequest{id: m.id, toolID: id, allowID: allow, denyID: deny, evidence: evidence}, nil
}

func permissionToken(value string) bool {
	return strings.TrimSpace(value) != "" && !strings.ContainsFunc(value, unicode.IsControl)
}

func permissionOptions(raw json.RawMessage, kimi bool) (allow, deny string, valid bool) {
	var options []json.RawMessage
	if json.Unmarshal(raw, &options) != nil {
		return "", "", false
	}
	seen := make(map[string]bool, len(options))
	for _, option := range options {
		fields, ok := decodeObject(option)
		id, hasID := readString(fields["optionId"])
		name, named := readString(fields["name"])
		kind, typed := readString(fields["kind"])
		if !ok || !hasID || !named || !typed || !permissionToken(id) || !permissionToken(name) || seen[id] {
			return "", "", false
		}
		seen[id] = true
		if kimi && kimiOptionKind(id) != kind {
			return "", "", false
		}
		switch kind {
		case "allow_once":
			if allow != "" {
				return "", "", false
			}
			allow = id
		case "reject_once":
			if deny != "" {
				return "", "", false
			}
			deny = id
		case "allow_always", "reject_always":
		default:
			return "", "", false
		}
	}
	return allow, deny, allow != "" && deny != ""
}

func kimiOptionKind(id string) string {
	switch id {
	case "approve_once":
		return "allow_once"
	case "approve_always":
		return "allow_always"
	case "reject":
		return "reject_once"
	default:
		return ""
	}
}

func approvalAction(name string) (kind string, effects driver.Permission, known bool) {
	switch name {
	case "Read", "Glob", "Grep":
		return "read", 0, true
	case "Write", "Edit":
		return "edit", driver.FileWrite, true
	case "Bash":
		return "execute", driver.Shell, true
	default:
		return "", 0, false
	}
}

func forbiddenApprovalAction(name string) bool {
	return name == "Terminal" || name == "AskUserQuestion" || name == "ExitPlanMode"
}

type toolEvidence struct {
	name, kind, path, cwd string
	input, command, diff  [sha256.Size]byte
	invalid               bool
}

func (e *toolEvidence) merge(other toolEvidence) {
	compatible := mergeEvidence(&e.name, other.name) && mergeEvidence(&e.kind, other.kind) &&
		mergeEvidence(&e.path, other.path) && mergeEvidence(&e.cwd, other.cwd) &&
		mergeEvidence(&e.input, other.input) && mergeEvidence(&e.command, other.command) &&
		mergeEvidence(&e.diff, other.diff)
	e.invalid = e.invalid || other.invalid || !compatible
}

func mergeEvidence[T comparable](prior *T, incoming T) bool {
	var zero T
	if *prior == zero {
		*prior = incoming
	}
	return incoming == zero || *prior == incoming
}

func readToolEvidence(fields map[string]json.RawMessage, workspace string, permission bool) toolEvidence {
	var result toolEvidence
	title, _ := readString(fields["title"])
	if _, _, known := approvalAction(title); known || forbiddenApprovalAction(title) {
		result.name = title
	}
	result.kind, _ = readString(fields["kind"])
	if result.kind == "" && !absentOrNull(fields["kind"]) {
		result.invalid = true
	}
	if raw := fields["rawInput"]; !absentOrNull(raw) {
		input, ok := decodeObject(raw)
		if !ok {
			result.invalid = true
			return result
		}
		// Keep a comparison value for later updates, without retaining arguments.
		var value any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		_ = decoder.Decode(&value) // The object has already been decoded.
		canonical, _ := json.Marshal(value)
		result.input = sha256.Sum256(canonical)
		result.addPath(&result.path, input["path"], workspace)
		result.addPath(&result.path, input["file_path"], workspace)
		result.addPath(&result.cwd, input["cwd"], workspace)
		if raw := input["command"]; raw != nil {
			command, ok := readString(raw)
			if !ok || strings.TrimSpace(command) == "" {
				result.invalid = true
			} else {
				result.command = sha256.Sum256([]byte(command))
			}
		}
	}
	if raw := fields["locations"]; !absentOrNull(raw) {
		var locations []json.RawMessage
		if json.Unmarshal(raw, &locations) != nil {
			result.invalid = true
		}
		for _, raw := range locations {
			location, ok := decodeObject(raw)
			if !ok || location["path"] == nil {
				result.invalid = true
			}
			result.addPath(&result.path, location["path"], workspace)
		}
	}
	if raw := fields["content"]; !absentOrNull(raw) {
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			result.invalid = true
		}
		for _, raw := range items {
			item, _ := decodeObject(raw)
			kind, _ := readString(item["type"])
			switch kind {
			case "diff":
				diff, valid := diffFingerprint(item)
				if !valid || item["path"] == nil || !mergeEvidence(&result.diff, diff) {
					result.invalid = true
				}
				result.addPath(&result.path, item["path"], workspace)
			case "content":
			default:
				if permission {
					result.invalid = true
				}
			}
		}
	}
	return result
}

func diffFingerprint(fields map[string]json.RawMessage) ([sha256.Size]byte, bool) {
	newText, valid := readString(fields["newText"])
	if !valid {
		return [sha256.Size]byte{}, false
	}
	var oldText *string
	if raw := fields["oldText"]; !absentOrNull(raw) {
		text, valid := readString(raw)
		if !valid {
			return [sha256.Size]byte{}, false
		}
		oldText = &text
	}
	canonical, _ := json.Marshal([2]*string{oldText, &newText})
	return sha256.Sum256(canonical), true
}

func (e *toolEvidence) addPath(dest *string, raw json.RawMessage, workspace string) {
	if raw == nil {
		return
	}
	path, ok := readString(raw)
	path = approvalPath(path, workspace)
	if !ok || path == "" || !mergeEvidence(dest, path) {
		e.invalid = true
	}
}

func approvalPath(path, workspace string) string {
	if !permissionToken(path) || len(path) > maxApprovalSummary || strings.HasPrefix(path, "~") || strings.Contains(path, "://") {
		return ""
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	if filepath.VolumeName(path) != "" || strings.HasPrefix(filepath.ToSlash(path), "/") {
		return ""
	}
	return filepath.Join(workspace, path)
}

// The locked adapter sends Bash's full command and cwd in text blocks, while
// the matching live tool sends them in rawInput. Only the cwd is publishable.
func kimiShellDisplay(raw json.RawMessage, workspace string) toolEvidence {
	invalid := toolEvidence{invalid: true}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || (len(items) != 2 && len(items) != 3) {
		return invalid
	}
	command := permissionText(items[0])
	if strings.TrimSpace(command) == "" || !strings.HasPrefix(permissionText(items[len(items)-1]), "Requesting approval to ") {
		return invalid
	}
	evidence := toolEvidence{command: sha256.Sum256([]byte(command))}
	if len(items) == 3 {
		path, ok := strings.CutPrefix(permissionText(items[1]), "Working directory\n")
		evidence.cwd = approvalPath(path, workspace)
		evidence.invalid = !ok || evidence.cwd == ""
	}
	return evidence
}

func permissionText(raw json.RawMessage) string {
	block, _ := decodeObject(raw)
	content, _ := decodeObject(block["content"])
	kind, _ := readString(block["type"])
	contentKind, _ := readString(content["type"])
	if kind != "content" || contentKind != "text" {
		return ""
	}
	text, ok := readString(content["text"])
	if !ok {
		return ""
	}
	return text
}

func kimiTurnID(toolID string) string {
	turn, tool, ok := strings.Cut(toolID, ":")
	if !ok || tool == "" || !unsignedCount(json.RawMessage(turn)) {
		return ""
	}
	return turn
}
