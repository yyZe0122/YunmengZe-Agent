package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

const turnInput = "中文 🛰\n/run @workspace/file\n  exact spacing  "

func messageChunk(kind, text string) json.RawMessage {
	return asJSON(map[string]any{"sessionUpdate": kind, "content": map[string]string{"type": "text", "text": text}})
}

func runAsync(h *Handle, ctx context.Context, input string, opts driver.TurnOptions) <-chan turnResult {
	if opts.Approve == nil {
		opts.Approve = unexpectedFixtureApproval
	}
	done := make(chan turnResult, 1)
	go func() {
		text, err := h.RunTurn(ctx, input, opts)
		done <- turnResult{text, err}
	}()
	return done
}

func unexpectedFixtureApproval(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
	return "", errors.New("unexpected fixture approval")
}

func assertTurnError(t *testing.T, text string, err, want error) {
	t.Helper()
	if text != "" || err == nil || !errors.Is(err, want) || strings.Contains(err.Error(), wireSecret) {
		t.Fatalf("RunTurn = %q, %v, want %v with redacted output", text, err, want)
	}
}

func assertPromptParams(t *testing.T, request wireMessage, ref string) {
	t.Helper()
	requireParams(t, request.Params, map[string]any{
		"sessionId": ref, "prompt": []map[string]string{{"type": "text", "text": turnInput}},
	})
}

func (f fixture) protocolFaultRequests(t *testing.T) {
	t.Helper()
	methods := []string{"initialize", "session/new", "session/prompt"}
	for _, event := range f.events(t) {
		if event.Kind == "recv" && event.Message.Method == "session/cancel" {
			methods = append(methods, "session/cancel")
			break
		}
	}
	f.requests(t, methods...)
}

type eventLog struct {
	mu     sync.Mutex
	events []driver.Event
}

func (l *eventLog) emit(event driver.Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *eventLog) snapshot() []driver.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

func TestTurnProjectionOrderAndRedaction(t *testing.T) {
	long := strings.Repeat("中文🚀", eventTextBytes/2)
	s := turnScenario("script")
	s.Updates = []json.RawMessage{
		messageChunk("agent_message_chunk", "same"),
		messageChunk("agent_thought_chunk", "thought"),
		messageChunk("agent_message_chunk", "same"),
		json.RawMessage(`{"sessionUpdate":"agent_message_chunk","content":{"type":"image","text":"` + wireSecret + `"}}`),
		messageChunk("user_message_chunk", wireSecret),
		json.RawMessage(`{"sessionUpdate":"plan","entries":[{"content":"` + wireSecret + `"}]}`),
		json.RawMessage(`{"sessionUpdate":"session_info_update","title":"` + wireSecret + `"}`),
		json.RawMessage(`{"sessionUpdate":"available_commands_update","availableCommands":[]}`),
		json.RawMessage(`{"sessionUpdate":"tool_call","toolCallId":"one","kind":"read","status":"completed","title":"` +
			wireSecret + `","content":[{"type":"content","content":{"type":"text","text":"` + wireSecret +
			`"}}],"rawInput":{"argument":"` + wireSecret + `"},"rawOutput":"` + wireSecret +
			`","locations":[{"path":"` + wireSecret + `"}],"_meta":{"secret":"` + wireSecret + `"}}`),
		json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"one","status":"completed"}`),
		json.RawMessage(`{"sessionUpdate":"tool_call","toolCallId":"one","kind":"read","status":"completed"}`),
		json.RawMessage(`{"sessionUpdate":"tool_call","toolCallId":"two","kind":"` + wireSecret + `"}`),
		json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"two","status":"in_progress"}`),
		json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"two","status":"in_progress"}`),
		json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"two","kind":"execute","status":"failed"}`),
		messageChunk("agent_message_chunk", long),
	}
	f := newFixture(t, s)
	h := f.open(t, t.Context())
	var events eventLog
	var rules, handoff atomic.Int32
	got, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{
		Emit:           events.emit,
		Approve:        unexpectedFixtureApproval,
		RulesApplied:   func(string) error { rules.Add(1); return nil },
		HandoffApplied: func(string) error { handoff.Add(1); return nil },
	})
	if err != nil || got != "samesame"+long {
		t.Fatalf("turn bytes = %d, error = %v", len(got), err)
	}
	if rules.Load() != 0 || handoff.Load() != 0 {
		t.Fatalf("unexpected receipts: RulesApplied = %d, HandoffApplied = %d", rules.Load(), handoff.Load())
	}
	want := []driver.Event{
		{Type: "delta", Text: "same"}, {Type: "thinking", Text: "thought"}, {Type: "delta", Text: "same"},
		{Type: "tool_start", Tool: "read"}, {Type: "tool_end", Tool: "read"},
		{Type: "tool_start", Tool: "other"}, {Type: "tool_end", Tool: "other"},
	}
	out := events.snapshot()
	if len(out) <= len(want)+1 || !slices.Equal(out[:len(want)], want) {
		t.Fatalf("projected %d events, expected first %d in protocol order and segmented delta", len(out), len(want))
	}
	var joined strings.Builder
	for _, event := range out[len(want):] {
		if event.Type != "delta" || len(event.Text) > eventTextBytes || !utf8.ValidString(event.Text) {
			t.Fatalf("invalid event type %q or UTF-8 segment length %d", event.Type, len(event.Text))
		}
		joined.WriteString(event.Text)
	}
	if joined.String() != long || strings.Contains(string(asJSON(out)), wireSecret) {
		t.Fatal("long UTF-8 fragments or tool field redaction disagree")
	}
	requireTreeClose(t, h)
	reqs := f.requests(t, "initialize", "session/new", "session/prompt")
	assertPromptParams(t, reqs[2], opaqueRef)
}

