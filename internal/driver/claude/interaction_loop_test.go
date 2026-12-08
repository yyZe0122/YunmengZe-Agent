package claude

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

const optionWithSeparator = "Choice; with a separator"

func fixtureQuestions(n int) []wireObject {
	group := make([]wireObject, 0, n)
	for i := range n {
		group = append(group, wireObject{
			"question": fmt.Sprintf("Private question %d?", i+1), "header": "设置选择", "multiSelect": false,
			"options": []wireObject{
				{"label": optionWithSeparator, "description": "Private option description"},
				{"label": "Other choice", "description": "Another option"},
			},
		})
	}
	return group
}

func TestClaudeAnswersFourQuestionsInOneNativeReply(t *testing.T) {
	group := fixtureQuestions(4)
	input := wireObject{"questions": group}
	request := approval("r", "tool", "AskUserQuestion", input)
	request.Frame["request"].(wireObject)["requires_user_interaction"] = true
	f := scriptedFixture(t, initPolicy(), toolUse("tool", "AskUserQuestion", input), request,
		fixtureAction{Reply: "r"}, toolResult("tool"), finishTurn("completed"))
	want := []string{optionWithSeparator, "free-form;  punctuation, 中文!", "Other choice", "  exact text; "}
	answers := wireObject{}
	for i, question := range group {
		answers[question["question"].(string)] = want[i]
	}
	var calls []driver.Question
	var output []driver.Event
	opts := noInteractions(t)
	opts.Emit = func(event driver.Event) { output = append(output, event) }
	opts.Ask = func(_ context.Context, q driver.Question) (string, error) {
		at := len(calls)
		calls = append(calls, q)
		if at >= len(want) {
			return "", errors.New("fixture received extra question")
		}
		return want[at], nil
	}
	h := f.open(t)
	_, err := runWithBridge(h, t.Context(), turnInput, opts)
	if err != nil || len(calls) != 4 {
		t.Fatalf("four-question turn made %d calls: %v", len(calls), err)
	}
	closeTree(t, h)
	for i, call := range calls {
		if call.Multiple || !strings.Contains(call.Question, group[i]["question"].(string)) ||
			!strings.Contains(call.Question, "Private option description") || !slices.Equal(call.Options, []string{optionWithSeparator, "Other choice"}) {
			t.Errorf("question %d lost its private detail or label", i+1)
		}
	}
	got := f.decisions(t)
	if len(got) != 1 {
		t.Fatalf("native group replies = %d", len(got))
	}
	checkResponse(t, got[0], "r", wireObject{"behavior": "allow", "updatedInput": wireObject{"questions": group, "answers": answers}})
	checkRedacted(t, output, "Private question", optionWithSeparator, "Private option description", want[1])
}

func TestClaudeValidatesEntireQuestionGroupBeforePublishing(t *testing.T) {
	for _, mode := range []string{"duplicate prompt", "tail option count", "tail multi-select", "prefilled", "duplicate option",
		"empty option", "large display", "long header", "preview", "missing multi-select", "wrong field case"} {
		t.Run(mode, func(t *testing.T) {
			group := fixtureQuestions(4)
			last := group[3]
			options := last["options"].([]wireObject)
			input := wireObject{"questions": group}
			switch mode {
			case "duplicate prompt":
				last["question"] = group[0]["question"]
			case "tail option count":
				last["options"] = options[:1]
			case "tail multi-select":
				last["multiSelect"] = true
			case "prefilled":
				input["answers"] = wireObject{group[0]["question"].(string): wireSentinel}
			case "duplicate option":
				options[1]["label"] = options[0]["label"]
			case "empty option":
				options[1]["label"] = " "
			case "large display":
				options[1]["description"] = strings.Repeat("x", 4<<10)
			case "long header":
				last["header"] = strings.Repeat("星", 13)
			case "preview":
				options[1]["preview"] = wireSentinel
			case "missing multi-select":
				delete(last, "multiSelect")
			case "wrong field case":
				delete(last, "multiSelect")
				last["MultiSelect"] = false
			}
			f := scriptedFixture(t, initPolicy(), toolUse("tool", "AskUserQuestion", input), approval("r", "tool", "AskUserQuestion", input))
			_, err := runWithBridge(f.open(t), t.Context(), turnInput, noInteractions(t))
			checkTurnError(t, err, errQuestionGroup)
			if len(f.decisions(t)) != 0 {
				t.Fatal("invalid question group returned a native decision")
			}
		})
	}
}

