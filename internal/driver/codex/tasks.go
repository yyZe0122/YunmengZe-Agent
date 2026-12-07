package codex

import (
	"context"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

const (
	taskCall        = "item/tool/call"
	dynamicToolItem = "dynamicToolCall"
	taskToolTimeout = 10 * time.Minute // same wall-clock limit as the Native task tool
)

var taskToolDefinition = json.RawMessage(`[{"type":"function","name":"task","deferLoading":false,
"description":"Delegate separable work to a StarsCode child. Set model to a full provider/model reference or omit it for the default. Use the returned task_id to continue that child.",
"inputSchema":{"type":"object","required":["prompt"],"additionalProperties":false,"properties":{
"prompt":{"type":"string","minLength":1,"pattern":"\\S"},"kind":{"type":"string"},"model":{"type":"string"},
"task_id":{"type":"string"},"independent":{"type":"boolean"},"worktree":{"type":"boolean"}}}}]`)

func (h *Handle) taskInteraction(turn *turnProjection, req serverInteraction, tasks driver.TaskHooks) (serverInteraction, error) {
	var call struct {
		turnRef
		CallID    string          `json:"callId"`
		Tool      string          `json:"tool"`
		Namespace json.RawMessage `json:"namespace"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(req.message.Params, &call) != nil || call.Tool != "task" || call.CallID == "" {
		return req, errUnsupportedRequest
	}
	if !h.taskRegistered || h.permission&driver.Task == 0 || tasks.Dispatch == nil || call.ThreadID != h.ref || call.TurnID != turn.turnID ||
		!validItemID(call.CallID) || (call.Namespace != nil && string(call.Namespace) != "null") {
		return req, errors.New("Codex sent an unauthorized or misbound task request")
	}
	item := turn.items[call.CallID]
	if item == nil || item.kind != dynamicToolItem || !item.started || item.finished {
		return req, errors.New("Codex task request has no matching active dynamic tool item")
	}
	req.identity = requestIdentity{method: taskCall, item: call.CallID}
	req.verify = func() bool { return !item.finished }
	args, err := driver.ParseTaskArguments(call.Arguments)
	if err == nil {
		timeout := taskToolTimeout
		if tasks.ToolTimeout > 0 {
			timeout = min(timeout, tasks.ToolTimeout)
		}
		req.task = &driver.TaskWork{Spec: args.Spec(), Prompt: args.Prompt, Deadline: time.Now().Add(timeout)}
	}
	return req, nil
}

type taskResponse struct {
	Success bool        `json:"success"`
	Content []inputText `json:"contentItems"`
}

func (r serverInteraction) answerTask(ctx context.Context, hooks driver.TaskHooks) (driver.TaskResult, error) {
	if r.task == nil {
		return driver.TaskResult{Err: driver.InvalidSelection}, nil
	}
	results, err := hooks.Dispatch(ctx, []driver.TaskWork{*r.task})
	if err != nil {
		return driver.TaskResult{}, err
	}
	return results[0], nil
}

func (r serverInteraction) taskResponse(out driver.TaskResult) taskResponse {
	// The child's retirement stops its budget timer. The tool's wall-clock
	// limit still runs while its parent is queued and through event flushing.
	if r.task != nil && !r.task.Deadline.IsZero() && !time.Now().Before(r.task.Deadline) {
		out.Err = context.DeadlineExceeded
	}
	data := map[string]string{"result": boundTaskText(out.Text)}
	if out.Node.TaskID != "" {
		data["task_id"] = out.Node.TaskID
	}
	if out.Node.WorktreeKey != "" {
		data["worktree_key"], data["base_commit"] = out.Node.WorktreeKey, out.Node.BaseCommit
	}
	if out.Err != nil {
		// Do not include untrusted backend or transport error bodies.
		var selection driver.SelectionError
		switch {
		case errors.As(out.Err, &selection):
			data["error"] = string(selection)
		case errors.Is(out.Err, context.DeadlineExceeded):
			data["error"] = "deadline_exceeded"
		case errors.Is(out.Err, context.Canceled):
			data["error"] = "cancelled"
		default:
			data["error"] = "task_failed"
		}
	}
	text, _ := json.Marshal(data)
	return taskResponse{Success: out.Err == nil, Content: []inputText{{Type: "inputText", Text: string(text)}}}
}

func boundTaskText(s string) string {
	const maxBytes = 10000
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
