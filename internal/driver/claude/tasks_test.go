package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

func approveTask(requestID, toolID string, args wireObject) fixtureAction {
	action := approval(requestID, toolID, hostTaskTool, args)
	action.Frame["request"].(wireObject)["mcp_server"] = wireObject{"name": "starscode", "source": "sdk"}
	return action
}

func taskOutput(id, text string) driver.TaskResult {
	return driver.TaskResult{Node: driver.AdmittedNode{ParentRef: driver.ParentRef{TaskID: id}}, Text: text, Executed: true}
}

func TestClaudeHostTasksSerializeApprovalsQuestionsAndCalls(t *testing.T) {
	args := wireObject{"prompt": wireSentinel, "kind": "general", "model": "work/vendor/claude-sonnet",
		"task_id": "retained-id", "independent": true, "worktree": true}
	questions := wireObject{"questions": fixtureQuestions(1)}
	f := scriptedFixture(t, initPolicy(), toolUse("one", hostTaskTool, args), approveTask("approve", "one", args),
		fixtureAction{Reply: "approve"}, callTask("first", json.RawMessage("9007199254740993"), "one", args),
		fixtureAction{Wait: "queue"}, toolUse("question", "AskUserQuestion", questions), approval("ask", "question", "AskUserQuestion", questions),
		toolUse("two", hostTaskTool, args), callTask("second", "9007199254740993", "two", args),
		deltaFrame("buffered"), initPolicy(), fixtureAction{Signal: "queued"}, fixtureAction{Reply: "first"}, toolResult("one"),
		fixtureAction{Reply: "ask"}, toolResult("question"), fixtureAction{Reply: "second"}, toolResult("two"), finishTurn("completed"))
	h := openTaskFixture(t, f, "", driver.RuleBundle{})
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var sequence []string
	var firstReturned, buffered atomic.Bool
	var events []driver.Event
	opts := driver.TurnOptions{
		Approve: func(_ context.Context, request driver.ApprovalRequest) (driver.ApprovalDecision, error) {
			sequence = append(sequence, "approve")
			if request.Effects != driver.Task || strings.Contains(request.Summary, wireSentinel) {
				t.Error("task approval did not describe a single redacted Task effect")
			}
			return driver.Allow, nil
		},
		Ask: func(context.Context, driver.Question) (string, error) {
			sequence = append(sequence, "ask")
			return optionWithSeparator, nil
		},
		Emit: func(event driver.Event) {
			events = append(events, event)
			if event.Text == "buffered" {
				if !firstReturned.Load() {
					t.Error("output escaped before the parent recovered its slot")
				}
				buffered.Store(true)
			}
		},
	}
	startedAt := time.Now()
	var calls int
	opts.Tasks.ToolTimeout = 11 * time.Minute
	opts.Tasks.Dispatch = func(ctx context.Context, work []driver.TaskWork) ([]driver.TaskResult, error) {
		calls++
		sequence = append(sequence, fmt.Sprintf("task-%d", calls))
		if len(work) != 1 {
			t.Error("a single MCP call submitted a batch")
			return nil, driver.InvalidSelection
		}
		w := work[0]
		if w.Prompt != wireSentinel || w.Spec.TaskID != "retained-id" || w.Spec.Selection.Role != "general" ||
			w.Spec.Selection.Model != "work/vendor/claude-sonnet" || w.Spec.Worktree == nil || !*w.Spec.Worktree ||
			w.Deadline.Before(startedAt.Add(10*time.Minute)) || w.Deadline.After(time.Now().Add(10*time.Minute)) {
			t.Error("dispatch changed the parsed task spec or 10-minute receipt deadline")
		}
		if calls == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
			firstReturned.Store(true)
			out := taskOutput("first-child", strings.Repeat("界", 4000))
			out.Node.WorktreeKey, out.Node.BaseCommit = "tree-key", "base-commit"
			return []driver.TaskResult{out}, nil
		}
		return []driver.TaskResult{taskOutput("second-child", "second result")}, nil
	}
	stdin := h.process.Stdin
	h.process.Stdin = interceptedStdin{stdin, func(line []byte) (int, error) {
		if bytes.Contains(line, []byte(`"request_id":"first"`)) && !buffered.Load() {
			t.Error("task reply preceded the router's buffered output")
		}
		return stdin.Write(line)
	}}
	result := runTurnAsync(h, t.Context(), turnInput, opts)
	await(t, started, "first task dispatch")
	policy := h.initTools.Load()
	signalFixture(t, f, "queue")
	f.waitEvent(t, "queued")
	if err := waitForFixturePolicy(h, policy); err != nil {
		t.Fatal(err)
	}
	unblock()
	if got := waitTurn(t, result, startupWait); got.err != nil || got.text != "buffered" {
		t.Fatalf("FIFO turn failed: %v", got.err)
	}
	closeTree(t, h)
	if !slices.Equal(sequence, []string{"approve", "task-1", "ask", "task-2"}) {
		t.Errorf("bridge order = %v", sequence)
	}
	checkDecisionOrder(t, f, "approve", "first", "ask", "second")
	checkResponse(t, f.decisions(t)[0], "approve", wireObject{"behavior": "allow", "updatedInput": args})
	first := f.taskReply(t, "first", "9007199254740993", "")
	second := f.taskReply(t, "second", `"9007199254740993"`, "")
	if first["task_id"] != "first-child" || first["result"] != strings.Repeat("界", 3333) ||
		first["worktree_key"] != "tree-key" || first["base_commit"] != "base-commit" ||
		second["task_id"] != "second-child" || second["result"] != "second result" {
		t.Fatal("task IDs, bounded result or worktree metadata were lost")
	}
	checkRedacted(t, events, wireSentinel, "second result", "first-child")
}

