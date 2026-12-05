package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/contextpack"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/tools"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestOpenEphemeralUsesMemorySessions(t *testing.T) {
	dir := t.TempDir()
	const config = `{"model":"test/model","provider":{"test":{"protocol":"openai-chat",
		"options":{"baseURL":"http://127.0.0.1"},"models":{"model":{}}}}}`
	if err := os.WriteFile(filepath.Join(dir, providerconfig.Filename), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	engine, err := Open(ctx, dir, dir, OpenOptions{Ephemeral: true})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	item, err := engine.NewSession(ctx, session.Agent, "")
	if err != nil {
		t.Fatal(err)
	}
	appendTestMessage(t, engine, item.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "memory only"})
	if records := sessionRecords(t, engine, item.ID); len(records) != 1 || records[0].Message.Content != "memory only" {
		t.Fatalf("ephemeral records = %+v", records)
	}
	if _, err := os.Stat(filepath.Join(dir, "sessions")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ephemeral session opened file storage: %v", err)
	}
}

func TestRunRecoversTailBeforeUserInputAndResumesPartialRecovery(t *testing.T) {
	engine, s := newTestEngine(t, testBinding(providerapi.CompletionResponse{
		Content: "continued", FinishReason: "stop", Outcome: providerapi.CompletionComplete,
	}))
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "earlier"})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{questionCall("first")}})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleTool, ToolCallID: "first", Content: "earlier result"})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "interrupted"})
	appendTestMessage(t, engine, s.ID, providerapi.Message{
		Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{questionCall("first"), questionCall("recorded"), questionCall("last")},
	})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleTool, ToolCallID: "recorded", Content: "completed result"})
	restore := failToolResultSave(engine, "last")

	opts := RunOptions{Emit: func(event Event) {
		if event.Type == "tool_start" {
			t.Errorf("unexpected tool dispatch: %+v", event)
		}
	}}
	if _, err := engine.Run(t.Context(), s.ID, "resume", opts); err == nil || !strings.Contains(err.Error(), `recover tool result "last"`) {
		t.Fatalf("first recovery error = %v", err)
	}
	records := sessionRecords(t, engine, s.ID)
	if len(records) != 7 {
		t.Fatalf("first recovery persisted %d records, want 7", len(records))
	}
	assertUnknownToolResult(t, records[6].Message, questionCall("first"))

	restore()
	if answer, err := engine.Run(t.Context(), s.ID, "resume", opts); err != nil || answer != "continued" {
		t.Fatalf("Run = %q, %v", answer, err)
	}
	records = sessionRecords(t, engine, s.ID)
	if len(records) != 10 {
		t.Fatalf("resumed run persisted %d records, want 10", len(records))
	}
	assertUnknownToolResult(t, records[6].Message, questionCall("first"))
	assertUnknownToolResult(t, records[7].Message, questionCall("last"))
	if records[5].Message.Content != "completed result" ||
		records[8].Message.Role != providerapi.RoleUser || records[8].Message.Content != "resume" {
		t.Fatalf("restored tail = %+v", records[5:])
	}
}

func TestCompactRecoversTailOnceBeforeSummary(t *testing.T) {
	b := testBinding(providerapi.CompletionResponse{})
	b.config.ContextWindow, b.config.MaxTokens = 4096, 1024
	var engine *Engine
	var s session.Session
	compactions := 0
	b.provider = testCompletionProvider{
		response: providerapi.CompletionResponse{Content: "summary", Outcome: providerapi.CompletionComplete, FinishReason: "stop"},
		beforeComplete: func() {
			compactions++
			records := sessionRecords(t, engine, s.ID)
			if len(records) != 6 {
				t.Fatalf("records before compression = %d, want 6", len(records))
			}
			assertUnknownToolResult(t, records[4].Message, questionCall("a"))
			assertUnknownToolResult(t, records[5].Message, questionCall("b"))
		},
	}
	engine, s = newTestEngine(t, b)
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "first"})
	through := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "first reply"})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("long request ", 1000)})
	appendTestMessage(t, engine, s.ID, providerapi.Message{
		Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{questionCall("a"), questionCall("b")},
	})
	for range 2 {
		if err := engine.Compact(t.Context(), s.ID, ""); err != nil {
			t.Fatal(err)
		}
	}
	records := sessionRecords(t, engine, s.ID)
	if compactions != 1 || len(records) != 6 {
		t.Fatalf("compactions = %d, records = %d, want 1 and 6", compactions, len(records))
	}
	s, err := engine.GetSession(t.Context(), s.ID)
	if err != nil || s.SummaryThrough != through || s.Summary != "summary" {
		t.Fatalf("session after compact = %+v, %v", s, err)
	}
}

