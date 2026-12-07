package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func codexRootCall(t *testing.T, c *Core, run localipc.StartTurnResult) *scheduledCall {
	t.Helper()
	tree := c.tree(run.TreeID)
	defer c.releaseTree(tree)
	lease := tree.lease.Load()
	if lease == nil || lease.id != run.RunID {
		t.Fatal("expected a live Codex invocation")
	}
	return lease.root
}

func TestCodexApprovalYieldsAndWaitsForSlotWithClocks(t *testing.T) {
	install := newCodexInstall(t)
	for _, mode := range []string{"resume", "deadline", "revoked", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			behavior := "approval-hold"
			if mode == "revoked" {
				behavior = "approval-revoked"
			}
			f := install.scenario(t, behavior, `,"chat":{"max_duration":"2200ms","task":{"max_concurrency":1}}`)
			other := install.scenario(t, "hold", "")
			other.config, other.log = f.config, f.log
			other.setBehavior(t, "hold")
			c, l := f.core(t, f.log, allowFixturePolicy)
			other.host = c
			params := f.params()
			if mode == "deadline" {
				params.TimeoutMS = new(1600)
			}
			a := f.start(t, c, params)
			p := awaitCodexInteraction(t, c, a, localipc.ApprovalKind, "")
			aCall := codexRootCall(t, c, a)
			c.mu.Lock()
			frozen, paused := aCall.remainingDuration(time.Now()), aCall.pausedForHuman
			c.mu.Unlock()
			if !paused || frozen <= 0 {
				t.Fatalf("pending approval did not stop A's effective clock: %v, %v", paused, frozen)
			}
			bParams := other.params()
			bParams.Model = new("alt/vendor/model")
			b := other.start(t, c, bParams)
			other.awaitMethod(t, "turn/start")
			bCall := codexRootCall(t, c, b)
			peer := versionedPeer(t, l, 4, localipc.HumanInteractions)
			method, payload := answerParams(p, "allow")
			resultWire[localipc.Empty](t, callWire(t, peer, "release-a", method, payload), "release-a")
			if view := taskTreeView(t, c, a.TreeID); view.TreeState[0].State != queued || len(view.Pending) != 0 {
				t.Fatalf("answer did not enter the slot queue: %+v", view)
			}
			c.mu.Lock()
			aRemaining, bRemaining := aCall.remainingDuration(time.Now()), bCall.remainingDuration(time.Now())
			c.mu.Unlock()
			time.Sleep(125 * time.Millisecond)
			c.mu.Lock()
			laterA, laterB := aCall.remainingDuration(time.Now()), bCall.remainingDuration(time.Now())
			c.mu.Unlock()
			if aRemaining != frozen || laterA != frozen || laterB >= bRemaining || len(codexReplies(t, f)) != 0 {
				t.Fatalf("slot or duration invariant: A=%v/%v/%v B=%v/%v trace=%v", frozen, aRemaining, laterA, bRemaining, laterB, f.methods(t))
			}
			state, cancels := cancelled, 1
			switch mode {
			case "resume":
				if finish := other.finish(t, b, failed); !strings.Contains(finish.Error, "task_budget_exceeded") {
					t.Fatalf("B's effective clock did not expire: %+v", finish)
				}
				state, cancels = completed, 0
			case "revoked":
				f.write(t, ".trigger-backend", "go")
				state = failed
			case "cancel":
				if err := c.CancelRun(localipc.RunParams(a)); err != nil {
					t.Fatal(err)
				}
			}
			finish := f.finish(t, a, state)
			if mode == "deadline" && !strings.Contains(finish.Error, "deadline exceeded") ||
				mode == "revoked" && !strings.Contains(finish.Error, "withdrew a pending server request") {
				t.Fatalf("wrong queued terminal reason: %+v", finish)
			}
			if mode != "resume" {
				if err := c.CancelRun(localipc.RunParams(b)); err != nil {
					t.Fatal(err)
				}
				other.finish(t, b, cancelled)
			}
			replies := codexReplies(t, f)
			if state == completed && (len(replies) != 1 || replies[0].Text != `{"decision":"accept"}`) ||
				state != completed && (len(replies) != 0 || slices.Contains(f.methods(t), "effect")) {
				t.Fatalf("queued approval delivered at the wrong time: %+v", replies)
			}
			assertCodexLedger(t, f, a, 1, 1, cancels)
		})
	}
}