func TestClaudeHostTaskApprovalGate(t *testing.T) {
	for _, tc := range []struct {
		name, code      string
		ask, inactive   bool
		decision        driver.ApprovalDecision
		callWhileQueued bool
	}{
		{name: "explicit ask without callback", ask: true, code: "permission_unsupported"},
		{name: "inactive ask", ask: true, inactive: true},
		{name: "ask allowed", ask: true, decision: driver.Allow},
		{name: "denied", decision: driver.Deny, code: "permission_unsupported"},
		{name: "approval pending", decision: driver.Allow, callWhileQueued: true, code: "permission_unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := wireObject{"prompt": wireSentinel}
			call := callTask("call", 9, "tool", args)
			actions := []fixtureAction{initPolicy(), toolUse("tool", hostTaskTool, args)}
			if tc.decision != "" {
				actions = append(actions, approveTask("permission", "tool", args))
				if tc.callWhileQueued {
					actions = append(actions, fixtureAction{Wait: "call"}, call, initPolicy(), fixtureAction{Signal: "queued_call"})
				}
				actions = append(actions, fixtureAction{Reply: "permission"})
			}
			if !tc.callWhileQueued {
				actions = append(actions, call)
			}
			f := scriptedFixture(t, append(actions, fixtureAction{Reply: "call"}, toolResult("tool"), finishTurn("completed"))...)
			if tc.ask {
				withTaskRule(t, f, "turn-script", "ask", "mcp__starscode__*", tc.inactive)
			}
			h := openTaskFixture(t, f, "", driver.RuleBundle{})
			opt := noTaskDispatch(t)
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var approvals, dispatches int
			if tc.decision != "" {
				opt.Approve = func(ctx context.Context, req driver.ApprovalRequest) (driver.ApprovalDecision, error) {
					approvals++
					if req.Effects != driver.Task {
						t.Error("wrong task approval effect")
					}
					if tc.callWhileQueued {
						close(entered)
						select {
						case <-release:
						case <-ctx.Done():
							return "", context.Cause(ctx)
						}
					}
					return tc.decision, nil
				}
			}
			if tc.code == "" {
				opt.Tasks.Dispatch = func(context.Context, []driver.TaskWork) ([]driver.TaskResult, error) {
					dispatches++
					return []driver.TaskResult{taskOutput("child", "done")}, nil
				}
			}
			result := runTurnAsync(h, t.Context(), turnInput, opt)
			if tc.callWhileQueued {
				await(t, entered, "pending task approval")
				policy := h.initTools.Load()
				signalFixture(t, f, "call")
				f.waitEvent(t, "queued_call")
				if err := waitForFixturePolicy(h, policy); err != nil {
					t.Fatal(err)
				}
				unblock()
			}
			if got := waitTurn(t, result, startupWait); got.err != nil {
				t.Fatal(got.err)
			}
			closeTree(t, h)
			f.taskReply(t, "call", "9", tc.code)
			if (tc.decision != "") != (approvals == 1) || (tc.code == "") != (dispatches == 1) || approvals > 1 || dispatches > 1 {
				t.Errorf("procedure approved %d times and dispatched %d times", approvals, dispatches)
			}
		})
	}
}

func TestClaudeHostTaskApprovalDoesNotDispatchOrRepeat(t *testing.T) {
	args := wireObject{"prompt": wireSentinel}
	f := scriptedFixture(t, initPolicy(), toolUse("tool", hostTaskTool, args), approveTask("approve", "tool", args),
		fixtureAction{Reply: "approve"}, approveTask("second", "tool", args))
	h := openTaskFixture(t, f, "", driver.RuleBundle{})
	opts := noTaskDispatch(t)
	var approved int
	opts.Approve = func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
		approved++
		return driver.Allow, nil
	}
	_, err := runWithBridge(h, t.Context(), turnInput, opts)
	checkTurnError(t, err, errToolOwnership)
	checkDecisionOrder(t, f, "approve")
	if approved != 1 {
		t.Errorf("approval ledger received %d entries", approved)
	}
}