func TestTurnDrainsStdoutDuringPartialPromptWithoutProjection(t *testing.T) {
	s := turnScenario("partial-stdin-output")
	s.Updates = []json.RawMessage{messageChunk("agent_message_chunk", "live")}
	f := newFixture(t, s)
	h := f.open(t, t.Context())
	ctx, cancel := context.WithTimeout(t.Context(), teardownWait)
	defer cancel()
	var events eventLog
	text, err := h.RunTurn(ctx, strings.Repeat("prompt ", maxProtocolLine/8), driver.TurnOptions{Emit: events.emit, Approve: unexpectedFixtureApproval})
	if text != "live" || err != nil {
		t.Fatalf("RunTurn = %q, %v", text, err)
	}
	if got := events.snapshot(); !slices.Equal(got, []driver.Event{{Type: "delta", Text: "live"}}) {
		t.Fatalf("events = %+v, want only the active delta", got)
	}
	requireTreeClose(t, h)
	f.requests(t, "initialize", "session/new", "session/prompt")
}

func TestFastPromptReplyBeforeWriteConfirmation(t *testing.T) {
	s := turnScenario("script")
	s.Updates = []json.RawMessage{messageChunk("agent_message_chunk", "first"), messageChunk("agent_message_chunk", " second")}
	f := newFixture(t, s)
	h := f.open(t, t.Context())
	held, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	p := h.transport.process
	p.Stdin = interceptedStdin{WriteCloser: p.Stdin, write: func(w io.Writer, data []byte) (int, error) {
		n, err := w.Write(data)
		if n == len(data) && err == nil && bytes.HasSuffix(data, []byte{'\n'}) {
			close(held)
			<-release
		}
		return n, err
	}}
	ctx, cancel := context.WithTimeout(t.Context(), teardownWait)
	defer cancel()
	var events eventLog
	done := runAsync(h, ctx, turnInput, driver.TurnOptions{Emit: events.emit})
	waitForResult(t, held)
	result := waitForResult(t, done)
	if result.text != "first second" || result.err != nil {
		t.Fatalf("fast reply = %+v", result)
	}
	want := []driver.Event{{Type: "delta", Text: "first"}, {Type: "delta", Text: " second"}}
	if got := events.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("fast reply events = %+v, want %+v", got, want)
	}
	requireTreeClose(t, h)
	f.requests(t, "initialize", "session/new", "session/prompt")
}

