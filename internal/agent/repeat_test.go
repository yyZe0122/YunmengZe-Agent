package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/yyZe0122/yunmengze-agent/internal/mcp"
	"github.com/yyZe0122/yunmengze-agent/internal/providerconfig"
	"github.com/yyZe0122/yunmengze-agent/internal/tools"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func TestRepeatWindowUsesOnlyTheTail(t *testing.T) {
	for _, test := range []struct {
		batches      string
		single, pair bool
	}{
		{"AA", false, false},
		{"AAA", true, false},
		{"ABABA", false, false},
		{"ABABAB", false, true},
		{"CCCABABAB", false, true},
		{"ABABABC", false, false},
		{"AAAAAA", true, false},
	} {
		w := repeatWindow{limit: 3}
		for i := range len(test.batches) {
			w.add(sha256.Sum256([]byte{test.batches[i]}))
		}
		if w.repeated(1) != test.single || w.repeated(2) != test.pair || len(w.batches) > 6 {
			t.Errorf("%q repeat = %t / %t, window length %d", test.batches, w.repeated(1), w.repeated(2), len(w.batches))
		}
	}
}

func TestToolBatchSignaturePreservesOrderAndCanonicalizesArguments(t *testing.T) {
	a := providerapi.ToolCall{ID: "old", Name: "task", Arguments: `{"task_id":"a","data":{"b":9007199254740993,"a":["x","y"]}}`}
	permuted := providerapi.ToolCall{ID: "new", Name: "task", Arguments: ` { "data":{"a":["x","y"],"b":9007199254740993}, "task_id":"a" }`}
	b := providerapi.ToolCall{ID: "other", Name: "read", Arguments: `{"path":"xyz"}`}
	result := tools.Result{Digest: sha256.Sum256([]byte("outcome"))}
	sign := func(calls ...providerapi.ToolCall) [sha256.Size]byte {
		results := make([]tools.Result, len(calls))
		for i := range results {
			results[i] = result
		}
		return toolBatchSignature(calls, results)
	}
	if sign(a, b, a) != sign(permuted, b, permuted) {
		t.Fatal("call IDs or object key order changed the signature")
	}
	if sign(a, b, a) == sign(a, a, b) || sign(a, b, a) == sign(a, b) {
		t.Fatal("call order or duplicate entry was lost")
	}
	for _, pair := range [][2]string{
		{a.Arguments, strings.Replace(a.Arguments, "9007199254740993", "9007199254740992", 1)},
		{a.Arguments, strings.Replace(a.Arguments, `"x","y"`, `"y","x"`, 1)},
		{a.Arguments, strings.Replace(a.Arguments, `"task_id":"a"`, `"task_id":"b"`, 1)},
		{`{"key":"value"}`, `{"key":" value "}`},
		{`{} {}`, `{}`},
	} {
		if argumentDigest(pair[0]) == argumentDigest(pair[1]) {
			t.Errorf("different arguments matched: %s and %s", pair[0], pair[1])
		}
	}
	if argumentDigest(" invalid JSON\n") != argumentDigest("invalid JSON") ||
		argumentDigest("invalid JSON") == argumentDigest("other JSON") {
		t.Fatal("invalid arguments were not hashed as trimmed text")
	}
	failed := result
	failed.Failed = true
	if toolBatchSignature([]providerapi.ToolCall{a}, []tools.Result{result}) == toolBatchSignature([]providerapi.ToolCall{a}, []tools.Result{failed}) {
		t.Fatal("result category missing from signature")
	}
}