func TestClaudeHostTaskRejectsMisboundAndRepeatedCalls(t *testing.T) {
	for _, mode := range []string{"wrong server", "wrong session", "wrong inner session", "wrong user", "child request", "replay request",
		"child tool", "replay tool", "wrong tool ID", "wrong tool", "different input", "partial tool", "finished tool", "wrong approval origin",
		"request reused", "RPC ID reused", "tool already consumed"} {
		t.Run(mode, func(t *testing.T) {
			args := wireObject{"prompt": wireSentinel}
			call, tool := callTask("call", 2, "tool", args), toolUse("tool", hostTaskTool, args)
			req := call.Frame["request"].(wireObject)
			var extra fixtureAction
			var firstDispatch bool
			switch mode {
			case "wrong server":
				req["server_name"] = "other"
			case "wrong session":
				call.Frame["session_id"] = unknownUUID
			case "wrong inner session":
				req["session_id"] = unknownUUID
			case "wrong user":
				call.Frame["user_message_uuid"] = unknownUUID
			case "child request":
				call.Frame["parent_tool_use_id"] = "child"
			case "replay request":
				call.Frame["isReplay"] = true
			case "child tool":
				tool.Frame["agent_id"] = "child-agent"
			case "replay tool":
				tool.Frame["isReplay"] = true
			case "wrong tool ID":
				call = callTask("call", 2, "other-id", args)
			case "wrong tool":
				tool = toolUse("tool", "Bash", args)
			case "different input":
				call = callTask("call", 2, "tool", wireObject{"prompt": "changed"})
			case "partial tool":
				tool = stream(wireObject{"type": "content_block_start", "index": 0, "content_block": wireObject{
					"type": "tool_use", "id": "tool", "name": hostTaskTool, "input": args,
				}})
			case "finished tool":
				extra = toolResult("tool")
			case "wrong approval origin":
				call = approveTask("call", "tool", args)
				call.Frame["request"].(wireObject)["mcp_server"] = wireObject{"name": "starscode", "source": "stdio"}
			case "request reused", "RPC ID reused", "tool already consumed":
				firstDispatch = true
			}
			actions := []fixtureAction{initPolicy(), tool}
			if extra.Frame != nil {
				actions = append(actions, extra)
			}
			actions = append(actions, call)
			badID := "call"
			if firstDispatch {
				badID = "second"
				actions = append(actions, fixtureAction{Reply: "call"}, toolUse("next", hostTaskTool, args))
				switch mode {
				case "request reused":
					actions = append(actions, callTask("call", 3, "next", args))
				case "RPC ID reused":
					actions = append(actions, callTask(badID, 2, "next", args))
				case "tool already consumed":
					actions = append(actions, callTask(badID, 3, "tool", args))
				}
			}
			f := scriptedFixture(t, actions...)
			h := openTaskFixture(t, f, "", driver.RuleBundle{})
			opts := noTaskDispatch(t)
			var calls atomic.Int32
			if firstDispatch {
				opts.Tasks.Dispatch = func(context.Context, []driver.TaskWork) ([]driver.TaskResult, error) {
					calls.Add(1)
					return []driver.TaskResult{taskOutput("once", "done")}, nil
				}
			}
			_, err := runWithBridge(h, t.Context(), turnInput, opts)
			checkTurnError(t, err, nil)
			if firstDispatch {
				f.taskReply(t, "call", "2", "")
				if calls.Load() != 1 {
					t.Errorf("duplicate call dispatched %d times", calls.Load())
				}
			}
			if mode != "wrong approval origin" {
				checkNoNativeResponses(t, f, badID)
			}
		})
	}
}

