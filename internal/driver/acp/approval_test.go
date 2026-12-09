package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

func readCall(id string) json.RawMessage {
	return wireUpdate(opaqueRef, fileCall(id, "read", "notes.txt"))
}

func readPermissionFrame(id any, tool string) json.RawMessage {
	return filePermission(id, tool, "Read", "notes.txt")
}

func assistantOutput(text string) json.RawMessage {
	return wireUpdate(opaqueRef, messageChunk("agent_message_chunk", text))
}

func TestPermissionWaitsForLiveToolEvidence(t *testing.T) {
	for _, lazy := range []bool{false, true} {
		name := "request before tool creation"
		if lazy {
			name = "lazy pending tool and delta before full input"
		}
		t.Run(name, func(t *testing.T) {
			const tool = "20:read"
			f := approvalScript(t, true, func(fixture) []permissionStep {
				first := []json.RawMessage{readPermissionFrame(11, tool)}
				start := fileCall(tool, "read", "notes.txt")
				if lazy {
					first = append(first,
						wireUpdate(opaqueRef, wireObject{"sessionUpdate": "tool_call", "status": "pending", "toolCallId": tool, "title": "tool", "kind": "other"}),
						wireUpdate(opaqueRef, wireObject{"sessionUpdate": "tool_call_update", "status": "in_progress", "toolCallId": tool,
							"content": []wireObject{permissionBlock(wireSecret)}}))
					start["sessionUpdate"] = "tool_call_update"
				}
				return []permissionStep{
					{Frames: first, Signal: "permission-before-start", Gate: "evidence"},
					{Frames: []json.RawMessage{wireUpdate(opaqueRef, start)}, Read: 1, Action: "end_turn"},
				}
			})
			h := f.open(t, t.Context())
			called := make(chan driver.ApprovalRequest, 1)
			turn := runAsync(h, t.Context(), turnInput, driver.TurnOptions{
				Approve: func(_ context.Context, req driver.ApprovalRequest) (driver.ApprovalDecision, error) {
					called <- req
					return driver.Allow, nil
				},
			})
			f.waitEvent(t, "permission-before-start", "")
			select {
			case <-called:
				t.Fatal("approval started without live input evidence")
			case <-time.After(30 * time.Millisecond):
			}
			f.releasePermissionGate(t, "evidence")
			if req := waitForResult(t, called); req.Summary != "Read "+filepath.Join(f.workspace, "notes.txt") {
				t.Fatalf("unexpected approval %+v", req)
			}
			if result := waitForResult(t, turn); result.err != nil {
				t.Fatalf("turn = %+v", result)
			}
			requireTreeClose(t, h)
			_, replies := f.transcript(t, "initialize", "session/new", "session/prompt")
			if len(replies) != 1 {
				t.Fatalf("permission replies = %d", len(replies))
			}
			requirePermissionResult(t, replies[0], "11", "approve_once")
		})
	}
}

func TestPermissionRejectsUnownedTools(t *testing.T) {
	for _, tc := range []struct {
		name   string
		frames []json.RawMessage
	}{
		{"isolated permission", []json.RawMessage{readPermissionFrame(12, "20:absent")}},
		{"wrong session", []json.RawMessage{readCall("20:tool"), wirePermission(12, "another/session", wireObject{"toolCallId": "20:tool", "title": "Read"}, wireOptions())}},
		{"terminal tool", []json.RawMessage{readCall("20:tool"), wireUpdate(opaqueRef, wireObject{
			"sessionUpdate": "tool_call_update", "toolCallId": "20:tool", "status": "completed",
		}), readPermissionFrame(12, "20:tool")}},
		{"different Kimi turn", []json.RawMessage{readCall("20:root"), readCall("21:autonomous"), readPermissionFrame(12, "21:autonomous")}},
		{"unrecognized Kimi ownership", []json.RawMessage{readCall("unscoped"), readPermissionFrame(12, "unscoped")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := approvalScript(t, true, func(fixture) []permissionStep { return []permissionStep{{Frames: tc.frames}} })
			h := f.open(t, t.Context())
			assertNoApproval(t, h, errPermission)
			requireClientRejection(t, permissionFaultReplies(t, f), "12")
		})
	}
}

