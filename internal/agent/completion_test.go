package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yyZe0122/yunmengze-agent/internal/providerconfig"
	"github.com/yyZe0122/yunmengze-agent/internal/providers"
	"github.com/yyZe0122/yunmengze-agent/internal/providers/gemini"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

const questionArgs = `{"question":"May I run?"}`

func TestProviderFinishReasons(t *testing.T) {
	protocols := []struct {
		name      string
		fixture   func(string) (string, string)
		complete  []string
		truncated []string
		unknown   []string
	}{
		{providerconfig.ProtocolOpenAIChat, chatTerminalFixture,
			[]string{"stop", "tool_calls"}, []string{"length"}, []string{"content_filter", "STOP"}},
		{providerconfig.ProtocolOpenAIResponses, responsesTerminalFixture,
			[]string{"completed"}, []string{"max_output_tokens"}, []string{"content_filter", "incomplete", "other_limit"}},
		{providerconfig.ProtocolAnthropicMessages, anthropicTerminalFixture,
			[]string{"end_turn", "tool_use", "stop_sequence"}, []string{"max_tokens", "model_context_window_exceeded"}, []string{"refusal", "pause_turn"}},
		{providerconfig.ProtocolGeminiGenerate, geminiTerminalFixture,
			[]string{"STOP"}, []string{"MAX_TOKENS"}, []string{"SAFETY", "RECITATION", "MALFORMED_FUNCTION_CALL"}},
	}
	for _, protocol := range protocols {
		t.Run(protocol.name, func(t *testing.T) {
			for _, group := range []struct {
				reasons []string
				outcome providerapi.CompletionOutcome
			}{
				{protocol.complete, providerapi.CompletionComplete},
				{protocol.truncated, providerapi.CompletionTruncated},
				{protocol.unknown, providerapi.CompletionUnknown},
			} {
				for _, reason := range group.reasons {
					t.Run(reason, func(t *testing.T) {
						body, stream := protocol.fixture(reason)
						b := fixtureBinding(t, protocol.name, body, stream)
						for _, response := range fixtureResponses(t, b) {
							wantCall := providerapi.ToolCall{ID: "call", Name: "ask_user", Arguments: questionArgs}
							if response.FinishReason != reason || response.Outcome != group.outcome ||
								response.Content != "draft" || response.Thinking != "thought" ||
								len(response.ToolCalls) != 1 || response.ToolCalls[0] != wantCall ||
								response.Replay == nil || response.Usage.OutputTokens != 2 {
								t.Fatalf("unexpected response: %+v", response)
							}
						}
						if group.outcome != providerapi.CompletionComplete {
							assertRunRejectsToolBatch(t, b, reason, group.outcome)
						}
					})
				}
			}
		})
	}
}

func assertRunRejectsToolBatch(t *testing.T, b binding, reason string, outcome providerapi.CompletionOutcome) {
	t.Helper()
	engine, s := newTestEngine(t, b)
	var calls, toolStarts, assistantEnds int
	last, err := engine.Run(t.Context(), s.ID, "start", RunOptions{
		Ask: func(_ context.Context, _ Question) (string, error) {
			calls++
			return "yes", nil
		},
		Emit: func(event Event) {
			switch event.Type {
			case "tool_start":
				toolStarts++
			case "assistant_end":
				assistantEnds++
			}
		},
	})
	wantError := "did not complete normally"
	if outcome == providerapi.CompletionTruncated {
		wantError = "Increase maxTokens or send a message to continue"
	}
	if err == nil || !strings.Contains(err.Error(), wantError) || !strings.Contains(err.Error(), reason) || last != "draft" {
		t.Fatalf("Run = %q, %v, want persisted draft and %q error for %q", last, err, wantError, reason)
	}
	if calls != 0 || toolStarts != 0 || assistantEnds != 1 {
		t.Fatalf("tool invocations = %d, tool_start = %d, assistant_end = %d", calls, toolStarts, assistantEnds)
	}
	records := sessionRecords(t, engine, s.ID)
	if len(records) != 2 {
		t.Fatalf("records = %+v", records)
	}
	got := records[1].Message
	wantUsage := providerapi.Usage{InputTokens: 3, OutputTokens: 2, TotalTokens: 5}
	if got.Role != providerapi.RoleAssistant || got.Content != "draft" || got.Thinking != "thought" ||
		len(got.ToolCalls) != 0 || got.Replay != nil || records[1].Usage != wantUsage {
		t.Fatalf("saved assistant = %+v, usage = %+v", got, records[1].Usage)
	}
}