func TestRunChecksDoomLoopAfterSavingBatchAndDrainingSteering(t *testing.T) {
	for _, test := range []struct {
		name, batches, wantSteer string
		steering                 []string
		limit                    int
		closeInbox, stop         bool
	}{
		{name: "AA", batches: "AA"},
		{name: "AAA", batches: "AAA", stop: true},
		{name: "ABABA", batches: "ABABA"},
		{name: "ABABAB", batches: "ABABAB", stop: true},
		{name: "limit 2 last single allowed", limit: 2, batches: "A"},
		{name: "limit 2 first single blocked", limit: 2, batches: "AA", stop: true},
		{name: "limit 2 last alternating allowed", limit: 2, batches: "ABA"},
		{name: "limit 2 first alternating blocked", limit: 2, batches: "ABAB", stop: true},
		{name: "limit 8 last single allowed", limit: 8, batches: strings.Repeat("A", 7)},
		{name: "limit 8 first single blocked", limit: 8, batches: strings.Repeat("A", 8), stop: true},
		{name: "limit 8 last alternating allowed", limit: 8, batches: strings.Repeat("AB", 7) + "A"},
		{name: "limit 8 first alternating blocked", limit: 8, batches: strings.Repeat("AB", 8), stop: true},
		{
			name: "steering expands and resets", batches: "AAA",
			steering: []string{"/empty", "/recheck now", "/blank"}, wantSteer: " \nrecheck now\n",
		},
		{name: "empty steering keeps window", batches: "AAA", steering: []string{" "}, stop: true},
		{name: "empty template expansion keeps window", batches: "AAA", steering: []string{"/empty"}, stop: true},
		{name: "blank template expansion keeps window", batches: "AAA", steering: []string{"/blank"}, stop: true},
		{name: "closed inbox keeps window", batches: "AAA", closeInbox: true, stop: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			p := runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				requests++
				if requests > len(test.batches) {
					return respond(h, "done")
				}
				return respond(h, "", providerapi.ToolCall{
					ID: fmt.Sprint(requests), Name: "ask_user", Arguments: fmt.Sprintf(`{"question":"%c"}`, test.batches[requests-1]),
				})
			}}
			engine, s := newMemoryTestEngine(t, runBinding(p))
			engine.Config.MaxIterations = 0
			engine.Config.RepeatLimit = test.limit
			engine.Config.Commands = map[string]providerconfig.ChatCommandConfig{
				"empty":   {Template: "$ARGUMENTS"},
				"blank":   {Template: " \t$0\n"},
				"recheck": {Template: " \nrecheck $ARGUMENTS\n"},
			}
			inbox := make(chan string, len(test.steering))
			var steered []string
			text, err := engine.Run(t.Context(), s.ID, "start", RunOptions{
				Ask:   func(context.Context, Question) (string, error) { return "same answer", nil },
				Inbox: inbox,
				Emit: func(event Event) {
					if event.Type == "steer" {
						steered = append(steered, event.Text)
					}
					if event.Type == "tool_end" && requests == len(test.batches) {
						for _, text := range test.steering {
							inbox <- text
						}
						if test.closeInbox {
							close(inbox)
						}
					}
				},
			})
			records := sessionRecords(t, engine, s.ID)
			lastTool := 2 * len(test.batches)
			if len(records) <= lastTool || records[lastTool].Message.ToolCallID != fmt.Sprint(len(test.batches)) {
				t.Fatalf("last tool was not saved: %+v", records)
			}
			if test.stop {
				limit := test.limit
				if limit == 0 {
					limit = 3
				}
				if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("repeat_limit=%d", limit)) || requests != len(test.batches) || len(records) != lastTool+1 {
					t.Fatalf("Run = %q, %v; requests = %d, records = %d", text, err, requests, len(records))
				}
			} else if err != nil || text != "done" || requests != len(test.batches)+1 {
				t.Fatalf("Run = %q, %v; requests = %d", text, err, requests)
			}
			if test.wantSteer == "" {
				if len(steered) != 0 {
					t.Fatalf("unexpected steer events: %q", steered)
				}
			} else {
				if len(records) != lastTool+3 || records[lastTool+1].Message.Role != providerapi.RoleUser || records[lastTool+1].Message.Content != test.wantSteer {
					t.Fatalf("expanded steering did not follow the saved tool results: %+v", records)
				}
				if len(steered) != 1 || steered[0] != test.wantSteer {
					t.Fatalf("steer events = %q, want [%q]", steered, test.wantSteer)
				}
			}
		})
	}
}

