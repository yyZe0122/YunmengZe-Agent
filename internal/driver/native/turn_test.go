package native_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/native"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestNewTurnRunnerRequiresEngine(t *testing.T) {
	if runner, err := native.NewTurnRunner(nil); runner != nil || err == nil {
		t.Fatalf("NewTurnRunner(nil) = %v, %v", runner, err)
	}
}

func TestRunTurnPreservesEventsAndPlan(t *testing.T) {
	const input = "  inspect the workspace  "
	const usage = `"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10,"prompt_tokens_details":{"cached_tokens":2}}`
	const eventUsage = `"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":10,"cache_read_tokens":2,"cost":{"currency":"","micros":0}}`
	// Keep the child tool batch larger than the compaction tail budget.
	childText := strings.Repeat("x", 10000)
	var calls atomic.Int32
	engine, runner, saved := openTurn(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model    string
			Stream   bool
			Messages []providerapi.Message
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		step := calls.Add(1)
		if request.Model != "saved" || request.Stream != (step != 4) {
			t.Errorf("request %d: model = %q, stream = %t", step, request.Model, request.Stream)
		}
		switch step {
		case 1:
			if len(request.Messages) == 0 || request.Messages[len(request.Messages)-1].Content != input {
				t.Error("provider did not receive the original input")
			}
			writeChatStream(w, `{"index":0,"delta":{"content":"root starts","tool_calls":[{"index":0,"id":"child","function":{"name":"task","arguments":"{\"prompt\":\"inspect\"}"}}]},"finish_reason":"tool_calls"}`, usage)
		case 2:
			writeChatStream(w, fmt.Sprintf(`{"index":0,"delta":{"content":%q,"tool_calls":[{"index":0,"id":"write","function":{"name":"write","arguments":"{\"path\":\"denied.txt\",\"content\":\"denied\"}"}}]},"finish_reason":"tool_calls"}`, childText), usage)
		case 3:
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"context length exceeded"}}`)
		case 4:
			fmt.Fprint(w, `{"choices":[{"index":0,"message":{"content":"child summary"},"finish_reason":"stop"}],`+usage+`}`)
		case 5:
			writeChatStream(w, `{"index":0,"delta":{"content":"child finished"},"finish_reason":"stop"}`, usage)
		case 6:
			writeChatStream(w, `{"index":0,"delta":{"content":"root finished"},"finish_reason":"stop"}`, usage)
		default:
			t.Errorf("unexpected provider call %d", step)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	var events []driver.Event
	req := driver.TurnRequest{SessionID: saved.ID, Input: input}
	text, err := runner.RunTurn(t.Context(), req, driver.TurnOptions{Emit: func(event driver.Event) {
		events = append(events, event)
	}})
	if err != nil || text != "root finished" || calls.Load() != 6 {
		t.Fatalf("RunTurn = %q, %v, provider calls = %d", text, err, calls.Load())
	}
	want := []string{
		`{"type":"delta","text":"root starts"}`,
		`{"type":"usage",` + eventUsage + `}`,
		`{"type":"assistant_end"}`,
		`{"type":"tool_start","text":"{\"prompt\":\"inspect\"}","tool":"task"}`,
		`{"task_id":"$child","type":"task_start","text":"general"}`,
		fmt.Sprintf(`{"task_id":"$child","type":"delta","text":%q}`, childText),
		`{"task_id":"$child","type":"usage",` + eventUsage + `}`,
		`{"task_id":"$child","type":"assistant_end"}`,
		`{"task_id":"$child","type":"tool_start","text":"{\"path\":\"denied.txt\",\"content\":\"denied\"}","tool":"write"}`,
		`{"task_id":"$child","type":"tool_end","text":"{\"error\":\"write is unavailable in plan mode\"}","tool":"write"}`,
		`{"task_id":"$child","purpose":"compact","type":"usage",` + eventUsage + `}`,
		`{"task_id":"$child","type":"delta","text":"child finished"}`,
		`{"task_id":"$child","type":"usage",` + eventUsage + `}`,
		`{"task_id":"$child","type":"assistant_end"}`,
		`{"task_id":"$child","type":"task_end","text":"completed"}`,
		`{"type":"tool_end","text":"{\"result\":\"child finished\",\"task_id\":\"$child\"}","tool":"task"}`,
		`{"type":"delta","text":"root finished"}`,
		`{"type":"usage",` + eventUsage + `}`,
		`{"type":"assistant_end"}`,
	}
	if len(events) != len(want) {
		t.Fatalf("received %d events, want %d", len(events), len(want))
	}
	childID := events[4].TaskID
	child, err := engine.GetSession(t.Context(), childID)
	if err != nil || child.ParentID != saved.ID || child.Mode != session.Plan || child.Model != saved.Model {
		t.Fatalf("child session = %+v, %v", child, err)
	}
	for i, event := range events {
		got, err := json.Marshal(event)
		expected := strings.ReplaceAll(want[i], "$child", childID)
		if err != nil || string(got) != expected {
			t.Fatalf("event %d = %.300s, %v, want %.300s", i, got, err, expected)
		}
	}
	if _, err := os.Stat(filepath.Join(saved.Workspace, "denied.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plan write reached the filesystem: %v", err)
	}
}

func TestRunTurnReturnsEngineErrors(t *testing.T) {
	var calls atomic.Int32
	engine, runner, saved := openTurn(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":{"message":"fixture rejected input"}}`)
	})
	ctx := t.Context()
	stop := errors.New("caller canceled the turn")
	canceled, cancel := context.WithCancelCause(ctx)
	cancel(stop)
	options := driver.TurnOptions{Emit: func(event driver.Event) { t.Errorf("unexpected event: %+v", event) }}
	if text, err := runner.RunTurn(canceled, driver.TurnRequest{SessionID: saved.ID, Input: "canceled input"}, options); text != "" || err != stop {
		t.Fatalf("canceled turn = %q, %v", text, err)
	}
	if text, err := runner.RunTurn(ctx, driver.TurnRequest{SessionID: saved.ID, Input: " \t\n"}, options); text != "" || err == nil || err.Error() != "message is required" {
		t.Fatalf("blank turn = %q, %v", text, err)
	}
	if count := calls.Load(); count != 0 {
		t.Fatalf("canceled or blank turn reached the provider %d times", count)
	}
	req := driver.TurnRequest{SessionID: saved.ID, Input: "rejected input"}
	text, err := runner.RunTurn(ctx, req, options)
	var providerErr *providerapi.ProviderError
	if text != "" || !errors.As(err, &providerErr) || providerErr.StatusCode != http.StatusBadRequest || !strings.Contains(err.Error(), "fixture rejected input") {
		t.Fatalf("provider failure = %q, %v", text, err)
	}
	if count := calls.Load(); count != 1 {
		t.Fatalf("provider failure made %d requests, want 1", count)
	}
	records, err := engine.SessionRecords(ctx, saved.ID)
	if err != nil || len(records) != 1 || records[0].Message.Role != providerapi.RoleUser || records[0].Message.Content != req.Input {
		t.Fatalf("session records = %+v, %v", records, err)
	}
}

func openTurn(t *testing.T, handler http.HandlerFunc) (*agent.Engine, driver.TurnRunner, session.Session) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	home := t.TempDir()
	config := fmt.Sprintf(`{"model":"test/default","provider":{"test":{"options":{"baseURL":%q},"models":{"default":{},"saved":{"contextWindow":8192,"maxTokens":512}}}},"chat":{"web":{"enabled":false},"skills":{"enabled":false}}}`, server.URL+"/v1")
	if err := os.WriteFile(filepath.Join(home, "agent.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	engine, err := agent.Open(t.Context(), home, t.TempDir(), agent.OpenOptions{Ephemeral: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.Close(); err != nil {
			t.Error(err)
		}
	})
	saved, err := engine.NewSession(t.Context(), session.Plan, "test/saved")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := native.NewTurnRunner(engine)
	if err != nil {
		t.Fatal(err)
	}
	return engine, runner, saved
}

func writeChatStream(w http.ResponseWriter, choice, usage string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"choices\":[%s],%s}\n\ndata: [DONE]\n\n", choice, usage)
}
