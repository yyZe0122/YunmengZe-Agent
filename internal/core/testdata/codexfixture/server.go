package codexfixture

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/version"
)

const (
	Name              = "starscode-codex-fixture"
	Thread            = "019c0000-0000-7000-8000-000000000001"
	AltThread         = "019c0000-0000-7000-8000-000000000002"
	fakeCodexTurn     = "019c0000-0000-7000-8000-000000000003"
	fakeCodexTurnNext = "019c0000-0000-7000-8000-000000000004"
	StderrSentinel    = "FIXTURE_STDERR_MUST_NOT_LEAK"
	RPCSentinel       = "FIXTURE_RAW_RPC_MUST_NOT_LEAK"
	ImageSentinel     = "C:/FIXTURE_IMAGE_PATH_MUST_NOT_LEAK/image.png"
	ConfigFile        = ".codex-fixture.json"
	TraceFile         = ".codex-fixture-trace"
)

type Scenario struct {
	Config            string
	Behavior          string
	Child             string
	UsageReplay       string
	HostTurns         map[string]HostTurn
	RecordTurnHistory bool
	ReuseThread       string
}

type Record struct {
	Method       string
	Instance     string
	Model        string
	Thread       string
	Hash         string
	Text         string
	ID           string
	DynamicTools string `json:",omitempty"`
	WireBytes    int    `json:",omitempty"`
}

func Run(exe string, args []string) error {
	if len(args) == 2 && (args[0] == "--fixture-descendant" || args[0] == "--fixture-grandchild") {
		if args[0] == "--fixture-descendant" {
			child := exec.Command(exe, "--fixture-grandchild", args[1])
			child.Stdout, child.Stderr = os.Stdout, os.Stderr
			if err := child.Start(); err != nil {
				return err
			}
			go func() { _ = child.Wait() }()
		}
		return fakeCodexHoldConnection(args[1])
	}
	data, err := os.ReadFile(ConfigFile)
	if err != nil {
		return err
	}
	var setup Scenario
	if err := json.Unmarshal(data, &setup); err != nil {
		return err
	}
	home := os.Getenv("CODEX_HOME")
	instance := filepath.Base(home)
	auth := filepath.Join(setup.Config, "platform", "v2", "auth", "codex", instance)
	if home != auth || os.Getenv("HOME") != auth || (instance != "work" && instance != "alt") ||
		os.Getenv("OPENAI_API_KEY") != "" || os.Getenv("STARSCODE_FIXTURE_SECRET") != "" {
		return errors.New("fixture received an invalid isolated environment")
	}
	record := func(method string) error {
		return AppendRecord(TraceFile, Record{Method: method, Instance: instance})
	}
	if slices.Equal(args, []string{"--version"}) {
		if err := record("version"); err != nil {
			return err
		}
		if setup.Behavior == "hang-version" {
			_, err := io.Copy(io.Discard, os.Stdin)
			return errors.Join(err, record("version-eof"))
		}
		if setup.Behavior == "stuck-version" {
			return fakeCodexHoldConnection(setup.Child)
		}
		version := "codex-cli 0.171.0"
		if setup.Behavior == "unknown-version" {
			version = "codex-cli 0.171.1"
		}
		fmt.Fprintln(os.Stdout, version)
		return nil
	}
	wantArgs := []string{"-c", `cli_auth_credentials_store="file"`, "-c", `mcp_oauth_credentials_store="file"`,
		"-c", "project_doc_max_bytes=0", "-c", "agents.enabled=false", "-c", "features.multi_agent_v2=false",
		"-c", "features.tool_call_mcp_elicitation=true", "-c", "features.default_mode_request_user_input=true",
		"-c", "sandbox_workspace_write.network_access=false", "-c", "sandbox_workspace_write.writable_roots=[]",
		"-c", "sandbox_workspace_write.exclude_tmpdir_env_var=true", "-c", "sandbox_workspace_write.exclude_slash_tmp=true",
		"app-server", "--listen", "stdio://", "--strict-config"}
	if !slices.Equal(args, wantArgs) {
		return errors.New("app-server argv mismatch")
	}
	if err := record("launch"); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(os.Stderr, strings.Repeat(StderrSentinel, 4000))
	if setup.Child != "" {
		descendant := exec.Command(exe, "--fixture-descendant", setup.Child)
		descendant.Stdout, descendant.Stderr = os.Stdout, os.Stderr
		if err := descendant.Start(); err != nil {
			return err
		}
		go func() { _ = descendant.Wait() }()
	}
	f := fakeCodexServer{
		setup: setup, home: home, instance: instance, ref: Thread, turnID: fakeCodexTurn,
		input: bufio.NewReaderSize(os.Stdin, 4096), output: json.NewEncoder(os.Stdout),
	}
	if instance == "alt" {
		f.ref = AltThread
	}
	return f.serve()
}