func TestClaudeInvalidAnswerNeverReplies(t *testing.T) {
	for name, answer := range map[string]string{"empty": "", "oversized": strings.Repeat("x", (8<<10)+1), "invalid UTF-8": "\xff"} {
		t.Run(name, func(t *testing.T) {
			input := wireObject{"questions": fixtureQuestions(2)}
			f := scriptedFixture(t, initPolicy(), toolUse("tool", "AskUserQuestion", input), approval("r", "tool", "AskUserQuestion", input))
			opts := noInteractions(t)
			var calls atomic.Int32
			opts.Ask = func(context.Context, driver.Question) (string, error) {
				calls.Add(1)
				return answer, nil
			}
			_, err := runWithBridge(f.open(t), t.Context(), turnInput, opts)
			checkTurnError(t, err, nil)
			if calls.Load() != 1 || len(f.decisions(t)) != 0 {
				t.Fatal("invalid answer was forwarded or a second question was published")
			}
		})
	}
}

func TestClaudeSerializesApprovalsQuestionsAndBufferedOutput(t *testing.T) {
	shell := wireObject{"command": wireSentinel}
	write := wireObject{"file_path": "example.txt", "content": wireSentinel}
	questions := wireObject{"questions": fixtureQuestions(2)}
	f := scriptedFixture(t, initPolicy(), toolUse("t1", "Bash", shell), approval("r1", "t1", "Bash", shell),
		fixtureAction{Wait: "burst"},
		approval("r2", "t2", "AskUserQuestion", questions), toolUse("t2", "AskUserQuestion", questions),
		toolUse("t3", "Write", write), approval("r3", "t3", "Write", write),
		deltaFrame("streamed "), deltaFrame("while waiting"), fixtureAction{Signal: "burst_sent"},
		fixtureAction{Reply: "r1"}, toolResult("t1"), fixtureAction{Reply: "r2"}, toolResult("t2"),
		fixtureAction{Reply: "r3"}, toolResult("t3"),
		rootFrame("assistant", wireObject{"message": wireObject{
			"role": "assistant", "content": []wireObject{{"type": "text", "text": "streamed while waiting."}},
		}}), finishTurn("completed"))
	h := f.open(t)
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	trace := make(chan string, 16)
	opts := driver.TurnOptions{
		Approve: func(ctx context.Context, req driver.ApprovalRequest) (driver.ApprovalDecision, error) {
			if req.Effects == driver.Shell {
				trace <- "shell"
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return "", context.Cause(ctx)
				}
			} else {
				trace <- "write"
			}
			return driver.Allow, nil
		},
		Ask: func(_ context.Context, q driver.Question) (string, error) {
			switch {
			case strings.Contains(q.Question, "Private question 1?"):
				trace <- "question 1"
			case strings.Contains(q.Question, "Private question 2?"):
				trace <- "question 2"
			default:
				t.Error("unexpected private question")
			}
			return optionWithSeparator, nil
		},
		Emit: func(event driver.Event) {
			if event.Type == "delta" {
				trace <- event.Text
			}
		},
	}
	result := runTurnAsync(h, t.Context(), turnInput, opts)
	await(t, started, "first approval")
	signalFixture(t, f, "burst")
	f.waitEvent(t, "burst_sent")
	if len(trace) != 1 {
		t.Fatal("later callbacks or root output reached the host before slot reacquisition")
	}
	unblock()
	got := waitTurn(t, result, startupWait)
	if got.err != nil || got.text != "streamed while waiting." {
		t.Fatalf("root output = %q, error = %v", got.text, got.err)
	}
	closeTree(t, h)
	var order []string
	for len(trace) != 0 {
		order = append(order, <-trace)
	}
	want := []string{"shell", "streamed ", "while waiting", "question 1", "question 2", "write", "."}
	if !slices.Equal(order, want) {
		t.Fatalf("callback and output order = %v, want %v", order, want)
	}
	checkDecisionOrder(t, f, "r1", "r2", "r3")
}