func TestCompactIgnoresArchivedToolBatch(t *testing.T) {
	engine, s := newTestEngine(t, testBinding(providerapi.CompletionResponse{}))
	through := appendTestMessage(t, engine, s.ID, providerapi.Message{
		Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{questionCall("archived")},
	})
	setTestSummary(t, engine, s.ID, "older summary", through)
	if err := engine.Compact(t.Context(), s.ID, ""); err != nil {
		t.Fatal(err)
	}
	if records := sessionRecords(t, engine, s.ID); len(records) != 1 {
		t.Fatalf("archived batch gained results: %+v", records)
	}
}

func TestCompactKeepsPriorSummaryWhenModelDoesNotComplete(t *testing.T) {
	responses, _ := responsesIncompleteMessageFixture()
	for _, test := range []struct{ name, protocol, modelResponse, reason string }{
		{"refusal", providerconfig.ProtocolOpenAIChat, `{"choices":[{"message":{"refusal":"cannot summarize"},"finish_reason":"stop"}]}`, "refusal"},
		{"truncation", providerconfig.ProtocolOpenAIChat, `{"choices":[{"message":{"content":"partial summary"},"finish_reason":"length"}]}`, "length"},
		{"incomplete Responses message", providerconfig.ProtocolOpenAIResponses, responses, "message status incomplete"},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := fixtureBinding(t, test.protocol, test.modelResponse, "")
			b.config.ContextWindow, b.config.MaxTokens = 4096, 1024
			engine, s := newTestEngine(t, b)
			through := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "summarized input"})
			setTestSummary(t, engine, s.ID, "prior summary", through)
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "to summarize"})
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "earlier answer"})
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: strings.Repeat("long request ", 1000)})

			err := engine.Compact(t.Context(), s.ID, "")
			if err == nil || !strings.Contains(err.Error(), "compaction response did not complete normally") || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("Compact = %v", err)
			}
			s, err = engine.GetSession(t.Context(), s.ID)
			if err != nil || s.Summary != "prior summary" || s.SummaryThrough != through {
				t.Fatalf("session after failed compaction = %+v, %v", s, err)
			}
		})
	}
}

func TestNativeCompactRepairsMiddleToolBatchInWireInput(t *testing.T) {
	type inputItem struct {
		Type      string `json:"type"`
		Role      string `json:"role"`
		Content   string `json:"content"`
		CallID    string `json:"call_id"`
		Output    string `json:"output"`
		Encrypted string `json:"encrypted_content"`
	}
	type compactInput struct {
		Input        []inputItem
		Instructions string
	}
	var requests atomic.Int32
	inputs := make(chan compactInput, 1)
	b := httpTestBinding(t, providerconfig.ProtocolOpenAIResponses, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) != 1 || r.URL.Path != "/v1/responses/compact" {
			http.Error(w, "unexpected request "+r.URL.Path, http.StatusBadRequest)
			return
		}
		var body compactInput
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		inputs <- body
		_, _ = io.WriteString(w, `{"output":[{"type":"compaction","encrypted_content":"window"}]}`)
	})
	b.config.NativeCompaction = true
	engine, s := newTestEngine(t, b)
	const focus = "保留完整 \"重点\"\n以及下一步"
	const middle = "/keep/the/middle"
	previous := strings.Repeat("旧", 1700) + middle + strings.Repeat("摘", 1700)
	start := "start " + strings.Repeat("问", 240)
	recorded := "saved result " + strings.Repeat("查", 240)
	next := "next turn " + strings.Repeat("续", 240)
	s = seedCompactionSummary(t, engine, s, previous, oldCompactionReplay())
	missing := questionCall("missing")
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: start})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Thinking: "empty assistant"})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{missing, questionCall("recorded")}})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleTool, ToolCallID: "recorded", Content: recorded})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleTool, ToolCallID: "stray", Content: "unmatched"})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: next})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, Content: "reply"})
	through := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant})
	before := sessionRecords(t, engine, s.ID)
	if err := engine.Compact(t.Context(), s.ID, focus); err != nil {
		t.Fatal(err)
	}
	got, err := engine.GetSession(t.Context(), s.ID)
	if err != nil || got.SummaryThrough != through || got.SummaryReplay == nil || !got.SummaryReplay.Canonical || requests.Load() != 1 {
		t.Fatalf("native compact = %+v, %v, requests = %d", got, err, requests.Load())
	}
	wire := <-inputs
	wantInput := []inputItem{
		{Type: "compaction", Encrypted: "old-ciphertext"},
		{Role: "user", Content: start},
		{Type: "function_call", CallID: "missing"}, {Type: "function_call", CallID: "recorded"},
		{Type: "function_call_output", CallID: "missing", Output: contextpack.UnknownToolResult(missing).Content},
		{Type: "function_call_output", CallID: "recorded", Output: recorded},
		{Role: "user", Content: next}, {Role: "assistant", Content: "reply"},
	}
	if !reflect.DeepEqual(wire.Input, wantInput) || !strings.HasSuffix(wire.Instructions, focus) {
		t.Fatalf("native compaction input = %+v", wire)
	}
	var results []inputItem
	for _, item := range wire.Input {
		if item.Type == "function_call_output" {
			results = append(results, item)
		}
	}
	if len(results) != 2 || results[0].CallID != "missing" || results[1].CallID != "recorded" || results[1].Output != recorded {
		t.Fatalf("native compaction tool results = %+v", results)
	}
	assertUnknownToolResult(t, providerapi.Message{Role: providerapi.RoleTool, ToolCallID: results[0].CallID, Content: results[0].Output}, missing)
	if records := sessionRecords(t, engine, s.ID); !reflect.DeepEqual(records, before) {
		t.Fatalf("native compaction modified original records: %+v", records)
	}
	if len(got.Summary) > 12000 || !strings.Contains(got.Summary, previous) || !strings.Contains(got.Summary, focus) ||
		!strings.Contains(got.Summary, "assistant: reply") || strings.Contains(got.Summary, "old-ciphertext") ||
		strings.Contains(got.Summary, "outcome_unknown") {
		t.Fatalf("native text backup lost required text or included synthetic content (%d bytes)", len(got.Summary))
	}
	for _, dest := range []struct{ provider, model string }{{"other", "model"}, {"test", "other"}} {
		switched := b
		switched.config.ProviderID, switched.config.ModelID = dest.provider, dest.model
		switched.provider = runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
			if req.Model != dest.model || len(req.Messages) < 4 || req.Messages[2].Role != providerapi.RoleSystem ||
				req.Messages[2].Content != "Earlier conversation summary:\n"+got.Summary {
				t.Fatalf("request after switch to %s/%s did not use the text backup", dest.provider, dest.model)
			}
			for _, message := range req.Messages {
				if message.Replay != nil || strings.Contains(message.Content, "old-ciphertext") {
					t.Fatalf("native window leaked to %s/%s", dest.provider, dest.model)
				}
			}
			return respond(h, "continued")
		}}
		ref := dest.provider + "/" + dest.model
		engine.providers[ref] = switched
		if err := engine.SetModel(t.Context(), got, ref); err != nil {
			t.Fatal(err)
		}
		if answer, err := engine.Run(t.Context(), s.ID, "after model switch", RunOptions{}); err != nil || answer != "continued" {
			t.Fatalf("Run after switch = %q, %v", answer, err)
		}
	}
}