func fakeCodexHoldConnection(address string) error {
	conn, err := net.Dial("tcp", address)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ready\n")); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, conn)
	return err
}

func AppendRecord(path string, entry Record) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(json.NewEncoder(file).Encode(entry), file.Close())
}

type fakeCodexRPC struct {
	Method    string          `json:"method"`
	ID        json.RawMessage `json:"id"`
	Params    json.RawMessage `json:"params"`
	Result    json.RawMessage `json:"result"`
	Error     json.RawMessage `json:"error"`
	JSONRPC   json.RawMessage `json:"jsonrpc"`
	wireBytes int
}

type fakeCodexServer struct {
	setup               Scenario
	home, instance, ref string
	turnID              string
	input               *bufio.Reader
	output              *json.Encoder
	asyncRequest        *fixtureRequest
	taskRegistered      bool
	hostTurn            bool
}

func (f *fakeCodexServer) receive() (fakeCodexRPC, error) {
	line, err := f.input.ReadBytes('\n')
	if err != nil {
		return fakeCodexRPC{}, err
	}
	var msg fakeCodexRPC
	if err := json.Unmarshal(line, &msg); err != nil || msg.JSONRPC != nil {
		return msg, errors.New("fixture expected one JSONL message with no jsonrpc field")
	}
	msg.wireBytes = len(line)
	return msg, nil
}

func (f *fakeCodexServer) record(entry Record) error {
	entry.Instance = f.instance
	return AppendRecord(TraceFile, entry)
}

func (f *fakeCodexServer) reply(msg fakeCodexRPC, result any) error {
	return f.output.Encode(map[string]any{"id": msg.ID, "result": result})
}

func (f *fakeCodexServer) reject(msg fakeCodexRPC) error {
	return f.output.Encode(map[string]any{"id": msg.ID, "error": map[string]any{"code": -32000, "message": RPCSentinel}})
}

func (f *fakeCodexServer) announce(method string, extra map[string]any) error {
	if _, ok := extra["threadId"]; !ok {
		extra["threadId"] = f.ref
	}
	if _, ok := extra["turn"]; !ok {
		if _, ok := extra["turnId"]; !ok {
			extra["turnId"] = f.turnID
		}
	}
	return f.output.Encode(map[string]any{"method": method, "params": extra})
}