func TestClaudeRejectsConflictingQueuedRequestWhileHeadAwaitsAnswer(t *testing.T) {
	input := wireObject{"command": wireSentinel}
	conflicting := wireObject{"command": wireSentinel + " changed"}
	f := scriptedFixture(t, initPolicy(), toolUse("t1", "Bash", input), approval("r1", "t1", "Bash", input),
		fixtureAction{Wait: "conflict"}, toolUse("t2", "Bash", input), approval("r2", "t2", "Bash", conflicting))
	h := f.open(t)
	entered := make(chan struct{})
	sealed := make(chan driver.Cancellation, 1)
	opts := noInteractions(t)
	opts.Approve = func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
		close(entered)
		<-ctx.Done()
		return driver.Allow, nil
	}
	opts.Tasks.Cancel = func(signal driver.Cancellation) { sealed <- signal }
	result := runTurnAsync(h, t.Context(), turnInput, opts)
	await(t, entered, "first pending approval")
	trigger := time.Now()
	signalFixture(t, f, "conflict")
	got := waitTurn(t, result, teardownWait)
	checkTurnError(t, got.err, errToolOwnership)
	confirmSeal(t, sealed, errToolOwnership, trigger)
	checkDecisionOrder(t, f)
	checkNoNativeResponses(t, f, "r1")
	f.checkTurnReclaimed(t, h, 0, 0)
}

func TestClaudeDiscardsBufferedOutputOnBridgeFailure(t *testing.T) {
	for _, name := range []string{"Bash", "AskUserQuestion"} {
		t.Run(name, func(t *testing.T) {
			input := wireObject{"command": wireSentinel}
			failure := errors.New("host could not reacquire its execution slot")
			if name == "AskUserQuestion" {
				input = wireObject{"questions": fixtureQuestions(1)}
				failure = errors.New("host could not commit running state")
			}
			f := scriptedFixture(t, initPolicy(), toolUse("tool", name, input), approval("r", "tool", name, input),
				fixtureAction{Wait: "delta"}, deltaFrame(wireSentinel), initPolicy())
			h := f.open(t)
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			fail := func(ctx context.Context) error {
				close(entered)
				select {
				case <-release:
					return failure
				case <-ctx.Done():
					return context.Cause(ctx)
				}
			}
			var emitted strings.Builder
			opts := noInteractions(t)
			opts.Emit = func(event driver.Event) {
				if event.Type == "delta" {
					emitted.WriteString(event.Text)
				}
			}
			if name == "Bash" {
				opts.Approve = func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
					return driver.Allow, fail(ctx)
				}
			} else {
				opts.Ask = func(ctx context.Context, _ driver.Question) (string, error) {
					return optionWithSeparator, fail(ctx)
				}
			}
			result := runTurnAsync(h, t.Context(), turnInput, opts)
			await(t, entered, "bridge callback")
			before := h.initTools.Load()
			signalFixture(t, f, "delta")
			if err := waitForFixturePolicy(h, before); err != nil {
				t.Fatal(err)
			}
			unblock()
			got := waitTurn(t, result, teardownWait)
			checkTurnError(t, got.err, failure)
			if got.text != "" || emitted.Len() != 0 {
				t.Fatalf("failed callback released %d bytes to Emit and %d bytes in RunTurn", emitted.Len(), len(got.text))
			}
			checkNoNativeResponses(t, f, "r")
		})
	}
}

func TestClaudeQueuedWithdrawalOnlyRemovesItsOwnRequest(t *testing.T) {
	input := wireObject{"command": wireSentinel}
	f := scriptedFixture(t, initPolicy(), toolUse("t1", "Bash", input), approval("r1", "t1", "Bash", input),
		fixtureAction{Wait: "enqueue"}, toolUse("t2", "Bash", input), approval("r2", "t2", "Bash", input),
		cancelRequest("unknown"), cancelRequest("r2"), toolUse("t3", "Bash", input), approval("r3", "t3", "Bash", input),
		fixtureAction{Signal: "queued_cancel_sent"}, fixtureAction{Reply: "r1"}, toolResult("t1"),
		fixtureAction{Reply: "r3"}, toolResult("t3"), finishTurn("completed"))
	h := f.open(t)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var calls atomic.Int32
	opts := noInteractions(t)
	opts.Approve = func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return "", context.Cause(ctx)
			}
		}
		return driver.Allow, nil
	}
	opts.Tasks.Cancel = func(driver.Cancellation) { t.Error("queued withdrawal sealed the turn") }
	run := runTurnAsync(h, t.Context(), turnInput, opts)
	await(t, entered, "first occupied ledger entry")
	signalFixture(t, f, "enqueue")
	f.waitEvent(t, "queued_cancel_sent")
	unblock()
	if got := waitTurn(t, run, startupWait); got.err != nil || calls.Load() != 2 {
		t.Fatalf("queued withdrawal: callbacks = %d, error = %v", calls.Load(), got.err)
	}
	closeTree(t, h)
	checkDecisionOrder(t, f, "r1", "r3")
	checkNoNativeResponses(t, f, "r2", "unknown")
}