func TestPermissionRejectsBindingHistoryAndIdleTools(t *testing.T) {
	for _, tc := range []struct {
		name, bind string
		idle       bool
	}{
		{name: "load history", bind: "session/load"},
		{name: "idle autonomous turn", bind: "session/new", idle: true},
		{name: "live new binding turn", bind: "session/new"},
		{name: "live resume binding turn", bind: "session/resume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := turnScenario("permissions")
			options := kimiModeOptions(testModel, "mode", "mode", kimiDefaultMode)
			s.SessionResult = bindingResult(opaqueRef, options)
			ref := ""
			if tc.bind != "session/new" {
				ref = opaqueRef
				s.SessionResult = bindingResult("", options)
			}
			tool := "21:new-autonomous-tool"
			prior := []json.RawMessage{asJSON(fileCall("21:prior-tool", "read", "notes.txt"))}
			switch {
			case tc.bind == "session/load":
				s.InitializeResult = json.RawMessage(loadOnly)
				s.HistoryUpdates = prior
				tool = "21:prior-tool"
			case tc.idle:
				s.IdleUpdates = prior
			default:
				s.BindingUpdates = prior
			}
			s.PermissionSteps = []permissionStep{{Frames: []json.RawMessage{readCall(tool), readPermissionFrame("old", tool)}, Read: 1, Action: "end_turn"}}
			f := namedKimi(t, newFixture(t, s))
			h := bindTestTurn(t, f.backend().WithVerifiedRuleFreeRef(ref), f.spec(ref))
			if tc.idle {
				f.waitEvent(t, "idle-written", "")
			}
			assertNoApproval(t, h, errPermission)
			methods := []string{"initialize", tc.bind, "session/prompt"}
			for _, event := range f.events(t) {
				if event.Kind == "recv" && event.Message.Method == "session/cancel" {
					methods = append(methods, "session/cancel")
					break
				}
			}
			_, replies := f.transcript(t, methods...)
			requireClientRejection(t, replies, `"old"`)
		})
	}
}

func TestPermissionUsesFullToolIDForLoadHistory(t *testing.T) {
	const active = "21:active-tool"
	s := turnScenario("permissions")
	s.InitializeResult = json.RawMessage(loadOnly)
	s.SessionResult = bindingResult("", kimiModeOptions(testModel, "mode", "mode", kimiDefaultMode))
	s.HistoryUpdates = []json.RawMessage{asJSON(fileCall("21:historical-tool", "read", "notes.txt"))}
	s.PermissionSteps = []permissionStep{{Frames: []json.RawMessage{readCall(active), readPermissionFrame(10, active)}, Read: 1, Action: "end_turn"}}
	f := namedKimi(t, newFixture(t, s))
	h := bindTestTurn(t, f.backend().WithVerifiedRuleFreeRef(opaqueRef), f.spec(opaqueRef))
	_, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
		return driver.Allow, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	requireTreeClose(t, h)
	_, replies := f.transcript(t, "initialize", "session/load", "session/prompt")
	if len(replies) != 1 {
		t.Fatalf("permission replies = %d, want 1", len(replies))
	}
	requirePermissionResult(t, replies[0], "10", "approve_once")
}

func TestPermissionAfterPromptTerminalCannotOpenLedgerItem(t *testing.T) {
	f := approvalScript(t, true, func(fixture) []permissionStep {
		return []permissionStep{
			{Action: "end_turn"},
			{Frames: []json.RawMessage{readCall("21:autonomous"), readPermissionFrame(13, "21:autonomous")}, Read: 1},
		}
	})
	h := f.open(t, t.Context())
	if _, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
		t.Error("an autonomous tool opened a host approval after end_turn")
		return driver.Allow, nil
	}}); err != nil {
		t.Fatal(err)
	}
	waitForResult(t, h.transport.cleaned)
	if err := h.Close(context.Background()); !errors.Is(err, errClientRequest) {
		t.Fatalf("post-terminal Close = %v", err)
	}
	_, replies := f.transcript(t, "initialize", "session/new", "session/prompt")
	requireClientRejection(t, replies, "13")
}

func TestPermissionDuplicateConsumption(t *testing.T) {
	for _, sameRPC := range []bool{false, true} {
		name := "same tool under fresh RPC ID"
		if sameRPC {
			name = "same RPC ID using a different escape"
		}
		t.Run(name, func(t *testing.T) {
			const tool = "20:read"
			f := approvalScript(t, true, func(fixture) []permissionStep {
				other := readPermissionFrame("fresh", tool)
				if sameRPC {
					other = readPermissionFrame(json.RawMessage(`"\u0038"`), "20:different-tool")
				}
				return []permissionStep{
					{Frames: []json.RawMessage{readCall(tool), readPermissionFrame("8", tool)}, Read: 1},
					{Frames: []json.RawMessage{other}},
				}
			})
			h := f.open(t, t.Context())
			var calls atomic.Int32
			text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				calls.Add(1)
				return driver.Allow, nil
			}})
			assertTurnError(t, text, err, errPermission)
			requireTreeClose(t, h)
			replies := permissionFaultReplies(t, f)
			if calls.Load() != 1 || len(replies) == 0 {
				t.Fatalf("duplicate request: %d approvals, %d wire replies", calls.Load(), len(replies))
			}
			requirePermissionResult(t, replies[0], `"8"`, "approve_once")
			if sameRPC {
				if len(replies) != 1 {
					t.Fatalf("answered the same RPC ID again: %+v", replies)
				}
			} else {
				requireClientRejection(t, replies[1:], `"fresh"`)
			}
		})
	}
}