func TestClaudeHostTaskValidatesArgumentsAndRedactsErrors(t *testing.T) {
	input := wireObject{"prompt": wireSentinel}
	var cases = []struct {
		name, code string
		args       any
		modify     func(wireObject)
		out        driver.TaskResult
	}{
		{name: "prompt missing", code: "invalid_selection", args: wireObject{}},
		{name: "prompt blank", code: "invalid_selection", args: wireObject{"prompt": " \t "}},
		{name: "finite budget field", code: "invalid_selection", args: wireObject{"prompt": wireSentinel, "max_steps": 1}},
		{name: "bad worktree type", code: "invalid_selection", args: wireObject{"prompt": wireSentinel, "worktree": "true"}},
		{name: "duplicate prompt", code: "invalid_selection", args: json.RawMessage(`{"prompt":"a","prompt":"b"}`)},
		{name: "no tool use ID", code: "invalid_selection", args: input, modify: func(params wireObject) { delete(params, "_meta") }},
		{name: "wrong-case meta key", code: "invalid_selection", args: input, modify: func(params wireObject) {
			params["_META"] = params["_meta"]
			delete(params, "_meta")
		}},
		{name: "wrong-case tool use ID", code: "invalid_selection", args: input, modify: func(params wireObject) {
			params["_meta"] = wireObject{"claudecode/tooluseid": "tool"}
		}},
		{name: "non-string tool use ID", code: "invalid_selection", args: input, modify: func(params wireObject) {
			params["_meta"] = wireObject{"claudecode/toolUseId": 1}
		}},
		{name: "wrong short name", code: "invalid_selection", args: input, modify: func(params wireObject) { params["name"] = hostTaskTool }},
		{name: "worktree forbidden", code: "worktree_nested_forbidden", args: wireObject{"prompt": wireSentinel, "worktree": true},
			out: driver.TaskResult{Err: driver.WorktreeNested}},
		{name: "finite ancestor steps", code: "step_limit_unsupported", args: input, out: driver.TaskResult{Err: LimitedSteps}},
		{name: "admitted child fails", code: "task_failed", args: input, out: driver.TaskResult{
			Node: driver.AdmittedNode{ParentRef: driver.ParentRef{TaskID: "child"}}, Err: errors.New(wireSentinel), Executed: true,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool := toolUse("tool", hostTaskTool, nil)
			tool.Frame["message"].(wireObject)["content"].([]wireObject)[0]["input"] = tc.args
			call := callTask("call", 2, "tool", tc.args)
			if tc.modify != nil {
				tc.modify(mcpMessage(call)["params"].(wireObject))
			}
			f := scriptedFixture(t, initPolicy(), tool, call, fixtureAction{Reply: "call"}, toolResult("tool"), finishTurn("completed"))
			h := openTaskFixture(t, f, "", driver.RuleBundle{})
			opts := noTaskDispatch(t)
			var calls int
			var events []driver.Event
			opts.Emit = func(event driver.Event) { events = append(events, event) }
			if tc.out.Err != nil {
				opts.Tasks.Dispatch = func(context.Context, []driver.TaskWork) ([]driver.TaskResult, error) {
					calls++
					return []driver.TaskResult{tc.out}, nil
				}
			}
			if _, err := runWithBridge(h, t.Context(), turnInput, opts); err != nil {
				t.Fatal(err)
			}
			closeTree(t, h)
			data := f.taskReply(t, "call", "2", tc.code)
			if data["task_id"] != tc.out.Node.TaskID || data["result"] != "" || (tc.out.Err != nil && calls != 1) {
				t.Fatal("invalid result metadata or dispatch cardinality")
			}
			checkRedacted(t, events, wireSentinel, "invalid_selection", "step_limit_unsupported", "task_failed")
		})
	}
}

func TestClaudeHostTaskWithdrawsQueuedCallWithoutDisturbingFIFO(t *testing.T) {
	first, drop, last := wireObject{"prompt": "first"}, wireObject{"prompt": "drop"}, wireObject{"prompt": "last"}
	wrongQueued, wrongActive := cancelRequest("last"), cancelRequest("first")
	wrongQueued.Frame["user_message_uuid"] = unknownUUID
	wrongActive.Frame["user_message_uuid"] = unknownUUID
	f := scriptedFixture(t, initPolicy(), toolUse("one", hostTaskTool, first), callTask("first", 1, "one", first),
		fixtureAction{Wait: "queue"}, toolUse("two", hostTaskTool, drop), callTask("drop", 2, "two", drop),
		toolUse("three", hostTaskTool, last), callTask("last", 3, "three", last),
		wrongQueued, wrongActive, cancelRequest("drop"), initPolicy(),
		fixtureAction{Signal: "withdrawn_while_queued"}, fixtureAction{Reply: "first"}, toolResult("one"),
		fixtureAction{Reply: "last"}, toolResult("three"), finishTurn("completed"))
	h := openTaskFixture(t, f, "", driver.RuleBundle{})
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var prompts []string
	opts := noInteractions(t)
	opts.Tasks.Dispatch = func(ctx context.Context, work []driver.TaskWork) ([]driver.TaskResult, error) {
		prompt := work[0].Prompt
		prompts = append(prompts, prompt)
		if prompt == "first" {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}
		return []driver.TaskResult{taskOutput(prompt, "done")}, nil
	}
	opts.Tasks.Cancel = func(driver.Cancellation) { t.Error("queued withdrawal sealed the parent") }
	result := runTurnAsync(h, t.Context(), turnInput, opts)
	await(t, started, "first task")
	policy := h.initTools.Load()
	signalFixture(t, f, "queue")
	f.waitEvent(t, "withdrawn_while_queued")
	if err := waitForFixturePolicy(h, policy); err != nil {
		t.Fatal(err)
	}
	unblock()
	if got := waitTurn(t, result, startupWait); got.err != nil {
		t.Fatal(got.err)
	}
	closeTree(t, h)
	if !slices.Equal(prompts, []string{"first", "last"}) {
		t.Errorf("dispatched prompts = %v", prompts)
	}
	checkDecisionOrder(t, f, "first", "last")
	checkNoNativeResponses(t, f, "drop")
}