func TestClaudeCompletedWithdrawalAllowsNextRequest(t *testing.T) {
	input := wireObject{"command": wireSentinel}
	f := scriptedFixture(t, initPolicy(), toolUse("t1", "Bash", input), approval("r1", "t1", "Bash", input),
		toolUse("t2", "Bash", input), approval("r2", "t2", "Bash", input),
		fixtureAction{Reply: "r1"}, cancelRequest("r1"), initPolicy(), toolResult("t1"),
		fixtureAction{Reply: "r2"}, toolResult("t2"), finishTurn("completed"))
	h := f.open(t)
	stdin := h.process.Stdin
	var firstDecision atomic.Bool
	h.process.Stdin = interceptedStdin{stdin, func(line []byte) (int, error) {
		if bytes.Contains(line, []byte(`"request_id":"r1"`)) {
			firstDecision.Store(true)
		}
		before := h.initTools.Load()
		n, err := stdin.Write(line)
		if err == nil && bytes.Equal(line, []byte{'\n'}) && firstDecision.CompareAndSwap(true, false) {
			// The peer has the complete reply, but the writer cannot report it
			// until the reader hands the withdrawal to the turn loop.
			err = waitForFixturePolicy(h, before)
		}
		return n, err
	}}
	var calls atomic.Int32
	opts := noInteractions(t)
	opts.Approve = func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
		calls.Add(1)
		return driver.Allow, nil
	}
	opts.Tasks.Cancel = func(driver.Cancellation) { t.Error("completed withdrawal sealed the turn") }
	got := waitTurn(t, runTurnAsync(h, t.Context(), turnInput, opts), startupWait)
	if got.err != nil || calls.Load() != 2 {
		t.Fatalf("completed withdrawal: callbacks = %d, error = %v", calls.Load(), got.err)
	}
	closeTree(t, h)
	checkDecisionOrder(t, f, "r1", "r2")
	var firstReplies int
	for _, event := range f.eventsOf(t, "input:control_response") {
		if event.ResponseID == "r1" {
			firstReplies++
		}
	}
	if firstReplies != 1 {
		t.Fatalf("completed withdrawal produced %d responses to r1, want 1", firstReplies)
	}
}

func TestClaudeActiveWithdrawalSealsBeforeWakingBridge(t *testing.T) {
	for _, phase := range []string{"building", "awaiting answer", "consumed and awaiting slot", "half answered group"} {
		t.Run(phase, func(t *testing.T) {
			input, name := wireObject{"command": wireSentinel}, "Bash"
			if phase == "half answered group" {
				input, name = wireObject{"questions": fixtureQuestions(2)}, "AskUserQuestion"
			}
			f := scriptedFixture(t, initPolicy(), toolUse("tool", name, input), approval("r", "tool", name, input),
				fixtureAction{Wait: "withdraw"}, cancelRequest("r"))
			h := f.open(t)
			entered, commit, awaiting := make(chan struct{}), make(chan struct{}), make(chan struct{})
			consume, consumed, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
			sealed := make(chan driver.Cancellation, 1)
			var wasSealed atomic.Bool
			wait := func(ctx context.Context) {
				defer func() {
					if !wasSealed.Load() {
						t.Error("bridge awakened before host cancellation sealed the call")
					}
					close(returned)
				}()
				close(entered)
				select {
				case <-commit:
				case <-ctx.Done():
					return
				}
				close(awaiting)
				select {
				case <-consume:
					close(consumed)
				case <-ctx.Done():
					return
				}
				<-ctx.Done()
			}
			opts := noInteractions(t)
			opts.Approve = func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				wait(ctx)
				return driver.Allow, nil
			}
			if phase == "half answered group" {
				opts.Ask = func(ctx context.Context, q driver.Question) (string, error) {
					if strings.Contains(q.Question, "Private question 2?") {
						wait(ctx)
					}
					return optionWithSeparator, nil
				}
			}
			opts.Tasks.Cancel = func(signal driver.Cancellation) {
				wasSealed.Store(true)
				sealed <- signal
			}
			result := runTurnAsync(h, t.Context(), turnInput, opts)
			await(t, entered, "ledger callback")
			if phase != "building" {
				close(commit)
				await(t, awaiting, "committed ledger entry awaiting answer")
			}
			if phase == "consumed and awaiting slot" {
				close(consume)
				await(t, consumed, "consumed answer awaiting slot")
			}
			trigger := time.Now()
			signalFixture(t, f, "withdraw")
			got := waitTurn(t, result, teardownWait)
			checkTurnError(t, got.err, errWithdrawn)
			await(t, returned, "cancelled callback")
			if phase == "building" {
				select {
				case <-awaiting:
					t.Fatal("withdrawal during construction reached the pending ledger")
				default:
				}
			}
			confirmSeal(t, sealed, errWithdrawn, trigger)
			checkDecisionOrder(t, f)
			checkNoNativeResponses(t, f, "r")
			f.checkTurnReclaimed(t, h, 1, 0)
		})
	}
}