func TestPermissionRPCIDCannotBeReusedByAnotherMethod(t *testing.T) {
	const tool = "20:read"
	f := approvalScript(t, true, func(fixture) []permissionStep {
		return []permissionStep{
			{Frames: []json.RawMessage{readCall(tool), readPermissionFrame("8", tool)}, Read: 1},
			{Frames: []json.RawMessage{asJSON(wireObject{
				"jsonrpc": rpcVersion, "id": json.RawMessage(`"\u0038"`), "method": "fixture/unsupported", "params": wireObject{},
			})}},
		}
	})
	h := f.open(t, t.Context())
	text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
		return driver.Allow, nil
	}})
	assertTurnError(t, text, err, errClientRequest)
	requireTreeClose(t, h)
	replies := permissionFaultReplies(t, f)
	if len(replies) != 1 {
		t.Fatalf("permission replies = %d, want only the first response", len(replies))
	}
	requirePermissionResult(t, replies[0], `"8"`, "approve_once")
}

func TestPermissionRejectsNullRPCID(t *testing.T) {
	const tool = "20:read"
	f := approvalScript(t, true, func(fixture) []permissionStep {
		return []permissionStep{{Frames: []json.RawMessage{readCall(tool), readPermissionFrame(nil, tool)}}}
	})
	h := f.open(t, t.Context())
	assertNoApproval(t, h, errPermission)
	if replies := permissionFaultReplies(t, f); len(replies) != 0 {
		t.Fatalf("replied to a permission request with no usable ID: %+v", replies)
	}
}

func TestPermissionsAreSerialAndHoldOutputUntilDelivery(t *testing.T) {
	const a, b = "20:first", "20:second"
	f := approvalScript(t, true, func(fixture) []permissionStep {
		return []permissionStep{
			{Frames: []json.RawMessage{assistantOutput("prefix"), readCall(a), readPermissionFrame(7, a)}, Signal: "first-request"},
			{Gate: "second"},
			{Frames: []json.RawMessage{assistantOutput("after A"), readCall(b), readPermissionFrame("7", b), assistantOutput("after B")},
				Signal: "both-requests", Read: 2, Action: "end_turn"},
		}
	})
	h := f.open(t, t.Context())
	prefixEntered, releasePrefix := make(chan struct{}), make(chan struct{})
	finishPrefix := sync.OnceFunc(func() { close(releasePrefix) })
	defer finishPrefix()
	releaseFirst := make(chan struct{})
	finishFirst := sync.OnceFunc(func() { close(releaseFirst) })
	defer finishFirst()
	started := make(chan int32, 2)
	var count atomic.Int32
	var events eventLog
	done := runAsync(h, t.Context(), turnInput, driver.TurnOptions{
		Emit: func(event driver.Event) {
			events.emit(event)
			if event.Text == "prefix" {
				close(prefixEntered)
				<-releasePrefix
			}
		},
		Approve: func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
			n := count.Add(1)
			if n == 1 {
				want := []driver.Event{{Type: "delta", Text: "prefix"}, {Type: "tool_start", Tool: "read"}}
				if actual := events.snapshot(); !slices.Equal(actual, want) {
					t.Errorf("first approval preceded output: %+v", actual)
				}
				started <- n
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-releaseFirst:
					return driver.Deny, nil
				}
			}
			if actual := events.snapshot(); len(actual) != 5 || actual[2].Text != "after A" || actual[4].Text != "after B" {
				t.Errorf("second approval preceded the staged output: %+v", actual)
			}
			started <- n
			return driver.Allow, nil
		},
	})
	waitForResult(t, prefixEntered)
	f.waitEvent(t, "first-request", "")
	if count.Load() != 0 {
		t.Fatal("approval began with an unfinished prefix callback")
	}
	finishPrefix()
	if n := waitForResult(t, started); n != 1 {
		t.Fatalf("first callback number = %d", n)
	}
	f.releasePermissionGate(t, "second")
	f.waitEvent(t, "both-requests", "")
	if len(events.snapshot()) != 2 || count.Load() != 1 {
		t.Fatal("later approvals or output escaped the pending decision")
	}
	finishFirst()
	if n := waitForResult(t, started); n != 2 {
		t.Fatalf("second callback number = %d", n)
	}
	if result := waitForResult(t, done); result.err != nil || result.text != "prefixafter Aafter B" {
		t.Fatalf("turn = %+v", result)
	}
	requireTreeClose(t, h)
	_, replies := f.transcript(t, "initialize", "session/new", "session/prompt")
	if len(replies) != 2 {
		t.Fatalf("permission replies = %d", len(replies))
	}
	requirePermissionResult(t, replies[0], "7", "reject")
	requirePermissionResult(t, replies[1], `"7"`, "approve_once")
}

