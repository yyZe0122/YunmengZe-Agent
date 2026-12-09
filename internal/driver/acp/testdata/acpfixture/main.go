package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	secret  = "acp-fixture-secret-sentinel"
	session = "  agent/会话:+🚀#3  "
	limit   = 1 << 20
)

type scenario struct {
	Init, Bind, Idle string
	InitializeResult json.RawMessage
	SessionResult    json.RawMessage
	Callback         string
	CallbackID       json.RawMessage
	EarlyRef         string
	HistoryModel     json.RawMessage
	HistoryUpdates   []json.RawMessage
	BindingUpdates   []json.RawMessage
	IdleUpdates      []json.RawMessage
	Setter           string
	SetNotice        json.RawMessage
	SetResult        json.RawMessage
	Turn, Rules      string
	Updates, Tail    []json.RawMessage
	AfterTurn        []json.RawMessage
	PromptResult     json.RawMessage
	PermissionSteps  []permissionStep
}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
}

type object = map[string]any

type peer struct {
	scenario
	in *bufio.Scanner
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "hold-pipes" {
		time.Sleep(time.Minute)
		return
	}
	if err := run(); err != nil {
		_ = record("fixture-error", object{"Detail": err.Error()})
		os.Exit(1)
	}
}

func run() error {
	data, err := os.ReadFile("scenario.json")
	if err != nil {
		return err
	}
	f := &peer{in: bufio.NewScanner(os.Stdin)}
	f.in.Buffer(make([]byte, 4096), 2*limit)
	if err := json.Unmarshal(data, &f.scenario); err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if err := record("start", object{"Cwd": cwd}); err != nil {
		return err
	}
	if f.Init == "no-stdin" {
		time.Sleep(time.Minute)
		return nil
	}
	if f.Init == "read-until-eof" {
		return f.collect()
	}
	init, err := f.read()
	if err != nil {
		return err
	}
	switch f.Init {
	case "stall":
		return f.collect()
	case "auth":
		if err := rpcFailure(init.ID, -32000); err != nil {
			return err
		}
		return f.collect()
	case "auth-exit":
		return rpcFailure(init.ID, -32000)
	case "refused":
		if err := rpcFailure(init.ID, -32603); err != nil {
			return err
		}
		return f.collect()
	case "callback":
		return f.callback(init.ID)
	case "blocked-stdin":
		if err := write(object{"method": "fs/read_text_file", "id": strings.Repeat("x", limit/2), "params": object{}}); err != nil {
			return err
		}
		if err := record("callback-written", nil); err != nil {
			return err
		}
		time.Sleep(time.Minute)
		return nil
	case "wrong-ids", "only-wrong-id":
		if err := rpcFailure(json.RawMessage(strconv.Quote(string(init.ID))), -32000); err != nil {
			return err
		}
		if err := result(json.RawMessage(`0`), object{"sessionId": "unsolicited"}); err != nil {
			return err
		}
		if f.Init == "only-wrong-id" {
			return f.collect()
		}
	case "exact-line", "oversize":
		size := limit
		if f.Init == "oversize" {
			size++
		}
		prefix := `{"jsonrpc":"2.0","method":"_fixture","params":{"secret":"` + secret
		suffix := "\"}}\r\n"
		if _, err := io.WriteString(os.Stdout, prefix+strings.Repeat("x", size-len(prefix)-len(suffix))+suffix); err != nil {
			return err
		}
		if f.Init == "oversize" {
			return f.collect()
		}
	case "malformed", "truncated", "invalid-utf8", "wrong-jsonrpc":
		var raw string
		switch f.Init {
		case "malformed":
			raw = `{"jsonrpc":"2.0","method":"` + secret + "\n"
		case "truncated":
			raw = `{"jsonrpc":"2.0","method":"` + secret
		case "invalid-utf8":
			raw = `{"jsonrpc":"2.0","method":"` + secret + "\xff\"}\n"
		case "wrong-jsonrpc":
			raw = `{"jsonrpc":"1.0","method":"` + secret + "\"}\n"
		}
		if _, err := io.WriteString(os.Stdout, raw); err != nil {
			return err
		}
		if f.Init == "truncated" {
			_ = os.Stdout.Close()
		}
		return f.collect()
	case "stderr-exit":
		if err := writeStderr(); err != nil {
			return err
		}
		os.Exit(7)
	}
	var handshake any = object{
		"protocolVersion": 1, "agentCapabilities": object{"sessionCapabilities": object{"resume": object{}}},
	}
	if f.InitializeResult != nil {
		handshake = f.InitializeResult
	}
	if err := result(init.ID, handshake); err != nil {
		return err
	}
	if f.Init == "wrong-ids" {
		previous, err := strconv.ParseInt(string(init.ID), 10, 64)
		if err != nil {
			return err
		}
		// Queue both frames together so the second can reach the reader even
		// while it is handing off the notification on a zero-buffer pipe.
		notice := `{"jsonrpc":"2.0","method":"_fixture_notification"}`
		early := `{"jsonrpc":"2.0","id":` + strconv.FormatInt(previous+1, 10) + `,"result":{"sessionId":"early"}}`
		if _, err := io.WriteString(os.Stdout, notice+"\n"+early+"\n"); err != nil {
			return err
		}
	}
	bind, err := f.read()
	if err == io.EOF {
		return record("stdin-eof", nil)
	}
	if err != nil {
		return err
	}
	var params struct{ SessionID string }
	if err := json.Unmarshal(bind.Params, &params); err != nil {
		return err
	}
	switch f.Bind {
	case "stall":
		return f.collect()
	case "unknown", "auth":
		code := -32002
		if f.Bind == "auth" {
			code = -32000
		}
		if err := rpcFailure(bind.ID, code); err != nil {
			return err
		}
		return f.collect()
	case "eof":
		_ = os.Stdout.Close()
		return f.collect()
	case "root-exit":
		if err := startDescendant(true); err != nil {
			return err
		}
		return waitGate()
	case "history", "history-crossed", "history-callback", "history-duplicate":
		if err := history(params.SessionID); err != nil {
			return err
		}
		if f.Bind == "history-duplicate" {
			duplicate := json.RawMessage(`{"sessionUpdate":"usage_update","sessionUpdate":"agent_message_chunk","text":"` + secret + `"}`)
			if err := write(object{"method": "session/update", "params": object{"sessionId": params.SessionID, "update": duplicate}}); err != nil {
				return err
			}
		}
		if f.Bind == "history-crossed" {
			if err := update("other/agent/session", object{"sessionUpdate": "usage_update", "used": 99, "size": 100}); err != nil {
				return err
			}
			return f.collect()
		}
		if f.Bind == "history-callback" {
			return f.callback(bind.ID)
		}
	}
	if f.HistoryModel != nil {
		if err := modelUpdate(params.SessionID, f.HistoryModel); err != nil {
			return err
		}
	}
	if err := sendUpdates(params.SessionID, f.HistoryUpdates); err != nil {
		return err
	}
	if f.EarlyRef != "" {
		if err := update(f.EarlyRef, object{"sessionUpdate": "available_commands_update", "availableCommands": []object{}}); err != nil {
			return err
		}
	}
	res := any(object{})
	if bind.Method == "session/new" {
		res = object{"sessionId": session}
		params.SessionID = session
	}
	if f.SessionResult != nil {
		res = f.SessionResult
		var resultParams struct{ SessionID string }
		if json.Unmarshal(f.SessionResult, &resultParams) == nil && resultParams.SessionID != "" {
			params.SessionID = resultParams.SessionID
		}
	}
	if f.Rules != "" {
		if err := f.applyRules(bind); err != nil {
			return err
		}
	}
	if err := sendUpdates(params.SessionID, f.BindingUpdates); err != nil {
		return err
	}
	if err := result(bind.ID, res); err != nil {
		return err
	}
	switch f.Idle {
	case "descendant":
		if err := startDescendant(true); err != nil {
			return err
		}
	case "root-exit":
		if err := startDescendant(true); err != nil {
			return err
		}
		return waitGate()
	case "eof":
		if err := startDescendant(false); err != nil {
			return err
		}
		if err := waitGate(); err != nil {
			return err
		}
		_ = os.Stdout.Close()
		time.Sleep(time.Minute)
		return nil
	case "malformed", "wrong-session", "callback", "stderr-eof":
		if err := waitGate(); err != nil {
			return err
		}
		switch f.Idle {
		case "malformed":
			if _, err := io.WriteString(os.Stdout, `{"jsonrpc":"2.0","method":"`+secret+"\n"); err != nil {
				return err
			}
		case "wrong-session":
			if err := update(secret, object{"sessionUpdate": "usage_update", "used": 99, "size": 100}); err != nil {
				return err
			}
		case "callback":
			return f.callback(bind.ID)
		case "stderr-eof":
			if err := writeStderr(); err != nil {
				return err
			}
			_ = os.Stdout.Close()
		}
	}
	if f.IdleUpdates != nil {
		if err := sendUpdates(params.SessionID, f.IdleUpdates); err != nil {
			return err
		}
		if err := record("idle-written", nil); err != nil {
			return err
		}
	}
	if f.Turn != "" {
		return f.runTurn(params.SessionID)
	}
	return f.collect()
}