func TestClaudeWithdrawalAndBrokenPipeNeverRepeatResponse(t *testing.T) {
	for _, mode := range []string{"withdraw", "broken pipe", "unconfirmed delimiter", "failed delimiter"} {
		t.Run(mode, func(t *testing.T) {
			input := wireObject{"file_path": "example.txt", "content": strings.Repeat("x", 768<<10) + wireSentinel}
			if mode == "unconfirmed delimiter" || mode == "failed delimiter" {
				input["content"] = wireSentinel
			}
			actions := []fixtureAction{initPolicy(), toolUse("tool", "Write", input), approval("r", "tool", "Write", input),
				{Peek: true}, {Signal: "response_prefix_read"}}
			switch mode {
			case "withdraw":
				actions = append(actions, cancelRequest("r"), fixtureAction{Wait: "sealed"})
			case "broken pipe":
				actions = append(actions, fixtureAction{BreakInput: true})
			case "unconfirmed delimiter", "failed delimiter":
				// Drain the body so even an unbuffered pipe can reach the delimiter.
				actions = append(actions, fixtureAction{Wait: "delimiter"}, cancelRequest("r"), fixtureAction{Wait: "sealed"})
			}
			f := scriptedFixture(t, actions...)
			h := f.open(t)
			stdin := h.process.Stdin
			var attempts, delimiters atomic.Int32
			var failedAt atomic.Int64
			h.process.Stdin = interceptedStdin{stdin, func(line []byte) (int, error) {
				if bytes.Contains(line, []byte(`"request_id":"r"`)) {
					attempts.Add(1)
				}
				if (mode == "unconfirmed delimiter" || mode == "failed delimiter") && attempts.Load() != 0 && bytes.Equal(line, []byte{'\n'}) {
					delimiters.Add(1)
					if err := os.WriteFile(filepath.Join(f.workspace, "fixture-delimiter"), nil, 0o600); err != nil {
						return 0, err
					}
					if mode == "failed delimiter" {
						time.Sleep(25 * time.Millisecond)
						failedAt.Store(time.Now().UnixNano())
						return 0, io.ErrClosedPipe
					}
					<-h.stopping
					return 0, io.ErrClosedPipe
				}
				return stdin.Write(line)
			}}
			opts := noInteractions(t)
			opts.Approve = func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				return driver.Allow, nil
			}
			sealed := make(chan driver.Cancellation, 1)
			opts.Tasks.Cancel = func(signal driver.Cancellation) {
				if mode == "unconfirmed delimiter" && (time.Since(signal.At) < pipeSettleWait || !errors.Is(signal.Cause, errWriteUnknown)) {
					t.Errorf("uncertain delimiter was not settled within the write bound: %v", signal.Cause)
				}
				if mode == "failed delimiter" {
					if errTime := failedAt.Load(); errTime != 0 && signal.At.UnixNano() > errTime {
						t.Errorf("delimiter error displaced the earlier withdrawal time: %v", signal.At)
					}
					if !errors.Is(signal.Cause, errWithdrawn) || !errors.Is(signal.Cause, errWriteUnknown) {
						t.Errorf("delimiter error lost withdrawal or write cause: %v", signal.Cause)
					}
				}
				sealed <- signal
				// Let the peer drain stdin only after withdrawal has been latched.
				if err := os.WriteFile(filepath.Join(f.workspace, "fixture-sealed"), nil, 0o600); err != nil {
					t.Error(err)
				}
			}
			result := runTurnAsync(h, t.Context(), turnInput, opts)
			f.waitEvent(t, "response_prefix_read")
			got := waitTurn(t, result, teardownWait)
			checkTurnError(t, got.err, errWriteUnknown)
			var cause error = errWriteUnknown
			if mode != "broken pipe" {
				cause = errWithdrawn
				if !errors.Is(got.err, cause) {
					t.Fatalf("unknown response lost the withdrawal cause: %v", got.err)
				}
			}
			confirmSeal(t, sealed, cause, time.Time{})
			checkDecisionOrder(t, f)
			checkNoNativeResponses(t, f, "r")
			if attempts.Load() != 1 || ((mode == "unconfirmed delimiter" || mode == "failed delimiter") && delimiters.Load() != 1) {
				t.Fatalf("write attempts = %d, delimiter attempts = %d", attempts.Load(), delimiters.Load())
			}
			f.checkTurnReclaimed(t, h, 0, 0)
		})
	}
}