func TestQueuedPermissionEvidenceDeadlineWhileFirstAwaitsAnswer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		evidence bool
	}{
		{name: "missing evidence fails before first answer"},
		{name: "timely evidence clears deadline and preserves FIFO", evidence: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const first, second = "20:first", "20:second"
			f := approvalScript(t, true, func(fixture) []permissionStep {
				frames := []json.RawMessage{filePermission(18, second, "Read", "second.txt")}
				count := 1
				if tc.evidence {
					frames = append(frames, wireUpdate(opaqueRef, fileCall(second, "read", "second.txt")))
					count = 2
				}
				return []permissionStep{
					{Frames: []json.RawMessage{readCall(first), readPermissionFrame(17, first)}, Gate: "second-request"},
					{Frames: frames, Signal: "second-request-written", Read: count, Action: "end_turn"},
				}
			})
			h := f.open(t, t.Context())
			approvals := make(chan driver.ApprovalRequest, 2)
			release := make(chan struct{})
			var calls atomic.Int32
			done := runAsync(h, t.Context(), turnInput, driver.TurnOptions{Approve: func(ctx context.Context, req driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				n := calls.Add(1)
				approvals <- req
				if n == 1 {
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				return driver.Allow, nil
			}})
			if req := waitForResult(t, approvals); req.Summary != "Read "+filepath.Join(f.workspace, "notes.txt") {
				t.Fatalf("first approval = %+v", req)
			}
			f.releasePermissionGate(t, "second-request")
			f.waitEvent(t, "second-request-written", "")
			if !tc.evidence {
				result := waitForResult(t, done)
				assertTurnError(t, result.text, result.err, errPermission)
				if calls.Load() != 1 {
					t.Fatalf("approval calls = %d, want only the waiting request", calls.Load())
				}
				requireTreeClose(t, h)
				requireClientRejection(t, permissionFaultReplies(t, f), "18")
				return
			}
			select {
			case req := <-approvals:
				t.Fatalf("second approval escaped the FIFO: %+v", req)
			case result := <-done:
				t.Fatalf("turn ended while the first approval was waiting: %+v", result)
			case <-time.After(approvalEvidenceWait + 50*time.Millisecond):
			}
			close(release)
			if req := waitForResult(t, approvals); req.Summary != "Read "+filepath.Join(f.workspace, "second.txt") {
				t.Fatalf("second approval = %+v", req)
			}
			if result := waitForResult(t, done); result.err != nil {
				t.Fatalf("turn = %+v", result)
			}
			requireTreeClose(t, h)
			_, replies := f.transcript(t, "initialize", "session/new", "session/prompt")
			if len(replies) != 2 {
				t.Fatalf("permission replies = %d, want 2", len(replies))
			}
			requirePermissionResult(t, replies[0], "17", "approve_once")
			requirePermissionResult(t, replies[1], "18", "approve_once")
		})
	}
}