func TestProviderStreamRejectsProtocolErrors(t *testing.T) {
	_, chat := chatTerminalFixture("tool_calls")
	chatNestedError := strings.Replace(chat, "data: [DONE]", "data: {\"error\":{\"type\":\"server_error\",\"message\":\"stream failed\"}}\n\ndata: [DONE]", 1)
	chatNamedError := strings.Replace(chat, "data: [DONE]", "event: error\ndata: {\"message\":\"named stream error\"}\n\ndata: [DONE]", 1)
	chatMultilineError := strings.Replace(chat, "data: [DONE]", "data: {\ndata: \"message\":\"multiline stream error\"}\nevent: error\n\ndata: [DONE]", 1)
	_, anthropic := anthropicTerminalFixture("tool_use")
	anthropicOpenBlock := strings.Replace(anthropic, `data: {"type":"content_block_stop","index":0}`+"\n\n", "", 1)
	anthropicConflict := strings.Replace(anthropic, `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}`, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}", 1)
	_, geminiLimit := geminiTerminalFixture("MAX_TOKENS")
	_, geminiSafety := geminiTerminalFixture("SAFETY")
	geminiStop := "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n"
	_, geminiTool := geminiTerminalFixture("STOP")
	geminiLateTool := geminiStop + strings.Replace(geminiTool, `"finishReason":"STOP",`, "", 1)
	geminiLateThought := geminiStop + "data: " + `{"candidates":[{"content":{"parts":[{"thought":true,"text":"late"}]}}]}` + "\n\n"
	anthropicStart := "data: " + `{"type":"message_start","message":{}}` + "\n\n"
	anthropicEnd := "data: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}` + "\n\n"
	anthropicToolStart := "data: " + `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"late","name":"ask_user","input":{}}}` + "\n\n"
	anthropicToolDelta := "data: " + `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}` + "\n\n"
	anthropicToolStop := "data: " + `{"type":"content_block_stop","index":0}` + "\n\ndata: " + `{"type":"message_stop"}` + "\n\n"
	_, responses := responsesTerminalFixture("completed")
	responses = strings.Replace(responses, "response.completed", "response.incomplete", 1)

	type protocolErrorCase struct {
		name     string
		protocol string
		stream   string
		kind     providerapi.ErrorKind
		detail   string
	}
	tests := []protocolErrorCase{
		{"nested error", providerconfig.ProtocolOpenAIChat, chatNestedError, providerapi.ErrorUnavailable, "stream failed"},
		{"named error", providerconfig.ProtocolOpenAIChat, chatNamedError, providerapi.ErrorProtocol, "named stream error"},
		{"multiline named error", providerconfig.ProtocolOpenAIChat, chatMultilineError, providerapi.ErrorProtocol, "multiline stream error"},
		{"open block", providerconfig.ProtocolAnthropicMessages, anthropicOpenBlock, providerapi.ErrorProtocol, "content block 0 was not stopped"},
		{"conflicting stops", providerconfig.ProtocolAnthropicMessages, anthropicConflict, providerapi.ErrorProtocol, `conflicting stop reasons "max_tokens" and "tool_use"`},
		{"conflicting limit", providerconfig.ProtocolGeminiGenerate, geminiLimit + geminiStop, providerapi.ErrorProtocol, `conflicting finish reasons "MAX_TOKENS" and "STOP"`},
		{"conflicting safety", providerconfig.ProtocolGeminiGenerate, geminiSafety + geminiStop, providerapi.ErrorProtocol, `conflicting finish reasons "SAFETY" and "STOP"`},
		{"late Gemini tool", providerconfig.ProtocolGeminiGenerate, geminiLateTool, providerapi.ErrorProtocol, `after finish reason "STOP"`},
		{"late Gemini thought", providerconfig.ProtocolGeminiGenerate, geminiLateThought, providerapi.ErrorProtocol, `after finish reason "STOP"`},
		{"late Anthropic start", providerconfig.ProtocolAnthropicMessages, anthropicStart + anthropicEnd + anthropicToolStart + anthropicToolStop, providerapi.ErrorProtocol, `content_block_start after stop reason "end_turn"`},
		{"late Anthropic delta", providerconfig.ProtocolAnthropicMessages, anthropicStart + anthropicToolStart + anthropicEnd + anthropicToolDelta + anthropicToolStop, providerapi.ErrorProtocol, `content_block_delta after stop reason "end_turn"`},
		{"late Anthropic stop", providerconfig.ProtocolAnthropicMessages, anthropicStart + anthropicToolStart + anthropicEnd + anthropicToolStop, providerapi.ErrorProtocol, `content_block_stop after stop reason "end_turn"`},
		{"conflicting event status", providerconfig.ProtocolOpenAIResponses, responses, providerapi.ErrorProtocol, "differs from event status"},
	}
	for _, event := range []string{"content_block_start", "content_block_delta", "content_block_stop"} {
		prefix := `"type":"` + event + `"`
		stream := strings.Replace(anthropic, prefix+`,"index":0`, prefix, 1)
		tests = append(tests, protocolErrorCase{event, providerconfig.ProtocolAnthropicMessages, stream, providerapi.ErrorProtocol, event + " is missing index"})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			b := fixtureBinding(t, test.protocol, "", test.stream)
			var terminalEvents int
			err := b.provider.Stream(t.Context(), fixtureRequest(), func(event providerapi.StreamEvent) error {
				if event.Type == providerapi.StreamToolCall || event.Type == providerapi.StreamComplete {
					terminalEvents++
				}
				return nil
			})
			var remote *providerapi.ProviderError
			if !errors.As(err, &remote) || remote.Kind != test.kind || !strings.Contains(err.Error(), test.detail) || terminalEvents != 0 {
				t.Fatalf("stream = %v, tool/complete events = %d", err, terminalEvents)
			}
		})
	}
}