func (f *fakeCodexServer) serve() error {
	var initialized bool
	for {
		msg, err := f.receive()
		if err == io.EOF {
			if err := f.record(Record{Method: "eof"}); err != nil {
				return err
			}
			if f.setup.Behavior == "approval-hold-exit" {
				return fakeCodexAwaitFile(".allow-approval-exit")
			}
			return nil
		}
		if err != nil {
			return err
		}
		if msg.Method == "" && f.asyncRequest != nil {
			if err := f.recordInteractionReply(*f.asyncRequest, msg); err != nil {
				return err
			}
			f.asyncRequest = nil
			if err := f.terminal("completed"); err != nil {
				return err
			}
			continue
		}
		if msg.Method == "" && f.hostTurn {
			return errors.Join(errors.New("unexpected task server response"), f.record(Record{Method: "unexpected-task-reply", ID: string(msg.ID)}))
		}
		var params struct {
			Thread       string                        `json:"threadId"`
			Turn         string                        `json:"turnId"`
			Model        string                        `json:"model"`
			Exclude      bool                          `json:"excludeTurns"`
			Cwd          string                        `json:"cwd"`
			Sandbox      string                        `json:"sandbox"`
			Approval     string                        `json:"approvalPolicy"`
			Reviewer     string                        `json:"approvalsReviewer"`
			DynamicTools json.RawMessage               `json:"dynamicTools"`
			Input        []struct{ Type, Text string } `json:"input"`
			Items        []struct {
				Role    string                        `json:"role"`
				Type    string                        `json:"type"`
				Content []struct{ Type, Text string } `json:"content"`
			} `json:"items"`
		}
		if msg.Params != nil && json.Unmarshal(msg.Params, &params) != nil {
			return errors.New("invalid fixture RPC parameters")
		}
		entry := Record{Method: msg.Method, Thread: params.Thread, Model: params.Model, DynamicTools: string(params.DynamicTools)}
		if msg.Method == "turn/start" {
			if len(params.Input) != 1 || params.Input[0].Type != "text" {
				return errors.New("fixture expected one text turn input")
			}
			entry.Text = params.Input[0].Text
			entry.WireBytes = msg.wireBytes
		}
		if err := f.record(entry); err != nil {
			return err
		}
		switch msg.Method {
		case "initialize":
			if err := f.initialize(msg); err != nil {
				return err
			}
		case "initialized":
			if msg.ID != nil {
				return errors.New("initialized must be a notification")
			}
			initialized = true
		case "config/read":
			cwd, _ := os.Getwd()
			if !initialized || params.Cwd != cwd {
				return errors.New("config/read preceded initialized or used another workspace")
			}
			features := map[string]any{"multi_agent_v2": false, "tool_call_mcp_elicitation": true, "default_mode_request_user_input": true}
			switch f.setup.Behavior {
			case "no-mcp-elicitation":
				delete(features, "tool_call_mcp_elicitation")
			case "no-user-input":
				delete(features, "default_mode_request_user_input")
			case "explicit-workspace-root":
				features["unrelated_settings"] = map[string]string{"setting": "value"}
			}
			if err := f.reply(msg, map[string]any{"config": map[string]any{
				"cli_auth_credentials_store": "file", "mcp_oauth_credentials_store": "file",
				"project_doc_max_bytes": 0, "agents": map[string]bool{"enabled": f.setup.Behavior == "bad-config"},
				"features": features,
			}}); err != nil {
				return err
			}
		case "configRequirements/read":
			if err := f.reply(msg, map[string]any{"requirements": f.requirements()}); err != nil {
				return err
			}
		case "thread/start":
			cwd, _ := os.Getwd()
			if params.Cwd != cwd || params.Sandbox != "workspace-write" ||
				params.Approval != "untrusted" || params.Reviewer != "user" || params.Model == "" {
				return errors.New("invalid thread/start policy")
			}
			if f.setup.Behavior == "request-during-bind" {
				return f.demandApproval("fixture/unknown", json.RawMessage(`"during-bind"`))
			}
			if f.setup.ReuseThread != "" {
				f.ref = f.setup.ReuseThread
				if err := f.bind(msg, params.Model); err != nil {
					return err
				}
				continue
			}
			if f.setup.HostTurns != nil {
				f.ref = newFixtureThread()
			}
			if err := f.setTaskRegistration(params.DynamicTools); err != nil {
				return err
			}
			if err := os.WriteFile(f.threadPath()+".tools", params.DynamicTools, 0o600); err != nil {
				return err
			}
			if err := os.WriteFile(f.threadPath(), []byte(params.Model), 0o600); err != nil {
				return err
			}
			if err := f.bind(msg, params.Model); err != nil {
				return err
			}
		case "thread/resume":
			if f.setup.HostTurns != nil && len(params.Thread) == 36 && filepath.Base(params.Thread) == params.Thread {
				f.ref = params.Thread
			}
			if params.Thread != f.ref || !params.Exclude || params.Model != "" || params.Cwd != "" || params.DynamicTools != nil ||
				params.Sandbox != "workspace-write" || params.Approval != "untrusted" || params.Reviewer != "user" {
				return errors.New("invalid thread/resume binding")
			}
			model, err := os.ReadFile(f.threadPath())
			if err != nil {
				if err := f.reject(msg); err != nil {
					return err
				}
				continue
			}
			tools, err := os.ReadFile(f.threadPath() + ".tools")
			if err != nil {
				return err
			}
			if err := f.setTaskRegistration(tools); err != nil {
				return err
			}
			if f.setup.UsageReplay == "before-response" {
				if err := f.replayUsage(); err != nil {
					return err
				}
			}
			if err := f.bind(msg, string(model)); err != nil {
				return err
			}
			if f.setup.UsageReplay == "after-response" {
				if err := f.replayUsage(); err != nil {
					return err
				}
			}
			f.turnID = fakeCodexTurnNext
		case "thread/inject_items":
			if params.Thread != f.ref || len(params.Items) != 1 || params.Items[0].Role != "developer" || params.Items[0].Type != "message" {
				return errors.New("expected one developer item on the bound thread")
			}
			content := params.Items[0].Content
			if len(content) < 1 || len(content) > 2 || content[0].Type != "input_text" || !strings.Contains(content[0].Text, "following turn") ||
				(len(content) == 1 && !strings.Contains(content[0].Text, "clear all previous")) ||
				(len(content) == 2 && (content[1].Type != "input_text" || !strings.Contains(content[0].Text, "supersede all previous"))) {
				return errors.New("invalid turn-only developer input")
			}
			row := Record{Method: "inject", Thread: f.ref}
			if len(content) == 2 {
				row.Text = content[1].Text
				row.Hash = fmt.Sprintf("%x", sha256.Sum256([]byte(row.Text)))
			}
			if err := f.record(row); err != nil {
				return err
			}
			switch f.setup.Behavior {
			case "request-during-rules":
				return f.demandApproval("fixture/unknown", json.RawMessage(`"during-rules"`))
			case "inject-error":
				if err := f.reject(msg); err != nil {
					return err
				}
				continue
			case "inject-lost":
				return nil
			case "inject-malformed":
				if err := f.reply(msg, map[string]any{"unexpected": RPCSentinel}); err != nil {
					return err
				}
				continue
			case "gate-rules":
				if err := fakeCodexAwaitFile(".allow-inject"); err != nil {
					return err
				}
			}
			if err := f.record(Record{Method: "inject-ack"}); err != nil {
				return err
			}
			if err := f.reply(msg, map[string]any{}); err != nil {
				return err
			}
			if f.setup.Behavior == "blocked-input" {
				var prefix [64]byte
				if _, err := io.ReadFull(f.input, prefix[:]); err != nil {
					return err
				}
				if !bytes.Contains(prefix[:], []byte(`"method":"turn/start"`)) {
					return errors.New("fixture did not receive the start of turn/start")
				}
				if err := f.record(Record{Method: "turn-start-prefix"}); err != nil {
					return err
				}
				// Leave the rest of the 900 KiB write blocked on the pipe.
				time.Sleep(time.Minute)
				return errors.New("fixture was not reclaimed with its stdin blocked")
			}
		case "turn/start":
			if params.Thread != f.ref {
				return errors.New("turn started on another thread")
			}
			if f.setup.RecordTurnHistory {
				if err := AppendRecord(f.threadPath()+".history", entry); err != nil {
					return err
				}
			}
			if err := f.startTurn(msg, params.Input[0].Text); err != nil {
				return err
			}
		case "turn/interrupt":
			if params.Thread != f.ref || params.Turn != f.turnID {
				return errors.New("interrupt did not name the active turn")
			}
			// Deliberately omit the ACK. Shutdown must close stdin next.
		default:
			return fmt.Errorf("unexpected fixture method %s", msg.Method)
		}
	}
}

