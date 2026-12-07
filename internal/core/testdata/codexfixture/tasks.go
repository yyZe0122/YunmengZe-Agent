package codexfixture

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

const fixtureTaskCall = "item/tool/call"

type HostCall struct {
	ID        string
	CallID    string
	Arguments json.RawMessage
	Expect    string // success, failure, or rpc error
	Fault     string
}

type HostTurn struct {
	Calls      []HostCall
	Behavior   string
	Tokens     int
	UsageGate  string
	NextTokens int
	Text       string
}

func (f *fakeCodexServer) setTaskRegistration(raw json.RawMessage) error {
	f.taskRegistered = len(raw) != 0
	if !f.taskRegistered {
		return nil
	}
	var list []struct {
		Type, Name, Description string
		Namespace               json.RawMessage
		DeferLoading            *bool
		InputSchema             struct {
			Type                 string
			Required             []string
			AdditionalProperties *bool
			Properties           map[string]struct {
				Type      string
				MinLength int
			}
		}
	}
	if err := json.Unmarshal(raw, &list); err != nil || len(list) != 1 {
		return errors.New("expected one registered task function")
	}
	tool := list[0]
	schema := tool.InputSchema
	if tool.Type != "function" || tool.Name != "task" || tool.Description == "" || tool.Namespace != nil ||
		tool.DeferLoading == nil || *tool.DeferLoading || schema.Type != "object" ||
		schema.AdditionalProperties == nil || *schema.AdditionalProperties || !slices.Equal(schema.Required, []string{"prompt"}) ||
		len(schema.Properties) != 6 || schema.Properties["prompt"].MinLength != 1 {
		return errors.New("invalid registered task schema")
	}
	for name, kind := range map[string]string{"prompt": "string", "kind": "string", "model": "string", "task_id": "string", "independent": "boolean", "worktree": "boolean"} {
		if schema.Properties[name].Type != kind {
			return fmt.Errorf("invalid task schema property %s", name)
		}
	}
	return nil
}

func (f *fakeCodexServer) sendHostCall(call HostCall) (fixtureRequest, error) {
	if !f.taskRegistered && call.Fault != "unregistered" {
		return fixtureRequest{}, errors.New("attempted a fixture task without a stored registration")
	}
	if call.Fault != "missing-item" && call.Fault != "duplicate" {
		if err := f.startItem("dynamicToolCall", call.CallID, map[string]any{"tool": "task", "arguments": call.Arguments}); err != nil {
			return fixtureRequest{}, err
		}
	}
	params := map[string]any{"callId": call.CallID, "tool": "task", "arguments": call.Arguments}
	switch call.Fault {
	case "null-namespace":
		params["namespace"] = nil
	case "namespace":
		params["namespace"] = "unexpected"
	case "tool":
		params["tool"] = "unknown-task"
	case "turn":
		params["turnId"] = "unexpected-turn"
	case "thread":
		params["threadId"] = AltThread
	}
	req := fixtureRequest{method: fixtureTaskCall, id: call.ID, params: params}
	return req, f.sendInteraction(req)
}

func (f *fakeCodexServer) finishHostItem(callID string) error {
	return f.announce("item/completed", map[string]any{"item": map[string]any{
		"type": "dynamicToolCall", "id": callID, "tool": "task", "contentItems": []string{RPCSentinel},
	}})
}

func (f *fakeCodexServer) receiveHostResponse(req fixtureRequest, call HostCall) error {
	reply, err := f.receive()
	if err != nil {
		return err
	}
	if call.Expect == "rpc error" {
		if reply.Error == nil {
			return errors.New("fixture expected a correlated task RPC error")
		}
		return f.recordInteractionReply(req, reply)
	}
	var response map[string]json.RawMessage
	var content []map[string]json.RawMessage
	var text string
	if json.Unmarshal(reply.Result, &response) != nil || len(response) != 2 ||
		string(response["success"]) != fmt.Sprint(call.Expect != "failure") ||
		json.Unmarshal(response["contentItems"], &content) != nil || len(content) != 1 || len(content[0]) != 2 ||
		string(content[0]["type"]) != `"inputText"` || json.Unmarshal(content[0]["text"], &text) != nil || len(text) > 64<<10 {
		return errors.New("invalid task response shape")
	}
	var body map[string]string
	if json.Unmarshal([]byte(text), &body) != nil || (call.Expect == "failure") != (body["error"] != "") ||
		(call.Expect != "failure" && body["task_id"] == "") {
		return errors.New("invalid task response content")
	}
	if err := f.recordInteractionReply(req, reply); err != nil {
		return err
	}
	return f.finishHostItem(call.CallID)
}

func (f *fakeCodexServer) hostApproval() (fixtureRequest, error) {
	const item = "host-approval"
	cwd, _ := os.Getwd()
	req := commandFixture("31", item, "", "host-approved")
	if err := f.startItem("commandExecution", item, map[string]any{"cwd": cwd}); err != nil {
		return req, err
	}
	return req, f.sendInteraction(req)
}