func TestClaudeHostTaskSealsOnActiveWithdrawalAndEarlyTerminal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		settled    bool
		end        fixtureAction
		cause      error
		interrupts int
	}{
		{"dispatching", false, cancelRequest("call"), errWithdrawn, 1},
		{"settled awaiting slot", true, cancelRequest("call"), errWithdrawn, 1},
		{"premature tool result", true, toolResult("tool"), errToolOwnership, 0},
		{"premature turn result", true, finishTurn("completed"), errUnresolved, 0},
		{"stdout closed", false, fixtureAction{CloseOutput: true}, errProcessExit, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := wireObject{"prompt": wireSentinel}
			f := scriptedFixture(t, initPolicy(), toolUse("tool", hostTaskTool, args), callTask("call", 7, "tool", args),
				fixtureAction{Wait: "end"}, tc.end)
			h := openTaskFixture(t, f, "", driver.RuleBundle{})
			opts := noInteractions(t)
			started, childFinished, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
			sealed := make(chan driver.Cancellation, 1)
			var cancelled atomic.Bool
			opts.Tasks.Cancel = func(cause driver.Cancellation) { cancelled.Store(true); sealed <- cause }
			opts.Tasks.Dispatch = func(ctx context.Context, _ []driver.TaskWork) ([]driver.TaskResult, error) {
				defer close(returned)
				close(started)
				if tc.settled {
					close(childFinished)
				}
				<-ctx.Done()
				if !cancelled.Load() {
					t.Error("task callback woke before the host cancellation was latched")
				}
				return []driver.TaskResult{taskOutput("late", wireSentinel)}, nil
			}
			result := runTurnAsync(h, t.Context(), turnInput, opts)
			await(t, started, "task dispatch")
			if tc.settled {
				await(t, childFinished, "child settlement while waiting for parent slot")
			}
			trigger := time.Now()
			signalFixture(t, f, "end")
			got := waitTurn(t, result, teardownWait)
			checkTurnError(t, got.err, tc.cause)
			confirmSeal(t, sealed, tc.cause, trigger)
			await(t, returned, "cancelled task callback")
			checkNoNativeResponses(t, f, "call")
			f.checkTurnReclaimed(t, h, tc.interrupts, 0)
		})
	}
}

func TestClaudeHostTaskParentRestoreFailureNeverReplies(t *testing.T) {
	for _, wrongCount := range []bool{false, true} {
		t.Run(map[bool]string{false: "restore failed", true: "missing result"}[wrongCount], func(t *testing.T) {
			args := wireObject{"prompt": wireSentinel}
			f := scriptedFixture(t, initPolicy(), toolUse("tool", hostTaskTool, args), callTask("call", 1, "tool", args))
			h := openTaskFixture(t, f, "", driver.RuleBundle{})
			opts := noInteractions(t)
			opts.Tasks.Dispatch = func(context.Context, []driver.TaskWork) ([]driver.TaskResult, error) {
				if wrongCount {
					return nil, nil
				}
				return []driver.TaskResult{taskOutput("child", wireSentinel)}, errors.New(wireSentinel)
			}
			_, err := runWithBridge(h, t.Context(), turnInput, opts)
			checkTurnError(t, err, nil)
			if !strings.Contains(err.Error(), "task dispatch bridge failed") {
				t.Fatal("missing sanitized dispatch failure")
			}
			checkNoNativeResponses(t, f, "call")
		})
	}
}

