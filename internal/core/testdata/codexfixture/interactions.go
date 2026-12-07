package codexfixture

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	fixtureCommand     = "item/commandExecution/requestApproval"
	fixtureFile        = "item/fileChange/requestApproval"
	fixtureMCP         = "mcpServer/elicitation/request"
	fixtureQuestion    = "item/tool/requestUserInput"
	fixtureResolved    = "serverRequest/resolved"
	mcpAccepted        = `{"action":"accept","content":null,"_meta":null}`
	mcpDeclined        = `{"action":"decline","content":null,"_meta":null}`
	CommandSentinel    = "FIXTURE_PRIVATE_COMMAND_ARGUMENT"
	DiffSentinel       = "FIXTURE_PRIVATE_PATCH_BODY"
	QuestionSentinel   = "FIXTURE_PRIVATE_QUESTION"
	OptionSentinel     = "FIXTURE_PRIVATE_OPTION; label"
	AnswerSentinel     = "FIXTURE_PRIVATE_ANSWER; exactly"
	CredentialSentinel = "FIXTURE_SYNTHETIC_CREDENTIAL"
)

type fixtureRequest struct {
	method, id, effect string
	params             map[string]any
}

func (f *fakeCodexServer) sendInteraction(req fixtureRequest) error {
	if _, ok := req.params["threadId"]; !ok {
		req.params["threadId"] = f.ref
	}
	if _, ok := req.params["turnId"]; !ok {
		req.params["turnId"] = f.turnID
	}
	req.params["private"] = RPCSentinel
	if err := f.output.Encode(map[string]any{"method": req.method, "id": json.RawMessage(req.id), "params": req.params}); err != nil {
		return err
	}
	return f.record(Record{Method: "server-request", ID: req.id, Text: req.method})
}

func (f *fakeCodexServer) resolveInteraction(id string) error {
	return f.output.Encode(map[string]any{"method": fixtureResolved,
		"params": map[string]any{"threadId": f.ref, "requestId": json.RawMessage(id)}})
}

func (f *fakeCodexServer) recordInteractionReply(req fixtureRequest, reply fakeCodexRPC) error {
	if string(reply.ID) != req.id || reply.Method != "" || (reply.Result == nil) == (reply.Error == nil) {
		return errors.New("server request response did not preserve direction and ID")
	}
	body := string(append(reply.Result, reply.Error...))
	if err := f.record(Record{Method: "server-reply", ID: req.id, Text: body}); err != nil {
		return err
	}
	if req.method == fixtureMCP && body != mcpAccepted && body != mcpDeclined {
		return errors.New("fixture expected a one-time MCP decision with null content and metadata")
	}
	if (body == `{"decision":"accept"}` || body == mcpAccepted) && req.effect != "" {
		marker, err := os.OpenFile("effect-"+req.effect, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = marker.WriteString(req.effect)
		if err := errors.Join(err, marker.Close(), f.record(Record{Method: "effect", ID: req.id, Text: req.effect})); err != nil {
			return err
		}
	}
	return f.resolveInteraction(req.id)
}

func (f *fakeCodexServer) collectInteractions(requests ...fixtureRequest) error {
	for _, req := range requests {
		msg, err := f.receive()
		if err != nil {
			return err
		}
		if err := f.recordInteractionReply(req, msg); err != nil {
			return err
		}
		if string(msg.Result) == `{"decision":"cancel"}` {
			return f.terminal("interrupted")
		}
	}
	return f.terminal("completed")
}

func (f *fakeCodexServer) startItem(kind, id string, fields map[string]any) error {
	fields["type"], fields["id"] = kind, id
	return f.announce("item/started", map[string]any{"item": fields})
}

func commandFixture(id, item, approval, effect string) fixtureRequest {
	cwd, _ := os.Getwd()
	return fixtureRequest{fixtureCommand, id, effect, map[string]any{
		"itemId": item, "approvalId": approval, "kind": "command", "environmentId": "local", "cwd": cwd,
		"command":            "echo " + CommandSentinel,
		"availableDecisions": []any{"accept", map[string]any{"acceptWithExecpolicyAmendment": map[string]any{"execpolicy_amendment": []string{"echo"}}}, "cancel"},
	}}
}

func writeStdinFixture(id, item, effect string) fixtureRequest {
	req := commandFixture(id, item, "stdin-1", effect)
	req.params["kind"], req.params["command"] = "writeStdin", "write_stdin --session-id 6543 "+CommandSentinel
	req.params["availableDecisions"] = []string{"accept", "cancel"}
	return req
}

func fileFixture(id, item, effect string) fixtureRequest {
	return fixtureRequest{fixtureFile, id, effect, map[string]any{"itemId": item}}
}

func fileFixtureItem(path, destination string) map[string]any {
	return map[string]any{"changes": []map[string]any{{
		"path": path, "diff": DiffSentinel,
		"kind": map[string]any{"type": "update", "move_path": destination},
	}}}
}

func mcpFixture(id, effect string) fixtureRequest {
	return fixtureRequest{fixtureMCP, id, effect, map[string]any{
		"serverName": "fixture", "mode": "form", "environmentId": "local",
		"message":         CredentialSentinel,
		"requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		"_meta": map[string]any{"codex_approval_kind": "mcp_tool_call", "tool_name": "fixture_tool",
			"persist": []string{"session", "always"}, "tool_params": CredentialSentinel},
	}}
}

