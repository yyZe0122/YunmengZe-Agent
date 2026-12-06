package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestDirectAskKeepsChildIDsChoiceAnswersAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
			if req.Messages[len(req.Messages)-1].Role != providerapi.RoleUser {
				return errors.New("parent inferred again after the direct Ask was cancelled")
			}
			return respond(h, "",
				providerapi.ToolCall{ID: "left", Name: "task", Arguments: `{"prompt":"left","independent":true}`},
				providerapi.ToolCall{ID: "right", Name: "task", Arguments: `{"prompt":"right","independent":true}`})
		}}
		e, root := newMemoryTestEngine(t, runBinding(parent))
		defer e.Close()
		e.Config.MaxIterations = 8
		replies := make(chan string, 2)
		enableChildModel(e, runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
			last := req.Messages[len(req.Messages)-1]
			if last.Role == providerapi.RoleUser {
				args := fmt.Sprintf(`{"question":%q,"options":["label; with separator","second"],"multiple":%t}`, last.Content, last.Content == "left")
				return respond(h, "", providerapi.ToolCall{ID: "ask", Name: "ask_user", Arguments: args})
			}
			replies <- last.Content
			return respond(h, "child complete")
		}})
		type directQuestion struct {
			Question
			reply chan string
		}
		queued := make(chan directQuestion, 2)
		cancelled := make(chan string, 1)
		done := make(chan error, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			_, err := e.Run(ctx, root.ID, "start", RunOptions{Ask: func(ctx context.Context, q Question) (string, error) {
				reply := make(chan string, 1)
				queued <- directQuestion{q, reply}
				select {
				case answer := <-reply:
					return answer, nil
				case <-ctx.Done():
					cancelled <- q.TaskID
					return "", ctx.Err()
				}
			}})
			done <- err
		}()
		next := func() directQuestion {
			t.Helper()
			select {
			case q := <-queued:
				return q
			case err := <-done:
				t.Fatalf("direct run returned before both questions reached Ask: %v", err)
				return directQuestion{}
			}
		}
		a, b := next(), next()
		if a.TaskID == "" || b.TaskID == "" || a.TaskID == b.TaskID || a.TaskID == root.ID || b.TaskID == root.ID {
			t.Fatalf("direct Ask lost the display IDs: %v and %v", a.Question, b.Question)
		}
		if b.Multiple {
			a, b = b, a
		}
		if !a.Multiple || b.Multiple || a.Question.Question != "left" || b.Question.Question != "right" ||
			!slices.Equal(a.Options, []string{"label; with separator", "second"}) {
			t.Fatalf("direct Ask lost the choice payload: %+v and %+v", a.Question, b.Question)
		}
		const chosen = "label; with separator; second"
		a.reply <- chosen
		if got := <-replies; got != chosen {
			t.Fatalf("direct tool result = %q", got)
		}
		cancel()
		if got := <-cancelled; got != b.TaskID {
			t.Fatalf("direct cancellation closed question on %s, want %s", got, b.TaskID)
		}
		if err := <-done; !errors.Is(err, context.Canceled) || len(replies) != 0 {
			t.Fatalf("direct cancellation = %v with %d late replies", err, len(replies))
		}
	})
}