func TestClaudeHostTaskWriteWithdrawalAndDeadlineNeverRetry(t *testing.T) {
	for _, mode := range []string{"withdraw body", "withdraw delimiter", "broken pipe", "deadline body", "deadline delimiter"} {
		t.Run(mode, func(t *testing.T) {
			args := wireObject{"prompt": wireSentinel}
			atDelimiter := strings.HasSuffix(mode, "delimiter")
			withdraw := strings.HasPrefix(mode, "withdraw")
			deadline := strings.HasPrefix(mode, "deadline")
			actions := []fixtureAction{initPolicy(), toolUse("tool", hostTaskTool, args), callTask("call", 1, "tool", args)}
			if atDelimiter {
				actions = append(actions, fixtureAction{Peek: true})
			}
			if withdraw {
				actions = append(actions, fixtureAction{Wait: "withdraw"}, cancelRequest("call"))
			}
			f := scriptedFixture(t, actions...)
			h := openTaskFixture(t, f, "", driver.RuleBundle{})
			started := make(chan struct{})
			var bodies, delimiters atomic.Int32
			stdin := h.process.Stdin
			h.process.Stdin = interceptedStdin{stdin, func(line []byte) (int, error) {
				if bytes.Contains(line, []byte(`"request_id":"call"`)) {
					bodies.Add(1)
					if atDelimiter {
						return stdin.Write(line)
					}
					close(started)
					if mode != "broken pipe" {
						<-h.stopping
					}
					return 0, io.ErrClosedPipe
				}
				if bodies.Load() != 0 && bytes.Equal(line, []byte{'\n'}) {
					delimiters.Add(1)
					if atDelimiter {
						close(started)
						<-h.stopping
						return 0, io.ErrClosedPipe
					}
				}
				return stdin.Write(line)
			}}
			opts := noInteractions(t)
			opts.Tasks.Dispatch = func(context.Context, []driver.TaskWork) ([]driver.TaskResult, error) {
				return []driver.TaskResult{taskOutput("child", "done")}, nil
			}
			if deadline {
				opts.Tasks.ToolTimeout = time.Second
			}
			result := runTurnAsync(h, t.Context(), turnInput, opts)
			await(t, started, "task response write")
			if withdraw {
				signalFixture(t, f, "withdraw")
			}
			got := waitTurn(t, result, teardownWait)
			checkTurnError(t, got.err, errWriteUnknown)
			if withdraw && !errors.Is(got.err, errWithdrawn) || deadline && !errors.Is(got.err, context.DeadlineExceeded) {
				t.Fatal("unknown response lost the first cancellation reason")
			}
			if bodies.Load() != 1 || (delimiters.Load() == 1) != atDelimiter {
				t.Errorf("task write attempts: bodies=%d delimiters=%d", bodies.Load(), delimiters.Load())
			}
			checkNoNativeResponses(t, f, "call")
			f.checkTurnReclaimed(t, h, 0, 0)
		})
	}
}

func TestClaudeHostTaskTimeoutWhileQueuedAndWaitingForSlot(t *testing.T) {
	t.Run("queued behind approval", func(t *testing.T) {
		input := wireObject{"command": wireSentinel}
		args := wireObject{"prompt": wireSentinel}
		f := scriptedFixture(t, initPolicy(), toolUse("shell", "Bash", input), approval("approval", "shell", "Bash", input),
			fixtureAction{Wait: "queue"}, toolUse("tool", hostTaskTool, args), callTask("call", 1, "tool", args),
			initPolicy(), fixtureAction{Signal: "task_queued"}, fixtureAction{Reply: "approval"}, toolResult("shell"),
			fixtureAction{Reply: "call"}, toolResult("tool"), finishTurn("completed"))
		h := openTaskFixture(t, f, "", driver.RuleBundle{})
		opts := noTaskDispatch(t)
		opts.Tasks.ToolTimeout = 350 * time.Millisecond
		started, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		opts.Approve = func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
			close(started)
			select {
			case <-release:
				return driver.Allow, nil
			case <-ctx.Done():
				return "", context.Cause(ctx)
			}
		}
		result := runTurnAsync(h, t.Context(), turnInput, opts)
		await(t, started, "approval holding the FIFO worker")
		policy := h.initTools.Load()
		signalFixture(t, f, "queue")
		f.waitEvent(t, "task_queued")
		if err := waitForFixturePolicy(h, policy); err != nil {
			t.Fatal(err)
		}
		// The policy marker follows receipt of the queued call.
		<-time.After(opts.Tasks.ToolTimeout)
		unblock()
		if got := waitTurn(t, result, startupWait); got.err != nil {
			t.Fatal(got.err)
		}
		closeTree(t, h)
		f.taskReply(t, "call", "1", "deadline_exceeded")
	})
	t.Run("queued invalid call expires without sealing parent", func(t *testing.T) {
		shell := wireObject{"command": wireSentinel}
		badArgs := wireObject{}
		f := scriptedFixture(t, initPolicy(),
			toolUse("shell", "Bash", shell), approval("approve", "shell", "Bash", shell),
			fixtureAction{Wait: "queue"},
			toolUse("tool", hostTaskTool, badArgs), callTask("call", 1, "tool", badArgs),
			fixtureAction{Signal: "task_queued"}, initPolicy(),
			fixtureAction{Reply: "approve"}, fixtureAction{Reply: "call"},
			toolResult("shell"), toolResult("tool"), finishTurn("completed"))
		h := openTaskFixture(t, f, "", driver.RuleBundle{})
		opts := noTaskDispatch(t)
		opts.Tasks.ToolTimeout = 500 * time.Millisecond
		started, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		opts.Approve = func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
			close(started)
			select {
			case <-release:
				return driver.Allow, nil
			case <-ctx.Done():
				return "", context.Cause(ctx)
			}
		}
		result := runTurnAsync(h, t.Context(), turnInput, opts)
		await(t, started, "approval holding the FIFO worker")
		policy := h.initTools.Load()
		signalFixture(t, f, "queue")
		f.waitEvent(t, "task_queued")
		if err := waitForFixturePolicy(h, policy); err != nil {
			t.Fatal(err)
		}
		<-time.After(opts.Tasks.ToolTimeout)
		unblock()
		if got := waitTurn(t, result, startupWait); got.err != nil {
			t.Fatal(got.err)
		}
		closeTree(t, h)
		f.taskReply(t, "call", "1", "deadline_exceeded")
	})
	t.Run("child settled before parent slot", func(t *testing.T) {
		args := wireObject{"prompt": wireSentinel}
		f := scriptedFixture(t, initPolicy(), toolUse("tool", hostTaskTool, args), callTask("call", 2, "tool", args),
			fixtureAction{Reply: "call"}, toolResult("tool"), finishTurn("completed"))
		h := openTaskFixture(t, f, "", driver.RuleBundle{})
		opts := noInteractions(t)
		opts.Tasks.ToolTimeout = 700 * time.Millisecond
		started, release := make(chan struct{}), make(chan struct{})
		deadline := make(chan time.Time, 1)
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		receiptLower := time.Now()
		opts.Tasks.Dispatch = func(ctx context.Context, work []driver.TaskWork) ([]driver.TaskResult, error) {
			wall := work[0].Deadline
			if wall.Before(receiptLower.Add(opts.Tasks.ToolTimeout)) || wall.After(time.Now().Add(opts.Tasks.ToolTimeout)) {
				t.Error("tool timeout did not shorten the wall clock from receipt")
			}
			deadline <- wall
			close(started)
			select {
			case <-release:
				return []driver.TaskResult{taskOutput("admitted", "late success")}, nil
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}
		result := runTurnAsync(h, t.Context(), turnInput, opts)
		await(t, started, "settled child awaiting parent slot")
		<-time.After(time.Until(<-deadline))
		checkNoNativeResponses(t, f, "call")
		unblock()
		if got := waitTurn(t, result, startupWait); got.err != nil {
			t.Fatal(got.err)
		}
		closeTree(t, h)
		data := f.taskReply(t, "call", "2", "deadline_exceeded")
		if data["task_id"] != "admitted" || data["result"] != "" {
			t.Fatal("late result lost admitted identity or was returned as success")
		}
	})
}