func questionFixture() fixtureRequest {
	return fixtureRequest{fixtureQuestion, `"qs"`, "", map[string]any{"itemId": "questions", "isBlocking": false, "questions": []map[string]any{
		{"id": "one", "question": QuestionSentinel + " first", "isOther": true,
			"options": []map[string]any{{"label": OptionSentinel, "description": "Choose this option"}}},
		{"id": "two", "question": QuestionSentinel + " second", "options": nil},
	}}}
}

func (f *fakeCodexServer) earlyInteractions(msg fakeCodexRPC) error {
	req := commandFixture(string(msg.ID), "command", "", "early")
	if f.setup.Behavior == "early-approval" {
		req.params["availableDecisions"] = []string{"accept", "decline"}
	}
	if f.setup.Behavior == "early-overflow" || f.setup.Behavior == "early-overflow-count" {
		n := 257
		if f.setup.Behavior == "early-overflow" {
			req.params["privatePadding"] = strings.Repeat("x", 512<<10)
			n = 5
		}
		for i := range n {
			req.id = strconv.Itoa(200 + i)
			if err := f.sendInteraction(req); err != nil {
				return err
			}
		}
		return nil
	}
	if f.setup.Behavior == "early-valid" {
		cwd, _ := os.Getwd()
		if err := f.startItem("commandExecution", "command", map[string]any{"cwd": cwd, "source": "agent"}); err != nil {
			return err
		}
	}
	if err := f.sendInteraction(req); err != nil {
		return err
	}
	if f.setup.Behavior == "early-valid" {
		if err := fakeCodexAwaitFile(".release-start-response"); err != nil {
			return err
		}
	}
	if err := f.reply(msg, map[string]any{"turn": map[string]string{"id": f.turnID, "status": "inProgress"}}); err != nil {
		return err
	}
	return f.collectInteractions(req)
}

func (f *fakeCodexServer) interactionScenario() (bool, error) {
	switch f.setup.Behavior {
	case "approval-sequence":
		return true, f.approvalSequence()
	case "command-cancel", "write-stdin-cancel":
		return true, f.commandCancellation()
	case "approval-with-notifications":
		return true, f.approvalWithNotifications()
	case "mcp-repeat-request":
		return true, f.repeatMCPApproval()
	case "multi-question", "secret-question", "duplicate-question", "oversized-question", "restricted-question",
		"install-question", "fallback-question", "async-question", "blocked-response", "full-response",
		"completed-during-write", "revoked-during-write", "crash-during-write",
		"completed-then-drained", "revoked-then-drained", "unsupported-during-write":
		return true, f.questions()
	case "approval-hold", "approval-revoked", "approval-premature", "approval-crash", "approval-eof", "approval-protocol-error", "approval-file-drift":
		return true, f.pendingApproval()
	case "file-outside", "file-move-outside", "file-grant-root", "command-network", "command-additional", "human-command",
		"wrong-command-turn", "command-without-once", "command-without-deny", "unknown-terminal", "mcp-forged", "mcp-missing-marker", "mcp-wrong-tool",
		"mcp-ordinary-form", "mcp-required-field", "mcp-url", "mcp-elicitation-id", "mcp-no-turn", "mcp-wrong-turn",
		"mcp-wrong-environment", "mcp-ambiguous-item", "mcp-requires-input", "mcp-nonboolean-input-flag", "mcp-null-input-flag":
		return true, f.rejectedInteraction()
	}
	if method, ok := strings.CutPrefix(f.setup.Behavior, "unsupported:"); ok {
		return true, f.demandApproval(method, json.RawMessage(`"unsupported"`))
	}
	return false, nil
}

