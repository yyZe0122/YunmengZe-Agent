package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func sendPermissionRules(mode, cwd, id string) error {
	rules := make([]map[string]any, 0)
	for _, name := range []string{"Agent", "Workflow", "SendMessage", "mcp__*"} {
		if mode == "policy-missing-deny" && name == "mcp__*" {
			continue
		}
		rules = append(rules, map[string]any{
			"behavior": "deny", "rule": name, "source": "cliArg", "editability": "session",
		})
	}
	state := map[string]any{"originalCwd": cwd, "managedOnly": false, "workspaceDirectories": []string{}}
	switch mode {
	case "policy-allow", "policy-inactive":
		inactive := mode == "policy-inactive"
		state["managedOnly"] = inactive
		rules = append(rules, map[string]any{
			"behavior": "allow", "rule": "Bash(" + secret + ")", "source": "userSettings",
			"editability": "readonly", "notInEffect": inactive,
		})
	case "policy-extra-directory":
		state["workspaceDirectories"] = []map[string]string{{"path": filepath.Dir(cwd), "source": "session"}}
	case "policy-withheld":
		state["withheld"] = true
	case "policy-settings-error":
		state["errors"] = []map[string]string{{"message": secret, "path": secret}}
	case "policy-wrong-id":
		id = "unrelated"
	}
	state["rules"] = rules
	frame := map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype": "success", "request_id": id, "response": map[string]any{"state": state},
		},
	}
	switch mode {
	case "policy-wrong-session":
		frame["session_id"] = otherSession
	case "policy-child-response":
		frame["parent_tool_use_id"] = "toolu_child"
	case "policy-replayed-response":
		frame["isReplay"] = true
	}
	return writeFrame(frame)
}

func sendTurnInit(ref, mode string) error {
	names := []string{"Bash", "Write", "Edit", "NotebookEdit", "Read", "Glob", "Grep", "AskUserQuestion"}
	if runtime.GOOS == "windows" && mode != "turn-init-no-powershell" {
		names = append(names, "PowerShell")
	}
	permissionMode := "default"
	switch mode {
	case "turn-init-bypass":
		permissionMode = "bypassPermissions"
	case "turn-init-agent":
		names = append(names, "Agent")
	case "turn-init-mcp":
		names = append(names, "mcp__starscode__task")
	case "turn-init-duplicate-tool":
		names = append(names, "Bash")
	}
	return turnFrame(ref, "", "system", map[string]any{
		"subtype": "init", "permissionMode": permissionMode, "tools": names, "mcp_servers": []string{},
	})
}

type interactionAction struct {
	Frame                                           map[string]any
	Init, Signal, Wait                              string
	Reply, Effect                                   string
	Peek, BreakInput, CloseOutput, Descendant, Exit bool
	DescendantWithoutStdout                         bool
}

func runInteractions(in *bufio.Reader, ref string) error {
	data, err := os.ReadFile("fixture-interactions.json")
	if err != nil {
		return err
	}
	var actions []interactionAction
	if err := json.Unmarshal(data, &actions); err != nil {
		return err
	}
	for _, action := range actions {
		switch {
		case action.Frame != nil:
			if action.Frame["session_id"] == "$root" {
				action.Frame["session_id"] = ref
			}
			err = writeFrame(action.Frame)
		case action.Init != "":
			err = sendTurnInit(ref, action.Init)
		case action.Signal != "":
			err = record(event{Kind: action.Signal, PID: os.Getpid()})
		case action.Wait != "":
			err = waitSignal("fixture-" + action.Wait)
		case action.Reply != "":
			err = observeDecision(in, action.Reply, action.Effect)
		case action.Peek:
			_, err = in.Peek(128)
		case action.BreakInput:
			if err := os.Stdin.Close(); err != nil {
				return err
			}
			time.Sleep(slowExit)
			return nil
		case action.CloseOutput:
			err = os.Stdout.Close()
		case action.Descendant || action.DescendantWithoutStdout:
			var exe string
			exe, err = os.Executable()
			if err == nil {
				err = startDescendant(exe, !action.DescendantWithoutStdout)
			}
		case action.Exit:
			return nil
		}
		if err != nil {
			return err
		}
	}
	return collectInput(in)
}

func observeDecision(in *bufio.Reader, id, effect string) error {
	frame, err := readInput(in)
	if err != nil {
		return err
	}
	if frame.Type != "control_response" || frame.Response.RequestID != id || frame.Response.Subtype != "success" {
		return errors.New("fixture expected the next control decision")
	}
	if string(frame.Response.Response["behavior"]) == `"allow"` && effect != "" {
		if filepath.Base(effect) != effect || strings.ContainsAny(effect, `/\:`) {
			return errors.New("invalid fixture effect name")
		}
		file, err := os.OpenFile("fixture-effect-"+effect, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = file.WriteString("executed\n")
		return errors.Join(err, file.Close())
	}
	return nil
}