func TestExecuteToolsMarksSkippedCallsNotExecuted(t *testing.T) {
	engine, s := newTestEngine(t, testBinding(providerapi.CompletionResponse{
		Content: "continued", FinishReason: "stop", Outcome: providerapi.CompletionComplete,
	}))
	calls := []providerapi.ToolCall{
		{ID: "ran", Name: "count", Arguments: `{}`},
		{ID: "skipped", Name: "count", Arguments: `{}`},
	}
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, ToolCalls: calls})
	restore := failToolResultSave(engine, "ran")
	registry := tools.New()
	executed := 0
	registry.Register(tools.Tool{Name: "count", Schema: tools.Schema(`{}`), Handler: func(context.Context, tools.Env, json.RawMessage) (any, error) {
		executed++
		return "ok", nil
	}})
	ctx := t.Context()
	token, release, err := engine.acquireSession(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = engine.executeTools(ctx, s.ID, token, registry, tools.Env{}, calls, RunOptions{})
	release()
	if err == nil || !strings.Contains(err.Error(), "test result save failure") {
		t.Fatalf("executeTools error = %v", err)
	}
	records := sessionRecords(t, engine, s.ID)
	if executed != 1 || len(records) != 2 || records[1].Message.Role != providerapi.RoleTool || records[1].Message.ToolCallID != "skipped" {
		t.Fatalf("executed = %d, records = %+v", executed, records)
	}
	skipped := toolResultBody(t, records[1].Message)
	if skipped["status"] != "not_executed" || skipped["error"] != "not_executed" || !strings.Contains(skipped["detail"], "could not be saved") {
		t.Fatalf("skipped = %+v", skipped)
	}

	restore()
	if _, err := engine.Run(t.Context(), s.ID, "resume", RunOptions{Emit: func(event Event) {
		if event.Type == "tool_start" {
			t.Errorf("unexpected tool dispatch: %+v", event)
		}
	}}); err != nil {
		t.Fatal(err)
	}
	records = sessionRecords(t, engine, s.ID)
	if len(records) != 5 || records[1].Message.ToolCallID != "skipped" || toolResultBody(t, records[1].Message)["status"] != "not_executed" {
		t.Fatalf("resumed records = %+v", records)
	}
	assertUnknownToolResult(t, records[2].Message, calls[0])
}