func TestRunNeedsSavedSteeringAfterFinalReply(t *testing.T) {
	const firstReply = "first reply"
	const nextReply = "follow-up reply"
	const original = "  keep this text\n"
	for _, test := range []struct {
		name, wantError   string
		steps             int
		queued, wantSteer []string
		closeInbox        bool
	}{
		{name: "nil inbox", steps: 1},
		{name: "closed inbox", steps: 1, closeInbox: true},
		{name: "empty expansion on last step", steps: 1, queued: []string{"/empty"}},
		{name: "blank expansion on last step", steps: 1, queued: []string{"/blank"}},
		{name: "empty expansions with steps left", steps: 2, queued: []string{"/empty", "/blank"}},
		{
			name: "mixed steering", steps: 3,
			queued:    []string{"/empty", "/recheck now", "/blank", original},
			wantSteer: []string{" \nrecheck now\n", original},
		},
		{name: "expansion error", steps: 2, queued: []string{"/unknown"}, wantError: "unknown command /unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			var nextMessages []providerapi.Message
			p := runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				requests++
				if requests == 1 {
					return respond(h, firstReply)
				}
				nextMessages = req.Messages
				return respond(h, nextReply)
			}}
			engine, s := newMemoryTestEngine(t, runBinding(p))
			engine.Config.MaxIterations = test.steps
			engine.Config.Commands = map[string]providerconfig.ChatCommandConfig{
				"empty":   {Template: "$ARGUMENTS"},
				"blank":   {Template: " \t$0\n"},
				"recheck": {Template: " \nrecheck $ARGUMENTS\n"},
			}
			var inbox chan string
			if len(test.queued) > 0 || test.closeInbox {
				inbox = make(chan string, len(test.queued))
			}
			var events []Event
			text, err := engine.Run(t.Context(), s.ID, "start", RunOptions{Inbox: inbox, Emit: func(event Event) {
				switch event.Type {
				case "steer":
					events = append(events, event)
				case "assistant_end":
					events = append(events, event)
					if requests == 1 {
						for _, text := range test.queued {
							inbox <- text
						}
						if test.closeInbox {
							close(inbox)
						}
					} else if requests == 2 && len(test.wantSteer) > 0 {
						inbox <- "/blank"
					}
				}
			}})

			wantRequests, wantText := 1, firstReply
			wantMessages := []providerapi.Message{
				{Role: providerapi.RoleUser, Content: "start"},
				{Role: providerapi.RoleAssistant, Content: firstReply},
			}
			wantEvents := []Event{{Type: "assistant_end"}}
			for _, text := range test.wantSteer {
				wantMessages = append(wantMessages, providerapi.Message{Role: providerapi.RoleUser, Content: text})
				wantEvents = append(wantEvents, Event{Type: "steer", Text: text})
			}
			sameMessage := func(a, b providerapi.Message) bool { return a.Role == b.Role && a.Content == b.Content }
			if len(test.wantSteer) > 0 {
				wantRequests, wantText = 2, nextReply
				if len(nextMessages) < 2 || nextMessages[0].Role != providerapi.RoleSystem || nextMessages[1].Role != providerapi.RoleSystem ||
					!slices.EqualFunc(nextMessages[2:], wantMessages, sameMessage) {
					t.Errorf("follow-up request messages = %+v, want two system messages followed by %+v", nextMessages, wantMessages)
				}
				wantMessages = append(wantMessages, providerapi.Message{Role: providerapi.RoleAssistant, Content: nextReply})
				wantEvents = append(wantEvents, Event{Type: "assistant_end"})
			}
			gotError := ""
			if err != nil {
				gotError = err.Error()
			}
			if text != wantText || gotError != test.wantError || requests != wantRequests {
				t.Errorf("Run = %q, %v with %d requests, want %q, error %q with %d requests",
					text, err, requests, wantText, test.wantError, wantRequests)
			}
			if !slices.Equal(events, wantEvents) {
				t.Errorf("events = %+v, want %+v", events, wantEvents)
			}
			records := sessionRecords(t, engine, s.ID)
			if len(records) != len(wantMessages) {
				t.Fatalf("saved records = %+v, want %d", records, len(wantMessages))
			}
			for i, record := range records {
				if !sameMessage(record.Message, wantMessages[i]) {
					t.Errorf("saved record %d = %+v, want %+v", i, record.Message, wantMessages[i])
				}
			}
		})
	}
}