func TestTruncatedToolArgumentsPreserveTextAndUsage(t *testing.T) {
	chatBody, chatStream := chatTerminalFixture("length")
	responsesBody, responsesStream := responsesTerminalFixture("max_output_tokens")
	anthropicBody, anthropicStream := anthropicTerminalFixture("max_tokens")
	args, partial := fmt.Sprintf("%q", questionArgs), fmt.Sprintf("%q", `{"question":`)
	anthropicBody = strings.Replace(anthropicBody, `,"input":`+questionArgs, "", 1)
	anthropicStream = strings.Replace(anthropicStream, `data: {"type":"content_block_stop","index":2}`, fmt.Sprintf(
		"data: "+`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":%s}}`+"\n\ndata: "+`{"type":"content_block_stop","index":2}`, partial), 1)
	for _, test := range []struct{ protocol, reason, body, stream string }{
		{providerconfig.ProtocolOpenAIChat, "length", strings.Replace(chatBody, args, partial, 1), strings.Replace(chatStream, args, partial, 1)},
		{providerconfig.ProtocolOpenAIResponses, "max_output_tokens", strings.Replace(responsesBody, args, partial, 1), strings.Replace(responsesStream, args, partial, 1)},
		{providerconfig.ProtocolAnthropicMessages, "max_tokens", anthropicBody, anthropicStream},
	} {
		t.Run(test.protocol, func(t *testing.T) {
			b := fixtureBinding(t, test.protocol, test.body, test.stream)
			for _, response := range fixtureResponses(t, b) {
				if response.Outcome != providerapi.CompletionTruncated || response.FinishReason != test.reason || len(response.ToolCalls) != 0 {
					t.Fatalf("unexpected truncated response: %+v", response)
				}
			}
			assertRunRejectsToolBatch(t, b, test.reason, providerapi.CompletionTruncated)
		})
	}
}

func TestExplicitRefusalBlocksToolBatch(t *testing.T) {
	chatBody, chatStream := chatTerminalFixture("tool_calls")
	responsesBody, responsesStream := responsesTerminalFixture("completed")
	for _, test := range []struct{ protocol, body, stream, textField, refusalField string }{
		{providerconfig.ProtocolOpenAIChat, chatBody, chatStream, `"content":"draft"`, `"refusal":"draft"`},
		{providerconfig.ProtocolOpenAIResponses, responsesBody, "data: {\"type\":\"response.refusal.delta\",\"delta\":\"dra\"}\n\n" + responsesStream,
			`"type":"output_text","text":"draft"`, `"type":"refusal","refusal":"draft"`},
	} {
		t.Run(test.protocol, func(t *testing.T) {
			body := strings.Replace(test.body, test.textField, test.refusalField, 1)
			stream := strings.Replace(test.stream, test.textField, test.refusalField, 1)
			b := fixtureBinding(t, test.protocol, body, stream)
			for _, response := range fixtureResponses(t, b) {
				if response.FinishReason != "refusal" || response.Outcome != providerapi.CompletionUnknown || response.Content != "draft" || len(response.ToolCalls) != 0 || response.Replay != nil {
					t.Fatalf("unexpected refusal: %+v", response)
				}
			}
			assertRunRejectsToolBatch(t, b, "refusal", providerapi.CompletionUnknown)
		})
	}
}

func TestGeminiBlockedPromptIsNotRetried(t *testing.T) {
	const body = `{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":3}}`
	var requests atomic.Int32
	handler := fixtureHandler(body, "data: "+body+"\n\n")
	b := httpTestBinding(t, providerconfig.ProtocolGeminiGenerate, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		handler(w, r)
	})
	for _, response := range fixtureResponses(t, b) {
		if response.FinishReason != "SAFETY" || response.Outcome != providerapi.CompletionUnknown || response.Replay != nil ||
			len(response.ToolCalls) != 0 || response.Usage.InputTokens != 3 {
			t.Fatalf("unexpected prompt block: %+v", response)
		}
	}
	engine, s := newTestEngine(t, b)
	_, err := engine.Run(t.Context(), s.ID, "start", RunOptions{})
	if err == nil || !strings.Contains(err.Error(), `finish reason "SAFETY"`) || requests.Load() != 3 {
		t.Fatalf("Run error = %v, total requests = %d, want one request per entry point", err, requests.Load())
	}
	if records := sessionRecords(t, engine, s.ID); len(records) != 2 || records[1].Usage.InputTokens != 3 {
		t.Fatalf("blocked prompt records = %+v", records)
	}
}