func TestHostCancellationRepliesToPendingAndAnsweredApprovals(t *testing.T) {
	for _, tc := range []struct {
		name              string
		answered, timeout bool
		cause             error
	}{
		{name: "awaiting decision"},
		{name: "answered but waiting for a slot", answered: true},
		{name: "answered but absolute deadline expires before slot", answered: true, timeout: true},
		{name: "Core absolute deadline via cancellation cause", cause: context.DeadlineExceeded},
		{name: "Core task budget via cancellation cause", cause: driver.TaskBudgetExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const a, b = "20:first", "20:second"
			f := approvalScript(t, true, func(fixture) []permissionStep {
				return []permissionStep{{Frames: []json.RawMessage{
					readCall(a), readPermissionFrame(31, a), readCall(b), readPermissionFrame(json.RawMessage(`"\u0031"`), b),
				}, Signal: "queued-two", Read: 3, Action: "cancelled"}}
			})
			h := f.open(t, t.Context())
			parent := t.Context()
			var deadline time.Time
			if tc.timeout {
				deadline = time.Now().Add(time.Second)
				var stop context.CancelFunc
				parent, stop = context.WithDeadline(parent, deadline)
				defer stop()
			}
			work, cancel := context.WithCancelCause(parent)
			defer cancel(nil)
			waiting := make(chan struct{})
			decision := make(chan driver.ApprovalDecision, 1)
			answerRecorded := make(chan struct{})
			returned := make(chan struct{})
			var calls atomic.Int32
			done := runAsync(h, work, turnInput, driver.TurnOptions{
				Approve: func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
					if calls.Add(1) != 1 {
						t.Error("host opened a second approval during cancellation")
						return driver.Deny, nil
					}
					close(waiting)
					var recorded driver.ApprovalDecision
					if tc.answered {
						select {
						case recorded = <-decision:
							close(answerRecorded)
						case <-ctx.Done():
							return "", ctx.Err()
						}
					}
					// No slot is granted. Returning the recorded decision on
					// cancellation probes the race with the receiver's seal.
					<-ctx.Done()
					close(returned)
					if tc.answered {
						return recorded, nil
					}
					return "", ctx.Err()
				},
			})
			waitForResult(t, waiting)
			f.waitEvent(t, "queued-two", "")
			if tc.answered {
				decision <- driver.Allow
				waitForResult(t, answerRecorded)
			}
			at, cause := deadline, context.DeadlineExceeded
			if !tc.timeout {
				at, cause = time.Now(), tc.cause
				if cause == nil {
					cause = context.Canceled
				}
				cancel(driver.Cancellation{At: at, Cause: cause})
				if work.Err() != context.Canceled {
					t.Fatalf("WithCancelCause work.Err() = %v", work.Err())
				}
			}
			result := waitForResult(t, done)
			waitForResult(t, returned)
			var signal driver.Cancellation
			if !errors.Is(result.err, cause) || !errors.As(result.err, &signal) || signal.Cause != cause || !signal.At.Equal(at) {
				t.Fatalf("approval cancellation = %+v, %v, want %v at %v", signal, result.err, cause, at)
			}
			if calls.Load() != 1 || errors.Is(result.err, ErrInterrupted) {
				t.Fatalf("host cancellation = %+v, approval calls = %d", result, calls.Load())
			}
			requireTreeClose(t, h)
			_, replies := f.transcript(t, "initialize", "session/new", "session/prompt", "session/cancel")
			if len(replies) != 2 {
				t.Fatalf("cancelled permission replies = %d", len(replies))
			}
			requirePermissionResult(t, replies[0], "31", "")
			requirePermissionResult(t, replies[1], `"\u0031"`, "")
		})
	}
}

func TestPendingApprovalIsInvalidatedByToolTransition(t *testing.T) {
	for _, status := range []string{"completed", "in_progress"} {
		t.Run(status, func(t *testing.T) {
			const tool = "20:read"
			f := approvalScript(t, true, func(fixture) []permissionStep {
				update := wireObject{"sessionUpdate": "tool_call_update", "toolCallId": tool, "status": status}
				if status == "in_progress" {
					update["rawInput"] = wireObject{"path": "different.txt", "content": wireSecret}
				}
				return []permissionStep{
					{Frames: []json.RawMessage{readCall(tool), readPermissionFrame(57, tool)}, Gate: "change-tool"},
					{Frames: []json.RawMessage{wireUpdate(opaqueRef, update)}, Read: 1},
				}
			})
			h := f.open(t, t.Context())
			entered := make(chan struct{})
			done := runAsync(h, t.Context(), turnInput, driver.TurnOptions{Approve: func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				close(entered)
				<-ctx.Done()
				return driver.Allow, nil
			}})
			waitForResult(t, entered)
			f.releasePermissionGate(t, "change-tool")
			got := waitForResult(t, done)
			assertTurnError(t, got.text, got.err, errPermission)
			requireTreeClose(t, h)
			requireClientRejection(t, permissionFaultReplies(t, f), "57")
		})
	}
}

func TestKimiPermissionModeDriftSealsPendingApproval(t *testing.T) {
	for kind, fields := range map[string]wireObject{
		"current_mode_update":  {"currentModeId": "auto"},
		"config_option_update": {"configOptions": kimiModeOptions(testModel, "mode", "mode", "yolo")},
	} {
		t.Run(kind, func(t *testing.T) {
			const tool = "20:read"
			fields["sessionUpdate"] = kind
			f := approvalScript(t, true, func(fixture) []permissionStep {
				return []permissionStep{
					{Frames: []json.RawMessage{readCall(tool), readPermissionFrame(39, tool)}, Gate: "mode-drift"},
					{Frames: []json.RawMessage{wireUpdate(opaqueRef, fields)}, Read: 1, Action: "cancelled"},
				}
			})
			h := f.open(t, t.Context())
			entered := make(chan struct{})
			done := runAsync(h, t.Context(), turnInput, driver.TurnOptions{Approve: func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				close(entered)
				<-ctx.Done()
				return driver.Allow, nil
			}})
			waitForResult(t, entered)
			f.releasePermissionGate(t, "mode-drift")
			result := waitForResult(t, done)
			assertTurnError(t, result.text, result.err, errPermissionMode)
			requireTreeClose(t, h)
			f.requests(t, "initialize", "session/new", "session/prompt", "session/cancel")
		})
	}
}

