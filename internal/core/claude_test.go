package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

const (
	claudeInstance = "claude-main"
	claudeAlt      = "claude-alt"
	claudeModel    = claudeInstance + "/alpha"
	claudeCommand  = "private-fixture-command"
	claudeQuestion = "Private fixture question?"
	claudeAnswer   = "Free entry;  punctuation!"
)

type claudeCase struct {
	*handoffCase
	executable string
	gitCalls   atomic.Int32
}

func newClaudeCase(t *testing.T, respond func(http.ResponseWriter, string, providerapi.Message)) *claudeCase {
	t.Helper()
	install := claudeFixture.get(t, "claudefixture", "../driver/claude/testdata/claudefixture")
	f := &claudeCase{handoffCase: newHandoffCase(t, respond), executable: install.path}
	f.configure(t, schedulerChat(1, 2, 12, 0), true)
	f.mode(t, claudeInstance, "turn-simple")
	return f
}

func (f *claudeCase) configure(t *testing.T, chat string, mcp bool) {
	t.Helper()
	writeSelectionConfig(t, f.config, fmt.Sprintf(`{"model":"test/vendor/native","models":{"subagent":%q},"provider":{
		"test":{"protocol":"openai-chat","options":{"baseURL":%q},"models":{"vendor/native":{}}},
		"work":{"driver":"codex","executable":%q},
		%q:{"driver":"claude","executable":%q},%q:{"driver":"claude","executable":%q}},
		"mcp":{"enabled":%t},"chat":%s}`,
		claudeModel, f.url, f.program, claudeInstance, f.executable, claudeAlt, f.executable, mcp, chat))
}

func (f *claudeCase) authRoot(instance string) string {
	return filepath.Join(f.config, "platform", "v2", "auth", claude.ID, instance)
}

func (f *claudeCase) mode(t *testing.T, instance, mode string) {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"Mode": mode, "AuthRoot": f.authRoot(instance)})
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "fixture-scenario.json", string(raw))
}