func writeStderr() error {
	chunk := strings.Repeat(secret, 500)
	for range 256 {
		if _, err := io.WriteString(os.Stderr, chunk); err != nil {
			return err
		}
	}
	return record("stderr-written", nil)
}

func history(ref string) error {
	// More than one full frame of history, emitted in several small batches.
	for range 50 {
		updates := []object{
			{"sessionUpdate": "user_message_chunk", "content": object{"type": "text", "text": strings.Repeat(secret, 900)}},
			{"sessionUpdate": "tool_call", "toolCallId": "tool-1", "title": "historical tool call", "status": "completed"},
			{"sessionUpdate": "usage_update", "used": 42, "size": 100, "cost": object{"amount": 2.50, "currency": "USD"}},
		}
		for _, u := range updates {
			if err := update(ref, u); err != nil {
				return err
			}
		}
	}
	if err := update(ref, object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": secret}}); err != nil {
		return err
	}
	return record("history-written", nil)
}

func (f *peer) callback(id json.RawMessage) error {
	if f.CallbackID != nil {
		id = f.CallbackID
	}
	// The notification has no ID. The following request is the only one
	// entitled to a response, even if its ID equals a host request's ID.
	if err := write(object{"method": "_fixture_notification", "params": object{"text": secret}}); err != nil {
		return err
	}
	if err := write(object{"method": f.Callback, "id": id, "params": object{"path": secret}}); err != nil {
		return err
	}
	return f.collect()
}