func TestPendingApprovalRejectsChangedPresentedTarget(t *testing.T) {
	const tool = "20:glob"
	f := approvalScript(t, true, func(fixture) []permissionStep {
		call := fileCall(tool, "read", "")
		call["rawInput"] = wireObject{"pattern": "*.txt"}
		return []permissionStep{{Frames: []json.RawMessage{
			wireUpdate(opaqueRef, call), wirePermission(45, opaqueRef, wireObject{"toolCallId": tool, "title": "Glob"}, wireOptions()),
		}, Read: 1, Action: "end_turn"}}
	})
	h := f.open(t, t.Context())
	shown := make(chan driver.ApprovalRequest, 1)
	release := make(chan struct{})
	done := runAsync(h, t.Context(), turnInput, driver.TurnOptions{Approve: func(ctx context.Context, req driver.ApprovalRequest) (driver.ApprovalDecision, error) {
		shown <- req
		select {
		case <-release:
			return driver.Allow, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}})
	if req := waitForResult(t, shown); req.Summary != "Glob "+f.workspace || req.Effects != 0 {
		t.Fatalf("presented request = %+v", req)
	}
	update, ok := decodeMessage(wireUpdate(opaqueRef, wireObject{
		"sessionUpdate": "tool_call_update", "toolCallId": tool, "locations": []wireObject{{"path": "narrower"}},
	}))
	if !ok {
		t.Fatal("invalid fixture update")
	}
	// Hand off the update before releasing the decision, so the receiver
	// observes the new evidence before it can write the reply.
	update.window = h.transport.promptWindow.Load()
	select {
	case h.transport.incoming <- update:
	case <-time.After(time.Second):
		t.Fatal("receiver did not read the target update")
	}
	close(release)
	result := waitForResult(t, done)
	assertTurnError(t, result.text, result.err, errPermission)
	requireTreeClose(t, h)
	requireClientRejection(t, permissionFaultReplies(t, f), "45")
}

func TestPermissionTargetChangeStopsSelectedWrite(t *testing.T) {
	const tool = "20:glob"
	f := approvalScript(t, true, func(fixture) []permissionStep {
		call := fileCall(tool, "read", "")
		call["rawInput"] = wireObject{"pattern": "*.txt"}
		ask := wirePermission(45, opaqueRef, wireObject{"toolCallId": tool, "title": "Glob"}, wireOptions())
		changed := wireUpdate(opaqueRef, wireObject{
			"sessionUpdate": "tool_call_update", "toolCallId": tool, "locations": []wireObject{{"path": "narrower"}},
		})
		return []permissionStep{
			{Frames: []json.RawMessage{wireUpdate(opaqueRef, call), ask}, Gate: "selected-write"},
			// The permission fault takes precedence over the following terminal response.
			{Frames: []json.RawMessage{changed}, Action: "end_turn"},
		}
	})
	h := f.open(t, t.Context())
	process := h.transport.process
	writing, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	process.Stdin = interceptedStdin{WriteCloser: process.Stdin, write: func(w io.Writer, data []byte) (int, error) {
		if bytes.Contains(data, []byte(`"outcome":"selected"`)) {
			close(writing)
			<-release
		}
		return w.Write(data)
	}}
	done := runAsync(h, t.Context(), turnInput, driver.TurnOptions{
		Approve: func(_ context.Context, req driver.ApprovalRequest) (driver.ApprovalDecision, error) {
			if want := (driver.ApprovalRequest{Summary: "Glob " + f.workspace}); req != want {
				t.Errorf("approval request = %+v, want %+v", req, want)
			}
			return driver.Allow, nil
		},
	})
	waitForResult(t, writing)
	f.releasePermissionGate(t, "selected-write")
	result := waitForResult(t, done)
	assertTurnError(t, result.text, result.err, errPermission)
	requireTreeClose(t, h)
	f.requests(t, "initialize", "session/new", "session/prompt")
}

func TestPermissionPartialSelectedWriteStopsFurtherFrames(t *testing.T) {
	f := approvalScript(t, true, func(fixture) []permissionStep {
		return []permissionStep{{Frames: []json.RawMessage{readCall("20:read"), readPermissionFrame(41, "20:read")}, Action: "partial-approval"}}
	})
	h := f.open(t, t.Context())
	stdin := auditStdin(h)
	release := make(chan struct{})
	defer close(release)
	h.transport.process.Stdin = interceptedStdin{WriteCloser: stdin, write: func(w io.Writer, data []byte) (int, error) {
		if bytes.Contains(data, []byte(`"outcome":"selected"`)) {
			n, err := w.Write(data[:32])
			<-release
			return n, err
		}
		return w.Write(data)
	}}
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	done := runAsync(h, work, turnInput, driver.TurnOptions{
		Approve: func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
			return driver.Allow, nil
		},
	})
	f.waitEvent(t, "partial-approval", "")
	at := time.Now()
	cancel(driver.Cancellation{At: at, Cause: context.Canceled})
	result := waitForResult(t, done)
	requireCancellation(t, result.err, at)
	if stdin.writes.Load() != 3 || stdin.frames.Load() != 1 || stdin.cancels.Load() != 0 {
		t.Fatalf("partial response was followed by a write: writes %d, frames %d, cancels %d",
			stdin.writes.Load(), stdin.frames.Load(), stdin.cancels.Load())
	}
	requireTreeClose(t, h)
	f.requests(t, "initialize", "session/new", "session/prompt")
}