func newFixtureThread() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func (f *fakeCodexServer) threadPath() string {
	name := ".fixture-thread"
	if f.setup.HostTurns != nil {
		name += "-" + f.ref
	}
	return filepath.Join(f.home, name)
}

func (f *fakeCodexServer) requirements() any {
	const granular = `{"granular":{"sandbox_approval":true,"rules":false,"skill_approval":false,"request_permissions":true,"mcp_elicitations":false}}`
	switch f.setup.Behavior {
	case "bad-requirements":
		return json.RawMessage(`{"featureRequirements":{"multi_agent_v2":true}}`)
	case "approval-list-mixed":
		return json.RawMessage(`{"allowedApprovalPolicies":["untrusted",` + granular + `]}`)
	case "approval-list-empty":
		return json.RawMessage(`{"allowedApprovalPolicies":[]}`)
	case "approval-list-granular":
		return json.RawMessage(`{"allowedApprovalPolicies":[` + granular + `]}`)
	case "approval-list-other":
		return json.RawMessage(`{"allowedApprovalPolicies":["on-request","never"]}`)
	case "approval-list-malformed":
		return json.RawMessage(`{"allowedApprovalPolicies":["untrusted",{"granular":{"sandbox_approval":true}}]}`)
	}
	return nil
}

func (f *fakeCodexServer) initialize(msg fakeCodexRPC) error {
	var params struct {
		ClientInfo struct {
			Name, Title, Version string
		}
		Capabilities struct {
			ExperimentalAPI       *bool
			RequiredHumanApproval json.RawMessage
		}
	}
	if json.Unmarshal(msg.Params, &params) != nil || params.ClientInfo.Name != "starscode" || params.ClientInfo.Title != "StarsCode" ||
		params.ClientInfo.Version != version.Version || params.Capabilities.ExperimentalAPI == nil || !*params.Capabilities.ExperimentalAPI ||
		params.Capabilities.RequiredHumanApproval != nil {
		return errors.New("invalid StarsCode identity or capabilities")
	}
	version, home := "0.171.0", f.home
	switch f.setup.Behavior {
	case "request-during-initialize":
		return f.demandApproval("fixture/unknown", json.RawMessage(`"during-initialize"`))
	case "hang-init":
		return nil
	case "bad-handshake-version":
		version = "0.171.1"
	case "bad-handshake-home":
		home = filepath.Dir(f.home)
	}
	return f.reply(msg, map[string]string{"codexHome": home, "userAgent": "starscode/" + version + " (fixture)"})
}