func TestGeminiRecoverySendsSameNameResultsInOriginalCallOrder(t *testing.T) {
	const calls = `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"functionCall":{"name":"ask_user","args":{"question":"first"}}},{"functionCall":{"name":"ask_user","args":{"question":"second"}}}]}}]}`
	const answer = `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"continued"}]}}]}`
	var requests atomic.Int32
	secondRequest := make(chan []byte, 1)
	b := httpTestBinding(t, providerconfig.ProtocolGeminiGenerate, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("alt") != "sse" {
			http.Error(w, "expected SSE request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch requests.Add(1) {
		case 1:
			_, _ = io.WriteString(w, "data: "+calls+"\n\n")
		case 2:
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			secondRequest <- raw
			_, _ = io.WriteString(w, "data: "+answer+"\n\n")
		default:
			http.Error(w, "unexpected extra request", http.StatusBadRequest)
		}
	})
	engine, s := newTestEngine(t, b)
	restore := failToolResultSave(engine, "gemini-call-0")
	var questions []string
	options := RunOptions{Ask: func(_ context.Context, q Question) (string, error) {
		questions = append(questions, q.Question)
		return "answered", nil
	}}
	if _, err := engine.Run(t.Context(), s.ID, "start", options); err == nil || !strings.Contains(err.Error(), "test result save failure") {
		t.Fatalf("first Run error = %v", err)
	}
	restore()
	if last, err := engine.Run(t.Context(), s.ID, "resume", options); err != nil || last != "continued" || requests.Load() != 2 {
		t.Fatalf("resumed Run = %q, %v, requests = %d", last, err, requests.Load())
	}
	if len(questions) != 1 || questions[0] != "first" {
		t.Fatalf("executed questions = %v", questions)
	}
	records := sessionRecords(t, engine, s.ID)
	if len(records) != 6 || records[2].Message.ToolCallID != "gemini-call-1" || toolResultBody(t, records[2].Message)["status"] != "not_executed" {
		t.Fatalf("stored messages did not keep original result first: %+v", records)
	}
	assertUnknownToolResult(t, records[3].Message, records[1].Message.ToolCalls[0])
	var wire struct {
		Contents []struct {
			Parts []struct {
				Call *struct {
					ID   *string
					Name string
					Args map[string]string
				} `json:"functionCall"`
				Result *struct {
					ID       *string
					Name     string
					Response map[string]string
				} `json:"functionResponse"`
			}
		}
	}
	if err := json.Unmarshal(<-secondRequest, &wire); err != nil {
		t.Fatal(err)
	}
	var callQuestions, resultStatuses []string
	for _, content := range wire.Contents {
		for _, part := range content.Parts {
			if part.Call != nil {
				if part.Call.ID != nil || part.Call.Name != "ask_user" {
					t.Fatalf("unexpected wire call: %+v", part.Call)
				}
				callQuestions = append(callQuestions, part.Call.Args["question"])
			}
			if part.Result != nil {
				if part.Result.ID != nil || part.Result.Name != "ask_user" {
					t.Fatalf("unexpected wire result: %+v", part.Result)
				}
				resultStatuses = append(resultStatuses, part.Result.Response["status"])
			}
		}
	}
	if !reflect.DeepEqual(callQuestions, []string{"first", "second"}) || !reflect.DeepEqual(resultStatuses, []string{"outcome_unknown", "not_executed"}) {
		t.Fatalf("wire call order = %v, result order = %v", callQuestions, resultStatuses)
	}
}