func TestPendingApprovalSealsOnBackendTerminalOrLoss(t *testing.T) {
	for _, tc := range []struct {
		action string
		want   error
	}{
		{"end_turn", errUnresolved}, {"cancelled", ErrInterrupted}, {"eof", errStdoutEOF}, {"root-exit", errProcessExit},
	} {
		t.Run(tc.action, func(t *testing.T) {
			f := approvalScript(t, true, func(fixture) []permissionStep {
				var steps []permissionStep
				if tc.action == "root-exit" {
					steps = append(steps, permissionStep{Action: "descendant"})
				}
				return append(steps, permissionStep{Frames: []json.RawMessage{readCall("20:read"), readPermissionFrame(41, "20:read")}, Gate: "terminal", Action: tc.action})
			})
			h := f.open(t, t.Context())
			entered := make(chan context.Context, 1)
			sealed := make(chan driver.Cancellation, 1)
			done := runAsync(h, t.Context(), turnInput, driver.TurnOptions{
				Approve: func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
					entered <- ctx
					<-ctx.Done()
					select {
					case signal := <-sealed:
						if !errors.Is(signal.Cause, tc.want) {
							t.Errorf("host sealed with %v, want %v", signal.Cause, tc.want)
						}
					default:
						t.Error("approval worker cancelled before the host sealed the call")
					}
					return driver.Allow, nil
				},
				Tasks: driver.TaskHooks{Cancel: func(signal driver.Cancellation) { sealed <- signal }},
			})
			worker := waitForResult(t, entered)
			if tc.action == "root-exit" {
				child := f.waitEvent(t, "descendant", "").Child
				if isExited(t, child) {
					t.Fatal("fixture did not leave a pipe-holding descendant")
				}
			}
			f.releasePermissionGate(t, "terminal")
			got := waitForResult(t, done)
			waitForResult(t, worker.Done())
			assertTurnError(t, got.text, got.err, tc.want)
			if tc.want == ErrInterrupted && !errors.Is(got.err, context.Canceled) {
				t.Fatalf("ErrInterrupted lost context cancellation: %v", got.err)
			}
			requireTreeClose(t, h)
			f.requests(t, "initialize", "session/new", "session/prompt")
			f.checkExited(t)
		})
	}
}

func TestPendingApprovalSharesEarlierTeardownDeadline(t *testing.T) {
	f := approvalScript(t, true, func(fixture) []permissionStep {
		return []permissionStep{{Action: "descendant"}, {Frames: []json.RawMessage{readCall("20:read"), readPermissionFrame(17, "20:read")}, Read: 2}}
	})
	var upstream atomic.Pointer[time.Time]
	parent := proctree.WithTeardownDeadlineSource(t.Context(), func() time.Time {
		if by := upstream.Load(); by != nil {
			return *by
		}
		return time.Time{}
	})
	h := f.open(t, parent)
	work, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	entered := make(chan struct{})
	done := runAsync(h, work, turnInput, driver.TurnOptions{Approve: func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
		close(entered)
		<-ctx.Done()
		return "", ctx.Err()
	}})
	waitForResult(t, entered)
	at := time.Now().Add(-1200 * time.Millisecond)
	by := time.Now().Add(1200 * time.Millisecond)
	upstream.Store(&by)
	cancel(driver.Cancellation{At: at, Cause: context.Canceled})
	f.waitEvent(t, "recv", "session/cancel")
	closes := closeConcurrently(h, 3, context.Background())
	result := waitForResult(t, done)
	requireCancellation(t, result.err, at)
	started, deadline := h.transport.budget.times()
	if !started.Equal(at) || !deadline.Equal(by) || time.Now().After(by.Add(300*time.Millisecond)) {
		t.Fatalf("cleanup budget started %v due %v, want %v and %v", started, deadline, at, by)
	}
	for range cap(closes) {
		if err := waitForResult(t, closes); err != nil {
			t.Fatal(err)
		}
	}
	requireTreeClose(t, h)
	_, replies := f.transcript(t, "initialize", "session/new", "session/prompt", "session/cancel")
	if len(replies) != 1 {
		t.Fatalf("cancelled permission replies = %d", len(replies))
	}
	requirePermissionResult(t, replies[0], "17", "")
	f.checkExited(t)
}

