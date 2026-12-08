package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

const otherSession = "25b8502b-277d-47bb-b26e-20d2f7803bc9"

func runTurn(in *bufio.Reader, mode, ref string, replay, taskRegistered bool) error {
	switch mode {
	case "turn-control-before-user":
		if err := waitSignal("fixture-control-request"); err != nil {
			return err
		}
		if err := sendControlRequest("can_use_tool"); err != nil {
			return err
		}
		return collectInput(in)
	case "turn-blocked-stdin", "turn-control-during-write":
		if _, err := in.Peek(128); err != nil {
			return err
		}
		if err := record(event{Kind: "turn_write_blocked", PID: os.Getpid()}); err != nil {
			return err
		}
		if mode == "turn-control-during-write" {
			if err := writeFrame(map[string]string{"type": "keep_alive"}); err != nil {
				return err
			}
			if err := sendControlRequest("can_use_tool"); err != nil {
				return err
			}
		}
		time.Sleep(slowExit)
		return nil
	case "turn-result-during-write":
		if _, err := in.Peek(128); err != nil {
			return err
		}
		if err := staleResult(ref); err != nil {
			return err
		}
		if err := record(event{Kind: "stale_result_during_write", PID: os.Getpid()}); err != nil {
			return err
		}
	case "turn-early-result":
		for _, point := range []string{"before_turn", "before_user"} {
			if err := sendEarlyResults(ref, point); err != nil {
				return err
			}
		}
	}
	user, err := readInput(in)
	if errors.Is(err, io.EOF) {
		return record(event{Kind: "stdin_closed", PID: os.Getpid()})
	}
	if err != nil {
		return err
	}
	if user.Type != "user" || user.SessionID != ref || !uuid.MatchString(user.UUID) || user.UUID[14] != '4' ||
		string(user.ParentToolUseID) != "null" || user.Message.Role != "user" {
		return errors.New("fixture expected a root user message with a UUIDv4")
	}
	if mode == "turn-script-before-replay" {
		return runInteractions(in, ref, taskRegistered)
	}
	if mode != "turn-script" && mode != "turn-no-init" {
		if err := sendTurnInit(ref, mode, taskRegistered); err != nil {
			return err
		}
	}

	switch mode {
	case "turn-handoff-no-replay":
		return collectInput(in)
	case "turn-handoff-eof":
		return nil
	case "turn-handoff-malformed":
		if _, err := fmt.Fprintln(os.Stdout, `{"type":`+secret); err != nil {
			return err
		}
		return collectInput(in)
	case "turn-late-replay":
		if err := assistant(ref, "", textBlock("收到")); err != nil {
			return err
		}
		if replay {
			if err := sendReplay(mode, user); err != nil {
				return err
			}
		}
		return turnFrame(ref, "", "result", resultFields("success", "completed", false))
	}
	if replay {
		if err := sendReplay(mode, user); err != nil {
			return err
		}
	}
	if mode == "turn-script" {
		return runInteractions(in, ref, taskRegistered)
	}
	switch mode {
	case "turn-hold":
		if err := delta(ref, "", 0, "text_delta", "收到"); err != nil {
			return err
		}
		return collectInput(in)
	case "turn-handoff-hold":
		return collectInput(in)
	case "turn-control-tool", "turn-control-unknown":
		subtype := "can_use_tool"
		if mode == "turn-control-unknown" {
			subtype = "unknown"
		}
		if err := sendControlRequest(subtype); err != nil {
			return err
		}
		return collectInput(in)
	case "turn-projection":
		if err := sendProjection(ref); err != nil {
			return err
		}
	case "turn-multi-block-projection":
		if err := sendMultiBlockProjection(ref); err != nil {
			return err
		}
	default:
		if mode != "turn-handoff-result" {
			if err := assistant(ref, "", textBlock("收到")); err != nil {
				return err
			}
		}
	}
	subtype, reason, isError := "success", "completed", false
	switch mode {
	case "turn-result-is-error":
		isError = true
	case "turn-result-subtype":
		subtype = "error_during_execution"
	case "turn-result-interrupted":
		reason = "interrupted"
	case "turn-result-failed":
		reason = secret
	case "turn-result-exit":
		reason = ""
	case "turn-projection":
		reason = "end_turn"
	}
	fields := resultFields(subtype, reason, isError)
	switch mode {
	case "turn-result-missing-is-error":
		delete(fields, "is_error")
	case "turn-result-null-is-error":
		fields["is_error"] = nil
	}
	if err := turnFrame(ref, "", "result", fields); err != nil {
		return err
	}
	if mode == "turn-result-exit" {
		return nil
	}
	return collectInput(in)
}