func (f *fakeCodexServer) approvalSequence() error {
	cwd, _ := os.Getwd()
	if err := f.startItem("commandExecution", "command", map[string]any{"cwd": cwd, "source": "agent"}); err != nil {
		return err
	}
	if err := f.startItem("commandExecution", "terminal", map[string]any{"cwd": cwd, "source": "unifiedExecStartup", "processId": "6543"}); err != nil {
		return err
	}
	for _, item := range []string{"file1", "file2"} {
		if err := f.startItem("fileChange", item, fileFixtureItem("source.txt", "target.txt")); err != nil {
			return err
		}
	}
	for _, environment := range []string{"local", "other"} {
		if err := f.startItem("mcpToolCall", "mcp-"+environment, map[string]any{
			"server": "fixture", "tool": "fixture_tool", "environmentId": environment,
			"arguments": map[string]string{"credential": CredentialSentinel},
		}); err != nil {
			return err
		}
	}
	for _, progress := range []struct {
		method string
		params map[string]any
	}{
		{"item/commandExecution/outputDelta", map[string]any{"itemId": "command", "delta": CommandSentinel}},
		{"item/fileChange/outputDelta", map[string]any{"itemId": "file1", "delta": DiffSentinel}},
		{"item/mcpToolCall/progress", map[string]any{"itemId": "mcp-local", "message": CredentialSentinel}},
	} {
		if err := f.announce(progress.method, progress.params); err != nil {
			return err
		}
	}
	mcpNo := mcpFixture(`"mcp-no"`, "mcp-no")
	mcpNo.params["environmentId"] = "other"
	mcpNo.params["requestedSchema"] = map[string]any{"type": "object"}
	commandNo := commandFixture(`"12"`, "command", "subcommand-2", "command-no")
	commandNo.params["availableDecisions"] = []string{"accept", "cancel", "decline", "acceptForSession"}
	requests := []fixtureRequest{
		commandFixture(`12`, "command", "subcommand-1", "command-yes"), commandNo,
		fileFixture(`"file-yes"`, "file1", "file-yes"), fileFixture(`"file-no"`, "file2", "file-no"),
		writeStdinFixture(`"stdin"`, "terminal", "stdin"), mcpFixture(`"mcp-yes"`, "mcp-yes"), mcpNo,
	}
	for _, req := range requests {
		if err := f.sendInteraction(req); err != nil {
			return err
		}
	}
	if err := f.record(Record{Method: "burst-sent"}); err != nil {
		return err
	}
	return f.collectInteractions(requests...)
}

func (f *fakeCodexServer) commandCancellation() error {
	cwd, _ := os.Getwd()
	item := map[string]any{"cwd": cwd, "source": "agent"}
	req := commandFixture(`"cancel"`, "command", "", "disallowed")
	if f.setup.Behavior == "write-stdin-cancel" {
		item["source"], item["processId"] = "unifiedExecStartup", "6543"
		req = writeStdinFixture(req.id, "command", req.effect)
	}
	if err := f.startItem("commandExecution", "command", item); err != nil {
		return err
	}
	if err := f.sendInteraction(req); err != nil {
		return err
	}
	return f.collectInteractions(req)
}