func TestTurnRejectsInvalidToolTransitions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		updates []json.RawMessage
	}{
		{"orphan", []json.RawMessage{json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"stray","status":"completed"}`)}},
		{"terminal reversed to progress", []json.RawMessage{
			json.RawMessage(`{"sessionUpdate":"tool_call","toolCallId":"one","status":"completed"}`),
			json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"one","status":"in_progress"}`),
		}},
		{"terminal reversed to different terminal", []json.RawMessage{
			json.RawMessage(`{"sessionUpdate":"tool_call","toolCallId":"one","status":"failed"}`),
			json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"one","status":"completed"}`),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := turnScenario("script")
			s.Updates = tc.updates
			f := newFixture(t, s)
			h := f.open(t, t.Context())
			text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: unexpectedFixtureApproval})
			assertTurnError(t, text, err, errToolUpdate)
			requireTreeClose(t, h)
			f.protocolFaultRequests(t)
		})
	}
}

func TestTurnIgnoresHistoryIdleAndPostTerminalUpdates(t *testing.T) {
	s := turnScenario("script")
	s.InitializeResult = json.RawMessage(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"systemPrompt":{}}}}`)
	s.Rules = "replace"
	f := newFixture(t, s)
	d := f.backend()
	d.fixtureRules = ruleDelivery{appendNew: true, replaceOnResume: true, clearOnResume: true}
	h := bindTestTurn(t, d, f.spec(""))
	requireTreeClose(t, h)
	f.checkExited(t)
	s.Bind, s.HistoryModel = "history", flatOptions(otherModel)
	s.SessionResult = bindingResult("", flatOptions(testModel))
	s.IdleUpdates = []json.RawMessage{messageChunk("agent_message_chunk", wireSecret), messageChunk("agent_thought_chunk", wireSecret)}
	s.Updates = []json.RawMessage{messageChunk("agent_message_chunk", "live")}
	s.AfterTurn = []json.RawMessage{messageChunk("agent_message_chunk", wireSecret), messageChunk("agent_thought_chunk", wireSecret)}
	writeScenario(t, f, s)
	h = bindTestTurn(t, d, f.spec(h.Ref()))
	f.waitEvent(t, "idle-written", "")
	var events eventLog
	text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Emit: events.emit, Approve: unexpectedFixtureApproval})
	if text != "live" || err != nil {
		t.Fatalf("RunTurn = %q, %v", text, err)
	}
	f.waitEvent(t, "post-turn-written", "")
	requireTreeClose(t, h)
	if out := events.snapshot(); !slices.Equal(out, []driver.Event{{Type: "delta", Text: "live"}}) {
		t.Fatalf("turn events = %+v", out)
	}
	f.requests(t, "initialize", "session/load", "session/prompt")
}

func TestTurnPostTerminalFaultDrainsAcceptedOutput(t *testing.T) {
	s := turnScenario("wrong-session-after-turn")
	s.Updates = []json.RawMessage{messageChunk("agent_message_chunk", "A"), messageChunk("agent_message_chunk", "B")}
	s.AfterTurn = []json.RawMessage{messageChunk("agent_message_chunk", wireSecret)}
	f := newFixture(t, s)
	h := f.open(t, t.Context())
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var events eventLog
	done := runAsync(h, t.Context(), turnInput, driver.TurnOptions{Emit: func(event driver.Event) {
		events.emit(event)
		if event.Text == "A" {
			close(entered)
			<-release
		}
	}})
	waitForResult(t, entered)
	f.waitEvent(t, "post-turn-written", "")
	select {
	case early := <-done:
		t.Fatalf("RunTurn returned with accepted output still blocked: %+v", early)
	case <-time.After(100 * time.Millisecond):
	}
	unblock()
	if result := waitForResult(t, done); result.text != "AB" || result.err != nil {
		t.Fatalf("RunTurn = %+v", result)
	}
	want := []driver.Event{{Type: "delta", Text: "A"}, {Type: "delta", Text: "B"}}
	if got := events.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("published events = %+v, want %+v", got, want)
	}
	if err := h.Close(context.Background()); !errors.Is(err, errSessionUpdateID) || h.ReclaimScope() != proctree.Tree {
		t.Fatalf("Close = %v, scope = %q", err, h.ReclaimScope())
	}
	f.requests(t, "initialize", "session/new", "session/prompt")
	f.checkExited(t)
}