func TestCodexWaitingApprovalCancellationAndBackendFailure(t *testing.T) {
	install := newCodexInstall(t)
	for _, tc := range []struct {
		name, behavior, state, detail string
		descendants                   bool
	}{
		{"cancel", "approval-hold", cancelled, "context canceled", false},
		{"deadline", "approval-hold", cancelled, "deadline exceeded", false},
		{"close", "approval-hold", cancelled, "context canceled", false},
		{"revoke", "approval-revoked", failed, "withdrew a pending server request", false},
		{"completed", "approval-premature", failed, "unresolved server request", false},
		{"crash", "approval-crash", failed, "unexpected EOF or exit", false},
		{"EOF", "approval-eof", failed, "unexpected EOF", false},
		{"descendants keep pipes", "approval-crash", failed, "unexpected EOF or exit", true},
		{"protocol error", "approval-protocol-error", failed, "invalid Codex RPC message", false},
		{"file target drift", "approval-file-drift", failed, "changed its approval targets", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := install.scenario(t, tc.behavior, "")
			var listener net.Listener
			if tc.descendants {
				var err error
				listener, err = net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				f.setup.Child = listener.Addr().String()
				f.setBehavior(t, tc.behavior)
			}
			c, _ := f.core(t, f.log, allowFixturePolicy)
			params := f.params()
			if tc.name == "deadline" {
				params.TimeoutMS = new(1300)
			}
			run := f.start(t, c, params)
			var children []net.Conn
			if listener != nil {
				for range 2 {
					child := acceptCodexDescendant(t, listener)
					defer child.Close()
					children = append(children, child)
				}
			}
			p := awaitCodexInteraction(t, c, run, localipc.ApprovalKind, "")
			call := codexRootCall(t, c, run)
			switch tc.name {
			case "cancel":
				if err := c.CancelRun(localipc.RunParams(run)); err != nil {
					t.Fatal(err)
				}
			case "close":
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
			case "deadline":
			default:
				f.write(t, ".trigger-backend", "go")
			}
			finish := f.finish(t, run, tc.state)
			var cause driver.Cancellation
			cutoff, _ := call.cleanup.Deadline()
			if !errors.As(context.Cause(call.ctx), &cause) || !cutoff.Equal(cause.At.Add(closeGrace)) ||
				time.Now().After(cutoff.Add(300*time.Millisecond)) || !strings.Contains(finish.Error, tc.detail) {
				t.Fatalf("cutoff=%v cancellation=%v finish=%+v", cutoff, cause, finish)
			}
			if tc.name != "close" {
				requireCode(t, answerFixture(c, p, "allow"), errInteractionNotPending)
			}
			if len(codexReplies(t, f)) != 0 || slices.Contains(f.methods(t), "effect") ||
				countMethod(f.methods(t), "turn/interrupt") > 1 {
				t.Fatalf("closed interaction escaped or was interrupted twice: %v", f.methods(t))
			}
			for _, child := range children {
				if _, err := io.ReadAll(child); errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("a descendant retained its connection: %v", err)
				}
			}
			assertCodexLedger(t, f, run, 1, 0, 1)
		})
	}
}

