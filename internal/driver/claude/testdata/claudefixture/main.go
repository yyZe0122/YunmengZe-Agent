// claudefixture is a local stream-json peer driven by a scenario file in its
// working directory. It uses only the synthetic auth root named in that file.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	version  = "2.1.332"
	secret   = "fixture-protocol-secret-sentinel"
	slowExit = 30 * time.Second
)

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type scenario struct {
	Mode     string
	AuthRoot string
	TaskRule *fixturePermissionRule
}

type event struct {
	Kind, Executable, Cwd, SessionID, Source   string
	PID                                        int
	Args, EnvKeys                              []string
	AuthRoot, Home, UserProfile, Lang          string
	Leaked, WorkspaceOnPath                    bool
	AppendSystemPrompt                         *string         `json:",omitempty"`
	SystemPromptSnapshot                       *bool           `json:",omitempty"`
	UUID, Role, Content, RequestSubtype        string          `json:",omitempty"`
	RuleReceipt                                string          `json:",omitempty"`
	ParentToolUseID                            json.RawMessage `json:",omitempty"`
	ClientComposed                             bool            `json:",omitempty"`
	ResponseID, ResponseSubtype, ResponseError string          `json:",omitempty"`
	Reply                                      json.RawMessage `json:",omitempty"`
	SDKMCPServers                              json.RawMessage `json:",omitempty"`
	MCPNonblocking                             string          `json:",omitempty"`
}