func TestResponsesRejectsIncompleteFunctionCallBatch(t *testing.T) {
	body, stream := responsesTerminalFixture("completed")
	const marker = `{"type":"function_call","call_id":"call"`
	for _, status := range []string{"incomplete", "in_progress", "failed"} {
		t.Run(status, func(t *testing.T) {
			replacement := fmt.Sprintf(`{"type":"function_call","status":"completed","call_id":"sibling","name":"ask_user","arguments":%q},`, questionArgs)
			replacement += fmt.Sprintf(`{"type":"function_call","status":%q,"call_id":"call"`, status)
			b := fixtureBinding(t, providerconfig.ProtocolOpenAIResponses, strings.Replace(body, marker, replacement, 1), strings.Replace(stream, marker, replacement, 1))
			reason := "function_call status " + status
			for _, response := range fixtureResponses(t, b) {
				if response.FinishReason != reason || response.Outcome != providerapi.CompletionUnknown || len(response.ToolCalls) != 0 || response.Replay != nil {
					t.Fatalf("unexpected function call batch: %+v", response)
				}
			}
			assertRunRejectsToolBatch(t, b, reason, providerapi.CompletionUnknown)
		})
	}
}

func TestResponsesRejectsIncompleteMessageBatch(t *testing.T) {
	body, stream := responsesIncompleteMessageFixture()
	b := fixtureBinding(t, providerconfig.ProtocolOpenAIResponses, body, stream)
	const reason = "message status incomplete"
	for _, response := range fixtureResponses(t, b) {
		if response.FinishReason != reason || response.Outcome != providerapi.CompletionUnknown ||
			response.Content != "draft" || len(response.ToolCalls) != 0 || response.Replay != nil {
			t.Fatalf("unexpected response for incomplete message: %+v", response)
		}
	}
	assertRunRejectsToolBatch(t, b, reason, providerapi.CompletionUnknown)
}

func TestResponsesStreamKeepsOutputItemStatus(t *testing.T) {
	_, completed := responsesTerminalFixture("completed")
	for _, test := range []struct {
		name, event, item, status, callID string
		blocked                           bool
	}{
		{"call omitted from snapshot", "done", "function_call", "incomplete", "sibling", true},
		{"call overwritten by snapshot", "done", "function_call", "incomplete", "call", true},
		{"nonterminal call status on done", "done", "function_call", "in_progress", "call", true},
		{"terminal call status on added", "added", "function_call", "incomplete", "call", true},
		{"normal call progress on added", "added", "function_call", "in_progress", "call", false},
		{"message status omitted from snapshot", "done", "message", "incomplete", "call", true},
		{"nonterminal message status on done", "done", "message", "in_progress", "call", true},
		{"normal message progress on added", "added", "message", "in_progress", "call", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			itemEvent := fmt.Sprintf("data: "+`{"type":"response.output_item.%s","item":{"type":%q,"call_id":"call","status":%q}}`+"\n\n", test.event, test.item, test.status)
			snapshot := strings.Replace(completed, `"call_id":"call"`, fmt.Sprintf(`"call_id":%q,"status":"completed"`, test.callID), 1)
			b := fixtureBinding(t, providerconfig.ProtocolOpenAIResponses, "", itemEvent+snapshot)
			response, err := providerapi.CollectStream(t.Context(), b.provider, fixtureRequest())
			if err != nil {
				t.Fatal(err)
			}
			if test.blocked {
				reason := test.item + " status " + test.status
				if response.FinishReason != reason || response.Outcome != providerapi.CompletionUnknown || len(response.ToolCalls) != 0 || response.Replay != nil {
					t.Fatalf("unexpected response for blocked batch: %+v", response)
				}
			} else if response.Outcome != providerapi.CompletionComplete || len(response.ToolCalls) != 1 || response.ToolCalls[0].ID != test.callID {
				t.Fatalf("unexpected response for completed batch: %+v", response)
			}
		})
	}
}