func TestClaudeHostTaskErrorReplyHonorsWriteDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, code      string
		args            wireObject
		requireApproval bool
	}{
		{"invalid arguments", "invalid_selection", wireObject{}, false},
		{"permission denied", "permission_unsupported", wireObject{"prompt": wireSentinel}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := scriptedFixture(t, initPolicy(), toolUse("tool", hostTaskTool, tc.args),
				callTask("call", 1, "tool", tc.args), fixtureAction{Reply: "call"})
			if tc.requireApproval {
				withTaskRule(t, f, "turn-script", "ask", hostTaskTool, false)
			}
			h := openTaskFixture(t, f, "", driver.RuleBundle{})
			started := make(chan struct{})
			var attempts atomic.Int32
			stdin := h.process.Stdin
			h.process.Stdin = interceptedStdin{stdin, func(line []byte) (int, error) {
				if bytes.Contains(line, []byte(`"request_id":"call"`)) {
					if !bytes.Contains(line, []byte(tc.code)) || !bytes.Contains(line, []byte(`"isError":true`)) {
						t.Error("write did not contain the expected MCP task error")
					}
					if attempts.Add(1) == 1 {
						close(started)
					}
					<-h.stopping
					return 0, io.ErrClosedPipe
				}
				return stdin.Write(line)
			}}
			opts := noTaskDispatch(t)
			opts.Tasks.ToolTimeout = 500 * time.Millisecond
			sealed := make(chan driver.Cancellation, 2)
			opts.Tasks.Cancel = func(signal driver.Cancellation) { sealed <- signal }
			beforeTurn := time.Now()
			result := runTurnAsync(h, t.Context(), turnInput, opts)
			await(t, started, "blocked MCP error response write")
			got := waitTurn(t, result, opts.Tasks.ToolTimeout+teardownWait)
			checkTurnError(t, got.err, context.DeadlineExceeded)
			checkTurnError(t, got.err, errWriteUnknown)
			confirmSeal(t, sealed, context.DeadlineExceeded, beforeTurn.Add(opts.Tasks.ToolTimeout))
			if attempts.Load() != 1 {
				t.Errorf("MCP error response attempted %d writes, want one", attempts.Load())
			}
			checkNoNativeResponses(t, f, "call")
			f.checkTurnReclaimed(t, h, 0, 0)
		})
	}
}