type inputFrame struct {
	Type            string          `json:"type"`
	RequestID       string          `json:"request_id"`
	SessionID       string          `json:"session_id"`
	UUID            string          `json:"uuid"`
	ParentToolUseID json.RawMessage `json:"parent_tool_use_id"`
	ClientComposed  bool            `json:"client_composed"`
	Message         struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"message"`
	Request struct {
		Subtype              string          `json:"subtype"`
		AppendSystemPrompt   *string         `json:"appendSystemPrompt"`
		SystemPromptSnapshot *bool           `json:"systemPromptSnapshot"`
		SDKMCPServers        json.RawMessage `json:"sdkMcpServers"`
		Hooks                map[string][]struct {
			CallbackIDs []string `json:"hookCallbackIds"`
		} `json:"hooks"`
	} `json:"request"`
	Response struct {
		Subtype   string                     `json:"subtype"`
		RequestID string                     `json:"request_id"`
		Response  map[string]json.RawMessage `json:"response"`
		Error     string                     `json:"error"`
	} `json:"response"`
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(17)
	}
}

func run(args []string) error {
	if len(args) == 1 {
		switch args[0] {
		case "--fixture-descendant":
			if err := record(event{Kind: "descendant", PID: os.Getpid()}); err != nil {
				return err
			}
			time.Sleep(slowExit)
			return nil
		case "--fixture-undrained":
			if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
				return err
			}
			return record(event{Kind: "stdin_closed", PID: os.Getpid()})
		}
	}
	var test scenario
	if err := readScenario(&test); err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	pid := os.Getpid()
	probe := len(args) == 1 && args[0] == "--version"
	started := event{
		Kind: "session", PID: pid, Executable: exe, Cwd: cwd, Args: args,
		AuthRoot: os.Getenv("CLAUDE_CONFIG_DIR"), Home: os.Getenv("HOME"),
		UserProfile: os.Getenv("USERPROFILE"), Lang: os.Getenv("LANG"),
		MCPNonblocking: os.Getenv("MCP_CONNECTION_NONBLOCKING"),
	}
	if probe {
		started.Kind = "probe"
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		started.EnvKeys = append(started.EnvKeys, strings.ToUpper(key))
		started.Leaked = started.Leaked || strings.Contains(entry, "fixture-isolation-sentinel-")
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if rel, err := filepath.Rel(cwd, dir); err == nil && rel == "." {
			started.WorkspaceOnPath = true
		}
	}
	if err := record(started); err != nil {
		return err
	}
	if rel, err := filepath.Rel(test.AuthRoot, started.AuthRoot); err != nil || rel != "." {
		return errors.New("fixture requires its synthetic auth root")
	}
	if probe {
		return reportVersion(test.Mode)
	}

	ref, source := sessionArgument(args)
	if !uuid.MatchString(ref) {
		return errors.New("fixture requires a UUID")
	}
	in := bufio.NewReader(os.Stdin)
	init, err := readInput(in)
	if err != nil {
		return err
	}
	hooks := init.Request.Hooks["SessionStart"]
	if init.Type != "control_request" || init.RequestID == "" || init.Request.Subtype != "initialize" ||
		len(hooks) != 1 || len(hooks[0].CallbackIDs) != 1 || hooks[0].CallbackIDs[0] == "" {
		return errors.New("fixture expected initialize with a SessionStart callback")
	}
	taskRegistered, err := checkTaskRegistration(args, init.Request.SDKMCPServers)
	if err != nil {
		return err
	}
	if err := record(event{
		Kind: "initialize", PID: pid, SessionID: ref, Source: source,
		AppendSystemPrompt: init.Request.AppendSystemPrompt, SystemPromptSnapshot: init.Request.SystemPromptSnapshot,
		SDKMCPServers: init.Request.SDKMCPServers,
	}); err != nil {
		return err
	}
	if test.Mode == "stall" {
		return collectInput(in)
	}
	if test.Mode == "stderr-exit" {
		fmt.Fprintln(os.Stderr, strings.Repeat(secret, 12000))
		return errors.New("fixture failed")
	}
	if test.Mode == "malformed" {
		fmt.Fprintln(os.Stdout, `{"type":`+secret)
		return collectInput(in)
	}
	if test.Mode == "truncated" {
		fmt.Fprint(os.Stdout, `{"type":`+secret)
		_ = os.Stdout.Close()
		return collectInput(in)
	}
	if test.Mode == "oversized-line" {
		// Keep stdout open and omit the newline until the host closes stdin.
		if _, err := fmt.Fprint(os.Stdout, secret+strings.Repeat("x", 1<<20)); err != nil {
			return err
		}
		return collectInput(in)
	}
	if test.Mode == "max-line" {
		const pre, post = `{"type":"system","message":"`, "\"}\n"
		padding := (1 << 20) - len(pre) - len(post)
		fmt.Fprint(os.Stdout, pre+strings.Repeat("x", padding)+post)
	}
	if test.Mode == "turn-task-discovery" {
		if err := exchangeMCP(in, "binding-mcp", "initialize", json.RawMessage("9007199254740993"),
			map[string]string{"protocolVersion": "2025-06-18"}); err != nil {
			return err
		}
	}
	if test.Mode == "task-before-binding" {
		if err := sendMCP("early-call", "tools/call", 1, map[string]string{"name": "task"}); err != nil {
			return err
		}
		return collectInput(in)
	}

	reportVersion := version
	replyID, replySubtype := init.RequestID, "success"
	switch test.Mode {
	case "init-version":
		reportVersion = "2.1.331"
	case "init-no-version":
		reportVersion = ""
	case "init-request-id":
		replyID = "stale-request"
	case "init-error":
		replySubtype = "error"
	}
	initReply := map[string]any{
		"type": "control_response", "response": map[string]any{
			"subtype": replySubtype, "request_id": replyID, "error": secret,
			"response": map[string]string{"claude_code_version": reportVersion},
		},
	}
	callbackFirst := test.Mode == "callback-first"
	if !callbackFirst {
		if err := writeFrame(initReply); err != nil {
			return err
		}
	}
	switch test.Mode {
	case "init-error", "init-version", "init-no-version", "init-request-id", "missing-binding":
		return collectInput(in)
	case "early-result":
		if err := writeFrame(map[string]any{"type": "result", "session_id": ref, "result": secret}); err != nil {
			return err
		}
		return collectInput(in)
	case "tool-request":
		if err := writeFrame(map[string]any{
			"type": "control_request", "request_id": "approval",
			"request": map[string]string{"subtype": "can_use_tool", "tool_name": "Bash"},
		}); err != nil {
			return err
		}
		return collectInput(in)
	}

	sessions := filepath.Join(test.AuthRoot, "fixture-sessions")
	path := filepath.Join(sessions, ref)
	if source == "resume" {
		if _, err := os.Stat(path); err != nil {
			if err := record(event{Kind: "unknown_session", PID: pid, SessionID: ref, Source: source}); err != nil {
				return err
			}
			if err := writeFrame(map[string]any{"type": "result", "is_error": true, "errors": []string{secret}}); err != nil {
				return err
			}
			return collectInput(in)
		}
	} else if test.Mode != "transient" {
		if err := os.MkdirAll(sessions, 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(ref), 0o600); err != nil {
			return err
		}
	}

	hookID, hookEvent := "fixture-session-start", "SessionStart"
	callbackID := hooks[0].CallbackIDs[0]
	switch test.Mode {
	case "wrong-cwd":
		cwd = filepath.Dir(cwd)
	case "normalized-cwd":
		cwd += string(filepath.Separator) + "."
	case "wrong-source":
		if source == "startup" {
			source = "resume"
		} else {
			source = "startup"
		}
	case "wrong-uuid":
		ref = "25b8502b-277d-47bb-b26e-20d2f7803bc9"
	case "wrong-hook":
		callbackID, hookEvent = "unregistered", "PreToolUse"
	case "blocked-stdin":
		hookID = strings.Repeat("x", 768<<10)
	case "descendant", "turn-hold", "turn-blocked-stdin":
		if err := startDescendant(exe, true); err != nil {
			return err
		}
	}
	if err := writeFrame(map[string]any{
		"type": "control_request", "request_id": hookID, "request": map[string]any{
			"subtype": "hook_callback", "callback_id": callbackID,
			"input": map[string]string{"hook_event_name": hookEvent, "session_id": ref, "cwd": cwd, "source": source},
		},
	}); err != nil {
		return err
	}
	if test.Mode == "blocked-stdin" {
		// Observe the start of the large acknowledgment, then stop reading.
		if _, err := in.ReadByte(); err != nil {
			return err
		}
		if err := record(event{Kind: "write_blocked", PID: pid}); err != nil {
			return err
		}
		time.Sleep(slowExit)
		return nil
	}
	ack, err := readInput(in)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	if ack.Type != "control_response" || ack.Response.Subtype != "success" || ack.Response.RequestID != hookID ||
		ack.Response.Response == nil || len(ack.Response.Response) != 0 {
		return errors.New("fixture expected an empty SessionStart acknowledgment")
	}
	if err := record(event{Kind: "callback_ack", PID: pid, SessionID: ref, Source: source}); err != nil {
		return err
	}
	if callbackFirst {
		if err := writeFrame(initReply); err != nil {
			return err
		}
	}
	policy, err := readInput(in)
	if err != nil {
		return err
	}
	if policy.Type != "control_request" || policy.Request.Subtype != "list_permission_rules" || policy.RequestID == "" {
		return errors.New("fixture expected a permission rules query")
	}
	if test.Mode == "turn-task-discovery" {
		if err := exchangeMCP(in, "policy-mcp-notification", "notifications/initialized", nil, nil); err != nil {
			return err
		}
		if err := exchangeMCP(in, "policy-mcp-list", "tools/list", "9007199254740993", nil); err != nil {
			return err
		}
	}
	workdir, err := os.Getwd()
	if err != nil {
		return err
	}
	if err := sendPermissionRules(test, workdir, policy.RequestID, taskRegistered); err != nil {
		return err
	}
	if test.Mode == "malformed-after-binding" {
		for {
			_, err := os.Stat("fixture-emit-malformed")
			if err == nil {
				break
			}
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := fmt.Fprintln(os.Stdout, `{"type":`+secret); err != nil {
			return err
		}
		if err := record(event{Kind: "malformed_written", PID: pid}); err != nil {
			return err
		}
	}
	if test.Mode == "turn-task-idle-discovery" {
		if err := exchangeMCP(in, "idle-mcp", "tools/list", 2, nil); err != nil {
			return err
		}
		if err := record(event{Kind: "idle_discovery_done", PID: pid}); err != nil {
			return err
		}
	}
	if test.Mode == "task-before-user" {
		if err := waitSignal("fixture-early-task"); err != nil {
			return err
		}
		if err := sendMCP("early-call", "tools/call", 1, map[string]string{"name": "task"}); err != nil {
			return err
		}
	}
	if strings.HasPrefix(test.Mode, "turn-") {
		return runTurn(in, test.Mode, ref, slices.Contains(args, "--replay-user-messages"), taskRegistered)
	}
	return collectInput(in)
}

func startDescendant(exe string, inheritStdout bool) error {
	child := exec.Command(exe, "--fixture-descendant")
	child.Stderr = os.Stderr
	if inheritStdout {
		child.Stdout = os.Stdout
	}
	if err := child.Start(); err != nil {
		return err
	}
	go func() { _ = child.Wait() }()
	return nil
}

func readScenario(out *scenario) error {
	data, err := os.ReadFile("fixture-scenario.json")
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func reportVersion(mode string) error {
	switch mode {
	case "probe-version":
		fmt.Fprintln(os.Stdout, "2.1.331 (Claude Code)")
	case "probe-malformed":
		fmt.Fprintln(os.Stdout, version+" "+secret)
	case "probe-oversized":
		fmt.Fprintln(os.Stdout, strings.Repeat(secret, 128))
	case "probe-stall":
		time.Sleep(slowExit)
	default:
		fmt.Fprintln(os.Stdout, version+" (Claude Code)")
	}
	return nil
}

func sessionArgument(args []string) (ref, source string) {
	for _, arg := range args {
		if ref, ok := strings.CutPrefix(arg, "--session-id="); ok {
			return ref, "startup"
		}
		if ref, ok := strings.CutPrefix(arg, "--resume="); ok {
			return ref, "resume"
		}
	}
	return "", ""
}

func readInput(in *bufio.Reader) (inputFrame, error) {
	var frame inputFrame
	line, err := in.ReadBytes('\n')
	if err != nil {
		return frame, err
	}
	if err := json.Unmarshal(line, &frame); err != nil {
		return frame, errors.New("invalid input to fixture")
	}
	item := event{Kind: "input:" + frame.Type, PID: os.Getpid(), RequestSubtype: frame.Request.Subtype}
	if frame.Type == "user" {
		item.SessionID, item.UUID = frame.SessionID, frame.UUID
		item.Role, item.Content = frame.Message.Role, frame.Message.Content
		item.ParentToolUseID, item.ClientComposed = frame.ParentToolUseID, frame.ClientComposed
		data, err := os.ReadFile("fixture-rules-receipt")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return frame, err
		}
		item.RuleReceipt = string(data)
	}
	if frame.Type == "control_response" {
		item.ResponseID, item.ResponseSubtype, item.ResponseError = frame.Response.RequestID, frame.Response.Subtype, frame.Response.Error
		if frame.Response.Response != nil {
			item.Reply, _ = json.Marshal(frame.Response.Response)
		}
	}
	if err := record(item); err != nil {
		return frame, err
	}
	return frame, nil
}

func collectInput(in *bufio.Reader) error {
	for {
		if _, err := readInput(in); err != nil {
			if errors.Is(err, io.EOF) {
				return record(event{Kind: "stdin_closed", PID: os.Getpid()})
			}
			return err
		}
	}
}

func writeFrame(frame any) error { return json.NewEncoder(os.Stdout).Encode(frame) }

func record(item event) error {
	file, err := os.OpenFile("fixture-events.jsonl", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(json.NewEncoder(file).Encode(item), file.Close())
}