func TestClaudePendingTerminalsSealAndReclaim(t *testing.T) {
	for _, tc := range []struct {
		name     string
		terminal fixtureAction
		want     error
	}{
		{"early success", finishTurn("completed"), errUnresolved},
		{"official interrupt", finishTurn("interrupted"), ErrInterrupted},
		{"EOF", fixtureAction{CloseOutput: true}, errProcessExit},
		{"root exit with pipe holder", fixtureAction{Exit: true}, errProcessExit},
		{"permission drift", rootFrame("system", wireObject{"subtype": "status", "permissionMode": "acceptEdits"}), errPermissionPolicy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := wireObject{"command": wireSentinel}
			actions := []fixtureAction{initPolicy()}
			descendants := 0
			if tc.terminal.Exit {
				actions = append(actions, fixtureAction{Descendant: true})
				descendants++
			}
			actions = append(actions, toolUse("tool", "Bash", input), approval("r", "tool", "Bash", input),
				fixtureAction{Wait: "end"}, tc.terminal)
			f := scriptedFixture(t, actions...)
			h := f.open(t)
			entered := make(chan struct{})
			sealed := make(chan driver.Cancellation, 1)
			opts := noInteractions(t)
			opts.Tasks.Cancel = func(signal driver.Cancellation) { sealed <- signal }
			opts.Approve = func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				close(entered)
				<-ctx.Done()
				return driver.Allow, nil
			}
			result := runTurnAsync(h, t.Context(), turnInput, opts)
			await(t, entered, "pending approval")
			if descendants != 0 {
				f.waitEvent(t, "descendant")
			}
			trigger := time.Now()
			signalFixture(t, f, "end")
			got := waitTurn(t, result, teardownWait)
			checkTurnError(t, got.err, tc.want)
			if errors.Is(got.err, context.Canceled) != errors.Is(tc.want, ErrInterrupted) {
				t.Fatalf("unexpected cancellation classification: %v", got.err)
			}
			confirmSeal(t, sealed, tc.want, trigger)
			checkDecisionOrder(t, f)
			f.checkTurnReclaimed(t, h, 0, descendants)
		})
	}
}

func TestClaudeStreamFailureReclaimsWhileEmitIsBlocked(t *testing.T) {
	f := scriptedFixture(t, initPolicy(), fixtureAction{DescendantWithoutStdout: true}, deltaFrame("before EOF"),
		fixtureAction{Wait: "close-output"}, deltaFrame("buffered before EOF"), fixtureAction{CloseOutput: true}, fixtureAction{Wait: "keep-root-alive"})
	h := f.open(t)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	sealed := make(chan driver.Cancellation, 2)
	opts := noInteractions(t)
	opts.Tasks.Cancel = func(signal driver.Cancellation) { sealed <- signal }
	opts.Emit = func(event driver.Event) {
		if event.Type == "delta" {
			close(entered)
			<-release
		}
	}
	result := runTurnAsync(h, t.Context(), turnInput, opts)
	await(t, entered, "blocked Emit")
	child := f.waitEvent(t, "descendant")
	if gone, err := processExited(child.PID); gone || err != nil {
		t.Fatalf("descendant exited before EOF: %v", err)
	}
	trigger := time.Now()
	signalFixture(t, f, "close-output")
	var failure driver.Cancellation
	select {
	case failure = <-sealed:
	case <-time.After(time.Until(trigger.Add(teardownWait))):
		t.Fatal("stdout EOF did not seal the host call while Emit was blocked")
	}
	var observed driver.Cancellation
	if !errors.As(h.streamErr, &observed) || !errors.Is(failure.Cause, errProcessExit) ||
		failure.At.Before(trigger) || failure.At != observed.At {
		t.Fatalf("fault lost its source or observation time: %+v", failure)
	}
	deadline := failure.At.Add(teardownWait)
	cutoff := time.NewTimer(time.Until(deadline))
	defer cutoff.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for h.ReclaimScope() != proctree.Tree {
		select {
		case <-poll.C:
		case <-cutoff.C:
			t.Fatal("process tree was not reclaimed by the stdout fault cutoff")
		}
	}
	f.checkTurnReclaimed(t, h, 0, 1)
	if time.Now().After(deadline) {
		t.Fatal("stdout fault cleanup exceeded the original cutoff")
	}
	select {
	case <-result:
		t.Fatal("RunTurn returned before Emit was released")
	default:
	}
	unblock()
	got := waitTurn(t, result, teardownWait)
	checkTurnError(t, got.err, errProcessExit)
	var returned driver.Cancellation
	if !errors.As(got.err, &returned) || returned.At != failure.At {
		t.Fatalf("RunTurn lost the original fault time: %v", got.err)
	}
	select {
	case duplicate := <-sealed:
		t.Fatalf("driver sealed the call twice: %v", duplicate)
	default:
	}
}