func TestClaudeHostTaskBoundsQueuedRequests(t *testing.T) {
	for _, tc := range []struct {
		name, argument, want string
		count                int
	}{
		{"count", wireSentinel, "pending control request limit", maxPendingRequests},
		{"bytes", strings.Repeat("x", 720<<10), "interaction buffer limit", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := wireObject{"command": wireSentinel}
			actions := []fixtureAction{initPolicy(), toolUse("shell", "Bash", input), approval("approval", "shell", "Bash", input),
				{Wait: "flood"}}
			args := wireObject{"prompt": tc.argument}
			for i := range tc.count {
				id := fmt.Sprintf("tool-%d", i)
				actions = append(actions, toolUse(id, hostTaskTool, args), callTask(id, i, id, args))
			}
			f := scriptedFixture(t, actions...)
			h := openTaskFixture(t, f, "", driver.RuleBundle{})
			opts := noTaskDispatch(t)
			entered := make(chan struct{})
			opts.Approve = func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				close(entered)
				<-ctx.Done()
				return driver.Allow, nil
			}
			result := runTurnAsync(h, t.Context(), turnInput, opts)
			await(t, entered, "approval preceding task flood")
			signalFixture(t, f, "flood")
			got := waitTurn(t, result, startupWait)
			checkTurnError(t, got.err, nil)
			if !strings.Contains(got.err.Error(), tc.want) {
				t.Errorf("wrong buffer failure: %v", got.err)
			}
			checkDecisionOrder(t, f)
		})
	}
}

func TestClaudeHostTaskBoundsStdoutQueueWhileEmitIsBlocked(t *testing.T) {
	actions := []fixtureAction{initPolicy(), deltaFrame("block Emit"), {Wait: "queue"}}
	for range maxPendingRequests + 1 {
		actions = append(actions, deltaFrame("queued delta"))
	}
	for i := range maxPendingRequests {
		actions = append(actions, mcpFrame(fmt.Sprintf("queued-%d", i), "tools/list", i, nil))
	}
	actions = append(actions, initPolicy(), fixtureAction{Wait: "overflow"},
		mcpFrame("overflow", "tools/list", maxPendingRequests, nil))
	f := scriptedFixture(t, actions...)
	h := openTaskFixture(t, f, "", driver.RuleBundle{})
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	opts := noTaskDispatch(t)
	opts.Emit = func(event driver.Event) {
		if event.Text == "block Emit" {
			close(entered)
			<-release
		}
	}
	sealed := make(chan driver.Cancellation, 2)
	opts.Tasks.Cancel = func(signal driver.Cancellation) { sealed <- signal }
	result := runTurnAsync(h, t.Context(), turnInput, opts)
	await(t, entered, "blocked Emit")
	policy := h.initTools.Load()
	signalFixture(t, f, "queue")
	if err := waitForFixturePolicy(h, policy); err != nil {
		t.Fatal(err)
	}
	trigger := time.Now()
	signalFixture(t, f, "overflow")
	select {
	case <-h.process.Done():
	case <-time.After(teardownWait):
		t.Fatal("stdout request overflow did not reclaim the process while Emit was blocked")
	}
	confirmSeal(t, sealed, errPendingRequestLimit, trigger)
	select {
	case <-result:
		t.Fatal("RunTurn returned before Emit was released")
	default:
	}
	unblock()
	got := waitTurn(t, result, teardownWait)
	checkTurnError(t, got.err, errPendingRequestLimit)
	f.checkTurnReclaimed(t, h, 0, 0)
	checkDecisionOrder(t, f)
}

func TestClaudeHostTaskBoundsBufferedOutput(t *testing.T) {
	args := wireObject{"prompt": wireSentinel}
	actions := []fixtureAction{initPolicy(), toolUse("tool", hostTaskTool, args), callTask("call", 1, "tool", args),
		{Wait: "flood"}}
	for range maxPendingRequests + 1 {
		actions = append(actions, deltaFrame("x"))
	}
	f := scriptedFixture(t, actions...)
	h := openTaskFixture(t, f, "", driver.RuleBundle{})
	started := make(chan struct{})
	opts := noInteractions(t)
	opts.Tasks.Dispatch = func(ctx context.Context, work []driver.TaskWork) ([]driver.TaskResult, error) {
		close(started)
		<-ctx.Done()
		return nil, context.Cause(ctx)
	}
	result := runTurnAsync(h, t.Context(), turnInput, opts)
	await(t, started, "task blocking buffered output")
	signalFixture(t, f, "flood")
	got := waitTurn(t, result, startupWait)
	checkTurnError(t, got.err, nil)
	if !strings.Contains(got.err.Error(), "interaction buffer limit") || got.text != "" {
		t.Fatal("over-limit output escaped while the task held the slot")
	}
	checkNoNativeResponses(t, f, "call")
}