func TestPermissionQueueAndStagedOutputLimits(t *testing.T) {
	for _, output := range []bool{false, true} {
		name := "permission queue"
		want := errPendingApprovals
		if output {
			name, want = "staged output", errStagedOutput
		}
		t.Run(name, func(t *testing.T) {
			f := approvalScript(t, true, func(fixture) []permissionStep {
				var frames []json.RawMessage
				if output {
					chunk := assistantOutput(strings.Repeat("x", 800<<10))
					frames = []json.RawMessage{chunk, chunk, chunk}
				} else {
					for i := 1; i <= maxPendingApprovals; i++ {
						frames = append(frames, readPermissionFrame(i+1, "20:queued-"+strconv.Itoa(i)))
					}
				}
				return []permissionStep{
					{Frames: []json.RawMessage{readCall("20:active"), readPermissionFrame(1, "20:active")}, Gate: "overflow"},
					{Frames: frames},
				}
			})
			h := f.open(t, t.Context())
			entered := make(chan struct{})
			var calls atomic.Int32
			done := runAsync(h, t.Context(), turnInput, driver.TurnOptions{Approve: func(ctx context.Context, _ driver.ApprovalRequest) (driver.ApprovalDecision, error) {
				if calls.Add(1) == 1 {
					close(entered)
				}
				<-ctx.Done()
				return driver.Allow, nil
			}})
			waitForResult(t, entered)
			f.releasePermissionGate(t, "overflow")
			got := waitForResult(t, done)
			assertTurnError(t, got.text, got.err, want)
			if calls.Load() != 1 {
				t.Fatalf("approval calls after overflow = %d", calls.Load())
			}
			requireTreeClose(t, h)
			replies := permissionFaultReplies(t, f)
			if output {
				if len(replies) != 0 {
					t.Fatalf("output overflow replied to permissions: %+v", replies)
				}
			} else {
				requireClientRejection(t, replies, "257")
			}
		})
	}
}

func TestCancellationPermissionQueueOverflowFlushesKnownRequests(t *testing.T) {
	f := newFixture(t, scenario{Init: "read-until-eof"})
	transport, err := startTransport(t.Context(), f.launch())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		select {
		case <-transport.cleaned:
		default:
			_ = transport.reclaimAfter(context.Background(), nil)
		}
	})
	h := &Handle{ref: opaqueRef, transport: transport}
	id := transport.requestID()
	written, err := transport.send(t.Context(), rpcRequest{Version: rpcVersion, ID: id, Method: "session/prompt",
		Params: promptParams{SessionID: opaqueRef, Prompt: [1]textBlock{{Type: "text", Text: turnInput}}}})
	if !written || err != nil {
		t.Fatalf("fixture prompt delivery = %v, %v", written, err)
	}
	turn := promptTurn{
		turnProjection: turnProjection{workspace: f.workspace, out: startOutput(nil)},
		rpcIDs:         transport.rpcIDs,
		toolIDs:        make(map[string]*permissionRequest),
	}
	permission := func(rpcID int) rpcMessage {
		m, ok := decodeMessage(readPermissionFrame(rpcID, "20:tool-"+strconv.Itoa(rpcID)))
		if !ok {
			t.Fatal("invalid fixture permission")
		}
		m.window = id
		return m
	}
	for rpcID := 1; rpcID <= maxPendingApprovals; rpcID++ {
		if end := h.promptFrame(permission(rpcID), id, &turn, nil); end.terminal() {
			t.Fatalf("failed to fill queue at %d: %v", rpcID, end.err)
		}
	}
	work, cancel := context.WithCancelCause(t.Context())
	signal := driver.Cancellation{At: time.Now(), Cause: context.Canceled}
	cancel(signal)
	_, err = h.finishPrompt(work, work, id, true, &turn, promptEnd{
		err: signal, localCancel: true,
		buffered: []rpcMessage{permission(1), permission(maxPendingApprovals + 1), permission(maxPendingApprovals + 2)},
	})
	if !errors.Is(err, errPendingApprovals) {
		t.Fatalf("cancellation overflow = %v, want %v", err, errPendingApprovals)
	}
	requireCancellation(t, err, signal.At)
	requireTreeClose(t, h)
	_, replies := f.transcript(t, "session/prompt", "session/cancel")
	if len(replies) != maxPendingApprovals {
		t.Fatalf("cancelled replies = %d, want %d", len(replies), maxPendingApprovals)
	}
	for i, reply := range replies {
		requirePermissionResult(t, reply, strconv.Itoa(i+1), "")
	}
}