func TestEngineRejectsStaleLeaseWrites(t *testing.T) {
	engine, s := newTestEngine(t, testBinding(providerapi.CompletionResponse{}))
	calls := []providerapi.ToolCall{{ID: "first", Name: "count", Arguments: `{}`}, {ID: "second", Name: "count", Arguments: `{}`}}
	through := appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, ToolCalls: calls})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx, finish, err := engine.beginRun(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	oldToken, release, err := engine.acquireSession(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var newToken string
	executed := 0
	registry := tools.New()
	registry.Register(tools.Tool{Name: "count", Schema: tools.Schema(`{}`), Handler: func(context.Context, tools.Env, json.RawMessage) (any, error) {
		executed++
		if err := engine.store.Release(t.Context(), s.ID, oldToken); err != nil {
			t.Fatal(err)
		}
		var err error
		newToken, err = engine.store.Acquire(t.Context(), s.ID)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		return "late result", nil
	}})
	saves := 0
	engine.appendResult = func(ctx context.Context, id, token string, msg providerapi.Message, usage providerapi.Usage) (int64, error) {
		saves++
		return engine.store.AppendWithLease(ctx, id, token, msg, usage)
	}
	_, err = engine.executeTools(ctx, s.ID, oldToken, registry, tools.Env{}, calls, RunOptions{})
	engine.appendResult = engine.store.AppendWithLease
	if !errors.Is(err, session.ErrBusy) || executed != 1 || saves != 1 {
		t.Fatalf("tool execution = %v, dispatched %d calls and tried %d writes", err, executed, saves)
	}
	if err := engine.recoverToolResults(t.Context(), s, oldToken); !errors.Is(err, session.ErrBusy) {
		t.Fatalf("stale recovery = %v", err)
	}
	for _, replay := range []*providerapi.Replay{nil, {Data: json.RawMessage(`[]`)}} {
		if err := engine.store.SetSummaryWithLease(t.Context(), s.ID, oldToken, "stale summary", through, replay); !errors.Is(err, session.ErrBusy) {
			t.Fatalf("stale summary with replay %v = %v", replay, err)
		}
	}
	if got, err := engine.GetSession(t.Context(), s.ID); err != nil || got.Summary != "" || got.SummaryThrough != 0 || got.SummaryReplay != nil {
		t.Fatalf("stale lease changed session: %+v, %v", got, err)
	}
	if records := sessionRecords(t, engine, s.ID); len(records) != 1 {
		t.Fatalf("stale lease wrote messages: %+v", records)
	}
	release()
	if err := engine.recoverToolResults(t.Context(), s, newToken); err != nil {
		t.Fatal(err)
	}
	records := sessionRecords(t, engine, s.ID)
	if len(records) != 3 {
		t.Fatalf("new owner recovery = %+v", records)
	}
	assertUnknownToolResult(t, records[1].Message, calls[0])
	assertUnknownToolResult(t, records[2].Message, calls[1])
}

func TestRunAcceptsTextOnlyChatWithoutFinishReason(t *testing.T) {
	const body = `{"choices":[{"message":{"content":"answer","function_call":null,"refusal":null}}],"error":null}`
	const stream = "event: chunk\ndata: {\"choices\":[{\"delta\":{\"content\":\"answer\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[],\"error\":null,\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\ndata: [DONE]\n\n"
	b := fixtureBinding(t, providerconfig.ProtocolOpenAIChat, body, stream)
	for _, response := range fixtureResponses(t, b) {
		if response.Content != "answer" || response.Outcome != providerapi.CompletionComplete || response.FinishReason != "" || len(response.ToolCalls) != 0 {
			t.Fatalf("unexpected text-only response: %+v", response)
		}
	}
	engine, s := newTestEngine(t, b)
	if answer, err := engine.Run(t.Context(), s.ID, "start", RunOptions{}); err != nil || answer != "answer" {
		t.Fatalf("Run = %q, %v", answer, err)
	}
	if records := sessionRecords(t, engine, s.ID); len(records) != 2 || records[1].Usage.TotalTokens != 5 {
		t.Fatalf("usage-only frame was not saved: %+v", records)
	}
}

func TestChatFinishReasonCompatibilityRequiresTextWithoutToolsAndDone(t *testing.T) {
	for _, test := range []struct{ name, message, terminal, done, errorText string }{
		{"modern tool", `{"content":"answer","tool_calls":[{"index":0,"id":"a","function":{"name":"ask_user","arguments":"{}"}}]}`, "", "data: [DONE]\n\n", "without finish reason"},
		{"legacy tool", `{"content":"answer","function_call":{"name":"ask_user","arguments":"{}"}}`, "", "data: [DONE]\n\n", "without finish reason"},
		{"legacy terminal", `{"function_call":{"name":"ask_user","arguments":"{}"}}`, `,"finish_reason":"function_call"`, "data: [DONE]\n\n", "legacy function_call is unsupported"},
		{"thinking only", `{"reasoning_content":"thought"}`, "", "data: [DONE]\n\n", "without finish reason"},
		{"no done", `{"content":"answer"}`, "", "", "ended before [DONE]"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := `{"choices":[{"message":` + test.message + test.terminal + `}]}`
			stream := "data: " + strings.Replace(body, `"message":`, `"delta":`, 1) + "\n\n" + test.done
			b := fixtureBinding(t, providerconfig.ProtocolOpenAIChat, body, stream)
			response, err := b.provider.Complete(t.Context(), fixtureRequest())
			switch test.name {
			case "no done":
				if err != nil || response.Outcome != providerapi.CompletionComplete {
					t.Fatalf("non-streaming response = %+v, %v", response, err)
				}
			case "legacy terminal":
				if err == nil || !strings.Contains(err.Error(), test.errorText) {
					t.Fatalf("non-streaming response = %+v, %v", response, err)
				}
			default:
				if err != nil || response.Outcome != providerapi.CompletionUnknown {
					t.Fatalf("non-streaming response = %+v, %v", response, err)
				}
			}
			var terminalEvents int
			err = b.provider.Stream(t.Context(), fixtureRequest(), func(event providerapi.StreamEvent) error {
				if event.Type == providerapi.StreamComplete || event.Type == providerapi.StreamToolCall {
					terminalEvents++
				}
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), test.errorText) || terminalEvents != 0 {
				t.Fatalf("stream error = %v, terminal events = %d", err, terminalEvents)
			}
		})
	}
}