func TestRunTreatsChangedReadResultsAsProgress(t *testing.T) {
	requests := 0
	var path string
	p := runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		requests++
		if requests == 5 {
			return respond(h, "done")
		}
		if err := os.WriteFile(path, []byte(fmt.Sprintf("version %d", requests)), 0o600); err != nil {
			return err
		}
		return respond(h, "", providerapi.ToolCall{ID: fmt.Sprint(requests), Name: "read", Arguments: `{"path":"state.txt"}`})
	}}
	engine, s := newMemoryTestEngine(t, runBinding(p))
	engine.Config.MaxIterations = 0
	path = filepath.Join(s.Workspace, "state.txt")
	if text, err := engine.Run(t.Context(), s.ID, "start", RunOptions{}); err != nil || text != "done" || requests != 5 {
		t.Fatalf("Run = %q, %v; requests = %d", text, err, requests)
	}
	for i, record := range sessionRecords(t, engine, s.ID) {
		if record.Message.Role == providerapi.RoleTool && !strings.Contains(record.Message.Content, fmt.Sprintf("version %d", i/2)) {
			t.Errorf("expected successful read result in record %d: %s", i, record.Message.Content)
		}
	}
}

func TestRunTreatsShellOutcomeChangesAsProgress(t *testing.T) {
	command := `code=$(cat state.exit); if [ "$code" = 0 ]; then cat state.txt; else cat state.txt >&2; fi; exit "$code"`
	if runtime.GOOS == "windows" {
		command = `$code = [int](Get-Content -Raw -LiteralPath state.exit); $output = Get-Content -Raw -LiteralPath state.txt; if ($code -eq 0) { [Console]::Write($output) } else { [Console]::Error.Write($output) }; exit $code`
	}
	arguments, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		t.Fatal(err)
	}
	head, tail := strings.Repeat("a", 25000), strings.Repeat("z", 25000)
	visible := head[:24000] + "\n...[middle output omitted]...\n" + tail[:24000]
	type outcome struct {
		middle   string
		exitCode int
	}
	for _, test := range []struct {
		name        string
		first, next outcome
	}{
		{"hidden stdout changed", outcome{"detail A", 0}, outcome{"detail B", 0}},
		{"hidden stderr changed", outcome{"detail A", 7}, outcome{"detail B", 7}},
		{"only exit code changed", outcome{"detail A", 7}, outcome{"detail A", 8}},
	} {
		t.Run(test.name, func(t *testing.T) {
			outcomes := []outcome{test.first, test.next, test.next}
			requests := 0
			var workspace string
			p := runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				requests++
				if requests > len(outcomes) {
					return respond(h, "missed repeat")
				}
				next := outcomes[requests-1]
				if err := os.WriteFile(filepath.Join(workspace, "state.txt"), []byte(head+next.middle+tail), 0o600); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(workspace, "state.exit"), []byte(fmt.Sprint(next.exitCode)), 0o600); err != nil {
					return err
				}
				return respond(h, "", providerapi.ToolCall{ID: fmt.Sprint(requests), Name: "shell", Arguments: string(arguments)})
			}}
			engine, s := newMemoryTestEngine(t, runBinding(p))
			engine.Config.MaxIterations = 0
			engine.Config.RepeatLimit = 2
			workspace = s.Workspace
			text, err := engine.Run(t.Context(), s.ID, "start", RunOptions{})
			if err == nil || !strings.Contains(err.Error(), "repeat_limit=2") || requests != len(outcomes) {
				t.Fatalf("Run = %q, %v; requests = %d", text, err, requests)
			}
			records := sessionRecords(t, engine, s.ID)
			if len(records) != 2*len(outcomes)+1 {
				t.Fatalf("saved records = %d", len(records))
			}
			for i, want := range outcomes {
				msg := records[2*(i+1)].Message
				if msg.Role != providerapi.RoleTool || msg.ToolCallID != fmt.Sprint(i+1) {
					t.Fatalf("missing saved tool result %d", i+1)
				}
				var body struct {
					Output    string `json:"output"`
					ExitCode  int    `json:"exit_code"`
					Truncated bool   `json:"truncated"`
				}
				if err := json.Unmarshal([]byte(msg.Content), &body); err != nil {
					t.Fatal(err)
				}
				if body.Output != visible || body.ExitCode != want.exitCode || !body.Truncated {
					t.Errorf("tool result %d has exit code %d, truncated=%t and %d output bytes; want exit code %d and the bounded view",
						i+1, body.ExitCode, body.Truncated, len(body.Output), want.exitCode)
				}
			}
		})
	}
}