func TestTurnWrongSessionAndUnmatchedResponse(t *testing.T) {
	t.Run("wrong session", func(t *testing.T) {
		f := newFixture(t, turnScenario("wrong-session"))
		h := f.open(t, t.Context())
		text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: unexpectedFixtureApproval})
		assertTurnError(t, text, err, errSessionUpdateID)
		requireTreeClose(t, h)
		f.protocolFaultRequests(t)
	})
	t.Run("wrong response type", func(t *testing.T) {
		s := turnScenario("wrong-id")
		s.PromptResult = json.RawMessage(`{"stopReason":"refusal"}`)
		f := newFixture(t, s)
		h := f.open(t, t.Context())
		result := runAsync(h, t.Context(), turnInput, driver.TurnOptions{})
		f.waitEvent(t, "unmatched-response", "")
		select {
		case got := <-result:
			t.Fatalf("unmatched response completed the turn: %+v", got)
		case <-time.After(50 * time.Millisecond):
		}
		f.releaseGate(t)
		got := waitForResult(t, result)
		if got.err == nil || !strings.Contains(got.err.Error(), "refusal") {
			t.Fatalf("matching terminal result = %+v", got)
		}
		requireTreeClose(t, h)
		f.requests(t, "initialize", "session/new", "session/prompt")
	})
}

func TestUnsupportedTurnRequestsAreRejectedByOriginalID(t *testing.T) {
	for _, tc := range []struct{ method, id string }{
		{"session/request_permission", ""},
		{"fs/read_text_file", "2"},
		{"terminal/create", `"2"`},
		{"_unknown", `"\u0032"`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			s := turnScenario("callback")
			s.Callback, s.CallbackID = tc.method, json.RawMessage(tc.id)
			f := newFixture(t, s)
			h := f.open(t, t.Context())
			text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{
				Approve: func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
					t.Error("unexpected host approval")
					return driver.Deny, nil
				},
				Ask: func(context.Context, driver.Question) (string, error) {
					t.Error("unexpected host interaction")
					return "", nil
				},
				Emit: func(driver.Event) { t.Error("projected a client request") },
			})
			assertTurnError(t, text, err, errClientRequest)
			requireTreeClose(t, h)
			reqs, replies := f.transcript(t, "initialize", "session/new", "session/prompt", "session/cancel")
			id := tc.id
			if id == "" {
				id = string(reqs[2].ID)
			}
			requireClientRejection(t, replies, id)
		})
	}
}

func TestClientRejectionSkipsCancelWhenPromptStops(t *testing.T) {
	s := turnScenario("callback-terminal")
	s.Callback, s.CallbackID = "session/request_permission", json.RawMessage(`"callback-terminal"`)
	f := newFixture(t, s)
	h := f.open(t, t.Context())
	stdin := auditStdin(h)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	h.transport.process.Stdin = interceptedStdin{WriteCloser: stdin, write: func(w io.Writer, data []byte) (int, error) {
		if bytes.Contains(data, []byte(`"error":`)) {
			<-release
		}
		return w.Write(data)
	}}
	done := runAsync(h, t.Context(), turnInput, driver.TurnOptions{})
	f.waitEvent(t, "terminal-before-rejection", "")
	unblock()
	result := waitForResult(t, done)
	assertTurnError(t, result.text, result.err, errClientRequest)
	if stdin.cancels.Load() != 0 {
		t.Fatalf("rejected terminal prompt produced %d cancellation frames", stdin.cancels.Load())
	}
	requireTreeClose(t, h)
	_, replies := f.transcript(t, "initialize", "session/new", "session/prompt")
	requireClientRejection(t, replies, string(s.CallbackID))
	f.checkExited(t)
}