func TestRunRejectsUnclassifiedTerminalResponse(t *testing.T) {
	for _, test := range []struct{ reason, wantError string }{
		{"refusal", `finish reason "refusal"`},
		{"", "did not report a finish reason"},
	} {
		engine, s := newTestEngine(t, testBinding(providerapi.CompletionResponse{Content: "blocked", FinishReason: test.reason}))
		answer, err := engine.Run(t.Context(), s.ID, "start", RunOptions{})
		if err == nil || !strings.Contains(err.Error(), test.wantError) || answer != "blocked" {
			t.Fatalf("Run = %q, %v, want reason %q", answer, err, test.wantError)
		}
	}
}

func TestRunSavesDuplicateBatchTextAndUsageBeforeReturningError(t *testing.T) {
	usage := providerapi.Usage{InputTokens: 3, OutputTokens: 2, TotalTokens: 5}
	engine, s := newTestEngine(t, testBinding(providerapi.CompletionResponse{
		Content: "draft", Thinking: "thought", FinishReason: "tool_calls", Outcome: providerapi.CompletionComplete,
		ToolCalls: []providerapi.ToolCall{questionCall("duplicate"), questionCall("duplicate")},
		Usage:     usage, Replay: &providerapi.Replay{Data: json.RawMessage(`[]`)},
	}))
	assistantEnds := 0
	answer, err := engine.Run(t.Context(), s.ID, "start", RunOptions{Emit: func(event Event) {
		switch event.Type {
		case "tool_start":
			t.Errorf("unexpected tool dispatch: %+v", event)
		case "assistant_end":
			assistantEnds++
			records := sessionRecords(t, engine, s.ID)
			if len(records) != 2 || records[1].Usage != usage {
				t.Fatalf("assistant_end preceded save: %+v", records)
			}
		}
	}})
	if err == nil || !strings.Contains(err.Error(), "duplicate tool call IDs") || answer != "draft" || assistantEnds != 1 {
		t.Fatalf("Run = %q, %v, assistant_end = %d", answer, err, assistantEnds)
	}
	got := sessionRecords(t, engine, s.ID)[1].Message
	if got.Role != providerapi.RoleAssistant || got.Content != "draft" || got.Thinking != "thought" || len(got.ToolCalls) != 0 || got.Replay != nil {
		t.Fatalf("unexpected saved assistant: %+v", got)
	}
}

func TestRunDoesNotEmitAssistantEndWithoutSaving(t *testing.T) {
	for _, outcome := range []providerapi.CompletionOutcome{providerapi.CompletionTruncated, providerapi.CompletionUnknown} {
		engine, s := newTestEngine(t, testBinding(providerapi.CompletionResponse{Outcome: outcome, FinishReason: "length"}))
		_, err := engine.Run(t.Context(), s.ID, "start", RunOptions{Emit: func(event Event) {
			if event.Type == "assistant_end" {
				t.Error("assistant_end emitted for an unsaved response")
			}
		}})
		if records := sessionRecords(t, engine, s.ID); err == nil || len(records) != 1 {
			t.Fatalf("Run error = %v, records = %+v", err, records)
		}
	}
}

func TestEmptyNativeAssistantAllowsNextRequest(t *testing.T) {
	const anthropicBody = `{"stop_reason":"end_turn","content":[],"usage":{"input_tokens":3,"output_tokens":2}}`
	const anthropicStream = `data: {"type":"message_start","message":{"usage":{"input_tokens":3}}}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}

data: {"type":"message_stop"}

`
	const geminiBody = `{"candidates":[{"finishReason":"STOP","content":{"parts":[]}}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`
	for _, test := range []struct{ protocol, body, stream string }{
		{providerconfig.ProtocolAnthropicMessages, anthropicBody, anthropicStream},
		{providerconfig.ProtocolGeminiGenerate, geminiBody, "data: " + geminiBody + "\n\n"},
	} {
		t.Run(test.protocol, func(t *testing.T) {
			b := fixtureBinding(t, test.protocol, test.body, test.stream)
			for _, response := range fixtureResponses(t, b) {
				if response.Outcome != providerapi.CompletionComplete || response.Content != "" || response.Thinking != "" || response.Replay != nil {
					t.Fatalf("empty response = %+v", response)
				}
			}
			engine, s := newTestEngine(t, b)
			for _, input := range []string{"start", "next request"} {
				if answer, err := engine.Run(t.Context(), s.ID, input, RunOptions{}); err != nil || answer != "" {
					t.Fatalf("Run %q = %q, %v", input, answer, err)
				}
			}
			records := sessionRecords(t, engine, s.ID)
			if len(records) != 4 || records[1].Usage.TotalTokens != 5 || records[3].Usage.TotalTokens != 5 || records[1].Message.Replay != nil || records[3].Message.Replay != nil {
				t.Fatalf("empty replies were not stored with usage: %+v", records)
			}
		})
	}
}