func (f *fakeCodexServer) runHostTurn(turn HostTurn) error {
	if turn.Behavior == "frame-limit" {
		err := f.output.Encode(map[string]any{"method": fixtureTaskCall, "id": 1,
			"params": map[string]string{"arguments": strings.Repeat("q", 1<<20)}})
		return err
	}
	var requests []fixtureRequest
	var approval, question fixtureRequest
	for i, call := range turn.Calls {
		var err error
		if (i == 1 && turn.Behavior == "interleave") ||
			(i == 0 && (turn.Behavior == "queued-withdraw" || turn.Behavior == "duplicate-rpc-queued")) {
			approval, err = f.hostApproval()
			if err != nil {
				return err
			}
		}
		if i == 1 && turn.Behavior == "interleave" {
			question = questionFixture()
			question.params["questions"] = question.params["questions"].([]map[string]any)[:1]
			if err := f.sendInteraction(question); err != nil {
				return err
			}
		}
		req, err := f.sendHostCall(call)
		if err != nil {
			return err
		}
		requests = append(requests, req)
	}
	if turn.Behavior == "approval" {
		req, err := f.hostApproval()
		if err != nil {
			return err
		}
		return f.collectInteractions(req)
	}
	if turn.Behavior == "interleave" {
		if err := f.record(Record{Method: "host-queue-sent"}); err != nil {
			return err
		}
		if err := fakeCodexAwaitFile(".allow-parallel-notices"); err != nil {
			return err
		}
	}
	if turn.Tokens > 0 {
		if err := f.hostUsage(turn.Tokens); err != nil {
			return err
		}
	}
	if turn.UsageGate != "" {
		if err := fakeCodexAwaitFile(turn.UsageGate); err != nil {
			return err
		}
		if err := f.hostUsage(turn.NextTokens); err != nil {
			return err
		}
	}
	if turn.Text != "" && turn.Behavior == "interleave" {
		if err := f.announce("item/agentMessage/delta", map[string]any{"itemId": "host-result", "delta": turn.Text[:len(turn.Text)/2]}); err != nil {
			return err
		}
		if err := f.notificationBarrier(); err != nil {
			return err
		}
		if err := f.record(Record{Method: "host-notices-sent"}); err != nil {
			return err
		}
	}
	switch turn.Behavior {
	case "withdraw", "queued-withdraw", "item-completed", "turn-completed", "eof", "overlong", "write-withdraw", "duplicate-rpc-writing":
		return f.stopHostTurn(turn)
	case "duplicate", "duplicate-rpc-queued":
		return f.receiveHostResponse(requests[1], turn.Calls[1])
	}
	for i, req := range requests {
		if i == 1 && turn.Behavior == "interleave" {
			for _, human := range []fixtureRequest{approval, question} {
				reply, err := f.receive()
				if err != nil {
					return err
				}
				if err := f.recordInteractionReply(human, reply); err != nil {
					return err
				}
			}
		}
		if err := f.receiveHostResponse(req, turn.Calls[i]); err != nil || turn.Calls[i].Expect == "rpc error" {
			return err
		}
	}
	if turn.Behavior == "duplicate-rpc-written" {
		repeat := turn.Calls[0]
		repeat.Fault = "duplicate"
		_, err := f.sendHostCall(repeat)
		return err
	}
	if turn.Text != "" {
		if err := f.announce("item/completed", map[string]any{"item": map[string]string{"id": "host-result", "type": "agentMessage", "text": turn.Text}}); err != nil {
			return err
		}
	}
	switch turn.Behavior {
	case "interrupted":
		return f.terminal("interrupted")
	case "interrupted-hold-exit":
		if err := f.terminal("interrupted"); err != nil {
			return err
		}
		return fakeCodexAwaitFile(".allow-interrupted-exit")
	}
	return f.terminal("completed")
}

func (f *fakeCodexServer) hostUsage(tokens int) error {
	usage := fakeCodexTokens{input: tokens}
	return f.announce("thread/tokenUsage/updated", map[string]any{"tokenUsage": map[string]any{
		"total": usage.wire(), "last": usage.wire(),
	}})
}

func (f *fakeCodexServer) stopHostTurn(turn HostTurn) error {
	call := turn.Calls[0]
	if turn.Behavior == "write-withdraw" || turn.Behavior == "duplicate-rpc-writing" {
		prefix, err := f.input.Peek(64)
		if err != nil || !strings.Contains(string(prefix), `"id":`+call.ID) {
			return errors.New("fixture expected the start of the task response write")
		}
		if err := f.record(Record{Method: "task-response-prefix", ID: call.ID}); err != nil {
			return err
		}
	}
	if err := f.record(Record{Method: "task-trigger-ready"}); err != nil {
		return err
	}
	if err := fakeCodexAwaitFile(".allow-task-trigger"); err != nil {
		return err
	}
	switch turn.Behavior {
	case "item-completed":
		return f.finishHostItem(call.CallID)
	case "turn-completed":
		return f.terminal("completed")
	case "eof":
		os.Exit(0)
	case "overlong":
		_, err := os.Stdout.Write(bytes.Repeat([]byte{'q'}, (1<<20)+32))
		return err
	case "write-withdraw", "duplicate-rpc-writing":
		var err error
		if turn.Behavior == "duplicate-rpc-writing" {
			call.Fault = "duplicate"
			_, err = f.sendHostCall(call)
		} else {
			err = f.resolveInteraction(call.ID)
		}
		if err != nil {
			return err
		}
		time.Sleep(time.Minute)
		return errors.New("fixture was not reclaimed with a partially read task response")
	default:
		return f.resolveInteraction(call.ID)
	}
	return nil
}