func TestCodexCancelsInteractionAppendWhileReading(t *testing.T) {
	install := newCodexInstall(t)
	for _, test := range []struct{ name, behavior, state, detail string }{
		{"revoked", "approval-revoked", failed, "withdrew a pending server request"},
		{"crashed", "approval-crash", failed, "unexpected EOF or exit"},
		{"cancel run", "approval-hold", cancelled, "context canceled"},
		{"deadline", "approval-hold", cancelled, "deadline exceeded"},
		{"close", "approval-hold", cancelled, "context canceled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := install.scenario(t, test.behavior, "")
			enter := make(chan struct{})
			log := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, seq int64, kind string, payload json.RawMessage) (session.TreeEvent, error) {
				if kind == interactionRequested {
					close(enter)
					<-ctx.Done()
					return session.TreeEvent{}, ctx.Err()
				}
				return f.log.AppendEvent(ctx, id, seq, kind, payload)
			}}
			c, _ := f.core(t, log, allowFixturePolicy)
			params := f.params()
			if test.name == "deadline" {
				params.TimeoutMS = new(1500)
			}
			run := f.start(t, c, params)
			select {
			case <-enter:
			case <-time.After(5 * time.Second):
				t.Fatal("did not enter the interaction append")
			}
			switch test.name {
			case "cancel run":
				if err := c.CancelRun(localipc.RunParams(run)); err != nil {
					t.Fatal(err)
				}
			case "close":
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
			case "deadline":
			default:
				f.write(t, ".trigger-backend", "go")
			}
			if finish := f.finish(t, run, test.state); !strings.Contains(finish.Error, test.detail) {
				t.Fatalf("blocked interaction append finished as %+v", finish)
			}
			assertCodexLedger(t, f, run, 0, 0, 1)
			if len(codexReplies(t, f)) != 0 {
				t.Fatal("native response escaped a canceled ledger append")
			}
		})
	}
}

func answerCodexLargeQuestion(t *testing.T, c *Core, run localipc.StartTurnResult) {
	t.Helper()
	answer := strings.Repeat("\x01", 8<<10)
	previous := ""
	for range 3 {
		p := awaitCodexInteraction(t, c, run, localipc.QuestionKind, previous)
		if err := answerFixture(c, p, answer); err != nil {
			t.Fatal(err)
		}
		previous = p.ID
	}
}

func TestCodexResponseWriteIsReclaimedWithoutRetry(t *testing.T) {
	install := newCodexInstall(t)
	for _, test := range []struct{ name, behavior, state, detail string }{
		{"cancel run", "blocked-response", cancelled, "context canceled"},
		{"close", "blocked-response", cancelled, "context canceled"},
		{"deadline", "blocked-response", cancelled, "deadline exceeded"},
		{"completed", "completed-during-write", failed, "before its server response was written"},
		{"revoked", "revoked-during-write", failed, "withdrew a pending server request"},
		{"crash", "crash-during-write", failed, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := install.scenario(t, test.behavior, "")
			c, _ := f.core(t, f.log, allowFixturePolicy)
			params := f.params()
			if test.name == "deadline" {
				params.TimeoutMS = new(1650)
			}
			run := f.start(t, c, params)
			answerCodexLargeQuestion(t, c, run)
			f.awaitMethod(t, "server-reply-prefix")
			switch test.name {
			case "cancel run":
				if err := c.CancelRun(localipc.RunParams(run)); err != nil {
					t.Fatal(err)
				}
			case "close":
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
			}
			finish := f.finish(t, run, test.state)
			if !strings.Contains(finish.Error, test.detail) ||
				(!strings.Contains(finish.Error, "write outcome is unknown") && !strings.Contains(finish.Error, "response write failed")) ||
				countMethod(f.methods(t), "server-reply-prefix") != 1 || len(codexReplies(t, f)) != 0 ||
				slices.Contains(f.methods(t), "effect") || countMethod(f.methods(t), "turn/interrupt") > 1 {
				t.Fatalf("unexpected write result: %+v, trace %v", finish, f.methods(t))
			}
			assertCodexLedger(t, f, run, 3, 3, 1)
		})
	}
}