func TestPersistedEmptyNativeReplayAllowsNextRequest(t *testing.T) {
	const legacyEmptyText = `[{"type":"text","text":""}]`
	const anthropicBody = `{"stop_reason":"end_turn","content":[{"type":"text","text":"continued"}]}`
	const anthropicStream = `data: {"type":"message_start","message":{}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"continued"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}

data: {"type":"message_stop"}

`
	const geminiBody = `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"continued"}]}}]}`
	for _, test := range []struct{ protocol, adapter, body, stream string }{
		{providerconfig.ProtocolAnthropicMessages, "anthropic", anthropicBody, anthropicStream},
		{providerconfig.ProtocolGeminiGenerate, "gemini", geminiBody, "data: " + geminiBody + "\n\n"},
	} {
		t.Run(test.adapter, func(t *testing.T) {
			const keptText = "assistant text from legacy record"
			reply := fixtureHandler(test.body, test.stream)
			b := httpTestBinding(t, test.protocol, func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					http.Error(w, "could not read request", http.StatusBadRequest)
					return
				}
				wire := string(body)
				if strings.Contains(wire, "check fallback") && !strings.Contains(wire, keptText) {
					t.Error("empty native replay hid the stored assistant text")
				}
				r.Body = io.NopCloser(strings.NewReader(wire))
				reply(w, r)
			})
			engine, s := newTestEngine(t, b)
			appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "start"})
			legacyData := []string{`[]`, `null`, `{ }`, `[null,{ },[]]`}
			if test.adapter == "anthropic" {
				legacyData = append(legacyData, legacyEmptyText)
			}
			for _, raw := range legacyData {
				appendTestMessage(t, engine, s.ID, providerapi.Message{
					Role: providerapi.RoleAssistant,
					Replay: &providerapi.Replay{
						Provider: "test/" + test.adapter, Model: b.config.ModelID, Data: json.RawMessage(raw),
					},
				})
			}
			records := sessionRecords(t, engine, s.ID)
			if len(records) != 1+len(legacyData) || records[1].Message.Replay == nil || records[2].Message.Replay == nil {
				t.Fatalf("legacy empty replays were not persisted: %+v", records)
			}
			if test.adapter == "anthropic" {
				replay := records[len(records)-1].Message.Replay
				if replay == nil || string(replay.Data) != legacyEmptyText {
					t.Fatalf("legacy Anthropic message was not persisted: %+v", replay)
				}
			}
			catalog, _ := engine.Skills(s.Workspace)
			system := systemMessages(s, catalog, 0, "", providerconfig.EffectPermissions(engine.Config, engine.mcp))
			messages, historyStart := appendHistory(system, s, records, b.config)
			if historyStart != 2 || len(messages) != 3 || messages[2].Role != providerapi.RoleUser {
				t.Fatalf("request view includes empty assistant history: %+v", messages)
			}
			request := providerapi.CompletionRequest{
				Model: b.config.ModelID,
				Messages: []providerapi.Message{
					{Role: providerapi.RoleUser, Content: "check fallback"},
					{Role: providerapi.RoleAssistant, Content: keptText, Replay: records[1].Message.Replay},
					{Role: providerapi.RoleUser, Content: "continue"},
				},
			}
			if _, err := b.provider.Complete(t.Context(), request); err != nil {
				t.Fatal(err)
			}
			if answer, err := engine.Run(t.Context(), s.ID, "next request", RunOptions{}); err != nil || answer != "continued" {
				t.Fatalf("Run with legacy empty replays = %q, %v", answer, err)
			}
			if test.adapter == "anthropic" {
				const response = `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"switched"}]}]}`
				stream := "data: " + `{"type":"response.completed","response":` + response + "}\n\n"
				other := fixtureBinding(t, providerconfig.ProtocolOpenAIResponses, response, stream)
				other.config.ModelID = "responses"
				engine.providers["test/responses"] = other
				if err := engine.SetModel(t.Context(), s, "test/responses"); err != nil {
					t.Fatal(err)
				}
				if answer, err := engine.Run(t.Context(), s.ID, "after switching model", RunOptions{}); err != nil || answer != "switched" {
					t.Fatalf("Run after switching from Anthropic to Responses = %q, %v", answer, err)
				}
			}
		})
	}
}