func TestResponsesStreamPreservesRefusalEvents(t *testing.T) {
	_, completed := responsesTerminalFixture("completed")
	const textDelta = "data: " + `{"type":"response.output_text.delta","delta":"draft"}` + "\n\n"
	const refusalDelta = "data: " + `{"type":"response.refusal.delta","output_index":0,"content_index":1,"delta":"decl"}` + "\n\n"
	const refusalDone = "data: " + `{"type":"response.refusal.done","output_index":0,"content_index":1,"refusal":"declined"}` + "\n\n"
	const partDone = "data: " + `{"type":"response.content_part.done","output_index":0,"content_index":1,"part":{"type":"refusal","refusal":"declined"}}` + "\n\n"
	const itemDone = "data: " + `{"type":"response.output_item.done","output_index":0,"item":{"type":"message","status":"completed","content":[{"type":"output_text","text":"draft"},{"type":"refusal","refusal":"declined"}]}}` + "\n\n"
	withRefusal := strings.Replace(completed, `{"type":"output_text","text":"draft"}`, `{"type":"output_text","text":"draft"},{"type":"refusal","refusal":"declined"}`, 1)
	withoutMessage := strings.Replace(completed, `{"type":"message","content":[{"type":"output_text","text":"draft"}]}, `, "", 1)
	for _, test := range []struct{ name, events, snapshot, content string }{
		{"delta only", refusalDelta, completed, "draftdecl"},
		{"refusal done only", refusalDone, completed, "draftdeclined"},
		{"content part done only", partDone, completed, "draftdeclined"},
		{"refused item omitted from snapshot", itemDone, withoutMessage, "draftdeclined"},
		{"repeated snapshots", refusalDelta + refusalDone + partDone + itemDone, withRefusal, "draftdeclined"},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := fixtureBinding(t, providerconfig.ProtocolOpenAIResponses, "", textDelta+test.events+test.snapshot)
			response, err := providerapi.CollectStream(t.Context(), b.provider, fixtureRequest())
			if err != nil || response.Content != test.content || response.FinishReason != "refusal" ||
				response.Outcome != providerapi.CompletionUnknown || len(response.ToolCalls) != 0 || response.Replay != nil {
				t.Fatalf("streamed refusal = %+v, %v", response, err)
			}
		})
	}

	t.Run("stream interrupted after refusal", func(t *testing.T) {
		b := fixtureBinding(t, providerconfig.ProtocolOpenAIResponses, "", refusalDone)
		engine, s := newTestEngine(t, b)
		answer, err := engine.Run(t.Context(), s.ID, "start", RunOptions{})
		var remote *providerapi.ProviderError
		if !errors.As(err, &remote) || remote.Kind != providerapi.ErrorProtocol || answer != "declined" {
			t.Fatalf("interrupted refusal = %q, %v", answer, err)
		}
		records := sessionRecords(t, engine, s.ID)
		if len(records) != 2 || records[1].Message.Content != "declined" || len(records[1].Message.ToolCalls) != 0 {
			t.Fatalf("saved refusal = %+v", records)
		}
	})
}

func TestGeminiTransportTruncationAfterFinishRejectsTools(t *testing.T) {
	_, stream := geminiTerminalFixture("STOP")
	b := httpTestBinding(t, providerconfig.ProtocolGeminiGenerate, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", fmt.Sprint(len(stream)+32))
		_, _ = io.WriteString(w, stream)
	})
	var acc providerapi.StreamAccumulator
	err := b.provider.Stream(t.Context(), fixtureRequest(), func(event providerapi.StreamEvent) error {
		if event.Type == providerapi.StreamToolCall || event.Type == providerapi.StreamComplete {
			t.Errorf("received %s after transport truncation", event.Type)
		}
		return acc.Add(event)
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) || acc.Partial().Content != "draft" {
		t.Fatalf("stream = %v, partial = %+v", err, acc.Partial())
	}
}

func TestGeminiStreamLimitAfterFinishRejectsTools(t *testing.T) {
	const maximum = 512
	_, stream := geminiTerminalFixture("STOP")
	stream = strings.ReplaceAll(stream, "\n", "\r\n") + strings.Repeat(":\r\n", maximum*4/3+1)
	server := httptest.NewServer(fixtureHandler("", stream))
	defer server.Close()
	provider, err := gemini.New(gemini.Config{BaseURL: server.URL, MaxBodyBytes: maximum})
	if err != nil {
		t.Fatal(err)
	}
	var acc providerapi.StreamAccumulator
	err = provider.Stream(t.Context(), fixtureRequest(), func(event providerapi.StreamEvent) error {
		if event.Type == providerapi.StreamToolCall || event.Type == providerapi.StreamComplete {
			t.Errorf("received %s after exceeding the stream limit", event.Type)
		}
		return acc.Add(event)
	})
	if err == nil || err.Error() != "provider stream exceeds configured limit" || acc.Partial().Content != "draft" {
		t.Fatalf("stream = %v, partial = %+v", err, acc.Partial())
	}
}

func TestGeminiNativeExtensionReplayAndIncrementalUsage(t *testing.T) {
	const extension = `{"executableCode":{"language":"PYTHON","code":"print(1)"}}`
	const head = `{"candidates":[{"finishReason":"STOP","content":{"parts":[null,{},[],` + extension + `]}}],"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":3,"totalTokenCount":12}}`
	const tail = `{"usageMetadata":{"candidatesTokenCount":4}}`
	b := fixtureBinding(t, providerconfig.ProtocolGeminiGenerate, head, "data: "+head+"\n\ndata: "+tail+"\n\n")
	for i, response := range fixtureResponses(t, b) {
		if response.Outcome != providerapi.CompletionComplete || response.Replay == nil || string(response.Replay.Data) != "["+extension+"]" {
			t.Fatalf("unexpected extension replay: %+v", response)
		}
		want := providerapi.Usage{InputTokens: 7, CacheReadTokens: 3, TotalTokens: 12}
		if i == 1 {
			want.OutputTokens = 4
		}
		if response.Usage != want {
			t.Fatalf("usage = %+v, want %+v", response.Usage, want)
		}
	}
}