func (f *fakeCodexServer) bind(msg fakeCodexRPC, model string) error {
	cwd, _ := os.Getwd()
	ref, state := f.ref, "idle"
	parent := ""
	sandbox, reviewer := "workspaceWrite", "user"
	roots := []string{}
	network, excludeTmp := false, true
	switch f.setup.Behavior {
	case "busy":
		state = "active"
	case "wrong-id":
		if msg.Method == "thread/resume" {
			ref = AltThread
		}
	case "official-child":
		parent = AltThread
	case "wrong-model":
		model = "vendor/changed-model"
	case "wrong-cwd":
		cwd = filepath.Dir(cwd)
	case "wrong-policy":
		sandbox, reviewer = "dangerFullAccess", "autoReview"
	case "wide-network":
		network = true
	case "wide-roots":
		roots = []string{cwd, filepath.Dir(cwd)}
	case "wrong-root":
		roots = []string{filepath.Dir(cwd)}
	case "explicit-workspace-root":
		roots = []string{cwd}
	case "wide-tmp":
		excludeTmp = false
	}
	return f.reply(msg, map[string]any{
		"thread": map[string]any{"id": ref, "status": map[string]string{"type": state}, "cwd": cwd, "model": model, "ephemeral": false, "parentThreadId": parent},
		"cwd":    cwd, "model": model, "approvalPolicy": "untrusted", "approvalsReviewer": reviewer,
		"sandbox": map[string]any{"type": sandbox, "networkAccess": network, "writableRoots": roots,
			"excludeTmpdirEnvVar": excludeTmp, "excludeSlashTmp": true},
	})
}

