package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

func TestTurnCancelDrainsTailAndKeepsOutcome(t *testing.T) {
	for _, mode := range []string{"cancel-tail", "cancel-race"} {
		t.Run(mode, func(t *testing.T) {
			s := turnScenario(mode)
			s.Updates = []json.RawMessage{
				messageChunk("agent_message_chunk", "before"),
				json.RawMessage(`{"sessionUpdate":"tool_call","toolCallId":"read","kind":"read","status":"in_progress"}`),
			}
			s.Tail = []json.RawMessage{
				json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"read","status":"completed"}`),
				messageChunk("agent_message_chunk", " tail"),
			}
			f := newFixture(t, s)
			h := f.open(t, t.Context())
			work, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			projected := make(chan driver.Event, 8)
			done := runAsync(h, work, turnInput, driver.TurnOptions{Emit: func(e driver.Event) { projected <- e }})
			before := waitForResult(t, projected)
			start := waitForResult(t, projected)
			if before != (driver.Event{Type: "delta", Text: "before"}) || start != (driver.Event{Type: "tool_start", Tool: "read"}) {
				t.Fatalf("before cancel: %+v, %+v", before, start)
			}
			text, err := h.RunTurn(t.Context(), "second prompt", driver.TurnOptions{})
			assertTurnError(t, text, err, errTurnUsed)
			at := time.Now()
			cancel(driver.Cancellation{At: at, Cause: context.Canceled})
			result := waitForResult(t, done)
			requireCancellation(t, result.err, at)
			if result.text != "before tail" || len(projected) != 2 {
				t.Fatalf("cancelled turn = %+v, pending events = %d", result, len(projected))
			}
			tail := []driver.Event{<-projected, <-projected}
			if !slices.Equal(tail, []driver.Event{{Type: "tool_end", Tool: "read"}, {Type: "delta", Text: " tail"}}) {
				t.Fatalf("cancel tail = %+v", tail)
			}
			requireTreeClose(t, h)
			text, err = h.RunTurn(t.Context(), "third prompt", driver.TurnOptions{})
			assertTurnError(t, text, err, errTurnUsed)
			reqs := f.requests(t, "initialize", "session/new", "session/prompt", "session/cancel")
			requireParams(t, reqs[3].Params, map[string]string{"sessionId": opaqueRef})
			f.checkExited(t)
		})
	}
}

func requireCancellation(t *testing.T, err error, at time.Time) {
	t.Helper()
	var signal driver.Cancellation
	if !errors.Is(err, context.Canceled) || !errors.As(err, &signal) || !signal.At.Equal(at) {
		t.Fatalf("turn cancellation = %+v, %v, want timestamp %v", signal, err, at)
	}
}

func TestCancelUnacknowledgedUsesOriginalCancellationTime(t *testing.T) {
	f := newFixture(t, turnScenario("cancel-no-ack"))
	h := f.open(t, t.Context())
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	done := runAsync(h, work, turnInput, driver.TurnOptions{})
	f.waitEvent(t, "recv", "session/prompt")
	at := time.Now().Add(-1500 * time.Millisecond)
	cancel(driver.Cancellation{At: at, Cause: context.Canceled})
	result := waitForResult(t, done)
	requireCancellation(t, result.err, at)
	if elapsed := time.Since(at); elapsed < teardownWait-reclaimReserve-250*time.Millisecond || elapsed > teardownWait+350*time.Millisecond {
		t.Fatalf("reclaimed after %v from original cancellation", elapsed)
	}
	requireTreeClose(t, h)
	f.requests(t, "initialize", "session/new", "session/prompt", "session/cancel")
	f.checkExited(t)
}

type countingStdin struct {
	io.WriteCloser
	writes  atomic.Int32
	frames  atomic.Int32
	cancels atomic.Int32
}

func (w *countingStdin) Write(data []byte) (int, error) {
	w.writes.Add(1)
	n, err := w.WriteCloser.Write(data)
	if n == len(data) && err == nil && bytes.HasSuffix(data, []byte{'\n'}) {
		w.frames.Add(1)
		if bytes.Contains(data, []byte(`"method":"session/cancel"`)) {
			w.cancels.Add(1)
		}
	}
	return n, err
}

type interceptedStdin struct {
	io.WriteCloser
	write func(io.Writer, []byte) (int, error)
}

func (p interceptedStdin) Write(data []byte) (int, error) { return p.write(p.WriteCloser, data) }

func auditStdin(h *Handle) *countingStdin {
	p := h.transport.process
	pipe := &countingStdin{WriteCloser: p.Stdin}
	p.Stdin = pipe
	return pipe
}

func TestCancelDoesNotAppendToPartiallyWrittenPrompt(t *testing.T) {
	f := newFixture(t, turnScenario("partial-stdin"))
	h := f.open(t, t.Context())
	stdin := auditStdin(h)
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	done := runAsync(h, work, strings.Repeat("input ", maxProtocolLine), driver.TurnOptions{})
	f.waitEvent(t, "partial-prompt", "")
	at := time.Now()
	cancel(driver.Cancellation{At: at, Cause: context.Canceled})
	result := waitForResult(t, done)
	requireCancellation(t, result.err, at)
	if writes := stdin.writes.Load(); writes != 1 || time.Since(at) > teardownWait+350*time.Millisecond {
		t.Fatalf("partially written prompt produced %d writes after %v", writes, time.Since(at))
	}
	requireTreeClose(t, h)
	f.requests(t, "initialize", "session/new")
	f.checkExited(t)
}

func TestBlockedEmitDoesNotHoldProtocolOrTreeCleanup(t *testing.T) {
	s := turnScenario("cancel-tail")
	s.Updates = []json.RawMessage{messageChunk("agent_message_chunk", "started"), messageChunk("agent_message_chunk", "queued")}
	s.Tail = []json.RawMessage{messageChunk("agent_message_chunk", "cancel tail")}
	f := newFixture(t, s)
	h := f.open(t, t.Context())
	var deadline atomic.Pointer[time.Time]
	parent := proctree.WithTeardownDeadlineSource(t.Context(), func() time.Time {
		if by := deadline.Load(); by != nil {
			return *by
		}
		return time.Time{}
	})
	work, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	var calls atomic.Int32
	done := runAsync(h, work, turnInput, driver.TurnOptions{Emit: func(event driver.Event) {
		if calls.Add(1) != 1 || event.Text != "started" {
			t.Errorf("unexpected callback after sealing: %+v", event)
			return
		}
		close(entered)
		<-release
	}})
	waitForResult(t, entered)
	at := time.Now()
	by := at.Add(time.Second)
	deadline.Store(&by)
	cancel(driver.Cancellation{At: at, Cause: context.Canceled})
	f.waitEvent(t, "recv", "session/cancel")
	f.checkExited(t)
	result := waitForResult(t, done)
	requireCancellation(t, result.err, at)
	if result.text != "started" || calls.Load() != 1 || time.Now().After(by.Add(350*time.Millisecond)) {
		t.Fatalf("blocked publisher returned %+v after %v with %d callbacks", result, time.Since(at), calls.Load())
	}
	requireTreeClose(t, h)
	f.requests(t, "initialize", "session/new", "session/prompt", "session/cancel")
}

func TestBlockedEmitHonorsTighterDeadlineAfterTreeExit(t *testing.T) {
	for _, source := range []string{"ancestor", "Close"} {
		t.Run(source, func(t *testing.T) {
			s := turnScenario("cancel-exit")
			s.Updates = []json.RawMessage{messageChunk("agent_message_chunk", "started")}
			f := newFixture(t, s)
			h := f.open(t, t.Context())
			var deadline atomic.Pointer[time.Time]
			parent := proctree.WithTeardownDeadlineSource(t.Context(), func() time.Time {
				if by := deadline.Load(); by != nil {
					return *by
				}
				return time.Time{}
			})
			work, cancel := context.WithCancelCause(parent)
			defer cancel(nil)
			entered, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			done := runAsync(h, work, turnInput, driver.TurnOptions{Emit: func(driver.Event) {
				close(entered)
				<-release
			}})
			waitForResult(t, entered)
			at := time.Now()
			cancel(driver.Cancellation{At: at, Cause: context.Canceled})
			waitUntil(t, "managed tree reclaim", func() bool { return h.ReclaimScope() == proctree.Tree })
			f.checkExited(t)
			select {
			case result := <-done:
				t.Fatalf("RunTurn returned before tightening the deadline: %+v", result)
			default:
			}
			cutoff := time.Now().Add(350 * time.Millisecond)
			var closes <-chan error
			if source == "ancestor" {
				deadline.Store(&cutoff)
			} else {
				cleanup, stop := context.WithDeadline(context.Background(), cutoff)
				defer stop()
				closes = closeConcurrently(h, 1, cleanup)
			}
			select {
			case result := <-done:
				requireCancellation(t, result.err, at)
				if result.text != "started" {
					t.Fatalf("cancelled turn text = %q", result.text)
				}
			case <-time.After(time.Until(cutoff.Add(250 * time.Millisecond))):
				t.Fatal("blocked Emit outlived the tightened deadline")
			}
			if closes != nil {
				if err := waitForResult(t, closes); err != nil {
					t.Fatal(err)
				}
			}
			requireTreeClose(t, h)
			f.requests(t, "initialize", "session/new", "session/prompt", "session/cancel")
		})
	}
}

func TestEndTurnBlockedEmitHonorsTighterAncestorDeadlineAndPreservesReadFault(t *testing.T) {
	t.Run("root exit then tightened ancestor deadline", func(t *testing.T) {
		s := turnScenario("exit-after-turn")
		s.Updates = []json.RawMessage{messageChunk("agent_message_chunk", "done")}
		f := newFixture(t, s)
		var deadline atomic.Pointer[time.Time]
		work := proctree.WithTeardownDeadlineSource(t.Context(), func() time.Time {
			if at := deadline.Load(); at != nil {
				return *at
			}
			return time.Time{}
		})
		h := f.open(t, work)
		entered, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		done := runAsync(h, work, turnInput, driver.TurnOptions{Emit: func(driver.Event) {
			close(entered)
			<-release
		}})
		waitForResult(t, entered)
		f.checkExited(t)
		waitUntil(t, "root exit started shared cleanup budget", func() bool { return h.transport.budget.started() })
		cutoff := time.Now().Add(250 * time.Millisecond)
		deadline.Store(&cutoff)
		select {
		case result := <-done:
			if !errors.Is(result.err, errEventTimeout) || result.text != "done" {
				t.Fatalf("RunTurn = %+v, want event timeout with published text", result)
			}
		case <-time.After(time.Until(cutoff.Add(300 * time.Millisecond))):
			t.Fatal("end_turn blocked Emit outlived the tightened ancestor deadline")
		}
		requireTreeClose(t, h)
	})
	t.Run("malformed frame then concurrent Close preserves read failure", func(t *testing.T) {
		s := turnScenario("malformed-after-turn")
		s.Updates = []json.RawMessage{messageChunk("agent_message_chunk", "done")}
		f := newFixture(t, s)
		h := f.open(t, t.Context())
		entered, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		done := runAsync(h, t.Context(), turnInput, driver.TurnOptions{Emit: func(driver.Event) {
			close(entered)
			<-release
		}})
		waitForResult(t, entered)
		f.waitEvent(t, "post-turn-written", "")
		waitForResult(t, h.transport.failed)
		closeDone := closeConcurrently(h, 1, context.Background())
		result := waitForResult(t, done)
		if result.err == nil {
			t.Fatalf("RunTurn succeeded despite Close interrupting blocked Emit: %+v", result)
		}
		if err := waitForResult(t, closeDone); !errors.Is(err, errInvalidFrame) || h.ReclaimScope() != proctree.Tree {
			t.Fatalf("Close = %v, scope = %q, want errInvalidFrame and Tree", err, h.ReclaimScope())
		}
		f.checkExited(t)
	})
}

type cancellationOnCheck struct {
	context.Context
	check func()
}

func (c cancellationOnCheck) Err() error {
	c.check()
	return c.Context.Err()
}

func TestLocalCancellationSkipsCancelForBufferedTerminal(t *testing.T) {
	s := turnScenario("gated")
	s.Updates = []json.RawMessage{messageChunk("agent_message_chunk", "active")}
	f := newFixture(t, s)
	h := f.open(t, t.Context())
	stdin := auditStdin(h)
	base, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	var at atomic.Pointer[time.Time]
	// Once the first delta has been projected, the next check of the caller's
	// context is after the receiver takes the gated end_turn off stdout.
	work := cancellationOnCheck{Context: base, check: func() {
		if when := at.Load(); when != nil {
			cancel(driver.Cancellation{At: *when, Cause: context.Canceled})
		}
	}}
	projected := make(chan driver.Event, 1)
	done := runAsync(h, work, turnInput, driver.TurnOptions{Emit: func(e driver.Event) { projected <- e }})
	waitForResult(t, projected)
	when := time.Now()
	at.Store(&when)
	f.releaseGate(t)
	result := waitForResult(t, done)
	requireCancellation(t, result.err, when)
	if result.text != "active" || stdin.cancels.Load() != 0 {
		t.Fatalf("cancelled turn = %+v, cancel count = %d", result, stdin.cancels.Load())
	}
	requireTreeClose(t, h)
	f.requests(t, "initialize", "session/new", "session/prompt")
	f.checkExited(t)
}

func TestActiveConcurrentCloseTightensOneReclaim(t *testing.T) {
	f := newFixture(t, turnScenario("cancel-descendant"))
	h := f.open(t, t.Context())
	done := runAsync(h, t.Context(), turnInput, driver.TurnOptions{})
	branch := f.waitEvent(t, "descendant", "")
	if isExited(t, branch.Child) {
		t.Fatal("fixture descendant did not hold the pipes")
	}
	first := closeConcurrently(h, 1, context.Background())
	f.waitEvent(t, "recv", "session/cancel")
	at := time.Now()
	cutoff := at.Add(1100 * time.Millisecond)
	short := proctree.WithTeardownDeadline(context.Background(), cutoff)
	closes := closeConcurrently(h, 5, short)
	for range cap(closes) {
		if err := waitForResult(t, closes); err != nil {
			t.Fatal(err)
		}
	}
	if err := waitForResult(t, first); err != nil {
		t.Fatal(err)
	}
	got := waitForResult(t, done)
	assertTurnError(t, got.text, got.err, context.Canceled)
	if time.Now().After(cutoff.Add(350 * time.Millisecond)) {
		t.Fatalf("concurrent Close extended the earlier cutoff by %v", time.Since(cutoff))
	}
	requireTreeClose(t, h)
	f.requests(t, "initialize", "session/new", "session/prompt", "session/cancel")
	f.checkExited(t)
}

func TestActiveCloseReportsExpiredReclaimEvidence(t *testing.T) {
	f := newFixture(t, turnScenario("cancel-descendant"))
	h := f.open(t, t.Context())
	done := runAsync(h, t.Context(), turnInput, driver.TurnOptions{})
	f.waitEvent(t, "descendant", "")
	cutoff := proctree.WithTeardownDeadline(context.Background(), time.Now())
	requireCleanupScope(t, h.Close(cutoff), proctree.Unconfirmed)
	result := waitForResult(t, done)
	requireCleanupScope(t, result.err, proctree.Unconfirmed)
	if !errors.Is(result.err, context.Canceled) || h.ReclaimScope() != proctree.Unconfirmed {
		t.Fatalf("expired active Close = %v, scope = %q", result.err, h.ReclaimScope())
	}
	requireCleanupScope(t, h.Close(context.Background()), proctree.Unconfirmed)
	f.requests(t, "initialize", "session/new", "session/prompt")
	f.checkExited(t)
}