func (f *fakeCodexServer) notificationBarrier() error {
	// Outgrow the stdout pipe so the driver must consume earlier notices.
	padding := strings.Repeat(" ", 128<<10)
	for range 4 {
		if err := f.announce("fixture/barrier", map[string]any{"padding": padding}); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeCodexServer) approvalWithNotifications() error {
	if err := fakeCodexAwaitFile(".allow-approval-request"); err != nil {
		return err
	}
	cwd, _ := os.Getwd()
	if err := f.startItem("commandExecution", "command", map[string]any{"cwd": cwd, "source": "agent"}); err != nil {
		return err
	}
	if err := f.startItem("webSearch", "parallel", map[string]any{}); err != nil {
		return err
	}
	req := commandFixture(`"notification-approval"`, "command", "", "notification-approval")
	if err := f.sendInteraction(req); err != nil {
		return err
	}
	if err := fakeCodexAwaitFile(".send-pending-notifications"); err != nil {
		return err
	}
	if err := f.announce("item/agentMessage/delta", map[string]any{"itemId": "answer", "delta": "甲"}); err != nil {
		return err
	}
	if err := f.announce("item/completed", map[string]any{"item": map[string]string{"id": "parallel", "type": "webSearch", "status": "completed"}}); err != nil {
		return err
	}
	first, second := fakeCodexFirstUsage[0], fakeCodexFirstUsage[1]
	if err := f.announce("thread/tokenUsage/updated", map[string]any{
		"tokenUsage": map[string]any{"total": first.wire(), "last": first.wire()},
	}); err != nil {
		return err
	}
	if err := f.notificationBarrier(); err != nil {
		return err
	}
	if err := f.record(Record{Method: "pending-notifications-sent"}); err != nil {
		return err
	}
	reply, err := f.receive()
	if err != nil {
		return err
	}
	if err := f.recordInteractionReply(req, reply); err != nil {
		return err
	}
	if err := f.announce("item/completed", map[string]any{"item": map[string]string{"id": "answer", "type": "agentMessage", "text": "甲乙"}}); err != nil {
		return err
	}
	if err := f.announce("thread/tokenUsage/updated", map[string]any{
		"tokenUsage": map[string]any{"total": first.add(second).wire(), "last": second.wire()},
	}); err != nil {
		return err
	}
	return f.terminal("completed")
}

func (f *fakeCodexServer) repeatMCPApproval() error {
	if err := f.startItem("mcpToolCall", "mcp", map[string]any{"server": "fixture", "tool": "fixture_tool", "environmentId": "local"}); err != nil {
		return err
	}
	req := mcpFixture(`"mcp-first"`, "mcp-first")
	req.params["_meta"].(map[string]any)["codex_requires_user_input"] = false
	if err := f.sendInteraction(req); err != nil {
		return err
	}
	reply, err := f.receive()
	if err != nil {
		return err
	}
	if err := f.recordInteractionReply(req, reply); err != nil {
		return err
	}
	req.id, req.effect = `"mcp-repeat"`, "mcp-repeat"
	if err := f.sendInteraction(req); err != nil {
		return err
	}
	return f.collectInteractions(req)
}

func (f *fakeCodexServer) questions() error {
	req := questionFixture()
	questions := req.params["questions"].([]map[string]any)
	largeReply := false
	switch f.setup.Behavior {
	case "secret-question":
		questions[1]["isSecret"] = true
	case "duplicate-question":
		questions[1]["id"] = questions[0]["id"]
	case "oversized-question":
		questions[1]["question"] = strings.Repeat("中", 1400)
	case "restricted-question":
		questions[0]["isOther"] = false
	case "fallback-question":
		questions[1]["id"] = "mcp_tool_call_approval_1"
	case "install-question":
		req.params["itemId"] = "skill_mcp_dependency_install"
	case "async-question":
		if err := f.announce("item/completed", map[string]any{"item": map[string]any{"type": "agentMessage", "id": "async",
			"delivery": "async", "text": QuestionSentinel, "questions": []map[string]string{{"title": QuestionSentinel}}}}); err != nil {
			return err
		}
		return f.terminal("completed")
	case "blocked-response", "full-response", "completed-during-write", "revoked-during-write", "crash-during-write",
		"completed-then-drained", "revoked-then-drained", "unsupported-during-write":
		req.params["questions"] = append(questions, map[string]any{"id": "three", "question": QuestionSentinel})
		largeReply = true
	}
	if err := f.sendInteraction(req); err != nil {
		return err
	}
	if f.setup.Behavior == "unsupported-during-write" {
		if err := f.startItem("webSearch", "parallel-write", map[string]any{}); err != nil {
			return err
		}
		if err := f.announce("item/completed", map[string]any{"item": map[string]string{"id": "parallel-write", "type": "webSearch", "status": "completed"}}); err != nil {
			return err
		}
		first := fakeCodexFirstUsage[0]
		if err := f.announce("thread/tokenUsage/updated", map[string]any{
			"tokenUsage": map[string]any{"total": first.wire(), "last": first.wire()},
		}); err != nil {
			return err
		}
	}
	if largeReply {
		return f.questionWrite(req)
	}
	return f.collectInteractions(req)
}

func (f *fakeCodexServer) questionWrite(req fixtureRequest) error {
	prefix, err := f.input.Peek(96)
	if err != nil {
		return err
	}
	if !strings.Contains(string(prefix), `"id":"qs"`) {
		return errors.New("fixture expected the prefix of the native question response")
	}
	if err := f.record(Record{Method: "server-reply-prefix", ID: req.id}); err != nil {
		return err
	}
	behavior := f.setup.Behavior
	requests := []fixtureRequest{req}
	switch behavior {
	case "completed-during-write", "completed-then-drained":
		if err := f.terminal("completed"); err != nil {
			return err
		}
	case "revoked-during-write", "revoked-then-drained":
		if err := f.resolveInteraction(req.id); err != nil {
			return err
		}
	case "crash-during-write":
		os.Exit(9)
	case "unsupported-during-write":
		unsupported := fixtureRequest{method: "item/tool/call", id: `314`, params: map[string]any{"itemId": "dynamic-tool"}}
		if err := f.sendInteraction(unsupported); err != nil {
			return err
		}
		if err := fakeCodexAwaitFile(".drain-question-response"); err != nil {
			return err
		}
		requests = append(requests, unsupported)
	}
	switch behavior {
	case "completed-then-drained", "revoked-then-drained":
		if err := f.notificationBarrier(); err != nil {
			return err
		}
	case "full-response", "unsupported-during-write":
	default:
		time.Sleep(time.Minute)
		return errors.New("fixture was not reclaimed with an incomplete response")
	}
	if err := f.collectInteractions(requests...); err != nil {
		return err
	}
	return f.record(Record{Method: "completed-after-full-reply", Text: time.Now().Format(time.RFC3339Nano)})
}

func (f *fakeCodexServer) pendingApproval() error {
	req := commandFixture(`"pending"`, "command", "", "pending")
	req.params["availableDecisions"] = []string{"accept", "decline"}
	cwd, _ := os.Getwd()
	if f.setup.Behavior == "approval-file-drift" {
		req = fileFixture(`"pending"`, "file", "pending")
		if err := f.startItem("fileChange", "file", fileFixtureItem("before.txt", "target.txt")); err != nil {
			return err
		}
	} else if err := f.startItem("commandExecution", "command", map[string]any{"cwd": cwd, "source": "agent"}); err != nil {
		return err
	}
	if err := f.sendInteraction(req); err != nil {
		return err
	}
	f.asyncRequest = &req
	if f.setup.Behavior == "approval-hold" {
		return nil
	}
	events := *f
	events.output = json.NewEncoder(os.Stdout)
	go func() {
		if fakeCodexAwaitFile(".trigger-backend") != nil {
			return
		}
		switch events.setup.Behavior {
		case "approval-revoked":
			_ = events.announce("item/commandExecution/outputDelta", map[string]any{"itemId": "command", "delta": CredentialSentinel})
			_ = events.resolveInteraction(req.id)
			_ = events.terminal("completed")
		case "approval-premature":
			_ = events.terminal("completed")
		case "approval-crash":
			os.Exit(9)
		case "approval-eof":
			_ = os.Stdout.Close()
		case "approval-protocol-error":
			_, _ = fmt.Fprintln(os.Stdout, "invalid "+RPCSentinel)
			_ = events.terminal("completed")
		case "approval-file-drift":
			_ = events.startItem("fileChange", "file", fileFixtureItem("after.txt", "target.txt"))
		}
	}()
	return nil
}

func (f *fakeCodexServer) rejectedInteraction() error {
	cwd, _ := os.Getwd()
	behavior := f.setup.Behavior
	var req fixtureRequest
	switch {
	case strings.HasPrefix(behavior, "file-"):
		req = fileFixture(`"bad-file"`, "file", "disallowed")
		path, destination := "source.txt", "target.txt"
		switch behavior {
		case "file-outside":
			path = filepath.Join(filepath.Dir(cwd), "outside.txt")
		case "file-move-outside":
			destination = filepath.Join(filepath.Dir(cwd), "outside.txt")
		case "file-grant-root":
			req.params["grantRoot"] = cwd
		}
		if err := f.startItem("fileChange", "file", fileFixtureItem(path, destination)); err != nil {
			return err
		}
	case strings.HasPrefix(behavior, "mcp-"):
		req = mcpFixture(`"bad-mcp"`, "disallowed")
		tool := "fixture_tool"
		meta := req.params["_meta"].(map[string]any)
		switch behavior {
		case "mcp-missing-marker":
			delete(meta, "codex_approval_kind")
		case "mcp-requires-input":
			meta["codex_requires_user_input"] = true
		case "mcp-nonboolean-input-flag":
			meta["codex_requires_user_input"] = "false"
		case "mcp-null-input-flag":
			meta["codex_requires_user_input"] = nil
		case "mcp-wrong-tool":
			tool = "another_tool"
		case "mcp-wrong-environment":
			req.params["environmentId"] = "other"
		case "mcp-ordinary-form":
			req.params["requestedSchema"] = map[string]any{"type": "object", "properties": map[string]any{"field": map[string]any{"type": "string"}}}
		case "mcp-required-field":
			req.params["requestedSchema"].(map[string]any)["required"] = []string{"field"}
		case "mcp-url":
			req.params["mode"], req.params["url"] = "url", "https://invalid.example/"
		case "mcp-elicitation-id":
			req.params["elicitationId"] = "verification"
		case "mcp-no-turn":
			req.params["turnId"] = nil
		case "mcp-wrong-turn":
			req.params["turnId"] = fakeCodexTurnNext
		}
		if behavior != "mcp-forged" {
			if err := f.startItem("mcpToolCall", "mcp", map[string]any{"server": "fixture", "tool": tool, "environmentId": "local"}); err != nil {
				return err
			}
		}
		if behavior == "mcp-ambiguous-item" {
			if err := f.startItem("mcpToolCall", "mcp-other", map[string]any{"server": "fixture", "tool": tool, "environmentId": "local"}); err != nil {
				return err
			}
		}
	default:
		req = commandFixture(`"bad-command"`, "command", "", "disallowed")
		req.params["availableDecisions"] = []string{"accept", "decline"}
		switch behavior {
		case "command-network":
			req.params["networkApprovalContext"] = map[string]any{"host": CredentialSentinel}
		case "command-additional":
			req.params["additionalPermissions"] = map[string]any{"network": map[string]any{"enabled": true}}
		case "human-command":
			req.params["kind"] = "humanCommand"
		case "wrong-command-turn":
			req.params["turnId"] = fakeCodexTurnNext
		case "command-without-once":
			req.params["availableDecisions"] = []string{"acceptForSession", "cancel"}
		case "command-without-deny":
			req.params["availableDecisions"] = []string{"accept", "acceptForSession"}
		case "unknown-terminal":
			req.params["kind"], req.params["command"], req.params["approvalId"] = "writeStdin", "write_stdin --session-id 2222 "+CommandSentinel, "stdin-1"
		}
		if err := f.startItem("commandExecution", "command", map[string]any{"cwd": cwd, "source": "unifiedExecStartup", "processId": "6543"}); err != nil {
			return err
		}
	}
	if err := f.sendInteraction(req); err != nil {
		return err
	}
	return f.collectInteractions(req)
}