func (f *fakeCodexServer) startTurn(msg fakeCodexRPC, input string) error {
	switch f.setup.Behavior {
	case "no-turn-id":
		return nil
	case "early-turn-id":
		if err := f.announce("turn/started", map[string]any{"turn": map[string]string{"id": f.turnID, "status": "inProgress"}}); err != nil {
			return err
		}
		// Transfer more than the pipe buffer. The client must receive the
		// start notification before the fixture advertises this barrier.
		padding := strings.Repeat(" ", 128<<10)
		for range 8 {
			if err := f.announce("fixture/barrier", map[string]any{"padding": padding}); err != nil {
				return err
			}
		}
		return f.record(Record{Method: "early-turn-id"})
	case "early-approval", "early-valid", "early-overflow", "early-overflow-count":
		return f.earlyInteractions(msg)
	case "handoff-lost-ack":
		if err := f.announce("turn/started", map[string]any{"turn": map[string]string{"id": f.turnID, "status": "inProgress"}}); err != nil {
			return err
		}
		return os.Stdout.Close()
	case "handoff-early-output", "handoff-early-mismatch":
		id := f.turnID
		if f.setup.Behavior == "handoff-early-mismatch" {
			id = "unrelated-turn"
		}
		if err := f.announce("item/agentMessage/delta", map[string]any{"turnId": id, "itemId": "handoff-result", "delta": "early reply"}); err != nil {
			return err
		}
	case "events":
		if err := fakeCodexAwaitFile(".allow-events"); err != nil {
			return err
		}
		if err := f.announce("item/agentMessage/delta", map[string]any{"itemId": "answer", "delta": "开头"}); err != nil {
			return err
		}
		if err := f.announce("item/agentMessage/delta", map[string]any{"threadId": AltThread, "itemId": "answer", "delta": RPCSentinel}); err != nil {
			return err
		}
	}
	if err := f.reply(msg, map[string]any{"turn": map[string]string{"id": f.turnID, "status": "inProgress"}}); err != nil {
		return err
	}
	if turn, ok := f.setup.HostTurns[input]; ok {
		f.hostTurn = true
		return f.runHostTurn(turn)
	}
	switch f.setup.Behavior {
	case "hold":
		return f.announce("item/agentMessage/delta", map[string]any{"itemId": "ready", "delta": "ready"})
	case "gate-rules":
		if err := fakeCodexAwaitFile(".allow-completion"); err != nil {
			return err
		}
	case "command-approval", "approval-hold-exit":
		return f.demandApproval("item/commandExecution/requestApproval", msg.ID)
	case "file-approval":
		return f.demandApproval("item/fileChange/requestApproval", msg.ID)
	case "permissions-approval":
		return f.demandApproval("item/permissions/requestApproval", msg.ID)
	case "unknown-request":
		return f.demandApproval("fixture/unknown", json.RawMessage(`"server-1"`))
	case "interrupted":
		return f.terminal("interrupted")
	case "failed":
		return f.terminal("failed")
	case "eof":
		os.Exit(0)
	case "overlong":
		_, err := os.Stdout.Write(bytes.Repeat([]byte{'q'}, (1<<20)+32))
		return err
	case "events":
		if err := f.events(); err != nil {
			return err
		}
	case "retry":
		if err := f.announce("error", map[string]any{"willRetry": true, "error": map[string]string{"message": RPCSentinel}}); err != nil {
			return err
		}
		if err := f.announce("item/completed", map[string]any{"item": map[string]string{"type": "agentMessage", "id": "after", "text": "retried"}}); err != nil {
			return err
		}
	}
	if handled, err := f.interactionScenario(); handled {
		return err
	}
	return f.terminal("completed")
}

func (f *fakeCodexServer) terminal(state string) error {
	return f.announce("turn/completed", map[string]any{"turn": map[string]any{
		"id": f.turnID, "status": state, "error": RPCSentinel,
	}})
}

func (f *fakeCodexServer) demandApproval(method string, id json.RawMessage) error {
	req := fixtureRequest{method: method, id: string(id), params: map[string]any{
		"itemId": "unbound", "availableDecisions": []string{"accept", "decline"}, "private": RPCSentinel,
	}}
	if err := f.sendInteraction(req); err != nil {
		return err
	}
	return f.collectInteractions(req)
}

func Text() string { return "开头" + strings.Repeat("\x01<>&\"\n\\中文🙂\u2028", 8500) }

type fakeCodexTokens struct{ input, cached, write, output int }

func (a fakeCodexTokens) add(b fakeCodexTokens) fakeCodexTokens {
	return fakeCodexTokens{a.input + b.input, a.cached + b.cached, a.write + b.write, a.output + b.output}
}