func TestTurnStopReasonsAndPrematureEOF(t *testing.T) {
	for _, tc := range []struct {
		name, mode, result, want string
		cancelled, cancelWire    bool
	}{
		{name: "end_turn", result: `{"stopReason":"end_turn"}`},
		{name: "cancelled", result: `{"stopReason":"cancelled"}`, cancelled: true},
		{name: "max_tokens", result: `{"stopReason":"max_tokens"}`, want: "ACP prompt stopped: max_tokens"},
		{name: "max_turn_requests", result: `{"stopReason":"max_turn_requests"}`, want: "ACP prompt stopped: max_turn_requests"},
		{name: "refusal", result: `{"stopReason":"refusal"}`, want: "ACP prompt stopped: refusal"},
		{name: "unknown", result: `{"stopReason":"` + wireSecret + `"}`, want: "no recognized stop reason", cancelWire: true},
		{name: "missing", result: `{}`, want: "no recognized stop reason", cancelWire: true},
		{name: "RPC error", mode: "rpc-error", want: "Agent rejected the prompt", cancelWire: true},
		{name: "early EOF", mode: "eof", want: "unexpected ACP "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode := tc.mode
			if mode == "" {
				mode = "script"
			}
			s := turnScenario(mode)
			s.PromptResult = json.RawMessage(tc.result)
			s.Updates = []json.RawMessage{messageChunk("agent_message_chunk", "prefix")}
			f := newFixture(t, s)
			h := f.open(t, t.Context())
			text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: unexpectedFixtureApproval})
			if text != "prefix" || err != nil && strings.Contains(err.Error(), wireSecret) {
				t.Fatalf("RunTurn returned %q, %v", text, err)
			}
			switch {
			case tc.cancelled:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("RunTurn error = %v, want cancellation", err)
				}
			case tc.want != "":
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("RunTurn error = %v, want %q", err, tc.want)
				}
			case err != nil:
				t.Fatal(err)
			}
			requireTreeClose(t, h)
			if tc.cancelWire {
				f.protocolFaultRequests(t)
			} else {
				f.requests(t, "initialize", "session/new", "session/prompt")
			}
		})
	}
}

func TestWindowUsageIsValidatedWithoutBillingEvents(t *testing.T) {
	t.Run("snapshots", func(t *testing.T) {
		s := turnScenario("script")
		s.InitializeResult = json.RawMessage(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"systemPrompt":{}}}}`)
		s.Rules = "replace"
		f := newFixture(t, s)
		d := f.backend()
		d.fixtureRules = ruleDelivery{appendNew: true, replaceOnResume: true, clearOnResume: true}
		h := bindTestTurn(t, d, f.spec(""))
		requireTreeClose(t, h)
		f.checkExited(t)
		s.Bind, s.SessionResult = "history", bindingResult("", flatOptions(testModel))
		s.Updates = []json.RawMessage{
			json.RawMessage(`{"sessionUpdate":"usage_update","used":8,"size":100,"cost":{"amount":1.5,"currency":"USD"}}`),
			json.RawMessage(`{"sessionUpdate":"usage_update","used":8,"size":100}`),
			json.RawMessage(`{"sessionUpdate":"usage_update","used":3,"size":100}`),
			json.RawMessage(`{"sessionUpdate":"usage_update","used":18446744073709551615,"size":18446744073709551615}`),
		}
		s.AfterTurn = []json.RawMessage{json.RawMessage(`{"sessionUpdate":"usage_update","used":80,"size":100}`)}
		s.PromptResult = json.RawMessage(`{"stopReason":"end_turn","usage":{"inputTokens":99,"outputTokens":42}}`)
		writeScenario(t, f, s)
		spec := f.spec(h.Ref())
		spec.PriorUsage.TotalTokens = 42
		h = bindTestTurn(t, d, spec)
		text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: unexpectedFixtureApproval, Emit: func(e driver.Event) {
			t.Errorf("unexpected event from usage: %+v", e)
		}})
		if err != nil || text != "" {
			t.Fatalf("usage-only turn = %q, %v", text, err)
		}
		f.waitEvent(t, "post-turn-written", "")
		requireTreeClose(t, h)
		f.requests(t, "initialize", "session/load", "session/prompt")
	})
	for _, fields := range []string{
		`"used":18446744073709551616,"size":18446744073709551615`,
		`"used":0,"size":18446744073709551616`,
		`"used":-1,"size":4`,
		`"used":2,"size":-1`,
		`"used":0.5,"size":4`,
		`"used":1,"size":4.5`,
		`"used":"7","size":4`,
		`"size":4`,
		`"used":0,"size":null`,
	} {
		t.Run(fields, func(t *testing.T) {
			s := turnScenario("script")
			s.Updates = []json.RawMessage{json.RawMessage(`{"sessionUpdate":"usage_update",` + fields + `}`)}
			f := newFixture(t, s)
			h := f.open(t, t.Context())
			text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: unexpectedFixtureApproval, Emit: func(e driver.Event) {
				t.Errorf("projected invalid usage: %+v", e)
			}})
			assertTurnError(t, text, err, errUsageUpdate)
			requireTreeClose(t, h)
			f.protocolFaultRequests(t)
		})
	}
}