func TestClaudeHostShutdownAndDeadlineWinWhileWaitingForSlot(t *testing.T) {
	for _, mode := range []string{"shutdown", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			input := wireObject{"command": wireSentinel}
			f := scriptedFixture(t, initPolicy(), toolUse("tool", "Bash", input), approval("r", "tool", "Bash", input))
			binding, shutdown := context.WithCancelCause(t.Context())
			defer shutdown(context.Canceled)
			h := f.bindTurn(t, binding, "", driver.RuleBundle{})
			ctx := t.Context()
			if mode == "deadline" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, time.Second)
				defer stop()
			}
			consumed := make(chan struct{})
			opts := noInteractions(t)
			opts.Approve = func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				close(consumed)
				<-ctx.Done()
				return driver.Allow, nil
			}
			opts.Tasks.Cancel = func(driver.Cancellation) { t.Error("driver replaced a host cancellation") }
			result := runTurnAsync(h, ctx, turnInput, opts)
			await(t, consumed, "consumed decision awaiting slot")
			var cause error = context.DeadlineExceeded
			if mode == "shutdown" {
				cause = errors.New("host shutdown")
				shutdown(driver.Cancellation{At: time.Now(), Cause: cause})
			}
			got := waitTurn(t, result, teardownWait)
			checkTurnError(t, got.err, cause)
			if errors.Is(got.err, ErrInterrupted) {
				t.Error("host cancellation reported as a backend interruption")
			}
			checkDecisionOrder(t, f)
			f.checkTurnReclaimed(t, h, 1, 0)
		})
	}
}

func TestClaudeBoundsEarlyRequestsAndBufferedOutput(t *testing.T) {
	t.Run("pending requests", func(t *testing.T) {
		actions := []fixtureAction{initPolicy()}
		for i := range maxPendingRequests + 1 {
			id := fmt.Sprintf("request-%d", i)
			actions = append(actions, approval(id, id, "Bash", wireObject{"command": wireSentinel}))
		}
		f := scriptedFixture(t, actions...)
		_, err := runWithBridge(f.open(t), t.Context(), turnInput, noInteractions(t))
		if err == nil || !strings.Contains(err.Error(), "pending control request limit") {
			t.Fatalf("early request overflow: %v", err)
		}
		checkDecisionOrder(t, f)
	})
	t.Run("buffered output", func(t *testing.T) {
		input := wireObject{"command": wireSentinel}
		chunk := strings.Repeat("x", 768<<10)
		f := scriptedFixture(t, initPolicy(), toolUse("tool", "Bash", input), approval("r", "tool", "Bash", input),
			fixtureAction{Wait: "overflow"}, deltaFrame(chunk), deltaFrame(chunk), deltaFrame(chunk))
		h := f.open(t)
		entered := make(chan struct{})
		opts := noInteractions(t)
		opts.Approve = func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
			close(entered)
			<-ctx.Done()
			return driver.Allow, nil
		}
		opts.Emit = func(event driver.Event) {
			if event.Type == "delta" {
				t.Error("buffered output escaped while slot was held by the bridge")
			}
		}
		result := runTurnAsync(h, t.Context(), turnInput, opts)
		await(t, entered, "pending approval")
		signalFixture(t, f, "overflow")
		got := waitTurn(t, result, teardownWait)
		if got.err == nil || !strings.Contains(got.err.Error(), "interaction buffer limit") || got.text != "" {
			t.Fatalf("output overflow: returned %d bytes, error = %v", len(got.text), got.err)
		}
		checkDecisionOrder(t, f)
	})
}