func update(ref string, u object) error {
	return write(object{"method": "session/update", "params": object{"sessionId": ref, "update": u}})
}

func result(id json.RawMessage, result any) error {
	return write(object{"id": id, "result": result})
}

func rpcFailure(id json.RawMessage, code int) error {
	return write(object{"id": id, "error": object{"code": code, "message": "Sign in with " + secret, "data": object{"secret": secret}}})
}

func write(m object) error {
	m["jsonrpc"] = "2.0"
	return json.NewEncoder(os.Stdout).Encode(m)
}

func (f *peer) read() (message, error) {
	var m message
	if !f.in.Scan() {
		if err := f.in.Err(); err != nil {
			return m, err
		}
		return m, io.EOF
	}
	if err := json.Unmarshal(f.in.Bytes(), &m); err != nil {
		return m, err
	}
	return m, record("recv", object{"Message": m})
}

func (f *peer) collect() error {
	for {
		if _, err := f.read(); err != nil {
			if err == io.EOF {
				return record("stdin-eof", nil)
			}
			return err
		}
	}
}

func waitGate() error {
	for {
		if _, err := os.Stat("exit-gate"); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func startDescendant(inheritStdout bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	child := exec.Command(exe, "hold-pipes")
	child.Stderr = os.Stderr
	if inheritStdout {
		child.Stdout = os.Stdout
	}
	if err := child.Start(); err != nil {
		return err
	}
	go func() { _ = child.Wait() }()
	return record("descendant", object{"Child": child.Process.Pid})
}

func record(kind string, fields object) error {
	if fields == nil {
		fields = object{}
	}
	fields["Kind"], fields["PID"] = kind, os.Getpid()
	log, err := os.OpenFile("events.jsonl", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	return json.NewEncoder(log).Encode(fields)
}