func TestCodexFullReplyAfterOverlapPreservesFirstFailure(t *testing.T) {
	install := newCodexInstall(t)
	for _, test := range []struct{ behavior, state, reason string }{
		{"full-response", completed, ""},
		{"completed-then-drained", failed, "Codex completed the turn before its server response was written"},
		{"revoked-then-drained", failed, "Codex withdrew a pending server request"},
	} {
		t.Run(test.behavior, func(t *testing.T) {
			f := install.scenario(t, test.behavior, "")
			c, _ := f.core(t, f.log, allowFixturePolicy)
			run := f.start(t, c, f.params())
			call := codexRootCall(t, c, run)
			answerCodexLargeQuestion(t, c, run)
			finish := f.finish(t, run, test.state)
			var completedAt time.Time
			for _, entry := range f.trace(t) {
				if entry.Method == "completed-after-full-reply" {
					var err error
					completedAt, err = time.Parse(time.RFC3339Nano, entry.Text)
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			replies := codexReplies(t, f)
			if completedAt.IsZero() || len(replies) != 1 || replies[0].ID != `"qs"` ||
				!strings.HasPrefix(replies[0].Text, `{"answers":`) || countMethod(f.methods(t), "server-reply-prefix") != 1 {
				t.Fatalf("fixture did not read one complete reply and send completion: %v", f.methods(t))
			}
			if finish.Error != test.reason {
				t.Fatalf("wrong terminal reason after a complete write: %+v", finish)
			}
			cancels := 0
			if test.state == failed {
				cancels = 1
				var cause driver.Cancellation
				cutoff, _ := call.cleanup.Deadline()
				if !errors.As(context.Cause(call.ctx), &cause) || cause.Cause.Error() != test.reason ||
					cause.At.After(completedAt) || !cutoff.Equal(cause.At.Add(closeGrace)) {
					t.Fatalf("first overlap did not set the shared cutoff: %v, cutoff %v, follow-up %v", cause, cutoff, completedAt)
				}
			}
			assertCodexLedger(t, f, run, 3, 3, cancels)
		})
	}
}

func TestCodexUnsupportedRequestWaitsForActiveReplyWrite(t *testing.T) {
	f := newCodexInstall(t).scenario(t, "unsupported-during-write", "")
	c, _ := f.core(t, f.log, allowFixturePolicy)
	run := f.start(t, c, f.params())
	call := codexRootCall(t, c, run)
	answerCodexLargeQuestion(t, c, run)
	select {
	case <-call.ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the unsupported request did not seal the call")
	}
	f.write(t, ".drain-question-response", "go")
	if finish := f.finish(t, run, failed); finish.Error != "Codex sent an unsupported server request" {
		t.Fatalf("wrong terminal reason for unsupported request: %+v", finish)
	}
	replies := codexReplies(t, f)
	if len(replies) != 2 || replies[0].ID != `"qs"` || !strings.HasPrefix(replies[0].Text, `{"answers":`) ||
		replies[1].ID != `314` || replies[1].Text != `{"code":-32601,"message":"Unsupported server request"}` ||
		countMethod(f.methods(t), "server-reply-prefix") != 1 {
		t.Fatalf("fixture did not receive one question reply followed by its correlated RPC error: %v", f.methods(t))
	}
	assertCodexLedger(t, f, run, 3, 3, 1)
	outputs := codexOutputs(t, readCodexTree(t, f.log, run.TreeID))[run.RunID]
	var sawToolEnd, sawUsage bool
	for _, out := range outputs {
		if out.Event.Type == "tool_end" && out.Event.Tool == "web" && out.Event.Text == "completed" {
			sawToolEnd = true
		}
		if out.Event.Type == "usage" && out.Event.Usage != nil && out.Event.Usage.TotalTokens > 0 {
			sawUsage = true
		}
	}
	if !sawToolEnd || !sawUsage {
		t.Fatalf("buffered notifications before response write were not flushed to tree log: %+v", outputs)
	}
}