func TestClaudeApprovalsRequireCurrentReplayAndHandoffReceipt(t *testing.T) {
	input := wireObject{"command": wireSentinel}
	t.Run("resume before replay", func(t *testing.T) {
		f := scriptedFixture(t, initPolicy(), toolUse("tool", "Bash", input), approval("r", "tool", "Bash", input))
		open := f.open(t)
		closeTree(t, open)
		f.setMode(t, "turn-script-before-replay")
		h := f.bindTurn(t, t.Context(), open.Ref(), driver.RuleBundle{})
		_, err := runWithBridge(h, t.Context(), turnInput, noInteractions(t))
		checkTurnError(t, err, errControlRequest)
		checkDecisionOrder(t, f)
	})
	t.Run("handoff before replay", func(t *testing.T) {
		f := scriptedFixture(t, initPolicy(), toolUse("tool", "Bash", input), approval("r", "tool", "Bash", input))
		f.setMode(t, "turn-script-before-replay")
		h := f.open(t)
		handoff := newHandoff(t)
		opts := noInteractions(t)
		opts.Handoff = &handoff
		opts.HandoffApplied = func(string) error {
			t.Error("handoff receipt ran before replay")
			return nil
		}
		_, err := runWithBridge(h, t.Context(), turnInput, opts)
		checkTurnError(t, err, driver.HandoffUnconfirmed)
		checkDecisionOrder(t, f)
	})
	t.Run("waiting for handoff receipt", func(t *testing.T) {
		f := scriptedFixture(t, approval("r", "tool", "Bash", input), fixtureAction{Signal: "approval_sent"},
			initPolicy(), toolUse("tool", "Bash", input), fixtureAction{Reply: "r"}, toolResult("tool"), finishTurn("completed"))
		h := f.open(t)
		handoff := newHandoff(t)
		entered, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		var receipt, approved atomic.Bool
		opts := driver.TurnOptions{
			Handoff: &handoff, HandoffApplied: func(string) error {
				close(entered)
				<-release
				receipt.Store(true)
				return nil
			},
			Approve: func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				if !receipt.Load() {
					t.Error("approval entered before handoff receipt was committed")
				}
				approved.Store(true)
				return driver.Allow, nil
			},
		}
		result := runTurnAsync(h, t.Context(), turnInput, opts)
		await(t, entered, "handoff receipt callback")
		f.waitEvent(t, "approval_sent")
		if approved.Load() {
			t.Error("approval published while receipt callback remained blocked")
		}
		unblock()
		if got := waitTurn(t, result, startupWait); got.err != nil || !approved.Load() {
			t.Fatalf("handoff turn did not deliver one approval after the receipt: %v", got.err)
		}
		closeTree(t, h)
		checkDecisionOrder(t, f, "r")
	})
}

func checkDecisionOrder(t *testing.T, f fixture, want ...string) {
	t.Helper()
	var got []string
	for _, decision := range f.decisions(t) {
		got = append(got, decision.ResponseID)
	}
	if !slices.Equal(got, want) {
		t.Errorf("native response order = %v, want %v", got, want)
	}
}

func checkNoNativeResponses(t *testing.T, f fixture, ids ...string) {
	t.Helper()
	for _, event := range f.eventsOf(t, "input:control_response") {
		if slices.Contains(ids, event.ResponseID) {
			t.Errorf("request %q received a native %q response", event.ResponseID, event.ResponseSubtype)
		}
	}
}

type interceptedStdin struct {
	io.WriteCloser
	write func([]byte) (int, error)
}

func (w interceptedStdin) Write(line []byte) (int, error) { return w.write(line) }

// A repeated system/init marks that the reader handed off the previous frame.
func waitForFixturePolicy(h *Handle, before *reportedTools) error {
	timer := time.NewTimer(startupWait)
	defer timer.Stop()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for h.initTools.Load() == before {
		select {
		case <-poll.C:
		case <-h.stopping:
			return errClosing
		case <-timer.C:
			return errors.New("fixture policy checkpoint did not arrive")
		}
	}
	return nil
}

func await(t *testing.T, ready <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ready:
	case <-time.After(startupWait):
		t.Fatalf("fixture did not reach %s", what)
	}
}

func confirmSeal(t *testing.T, seen <-chan driver.Cancellation, cause error, trigger time.Time) {
	t.Helper()
	select {
	case got := <-seen:
		if !errors.Is(got.Cause, cause) || got.At.IsZero() || got.At.Before(trigger) || time.Since(got.At) > teardownWait {
			t.Fatalf("unexpected cancellation signal: %+v", got)
		}
	default:
		t.Fatal("driver did not seal the host call")
	}
	select {
	case got := <-seen:
		t.Fatalf("driver sealed its call twice: %v", got)
	default:
	}
}
