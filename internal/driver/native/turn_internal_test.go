package native

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestRunTurnCallsEngineOnceOnFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":{"message":"fixture rejected input"}}`)
	}))
	t.Cleanup(server.Close)
	home := t.TempDir()
	config := fmt.Sprintf(`{"model":"test/saved","provider":{"test":{"options":{"baseURL":%q}}},"chat":{"web":{"enabled":false},"skills":{"enabled":false}}}`, server.URL+"/v1")
	if err := os.WriteFile(filepath.Join(home, "agent.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	engine, err := agent.Open(ctx, home, t.TempDir(), agent.OpenOptions{Ephemeral: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.Close(); err != nil {
			t.Error(err)
		}
	})
	bound, err := NewTurnRunner(engine)
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("caller canceled the turn")
	canceled, cancel := context.WithCancelCause(ctx)
	cancel(stop)

	for _, test := range []struct {
		name      string
		ctx       context.Context
		input     string
		errorText string
	}{
		{"canceled context", canceled, "canceled input", stop.Error()},
		{"blank input", ctx, " \t\n", "message is required"},
		{"provider error", ctx, "  rejected input  ", "fixture rejected input"},
	} {
		t.Run(test.name, func(t *testing.T) {
			saved, err := engine.NewSession(t.Context(), session.Plan, engine.Main)
			if err != nil {
				t.Fatal(err)
			}
			req := driver.TurnRequest{SessionID: saved.ID, Input: test.input}
			marker := driver.Event{Type: "probe", Text: test.name}
			var got []driver.Event
			emit := func(event driver.Event) { got = append(got, event) }
			runner := bound.(turnRunner)
			engineRun := runner.run
			var calls int
			var engineErr error
			runner.run = func(ctx context.Context, id, input string, opts agent.RunOptions) (string, error) {
				calls++
				if ctx != test.ctx || id != req.SessionID || input != req.Input {
					t.Errorf("Engine.Run received ctx = %v, session ID = %q, input = %q; want original ctx, %q, %q", ctx, id, input, req.SessionID, req.Input)
				}
				opts.Emit(marker)
				if len(got) != 1 || got[0] != marker {
					t.Fatalf("Engine.Run Emit delivered %+v, want exactly %+v", got, marker)
				}
				got = nil
				text, err := engineRun(ctx, id, input, opts)
				engineErr = err
				return text, err
			}
			text, err := runner.RunTurn(test.ctx, req, driver.TurnOptions{Emit: emit})
			if calls != 1 {
				t.Fatalf("Engine.Run called %d times, want 1", calls)
			}
			if len(got) != 0 {
				t.Errorf("failed turn emitted unexpected events: %+v", got)
			}
			if text != "" || err == nil || err != engineErr || !strings.Contains(err.Error(), test.errorText) {
				t.Fatalf("RunTurn = %q, %v; want original Engine.Run error containing %q (got %v from Engine.Run)", text, err, test.errorText, engineErr)
			}
		})
	}
}