func TestRunKeepsParentSiblingAndResumedRepeatWindowsIndependent(t *testing.T) {
	requests := 0
	parent := runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		requests++
		switch requests {
		case 1, 2:
			return respond(h, "", questionCall(fmt.Sprintf("parent-%d", requests)))
		case 3:
			return respond(h, "",
				providerapi.ToolCall{ID: "child-a", Name: "task", Arguments: `{"prompt":"first","independent":true}`},
				providerapi.ToolCall{ID: "child-b", Name: "task", Arguments: `{"prompt":"second","independent":true}`},
			)
		case 4:
			for _, msg := range req.Messages {
				if msg.ToolCallID == "child-a" {
					id := toolResultBody(t, msg)["task_id"]
					args := fmt.Sprintf(`{"prompt":"resumed","task_id":%q}`, id)
					return respond(h, "", providerapi.ToolCall{ID: "resume-a", Name: "task", Arguments: args})
				}
			}
			return fmt.Errorf("child-a result missing")
		case 5:
			return respond(h, "", providerapi.ToolCall{ID: "loop-child", Name: "task", Arguments: `{"prompt":"loop"}`})
		default:
			return respond(h, "parent finished")
		}
	}}
	engine, s := newMemoryTestEngine(t, runBinding(parent))
	engine.Config.MaxIterations = 0
	enableChildModel(engine, runTestProvider{
		stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
			batches := 0
			for i := len(req.Messages) - 1; i >= 0; i-- {
				msg := req.Messages[i]
				if msg.Role == providerapi.RoleUser {
					limit := 2
					if msg.Content == "loop" {
						limit = 4
					}
					if batches == limit {
						return respond(h, "finished "+msg.Content)
					}
					return respond(h, "", questionCall(fmt.Sprintf("%s-%d", msg.Content, batches)))
				}
				if len(msg.ToolCalls) != 0 {
					batches++
				}
			}
			return fmt.Errorf("child user message missing")
		},
	})
	text, err := engine.Run(t.Context(), s.ID, "start", RunOptions{Ask: func(context.Context, Question) (string, error) {
		return "same answer", nil
	}})
	if err != nil || text != "parent finished" || requests != 6 {
		t.Fatalf("parent Run = %q, %v with %d requests", text, err, requests)
	}
	results := make(map[string]map[string]string)
	for _, record := range sessionRecords(t, engine, s.ID) {
		switch record.Message.ToolCallID {
		case "child-a", "child-b", "resume-a", "loop-child":
			results[record.Message.ToolCallID] = toolResultBody(t, record.Message)
		}
	}
	for id, want := range map[string]string{"child-a": "finished first", "child-b": "finished second", "resume-a": "finished resumed"} {
		if body := results[id]; body["result"] != want || body["error"] != "" {
			t.Errorf("task %s = %+v", id, body)
		}
	}
	if results["child-a"]["task_id"] != results["resume-a"]["task_id"] ||
		!strings.Contains(results["loop-child"]["error"], "repeat_limit=3") {
		t.Fatalf("task continuation or repeat error = %+v", results)
	}
}

