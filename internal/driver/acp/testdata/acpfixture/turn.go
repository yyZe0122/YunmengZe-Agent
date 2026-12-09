package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

const rulesFile = "system-prompt.txt"

func (f *peer) applyRules(bind message) error {
	var params struct {
		SystemPrompt *struct {
			Mode    string
			Content []struct{ Type, Text string }
		}
	}
	if err := json.Unmarshal(bind.Params, &params); err != nil {
		return err
	}
	prompt := params.SystemPrompt
	if prompt == nil {
		return nil
	}
	if prompt.Mode != "append" || len(prompt.Content) != 1 || prompt.Content[0].Type != "text" {
		return errors.New("incorrect fixture systemPrompt envelope")
	}
	text := prompt.Content[0].Text
	switch {
	case f.Rules == "defer-replacement" && bind.Method != "session/new":
		return os.WriteFile("pending-system-prompt.txt", []byte(text), 0o600)
	case f.Rules == "retain-on-empty" && text == "":
		return nil
	default:
		return os.WriteFile(rulesFile, []byte(text), 0o600)
	}
}

func (f *peer) runTurn(ref string) error {
	if f.Turn == "partial-stdin" || f.Turn == "partial-stdin-output" {
		prefix := make([]byte, 256)
		if _, err := io.ReadFull(os.Stdin, prefix); err != nil {
			return err
		}
		if !bytes.Contains(prefix, []byte(`"session/prompt"`)) || bytes.ContainsRune(prefix, '\n') {
			return errors.New("expected a partial prompt frame")
		}
		if err := record("partial-prompt", nil); err != nil {
			return err
		}
		if f.Turn == "partial-stdin" {
			time.Sleep(time.Minute)
			return nil
		}
		if err := update(ref, object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": secret}}); err != nil {
			return err
		}
		if err := fillStdout(); err != nil {
			return err
		}
		f.in = bufio.NewScanner(io.MultiReader(bytes.NewReader(prefix), os.Stdin))
		f.in.Buffer(make([]byte, 4096), 2*limit)
	}
	prompt, err := f.read()
	if err == nil && prompt.Method == "session/set_config_option" {
		if err := f.setModel(ref, prompt); err != nil {
			return err
		}
		prompt, err = f.read()
	}
	if err == io.EOF {
		return record("stdin-eof", nil)
	}
	if err != nil {
		return err
	}
	if prompt.Method != "session/prompt" {
		return errors.New("expected a prompt request")
	}
	if f.Rules != "" {
		rules, err := os.ReadFile(rulesFile)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := record("inference", object{"Detail": string(rules)}); err != nil {
			return err
		}
	}
	if err := sendUpdates(ref, f.Updates); err != nil {
		return err
	}
	switch f.Turn {
	case "permissions":
		return f.permissions(prompt.ID)
	case "wrong-session":
		if err := update(secret, object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": secret}}); err != nil {
			return err
		}
	case "wrong-id":
		// Same textual ID but a different JSON-RPC ID type.
		if err := result(json.RawMessage(strconv.Quote(string(prompt.ID))), object{"stopReason": "end_turn"}); err != nil {
			return err
		}
		if err := record("unmatched-response", nil); err != nil {
			return err
		}
		if err := waitGate(); err != nil {
			return err
		}
	case "gated":
		if err := waitGate(); err != nil {
			return err
		}
	case "callback":
		return f.callback(prompt.ID)
	case "callback-terminal":
		if err := write(object{"method": f.Callback, "id": f.CallbackID, "params": object{}}); err != nil {
			return err
		}
		if err := result(prompt.ID, object{"stopReason": "end_turn"}); err != nil {
			return err
		}
		// The host has to receive the terminal before it can drain this burst.
		if err := fillStdout(); err != nil {
			return err
		}
		if err := record("terminal-before-rejection", nil); err != nil {
			return err
		}
		return f.collect()
	case "rpc-error":
		if err := writeStderr(); err != nil {
			return err
		}
		if err := rpcFailure(prompt.ID, -32603); err != nil {
			return err
		}
		return f.collect()
	case "eof":
		return os.Stdout.Close()
	case "cancel-descendant":
		if err := startDescendant(true); err != nil {
			return err
		}
		fallthrough
	case "cancel-tail", "cancel-no-ack", "cancel-race", "cancel-exit":
		cancel, err := f.read()
		if err == io.EOF {
			return record("stdin-eof", nil)
		}
		if err != nil {
			return err
		}
		if cancel.Method != "session/cancel" || cancel.ID != nil {
			return errors.New("expected a session/cancel notification")
		}
		if f.Turn == "cancel-no-ack" || f.Turn == "cancel-descendant" {
			if err := result(json.RawMessage("0"), object{"stopReason": "cancelled"}); err != nil {
				return err
			}
			return f.collect()
		}
	}
	if err := sendUpdates(ref, f.Tail); err != nil {
		return err
	}
	res := any(object{"stopReason": "end_turn"})
	if f.Turn == "cancel-tail" || f.Turn == "cancel-exit" {
		res = object{"stopReason": "cancelled"}
	}
	if f.PromptResult != nil {
		res = f.PromptResult
	}
	if err := result(prompt.ID, res); err != nil {
		return err
	}
	if f.Turn == "cancel-exit" || f.Turn == "exit-after-turn" {
		return nil
	}
	if f.Turn == "malformed-after-turn" {
		if _, err := os.Stdout.WriteString("{bad json\n"); err != nil {
			return err
		}
		if err := record("post-turn-written", nil); err != nil {
			return err
		}
		return f.collect()
	}
	if f.AfterTurn != nil {
		if f.Turn == "wrong-session-after-turn" {
			ref = secret
		}
		if err := sendUpdates(ref, f.AfterTurn); err != nil {
			return err
		}
		if err := record("post-turn-written", nil); err != nil {
			return err
		}
	}
	return f.collect()
}

func fillStdout() error {
	text := strings.Repeat("x", limit/4)
	for range 8 {
		if err := write(object{"method": "_fixture_notification", "params": object{"text": text}}); err != nil {
			return err
		}
	}
	return nil
}

func (f *peer) setModel(ref string, request message) error {
	if f.SetNotice != nil {
		if err := modelUpdate(ref, f.SetNotice); err != nil {
			return err
		}
	}
	if f.Setter == "wrong-id" {
		if err := result(json.RawMessage(strconv.Quote(string(request.ID))), object{"configOptions": f.SetNotice}); err != nil {
			return err
		}
	}
	if f.Setter == "rpc-error" {
		return rpcFailure(request.ID, -32603)
	}
	if f.SetResult == nil {
		return result(request.ID, object{})
	}
	return result(request.ID, f.SetResult)
}

func modelUpdate(ref string, options json.RawMessage) error {
	return update(ref, object{"sessionUpdate": "config_option_update", "configOptions": options})
}

func sendUpdates(ref string, updates []json.RawMessage) error {
	for _, u := range updates {
		if err := write(object{"method": "session/update", "params": object{"sessionId": ref, "update": u}}); err != nil {
			return err
		}
	}
	return nil
}