func sendControlRequest(subtype string) error {
	return writeFrame(map[string]any{
		"type": "control_request", "request_id": "fixture-approval",
		"request": map[string]any{"subtype": subtype, "tool_name": "Bash", "input": secret},
	})
}

func sendEarlyResults(ref, point string) error {
	if err := waitSignal("fixture-" + point); err != nil {
		return err
	}
	for range 12 {
		if err := staleResult(ref); err != nil {
			return err
		}
	}
	// Let the host prove its idle reader can drain more than the pipe holds.
	if err := writeFrame(map[string]any{"type": "keep_alive", "padding": strings.Repeat("x", 768<<10)}); err != nil {
		return err
	}
	return record(event{Kind: "early_result_" + point, PID: os.Getpid()})
}

func staleResult(ref string) error {
	return turnFrame(ref, "", "result", map[string]any{
		"subtype": "success", "terminal_reason": "completed", "is_error": false, "result": secret,
		"usage": map[string]int{"input_tokens": 99000, "output_tokens": 5000},
	})
}

func sendReplay(mode string, user inputFrame) error {
	ref, id, parent, replay := user.SessionID, user.UUID, "", true
	var body any = user.Message.Content
	switch mode {
	case "turn-handoff-assistant", "turn-handoff-result":
		return nil
	case "turn-handoff-confirm":
		// A historical replay arrives before the release of the current echo.
		if err := replayUser(ref, otherSession, "", true, body); err != nil {
			return err
		}
		if err := record(event{Kind: "handoff_waiting", PID: os.Getpid()}); err != nil {
			return err
		}
		if err := waitSignal("fixture-replay"); err != nil {
			return err
		}
	case "turn-handoff-block-echo":
		body = []map[string]any{textBlock(user.Message.Content)}
	case "turn-handoff-uuid":
		id = otherSession
	case "turn-handoff-session":
		ref = otherSession
	case "turn-handoff-parent":
		parent = "toolu_child"
	case "turn-handoff-content":
		body = user.Message.Content + " "
	case "turn-handoff-replay-flag":
		replay = false
	}
	if err := replayUser(ref, id, parent, replay, body); err != nil {
		return err
	}
	if mode == "turn-handoff-confirm" {
		return replayUser(ref, id, parent, replay, body)
	}
	return nil
}