func (u fakeCodexTokens) wire() map[string]int {
	return map[string]int{
		"inputTokens": u.input, "cachedInputTokens": u.cached, "cacheWriteInputTokens": u.write,
		"outputTokens": u.output, "totalTokens": u.input + u.output, "reasoningOutputTokens": 0,
	}
}

var fakeCodexFirstUsage = [2]fakeCodexTokens{{10, 2, 1, 3}, {12, 2, 1, 3}}

func (f *fakeCodexServer) historicalUsage() (total, last fakeCodexTokens) {
	total, last = fakeCodexFirstUsage[0].add(fakeCodexFirstUsage[1]), fakeCodexFirstUsage[1]
	if f.setup.UsageReplay != "" {
		last = fakeCodexTokens{9, 3, 1, 4}
		total = total.add(last)
	}
	return total, last
}

func (f *fakeCodexServer) replayUsage() error {
	total, last := f.historicalUsage()
	return f.announce("thread/tokenUsage/updated", map[string]any{
		"turnId": fakeCodexTurn, "tokenUsage": map[string]any{"total": total.wire(), "last": last.wire()},
	})
}

func (f *fakeCodexServer) events() error {
	full := Text()
	side := "outline"
	previous := "previous-turn"
	samples := fakeCodexFirstUsage
	var total fakeCodexTokens
	if f.turnID == fakeCodexTurnNext {
		previous = fakeCodexTurn
		samples = [2]fakeCodexTokens{{17, 4, 2, 5}, {7, 1, 1, 2}}
		history, last := f.historicalUsage()
		total = history
		// A rate limit update can replay history under the new turn ID.
		if err := f.announce("thread/tokenUsage/updated", map[string]any{
			"tokenUsage": map[string]any{"total": history.wire(), "last": last.wire()},
		}); err != nil {
			return err
		}
	}
	advance := func(sample fakeCodexTokens) map[string]any {
		total = total.add(sample)
		return map[string]any{"tokenUsage": map[string]any{"total": total.wire(), "last": sample.wire()}}
	}
	first := advance(samples[0])
	second := advance(samples[1])
	for _, notice := range []struct {
		method string
		params map[string]any
	}{
		{"thread/tokenUsage/updated", map[string]any{
			"turnId": previous, "tokenUsage": map[string]any{"total": fakeCodexTokens{input: 900}.wire(), "last": samples[0].wire()},
		}},
		{"thread/tokenUsage/updated", first},
		{"thread/tokenUsage/updated", first},
		{"thread/tokenUsage/updated", second},
		{"item/agentMessage/delta", map[string]any{"turnId": previous, "itemId": "answer", "delta": RPCSentinel}},
		{"item/reasoning/summaryTextDelta", map[string]any{"itemId": "reasoning", "summaryIndex": 0, "delta": side}},
		{"item/completed", map[string]any{"item": map[string]any{"id": "reasoning", "type": "reasoning", "summary": []string{side + " done"}, "content": []string{RPCSentinel}}}},
		{"item/started", map[string]any{"item": map[string]string{"id": "shell", "type": "commandExecution", "command": RPCSentinel}}},
		{"item/commandExecution/outputDelta", map[string]any{"itemId": "shell", "delta": "output"}},
		{"item/completed", map[string]any{"item": map[string]string{"id": "shell", "type": "commandExecution", "status": "completed", "aggregatedOutput": RPCSentinel}}},
		{"item/started", map[string]any{"item": map[string]string{"id": "image", "type": "imageView", "path": ImageSentinel}}},
		{"item/completed", map[string]any{"item": map[string]string{"id": "image", "type": "imageView", "path": ImageSentinel}}},
		{"item/completed", map[string]any{"item": map[string]string{"id": "answer", "type": "agentMessage", "text": full}}},
		{"item/completed", map[string]any{"item": map[string]string{"id": "answer", "type": "agentMessage", "text": full}}},
	} {
		if err := f.announce(notice.method, notice.params); err != nil {
			return err
		}
	}
	return nil
}

func fakeCodexAwaitFile(path string) error {
	until := time.Now().Add(10 * time.Second)
	for time.Now().Before(until) {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("fixture timed out waiting for a release marker")
}