type testCompletionProvider struct {
	response       providerapi.CompletionResponse
	beforeComplete func()
}

func (p testCompletionProvider) Complete(context.Context, providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
	if p.beforeComplete != nil {
		p.beforeComplete()
	}
	return p.response, nil
}

func (p testCompletionProvider) Stream(_ context.Context, _ providerapi.CompletionRequest, handler providerapi.StreamHandler) error {
	return providerapi.EmitResponse(p.response, handler)
}

func testBinding(response providerapi.CompletionResponse) binding {
	return binding{
		provider: testCompletionProvider{response: response},
		config:   providerconfig.Resolved{ModelID: "model", ContextWindow: 65536, MaxTokens: 4096},
	}
}

func newTestEngine(t *testing.T, b binding) (*Engine, session.Session) {
	t.Helper()
	dir := t.TempDir()
	store, err := session.Open(filepath.Join(dir, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	return newTestEngineWithStore(t, b, dir, store)
}

func newTestEngineWithStore(t *testing.T, b binding, dir string, store *session.Store) (*Engine, session.Session) {
	t.Helper()
	engine := makeTestEngine(t, b, dir, store)
	t.Cleanup(func() {
		if err := engine.Close(); err != nil {
			t.Error(err)
		}
	})
	s, err := engine.NewSession(t.Context(), session.Agent, "")
	if err != nil {
		t.Fatal(err)
	}
	return engine, s
}

func makeTestEngine(t *testing.T, b binding, dir string, store *session.Store) *Engine {
	t.Helper()
	b.config.SelectionRef = "test/model"
	life, cancel := context.WithCancel(t.Context())
	off := false
	disabled := &providerconfig.ChatFeatureConfig{Enabled: &off}
	return &Engine{
		life: life, cancel: cancel, store: store, appendResult: store.AppendWithLease,
		ConfigDir: dir, Workspace: dir, Main: "test/model",
		providers:  map[string]binding{"test/model": b},
		mcpClients: map[string]*mcpConnection{},
		Config: providerconfig.ChatConfig{
			MaxIterations: 2, Compaction: disabled, Skills: disabled, Task: &providerconfig.ChatTaskConfig{Enabled: &off},
			Web: &providerconfig.ChatWebConfig{Enabled: &off},
		},
	}
}

func appendTestMessage(t *testing.T, engine *Engine, id string, message providerapi.Message) int64 {
	t.Helper()
	token, release, err := engine.acquireSession(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	recordID, err := engine.store.AppendWithLease(t.Context(), id, token, message, providerapi.Usage{})
	if err != nil {
		t.Fatal(err)
	}
	return recordID
}

func setTestSummary(t *testing.T, engine *Engine, id, summary string, through int64) {
	t.Helper()
	token, release, err := engine.acquireSession(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := engine.store.SetSummaryWithLease(t.Context(), id, token, summary, through, nil); err != nil {
		t.Fatal(err)
	}
}

func sessionRecords(t *testing.T, engine *Engine, id string) []session.Record {
	t.Helper()
	records, err := engine.SessionRecords(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return records
}

func questionCall(id string) providerapi.ToolCall {
	return providerapi.ToolCall{ID: id, Name: "ask_user", Arguments: questionArgs}
}

func failToolResultSave(engine *Engine, callID string) func() {
	appendResult := engine.appendResult
	engine.appendResult = func(ctx context.Context, id, token string, message providerapi.Message, usage providerapi.Usage) (int64, error) {
		if message.ToolCallID == callID {
			return 0, errors.New("test result save failure")
		}
		return appendResult(ctx, id, token, message, usage)
	}
	return func() { engine.appendResult = appendResult }
}

func toolResultBody(t *testing.T, message providerapi.Message) map[string]string {
	t.Helper()
	var body map[string]string
	if err := json.Unmarshal([]byte(message.Content), &body); err != nil {
		t.Fatalf("invalid tool result %q: %v", message.Content, err)
	}
	return body
}

func assertUnknownToolResult(t *testing.T, message providerapi.Message, call providerapi.ToolCall) {
	t.Helper()
	body := toolResultBody(t, message)
	if message.Role != providerapi.RoleTool || message.ToolCallID != call.ID ||
		body["status"] != "outcome_unknown" || body["error"] != "orphan_tool_call" || body["tool"] != call.Name ||
		!strings.Contains(body["hint"], "external side effects are unknown") || !strings.Contains(body["hint"], "Verify actual state before retrying") {
		t.Fatalf("unexpected recovered result: %+v", message)
	}
}