func TestRunIgnoresNewTaskIDsInRepeatedResults(t *testing.T) {
	requests := 0
	parent := runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		requests++
		if requests > 3 {
			return respond(h, "missed repeat")
		}
		return respond(h, "", providerapi.ToolCall{ID: fmt.Sprint(requests), Name: "task", Arguments: `{"prompt":"same work"}`})
	}}
	engine, s := newMemoryTestEngine(t, runBinding(parent))
	engine.Config.MaxIterations = 0
	enableChildModel(engine, runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		return respond(h, "same result")
	}})
	_, err := engine.Run(t.Context(), s.ID, "start", RunOptions{})
	if err == nil || !strings.Contains(err.Error(), "repeat_limit=3") || requests != 3 {
		t.Fatalf("Run = %v with %d requests", err, requests)
	}
	ids := map[string]bool{}
	for _, record := range sessionRecords(t, engine, s.ID) {
		if record.Message.Role == providerapi.RoleTool {
			body := toolResultBody(t, record.Message)
			if body["result"] != "same result" || body["task_id"] == "" {
				t.Fatalf("saved task result = %+v", body)
			}
			ids[body["task_id"]] = true
		}
	}
	if len(ids) != 3 {
		t.Fatalf("saved task IDs = %v", ids)
	}
}

type testMCPResult struct{ data json.RawMessage }

func (s testMCPResult) ListTools(context.Context) ([]mcp.ToolDesc, error) { return nil, nil }
func (s testMCPResult) Close() error                                      { return nil }
func (s testMCPResult) CallTool(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return s.data, nil
}

func TestToolResultSummariesUseStructuredFailureBeforeTruncation(t *testing.T) {
	engine, s := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{}))
	engine.mcp.Servers = map[string]providerconfig.MCPServer{"test": {}}
	key := s.ID + "/test"
	setMCPResult := func(status bool, detail string) {
		raw := json.RawMessage(fmt.Sprintf(`{"head":"%s","isError":%t,"detail":"%s","tail":"%s"}`,
			strings.Repeat("a", 34000), status, detail, strings.Repeat("z", 34000)))
		engine.mcpClients = map[string]*mcpConnection{key: {session: testMCPResult{data: raw}, cancel: func() {}}}
	}
	catalog, _ := engine.Skills(s.Workspace)
	registry := engine.registry(s, RunOptions{}, catalog, nil)
	env := tools.Env{Workspace: s.Workspace, SessionID: s.ID}
	execute := func(name, args string) tools.Result {
		t.Helper()
		result, err := registry.Execute(t.Context(), env, name, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	failedShell := execute("shell", `{"command":"echo diagnostic; exit 7"}`)
	if !failedShell.Failed || !strings.Contains(failedShell.Text, `"exit_code":7`) || !strings.Contains(failedShell.Text, "diagnostic") {
		t.Fatalf("shell failure = %+v", failedShell)
	}
	successShell := execute("shell", `{"command":"echo error"}`)
	if successShell.Failed || !strings.Contains(successShell.Text, "error") {
		t.Fatalf("shell success = %+v", successShell)
	}
	setMCPResult(true, "first diagnostic")
	failedMCP := execute("mcp_test", `{"tool":"lookup"}`)
	if !failedMCP.Failed || !strings.Contains(failedMCP.Text, `"truncated":true`) || strings.Contains(failedMCP.Text, "isError") {
		t.Fatalf("MCP classification = %t, body length = %d", failedMCP.Failed, len(failedMCP.Text))
	}
	setMCPResult(true, "changed diagnostic")
	changed := execute("mcp_test", `{"tool":"lookup"}`)
	if changed.Text != failedMCP.Text || changed.Digest == failedMCP.Digest {
		t.Fatal("MCP error details hidden by truncation did not affect the digest")
	}
	setMCPResult(false, "normal output mentions error")
	successMCP := execute("mcp_test", `{"tool":"lookup"}`)
	if successMCP.Failed || successMCP.Text != failedMCP.Text || successMCP.Digest == failedMCP.Digest {
		t.Fatal("MCP success and failure with identical truncated output were not distinguished")
	}

	call := providerapi.ToolCall{ID: "missing", Name: "no_such_tool", Arguments: `{}`}
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{call}})
	token, release, err := engine.acquireSession(t.Context(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	results, err := engine.executeTools(t.Context(), s.ID, token, registry, env, []providerapi.ToolCall{call}, RunOptions{})
	if err != nil || len(results) != 1 || !results[0].Failed || !strings.Contains(results[0].Text, "unknown tool") {
		t.Fatalf("Go error result = %+v, %v", results, err)
	}
}