func (f *claudeCase) open(t *testing.T, log treeLog) *Core {
	t.Helper()
	c, err := start(t.Context(), f.config, startOptions{
		log: handoffSeedLog{log}, idleFor: time.Hour, codexPolicy: allowFixturePolicy,
		worktreeTests: worktreeTestHooks{command: func(*exec.Cmd) { f.gitCalls.Add(1) }, systemDirectories: worktreeTestDirectories},
		factory: func(ctx context.Context, config, dir string, opts agent.OpenOptions) (workspaceEngine, error) {
			f.engines.Add(1)
			return openNative(ctx, config, dir, opts)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func dialClaudePeer(t *testing.T, c *Core, minor uint32, capabilities ...string) (*localipc.Client, net.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	conn, err := endpoint.Dial(ctx, c.Endpoint())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(40 * time.Second)); err != nil {
		t.Fatal(err)
	}
	peer, err := localipc.NewClient(conn, localipc.Hello{Major: 1, Minor: minor, Capabilities: capabilities})
	if err != nil {
		t.Fatal(err)
	}
	return peer, conn
}

func claudePeer(t *testing.T, c *Core) *localipc.Client {
	t.Helper()
	peer, _ := dialClaudePeer(t, c, 5, "tree", localipc.TurnSelection, localipc.TurnRules, localipc.HumanInteractions,
		localipc.TurnHandoff, localipc.TurnDeadline)
	return peer
}

func (f *claudeCase) params(input string, tree *string) localipc.StartTurnParams {
	return localipc.StartTurnParams{Workspace: f.work, Input: input, SessionID: tree, Driver: new(claude.ID), Model: new(claudeModel)}
}

type claudeTrace struct {
	Kind, SessionID, Source, AuthRoot, UUID, Content, RequestSubtype, ResponseID, RuleReceipt string
	Args                                                                                      []string
	AppendSystemPrompt                                                                        *string
	Reply                                                                                     json.RawMessage
	SDKMCPServers                                                                             json.RawMessage
	ClientComposed                                                                            bool
}

func (f *claudeCase) events(t *testing.T, kind string) []claudeTrace {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.work, "fixture-events.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var events []claudeTrace
	for {
		line, rest, ok := bytes.Cut(raw, []byte{'\n'})
		if !ok {
			return events
		}
		var item claudeTrace
		if err := json.Unmarshal(line, &item); err != nil {
			t.Fatal(err)
		}
		if kind == "" || item.Kind == kind {
			events = append(events, item)
		}
		raw = rest
	}
}

func (f *claudeCase) decisions(t *testing.T) []claudeTrace {
	t.Helper()
	return slices.DeleteFunc(f.events(t, "input:control_response"), func(row claudeTrace) bool {
		return row.ResponseID == "fixture-session-start"
	})
}

type claudeFrame = map[string]any

type claudeAction struct {
	Frame                             claudeFrame
	Init, Signal, Wait, Reply, Effect string
	Peek, BreakInput, Descendant      bool
}

func (f *claudeCase) script(t *testing.T, actions ...claudeAction) {
	t.Helper()
	raw, err := json.Marshal(actions)
	if err != nil {
		t.Fatal(err)
	}
	f.mode(t, claudeInstance, "turn-script")
	f.write(t, "fixture-interactions.json", string(raw))
}

func claudeRequest(id, name string, input claudeFrame) []claudeAction {
	return []claudeAction{
		{Frame: claudeFrame{"type": "assistant", "session_id": "$root", "message": claudeFrame{
			"role": "assistant", "content": []claudeFrame{{"type": "tool_use", "id": id, "name": name, "input": input}},
		}}},
		{Frame: claudeFrame{"type": "control_request", "request_id": id, "request": claudeFrame{
			"subtype": "can_use_tool", "tool_use_id": id, "tool_name": name, "input": input,
		}}},
	}
}

func claudeResult(reason string) claudeAction {
	return claudeAction{Frame: claudeFrame{"type": "result", "session_id": "$root", "subtype": "success",
		"terminal_reason": reason, "is_error": false, "usage": claudeFrame{
			"input_tokens": 3, "output_tokens": 4, "cache_creation_input_tokens": 5, "cache_read_input_tokens": 6,
		}}}
}

func claudeApprovalScript() []claudeAction {
	return append([]claudeAction{{Init: "default"}}, claudeRequest("shell", "Bash", claudeFrame{"command": claudeCommand})...)
}

func awaitClaudeCondition(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func finishClaudeCase(t *testing.T, c *Core, peer *localipc.Client, run localipc.StartTurnResult, state string) finishRecord {
	t.Helper()
	awaitClaudeCondition(t, "terminal run "+run.RunID, func() bool {
		frame := callWire(t, peer, "status", "status", localipc.RunParams(run))
		if failure, ok := frame.(localipc.Error); ok {
			_, cause := c.Status(localipc.RunParams(run))
			t.Fatalf("status = %+v (%v)", failure, cause)
		}
		got := resultWire[localipc.StatusResult](t, frame, "status").State
		if got == running {
			return false
		}
		if got != state {
			t.Fatalf("run ended in %s, want %s", got, state)
		}
		return true
	})
	waitTaskLease(t, c, run)
	for _, row := range slices.Backward(readCodexTree(t, c.log, run.TreeID)) {
		if row.Type == runFinished {
			var finish finishRecord
			if err := json.Unmarshal(row.Payload, &finish); err != nil {
				t.Fatal(err)
			}
			if finish.RunID == run.RunID {
				return finish
			}
		}
	}
	t.Fatal("terminal run lacks a committed finish")
	return finishRecord{}
}

func requireClaudeReclaimed(t *testing.T, finish finishRecord) {
	t.Helper()
	if finish.ReclaimScope != proctree.Tree || finish.ReclaimError != "" {
		t.Fatalf("Claude process tree was not confirmed reclaimed: %+v", finish)
	}
}

func assertClaudeUnsupported(t *testing.T, c *Core, minor uint32, caps []string, method string, params any) {
	t.Helper()
	peer, conn := dialClaudePeer(t, c, minor, caps...)
	defer peer.Close()
	want := localipc.Error{RequestID: "unsupported", Code: "unsupported_command"}
	if err := peer.Send(want.RequestID, method, params); err != want {
		t.Fatalf("client guard = %v, want %+v", err, want)
	}
	if err := localipc.WriteFrame(conn, localipc.Request{InstanceID: c.InstanceID(), RequestID: want.RequestID,
		Method: method, Params: params}); err != nil {
		t.Fatal(err)
	}
	handoffWireError(t, readWire(t, peer), want.RequestID, want.Code)
}