func TestChatUsesPrimaryChoiceIndex(t *testing.T) {
	const body = `{"choices":[{"index":1,"message":{"content":"alternate"},"finish_reason":"stop"},{"index":0,"message":{"content":"answer","reasoning_content":"thought"},"finish_reason":"stop"}]}`
	const stream = `data: {"choices":[{"index":1,"delta":{"content":"alternate"}}]}

data: {"choices":[{"index":1,"delta":{"content":"more"}},{"index":0,"delta":{"content":"answer","reasoning_content":"thought"}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: {"choices":[{"index":1,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`
	b := fixtureBinding(t, providerconfig.ProtocolOpenAIChat, body, stream)
	for _, response := range fixtureResponses(t, b) {
		if response.Outcome != providerapi.CompletionComplete || response.FinishReason != "stop" ||
			response.Content != "answer" || response.Thinking != "thought" {
			t.Fatalf("unexpected primary response: %+v", response)
		}
	}
}

func TestChatAcceptsSingleChoiceWithoutIndex(t *testing.T) {
	body, stream := chatTerminalFixture("tool_calls")
	b := fixtureBinding(t, providerconfig.ProtocolOpenAIChat, body, stream)
	for _, response := range fixtureResponses(t, b) {
		if response.FinishReason != "tool_calls" || response.Outcome != providerapi.CompletionComplete ||
			len(response.ToolCalls) != 1 || response.ToolCalls[0].ID != "call" {
			t.Fatalf("unexpected response for single unindexed choice: %+v", response)
		}
	}
}

func TestChatRejectsAmbiguousChoiceIndices(t *testing.T) {
	for _, test := range []struct{ name, choices, detail string }{
		{"missing with explicit primary", `[{"finish_reason":"stop"},{"index":0,"finish_reason":"stop"}]`, "missing index"},
		{"duplicate primary", `[{"index":0,"finish_reason":"stop"},{"index":0,"finish_reason":"stop"}]`, "multiple choices with index 0"},
		{"no explicit primary", `[{"index":1,"finish_reason":"stop"},{"index":2,"finish_reason":"stop"}]`, "no choice with index 0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := `{"choices":` + test.choices + "}"
			b := fixtureBinding(t, providerconfig.ProtocolOpenAIChat, body, "data: "+body+"\n\ndata: [DONE]\n\n")
			_, completeErr := b.provider.Complete(t.Context(), fixtureRequest())
			_, streamErr := providerapi.CollectStream(t.Context(), b.provider, fixtureRequest())
			for _, err := range []error{completeErr, streamErr} {
				var remote *providerapi.ProviderError
				if !errors.As(err, &remote) || remote.Kind != providerapi.ErrorProtocol || !strings.Contains(err.Error(), test.detail) {
					t.Fatalf("expected protocol error %q, got %v", test.detail, err)
				}
			}
		})
	}
}

func TestChatSecondaryIncompleteFinishBlocksToolBatch(t *testing.T) {
	for _, test := range []struct {
		reason  string
		outcome providerapi.CompletionOutcome
	}{
		{"content_filter", providerapi.CompletionUnknown},
		{"length", providerapi.CompletionTruncated},
	} {
		t.Run(test.reason, func(t *testing.T) {
			body, stream := chatTerminalFixture("tool_calls")
			const choiceStart = `"choices":[{`
			body = strings.Replace(body, choiceStart, choiceStart+`"index":0,`, 1)
			stream = strings.Replace(stream, choiceStart, choiceStart+`"index":0,`, 1)
			secondary := fmt.Sprintf(`{"index":1,"finish_reason":%q}`, test.reason)
			body = strings.Replace(body, `}],"usage":`, "},"+secondary+`],"usage":`, 1)
			// Secondary choices can finish in a later frame than the primary choice.
			stream = strings.Replace(stream, "data: [DONE]", "data: "+`{"choices":[`+secondary+"]}\n\ndata: [DONE]", 1)
			b := fixtureBinding(t, providerconfig.ProtocolOpenAIChat, body, stream)
			for _, response := range fixtureResponses(t, b) {
				if response.Content != "draft" || response.FinishReason != test.reason ||
					response.Outcome != test.outcome || len(response.ToolCalls) != 0 {
					t.Fatalf("unexpected response for blocked batch: %+v", response)
				}
			}
			assertRunRejectsToolBatch(t, b, test.reason, test.outcome)
		})
	}
}