func waitSignal(name string) error {
	for {
		_, err := os.Stat(name)
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func sendProjection(ref string) error {
	fmt.Fprintln(os.Stderr, strings.Repeat(secret, 12000))
	for _, owner := range []struct{ ref, parent string }{{ref, "toolu_child"}, {otherSession, ""}} {
		if err := delta(owner.ref, owner.parent, 0, "text_delta", secret); err != nil {
			return err
		}
		if err := assistant(owner.ref, owner.parent, textBlock(secret), toolBlock("toolu_hidden", "Bash")); err != nil {
			return err
		}
		if err := turnFrame(owner.ref, owner.parent, "result", resultFields("success", "completed", false)); err != nil {
			return err
		}
	}
	if err := delta(ref, "", 0, "text_delta", "流"); err != nil {
		return err
	}
	if err := delta(ref, "", 0, "text_delta", "式"); err != nil {
		return err
	}
	if err := delta(ref, "", 1, "input_json_delta", secret); err != nil {
		return err
	}
	if err := assistant(ref, "", textBlock("流式补全"), toolBlock("toolu_read", "Read")); err != nil {
		return err
	}
	if err := turnFrame(ref, "toolu_child", "user", toolResult("toolu_read")); err != nil {
		return err
	}
	if err := turnFrame(ref, "", "user", toolResult("toolu_read")); err != nil {
		return err
	}
	if err := delta(ref, "", 0, "text_delta", "，流式"); err != nil {
		return err
	}
	return assistant(ref, "", textBlock("，流式补全"), textBlock("。"))
}

func sendMultiBlockProjection(ref string) error {
	tool := toolBlock("toolu_read", "Read")
	for _, event := range []map[string]any{
		{"type": "message_start"},
		{"type": "content_block_start", "index": 0, "content_block": textBlock("A")},
		{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "text_delta", "text": "X"}},
		{"type": "content_block_start", "index": 1, "content_block": tool},
		{"type": "content_block_start", "index": 2, "content_block": textBlock("B")},
		{"type": "content_block_delta", "index": 2, "delta": map[string]string{"type": "text_delta", "text": "Y"}},
	} {
		if err := streamEvent(ref, "", event); err != nil {
			return err
		}
	}
	if err := assistant(ref, "", textBlock("AX"), tool, textBlock("BY!"), textBlock("Z")); err != nil {
		return err
	}
	if err := turnFrame(ref, "", "user", toolResult("toolu_read")); err != nil {
		return err
	}
	if err := streamEvent(ref, "", map[string]any{"type": "message_start"}); err != nil {
		return err
	}
	if err := delta(ref, "", 0, "text_delta", "C"); err != nil {
		return err
	}
	if err := delta(ref, "", 1, "text_delta", "D"); err != nil {
		return err
	}
	return assistant(ref, "", textBlock("CE"), textBlock("D"))
}

func textBlock(text string) map[string]any { return map[string]any{"type": "text", "text": text} }

func toolBlock(id, name string) map[string]any {
	return map[string]any{"type": "tool_use", "id": id, "name": name, "input": map[string]string{"path": secret}}
}

func toolResult(id string) map[string]any {
	return map[string]any{"message": map[string]any{"role": "user", "content": []map[string]any{
		{"type": "tool_result", "tool_use_id": id, "content": secret},
	}}}
}

func assistant(ref, parent string, blocks ...map[string]any) error {
	return turnFrame(ref, parent, "assistant", map[string]any{
		"message": map[string]any{"role": "assistant", "content": blocks},
	})
}

func delta(ref, parent string, index int, kind, text string) error {
	return streamEvent(ref, parent, map[string]any{
		"type": "content_block_delta", "index": index, "delta": map[string]any{"type": kind, "text": text, "partial_json": secret},
	})
}

func streamEvent(ref, parent string, event map[string]any) error {
	return turnFrame(ref, parent, "stream_event", map[string]any{"event": event})
}

func replayUser(ref, id, parent string, replay bool, body any) error {
	return turnFrame(ref, parent, "user", map[string]any{
		"uuid": id, "isReplay": replay, "message": map[string]any{"role": "user", "content": body},
	})
}

func resultFields(subtype, reason string, isError bool) map[string]any {
	return map[string]any{
		"subtype": subtype, "is_error": isError, "terminal_reason": reason, "result": secret, "errors": []string{secret},
		"usage":          map[string]int{"input_tokens": 11, "output_tokens": 7, "cache_creation_input_tokens": 3, "cache_read_input_tokens": 5},
		"total_cost_usd": 100000, "modelUsage": map[string]any{"old-model": map[string]int{"inputTokens": 100000}},
	}
}

func turnFrame(ref, parent, kind string, frame map[string]any) error {
	frame["session_id"], frame["type"], frame["parent_tool_use_id"] = ref, kind, nil
	if parent != "" {
		frame["parent_tool_use_id"] = parent
	}
	return writeFrame(frame)
}