func TestChatOtherChoicesBlockTextFallback(t *testing.T) {
	for _, test := range []struct{ name, otherChoice string }{
		{"truncated", `{"index":1,"finish_reason":"length"}`},
		{"filtered", `{"index":1,"finish_reason":"content_filter"}`},
		{"tool fragment", `{"index":1,"message":{"tool_calls":[{"index":0,"function":{"arguments":"{"}}]}}`},
		{"legacy tool fragment", `{"index":1,"message":{"function_call":{"arguments":"{"}}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			const primary = `{"index":0,"message":{"content":"answer"}}`
			body := `{"choices":[` + test.otherChoice + "," + primary + "]}"
			stream := "data: " + strings.ReplaceAll(body, `"message":`, `"delta":`) + "\n\ndata: [DONE]\n\n"
			b := fixtureBinding(t, providerconfig.ProtocolOpenAIChat, body, stream)
			result, err := b.provider.Complete(t.Context(), fixtureRequest())
			if err != nil || result.Content != "answer" || result.Outcome != providerapi.CompletionUnknown {
				t.Fatalf("implicit completion = %+v, %v", result, err)
			}
			var acc providerapi.StreamAccumulator
			err = b.provider.Stream(t.Context(), fixtureRequest(), acc.Add)
			if err == nil || !strings.Contains(err.Error(), "without finish reason") || acc.Partial().Content != "answer" {
				t.Fatalf("implicit stream completion = %+v, %v", acc.Partial(), err)
			}
		})
	}
}

func TestChatRefusalInNonPrimaryChoiceBlocksToolBatch(t *testing.T) {
	body, stream := chatTerminalFixture("tool_calls")
	const refusal = `{"index":1,"message":{"refusal":"declined"},"finish_reason":"stop"}`
	body = strings.Replace(body, `"choices":[{`, `"choices":[{"index":0,`, 1)
	body = strings.Replace(body, `}],"usage":`, "},"+refusal+`],"usage":`, 1)
	stream = strings.Replace(stream, `"choices":[{`, `"choices":[{"index":0,`, 1)
	refusalFrame := "data: " + `{"choices":[` + strings.Replace(refusal, `"message":`, `"delta":`, 1) + "]}\n\n"
	stream = strings.Replace(stream, "data: [DONE]", refusalFrame+"data: [DONE]", 1)
	b := fixtureBinding(t, providerconfig.ProtocolOpenAIChat, body, stream)
	for _, response := range fixtureResponses(t, b) {
		if response.Content != "draftdeclined" || response.FinishReason != "refusal" ||
			response.Outcome != providerapi.CompletionUnknown || len(response.ToolCalls) != 0 || response.Replay != nil {
			t.Fatalf("unexpected non-primary refusal: %+v", response)
		}
	}
}

func TestTerminalFinishSurvivesUsageOnlyUpdate(t *testing.T) {
	_, anthropic := anthropicTerminalFixture("max_tokens")
	anthropic = strings.Replace(anthropic, `data: {"type":"message_stop"}`, "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":4}}\n\ndata: {\"type\":\"message_delta\"}\n\ndata: {\"type\":\"message_stop\"}", 1)
	_, gemini := geminiTerminalFixture("MAX_TOKENS")
	gemini += "data: {\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":4,\"totalTokenCount\":7}}\n\n"
	for _, test := range []struct{ protocol, reason, stream string }{
		{providerconfig.ProtocolAnthropicMessages, "max_tokens", anthropic},
		{providerconfig.ProtocolGeminiGenerate, "MAX_TOKENS", gemini},
	} {
		t.Run(test.protocol, func(t *testing.T) {
			b := fixtureBinding(t, test.protocol, "", test.stream)
			response, err := providerapi.CollectStream(t.Context(), b.provider, fixtureRequest())
			if err != nil || response.Outcome != providerapi.CompletionTruncated || response.FinishReason != test.reason || response.Usage.OutputTokens != 4 || response.Usage.InputTokens != 3 {
				t.Fatalf("stream response after usage update = %+v, %v", response, err)
			}
		})
	}
}

func TestNativeThinkingWithoutTextKeepsReplay(t *testing.T) {
	const signature = `"signature":"signed"`
	const redacted = `{"type":"redacted_thinking","data":"redacted"}`
	const anthropicBody = `{"stop_reason":"end_turn","content":[{"type":"thinking","thinking":"",` + signature + `},` + redacted + `]}`
	const anthropicStream = `data: {"type":"message_start","message":{}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta",` + signature + `}}

data: {"type":"content_block_stop","index":0}

data: {"type":"content_block_start","index":1,"content_block":` + redacted + `}

data: {"type":"content_block_stop","index":1}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}

data: {"type":"message_stop"}

`
	const geminiPart = `{"thought":true,"thoughtSignature":"signed"}`
	const geminiBody = `{"candidates":[{"finishReason":"STOP","content":{"parts":[` + geminiPart + `]}}]}`
	for _, test := range []struct {
		protocol, body, stream string
		wantParts              []string
	}{
		{providerconfig.ProtocolAnthropicMessages, anthropicBody, anthropicStream, []string{signature, `"data":"redacted"`}},
		{providerconfig.ProtocolGeminiGenerate, geminiBody, "data: " + geminiBody + "\n\n", []string{geminiPart}},
	} {
		t.Run(test.protocol, func(t *testing.T) {
			b := fixtureBinding(t, test.protocol, test.body, test.stream)
			for _, response := range fixtureResponses(t, b) {
				if response.Outcome != providerapi.CompletionComplete || response.Replay == nil || response.Content != "" {
					t.Fatalf("native thinking response = %+v", response)
				}
				for _, part := range test.wantParts {
					if !strings.Contains(string(response.Replay.Data), part) {
						t.Fatalf("replay %s missing %q", response.Replay.Data, part)
					}
				}
			}
		})
	}
}

func fixtureRequest() providerapi.CompletionRequest {
	return providerapi.CompletionRequest{Model: "model", Messages: []providerapi.Message{{Role: providerapi.RoleUser, Content: "start"}}}
}

func fixtureBinding(t *testing.T, protocol, body, stream string) binding {
	t.Helper()
	return httpTestBinding(t, protocol, fixtureHandler(body, stream))
}

func fixtureHandler(body, stream string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if request.Stream || r.URL.Query().Get("alt") == "sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, stream)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

func httpTestBinding(t *testing.T, protocol string, handler http.HandlerFunc) binding {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	config := providerconfig.Resolved{
		Protocol: protocol, ProviderID: "test", ModelID: "model", BaseURL: server.URL,
		ContextWindow: 65536, MaxTokens: 4096,
	}
	provider, err := providers.NewConfigured(config)
	if err != nil {
		t.Fatal(err)
	}
	return binding{provider: provider, config: config}
}

func fixtureResponses(t *testing.T, b binding) []providerapi.CompletionResponse {
	t.Helper()
	request := fixtureRequest()
	completed, err := b.provider.Complete(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	streamed, err := providerapi.CollectStream(t.Context(), b.provider, request)
	if err != nil {
		t.Fatal(err)
	}
	return []providerapi.CompletionResponse{completed, streamed}
}

func chatTerminalFixture(reason string) (string, string) {
	message := fmt.Sprintf(`{"content":"draft","reasoning_content":"thought","tool_calls":[{"index":0,"id":"call","function":{"name":"ask_user","arguments":%q}}]}`, questionArgs)
	usage := `{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}`
	body := fmt.Sprintf(`{"choices":[{"message":%s,"finish_reason":%q}],"usage":%s}`, message, reason, usage)
	return body, fmt.Sprintf("data: "+`{"choices":[{"delta":%s,"finish_reason":%q}],"usage":%s}`+"\n\ndata: [DONE]\n\n", message, reason, usage)
}

func responsesTerminalFixture(reason string) (string, string) {
	status, detail := "completed", ""
	if reason != "completed" {
		status = "incomplete"
		if reason != "incomplete" {
			detail = reason
		}
	}
	body := fmt.Sprintf(`{"status":%q,"incomplete_details":{"reason":%q},"output":[
		{"type":"message","content":[{"type":"output_text","text":"draft"}]},
		{"type":"reasoning","summary":[{"text":"thought"}]},
		{"type":"function_call","call_id":"call","name":"ask_user","arguments":%q}
	],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`, status, detail, questionArgs)
	return body, fmt.Sprintf("data: "+`{"type":"response.%s","response":%s}`+"\n\n", status, strings.Join(strings.Fields(body), " "))
}

func responsesIncompleteMessageFixture() (string, string) {
	body, stream := responsesTerminalFixture("completed")
	const message = `"type":"message"`
	const incomplete = message + `,"status":"incomplete"`
	return strings.Replace(body, message, incomplete, 1), strings.Replace(stream, message, incomplete, 1)
}

func anthropicTerminalFixture(reason string) (string, string) {
	tool := `{"type":"tool_use","id":"call","name":"ask_user","input":` + questionArgs + `}`
	body := fmt.Sprintf(`{"stop_reason":%q,"content":[{"type":"text","text":"draft"},{"type":"thinking","thinking":"thought"},%s],"usage":{"input_tokens":3,"output_tokens":2}}`, reason, tool)
	stream := fmt.Sprintf(`data: {"type":"message_start","message":{"usage":{"input_tokens":3}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"draft"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}

data: {"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"thought"}}

data: {"type":"content_block_stop","index":1}

data: {"type":"content_block_start","index":2,"content_block":%s}

data: {"type":"content_block_stop","index":2}

data: {"type":"message_delta","delta":{"stop_reason":%q},"usage":{"output_tokens":2}}

data: {"type":"message_stop"}

`, tool, reason)
	return body, stream
}

func geminiTerminalFixture(reason string) (string, string) {
	body := fmt.Sprintf(`{"candidates":[{"finishReason":%q,"content":{"parts":[{"text":"draft"},{"thought":true,"text":"thought"},{"functionCall":{"id":"call","name":"ask_user","args":%s}}]}}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`, reason, questionArgs)
	return body, "data: " + body + "\n\n"
}
