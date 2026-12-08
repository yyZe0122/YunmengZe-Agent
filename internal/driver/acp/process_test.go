package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

func (f fixture) waitEvent(t *testing.T, kind, method string) fixtureEvent {
	t.Helper()
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
		for _, event := range f.events(t) {
			if event.Kind == "fixture-error" {
				t.Fatalf("fixture error: %s", event.Detail)
			}
			if event.Kind == kind && (method == "" || event.Message.Method == method) {
				return event
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for fixture event %q %q", kind, method)
	return fixtureEvent{}
}

func (f fixture) checkExited(t *testing.T) {
	t.Helper()
	for _, event := range f.events(t) {
		switch event.Kind {
		case "start":
			waitUntil(t, fmt.Sprintf("fixture root %d exit", event.PID), func() bool {
				return isExited(t, event.PID)
			})
		case "descendant":
			waitUntil(t, fmt.Sprintf("fixture descendant %d exit", event.Child), func() bool {
				return isExited(t, event.Child)
			})
		}
	}
}

func isExited(t *testing.T, pid int) bool {
	t.Helper()
	exited, err := processExited(pid)
	if err != nil {
		t.Fatalf("observe fixture process %d: %v", pid, err)
	}
	return exited
}

func waitUntil(t *testing.T, reason string, condition func() bool) {
	t.Helper()
	for until := time.Now().Add(teardownWait + time.Second); time.Now().Before(until); {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", reason)
}

func waitForResult[T any](t *testing.T, done <-chan T) T {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(teardownWait + time.Second):
		t.Fatal("operation did not finish by cleanup cutoff")
		var zero T
		return zero
	}
}

type bindOutcome struct {
	h   driver.Handle
	err error
}

func (f fixture) bindAsync(ctx context.Context, ref string) <-chan bindOutcome {
	done := make(chan bindOutcome, 1)
	go func() {
		d, spec := f.backend(), f.spec(ref)
		var result bindOutcome
		if ref == "" {
			result.h, result.err = d.Open(ctx, spec)
		} else {
			result.h, result.err = d.Resume(ctx, ref, spec)
		}
		done <- result
	}()
	return done
}

func TestStartupTimeoutReclaimsProcess(t *testing.T) {
	f := newFixture(t, scenario{Init: "stall"})
	started := time.Now()
	h, err := f.backend().Open(t.Context(), f.spec(""))
	requireFailure(t, h, err, context.DeadlineExceeded, "initialize")
	if elapsed := time.Since(started); elapsed < startupWait || elapsed > startupWait+teardownWait+time.Second {
		t.Fatalf("startup timeout after %v", elapsed)
	}
	f.requests(t, "initialize")
	f.checkExited(t)
}

func TestCancelAtEachBindingPhase(t *testing.T) {
	for _, tc := range []struct {
		method, ref string
		script      scenario
	}{
		{"initialize", "", scenario{Init: "stall"}},
		{"session/new", "", scenario{Bind: "stall"}},
		{"session/load", opaqueRef, scenario{InitializeResult: json.RawMessage(loadOnly), Bind: "stall"}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			f := newFixture(t, tc.script)
			work, cancel := context.WithCancelCause(t.Context())
			defer cancel(context.Canceled)
			done := f.bindAsync(work, tc.ref)
			f.waitEvent(t, "recv", tc.method)
			at := time.Now()
			cancel(driver.Cancellation{At: at, Cause: errors.New(wireSecret)})
			result := waitForResult(t, done)
			requireFailure(t, result.h, result.err, context.Canceled, tc.method)
			if elapsed := time.Since(at); elapsed > teardownWait+500*time.Millisecond {
				t.Fatalf("cancellation returned after %v", elapsed)
			}
			methods := []string{"initialize"}
			if tc.method != "initialize" {
				methods = append(methods, tc.method)
			}
			f.requests(t, methods...)
			f.checkExited(t)
		})
	}
}

func TestBlockedCallbackStdinDoesNotHoldBinding(t *testing.T) {
	f := newFixture(t, scenario{Init: "blocked-stdin"})
	done := f.bindAsync(t.Context(), "")
	f.waitEvent(t, "callback-written", "")
	result := waitForResult(t, done)
	requireFailure(t, result.h, result.err, errClientRequest, "initialize")
	if !errors.Is(result.err, context.DeadlineExceeded) {
		t.Fatalf("blocked callback reply did not stop at its write deadline: %v", result.err)
	}
	f.requests(t, "initialize")
	f.checkExited(t)
}

type observedStdin struct {
	io.WriteCloser
	started, ended chan struct{}
}

func (p observedStdin) Write(data []byte) (int, error) {
	close(p.started)
	defer close(p.ended)
	return p.WriteCloser.Write(data)
}

func TestCancelUnblocksActualStdinWrite(t *testing.T) {
	f := newFixture(t, scenario{Init: "no-stdin"})
	work, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := f.startManaged(t)
	stdin := observedStdin{WriteCloser: p.Stdin, started: make(chan struct{}), ended: make(chan struct{})}
	p.Stdin = stdin
	transport := newTransport(work, p)
	go transport.readStdout()
	go transport.drainStderr()
	sent := false
	t.Cleanup(func() {
		if !sent {
			_ = transport.reclaimAfter(work, context.Canceled)
		}
		waitForResult(t, transport.cleaned)
	})
	f.waitEvent(t, "start", "")

	done := make(chan error, 1)
	sent = true
	go func() {
		params := map[string]string{"data": strings.Repeat("w", maxProtocolLine/2)}
		_, err := transport.send(work, rpcRequest{Version: rpcVersion, ID: 1, Method: "initialize", Params: params})
		done <- errors.Join(err, transport.reclaimAfter(work, err))
	}()
	waitForResult(t, stdin.started)
	select {
	case <-stdin.ended:
		t.Fatal("the fixture accepted the whole write without reading stdin")
	case <-time.After(50 * time.Millisecond):
	}
	at := time.Now()
	cancel()
	err := waitForResult(t, done)
	waitForResult(t, stdin.ended)
	if !errors.Is(err, context.Canceled) || time.Since(at) > teardownWait+500*time.Millisecond {
		t.Fatalf("blocked write after cancellation: %v, elapsed %v", err, time.Since(at))
	}
	if result := transport.reclaimed.Load(); result.Scope != proctree.Tree || result.Err != nil {
		t.Fatalf("blocked write cleanup: %+v", result)
	}
	f.requests(t)
	f.checkExited(t)
}

func (f fixture) startManaged(t *testing.T) *proctree.InteractiveProcess {
	t.Helper()
	launch := f.launch()
	cmd := exec.Command(launch.Path)
	cmd.Dir, cmd.Env = launch.Dir, launch.Env
	p, err := proctree.StartInteractive(cmd)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRootExitDuringBindingReclaimsPipeHoldingDescendant(t *testing.T) {
	f := newFixture(t, scenario{Bind: "root-exit"})
	done := f.bindAsync(t.Context(), "")
	branch := f.waitEvent(t, "descendant", "")
	if isExited(t, branch.Child) {
		t.Fatal("fixture descendant exited before its root")
	}
	at := time.Now()
	f.releaseGate(t)
	result := waitForResult(t, done)
	requireFailure(t, result.h, result.err, errProcessExit, "session/new")
	if elapsed := time.Since(at); elapsed > teardownWait+500*time.Millisecond {
		t.Fatalf("inherited pipes delayed root-exit cleanup for %v", elapsed)
	}
	f.requests(t, "initialize", "session/new")
	f.checkExited(t)
}

func (f fixture) releaseGate(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.workspace, "exit-gate"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkCancellationReclaimsBoundProcessTree(t *testing.T) {
	f := newFixture(t, scenario{Idle: "descendant"})
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(context.Canceled)
	h := f.open(t, work)
	branch := f.waitEvent(t, "descendant", "")
	if isExited(t, branch.Child) {
		t.Fatal("fixture descendant did not stay alive before cancellation")
	}
	at := time.Now()
	cancel(driver.Cancellation{At: at, Cause: context.Canceled})
	waitUntil(t, "automatic work cancellation cleanup", func() bool { return h.transport.reclaimed.Load() != nil })
	if elapsed := time.Since(at); elapsed > teardownWait+500*time.Millisecond {
		t.Fatalf("bound work cancellation took %v", elapsed)
	}
	requireTreeClose(t, h)
	f.requests(t, "initialize", "session/new")
	f.checkExited(t)
}

func TestBoundPeerFaultPersistsAcrossClose(t *testing.T) {
	for _, tc := range []struct {
		idle string
		want error
	}{
		{"malformed", errInvalidFrame},
		{"wrong-session", errSessionUpdateID},
		{"callback", errClientRequest},
		{"eof", errStdoutEOF},
		{"root-exit", errProcessExit},
	} {
		t.Run(tc.idle, func(t *testing.T) {
			f := newFixture(t, scenario{Idle: tc.idle, Callback: "session/request_permission"})
			h := f.open(t, t.Context())
			if tc.idle == "eof" || tc.idle == "root-exit" {
				f.waitEvent(t, "descendant", "")
			}
			f.releaseGate(t)
			waitForResult(t, h.transport.stopping)
			closes := closeConcurrently(h, 5, context.Background())
			check := func(err error) {
				t.Helper()
				requireFailure(t, nil, err, tc.want, "")
				if err.Error() != tc.want.Error() || h.ReclaimScope() != proctree.Tree {
					t.Fatalf("Close = %v, scope = %q, want only peer fault and confirmed tree", err, h.ReclaimScope())
				}
			}
			for range cap(closes) {
				check(waitForResult(t, closes))
			}
			check(h.Close(context.Background()))
			f.checkExited(t)
			if tc.idle == "callback" {
				reqs, replies := f.transcript(t, "initialize", "session/new")
				requireClientRejection(t, replies, string(reqs[1].ID))
			} else {
				f.requests(t, "initialize", "session/new")
			}
		})
	}
}

func TestIdleReadFailureWinsConcurrentClose(t *testing.T) {
	for _, stopWork := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopWork=%t", stopWork), func(t *testing.T) {
			f := newFixture(t, scenario{Idle: "malformed"})
			work, cancel := context.WithCancel(t.Context())
			defer cancel()
			launch := f.launch()
			transport, err := startTransport(work, launch)
			if err != nil {
				t.Fatal(err)
			}
			h, err := f.backend().bindSession(work, transport, launch, "", f.spec(""))
			if err != nil {
				t.Fatal(err)
			}
			serve := sync.OnceFunc(func() { go h.serve() })
			t.Cleanup(func() {
				serve()
				_ = h.Close(context.Background())
			})
			f.releaseGate(t)
			waitForResult(t, transport.failed)
			at := transport.readFailure.At
			closes := closeConcurrently(h, 5, context.Background())
			waitForResult(t, transport.closing.Done())
			if stopWork {
				cancel()
			}
			// Both the earlier read failure and shutdown are ready before serve selects.
			serve()
			for range cap(closes) {
				err := waitForResult(t, closes)
				var failure driver.Cancellation
				if !errors.Is(err, errInvalidFrame) || !errors.As(err, &failure) || !failure.At.Equal(at) {
					t.Fatalf("Close = %v (failure time %v), want invalid frame at %v", err, failure.At, at)
				}
			}
			if anchor, _ := transport.budget.times(); !anchor.Equal(at) || h.ReclaimScope() != proctree.Tree {
				t.Fatalf("cleanup started at %v with scope %q, want %v and Tree", anchor, h.ReclaimScope(), at)
			}
			f.requests(t, "initialize", "session/new")
			f.checkExited(t)
		})
	}
}

func TestBoundRootExitBeforeWorkCancelPersistsAcrossClose(t *testing.T) {
	f := newFixture(t, scenario{Idle: "root-exit"})
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	h := f.open(t, work)
	f.waitEvent(t, "descendant", "")
	f.releaseGate(t)
	waitForResult(t, h.transport.process.Done())
	cancel(context.Canceled)
	waitUntil(t, "automatic tree cleanup", func() bool { return h.transport.reclaimed.Load() != nil })
	for range 2 {
		err := h.Close(context.Background())
		requireFailure(t, nil, err, errProcessExit, "")
		if err.Error() != errProcessExit.Error() || h.ReclaimScope() != proctree.Tree {
			t.Fatalf("Close = %v, scope = %q, want errProcessExit and Tree", err, h.ReclaimScope())
		}
	}
	f.requests(t, "initialize", "session/new")
	f.checkExited(t)
}

func TestStderrCaptureIsBoundedAndDrained(t *testing.T) {
	f := newFixture(t, scenario{Idle: "stderr-eof"})
	h := f.open(t, t.Context())
	f.releaseGate(t)
	f.waitEvent(t, "stderr-written", "")
	waitForResult(t, h.transport.stopping)
	requireFailure(t, nil, h.Close(context.Background()), errStdoutEOF, "")
	requireFailure(t, nil, h.Close(context.Background()), errStdoutEOF, "")
	waitUntil(t, "stderr drain", func() bool { return h.transport.stderr.Load() != nil })
	capture := h.transport.stderr.Load()
	want := strings.Repeat(wireSecret, maxStderrCapture/len(wireSecret)+1)[:maxStderrCapture]
	if capture.size != maxStderrCapture || string(capture.data[:capture.size]) != want {
		t.Fatalf("stderr did not capture the first %d bytes (captured %d bytes)", maxStderrCapture, capture.size)
	}
	if h.ReclaimScope() != proctree.Tree {
		t.Fatalf("stderr cleanup scope = %q", h.ReclaimScope())
	}
	f.requests(t, "initialize", "session/new")
	f.checkExited(t)
}

func TestConcurrentAndRepeatedCloseWithDescendant(t *testing.T) {
	f := newFixture(t, scenario{Idle: "descendant"})
	h := f.open(t, t.Context())
	branch := f.waitEvent(t, "descendant", "")
	if isExited(t, branch.Child) || h.ReclaimScope() != proctree.Unconfirmed {
		t.Fatal("reclaim reported before Close while the fixture descendant was alive")
	}
	at := time.Now()
	results := closeConcurrently(h, 8, context.Background())
	for range cap(results) {
		if err := waitForResult(t, results); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(at); elapsed > teardownWait+500*time.Millisecond {
		t.Fatalf("concurrent closes took %v", elapsed)
	}
	requireTreeClose(t, h)
	requireTurnRejected(t, h, errClosing)
	f.requests(t, "initialize", "session/new")
	f.checkExited(t)
}

func closeConcurrently(h *Handle, count int, ctx context.Context) chan error {
	results, start := make(chan error, count), make(chan struct{})
	for range count {
		go func() {
			<-start
			results <- h.Close(ctx)
		}()
	}
	close(start)
	return results
}

func TestConcurrentCloseSharesCutoff(t *testing.T) {
	for _, tighten := range []bool{false, true} {
		t.Run(fmt.Sprintf("tighten=%t", tighten), func(t *testing.T) {
			f := newFixture(t, scenario{Init: "read-until-eof"})
			p := f.startManaged(t)
			// Leave the managed output pipes unread to hold cleanup open even
			// after proctree has observed the root and tree exit.
			h := &Handle{transport: newTransport(t.Context(), p), turns: make(chan turnRequest)}
			go h.serve()
			t.Cleanup(func() {
				_ = p.Stdout.Close()
				_ = p.Stderr.Close()
				_ = h.Close(context.Background())
			})
			f.waitEvent(t, "start", "")
			started := time.Now()
			first := closeConcurrently(h, 1, context.Background())
			f.waitEvent(t, "stdin-eof", "")
			time.Sleep(600 * time.Millisecond)

			limit := started.Add(teardownWait)
			otherCtx := context.Background()
			if tighten {
				limit = time.Now().Add(350 * time.Millisecond)
				var cancel context.CancelFunc
				otherCtx, cancel = context.WithDeadline(otherCtx, limit)
				defer cancel()
			}
			others := closeConcurrently(h, 5, otherCtx)
			err := waitForResult(t, first)
			requireCleanupScope(t, err, proctree.Tree)
			if delta := time.Since(limit); delta < -75*time.Millisecond || delta > 450*time.Millisecond {
				t.Fatalf("shared cleanup deadline moved by %v", delta)
			}
			for range cap(others) {
				requireCleanupScope(t, waitForResult(t, others), proctree.Tree)
			}
			requireCleanupScope(t, h.Close(context.Background()), proctree.Tree)
			if h.ReclaimScope() != proctree.Tree {
				t.Fatalf("confirmed tree evidence lost: %s", h.ReclaimScope())
			}
			f.requests(t)
			f.checkExited(t)
		})
	}
}

// cutoffOnCleanup gives the process only the evidence available when its
// first teardown begins, before the worker can confirm the whole tree.
type cutoffOnCleanup struct {
	context.Context
	once sync.Once
	at   time.Time
}

func (c *cutoffOnCleanup) Deadline() (time.Time, bool) {
	c.once.Do(func() { c.at = time.Now() })
	return c.at, true
}

func TestReclaimScopeDoesNotInferTreeFromRootOrEOF(t *testing.T) {
	for _, tc := range []struct {
		idle, scope string
		want        error
	}{
		{"root-exit", proctree.RootOnly, errProcessExit},
		{"eof", proctree.Unconfirmed, errStdoutEOF},
	} {
		t.Run(tc.idle, func(t *testing.T) {
			f := newFixture(t, scenario{Idle: tc.idle})
			cutoff := &cutoffOnCleanup{Context: t.Context()}
			work := proctree.WithTeardownContextSource(t.Context(), func() context.Context { return cutoff })
			h := f.open(t, work)
			branch := f.waitEvent(t, "descendant", "")
			if isExited(t, branch.PID) || isExited(t, branch.Child) {
				t.Fatal("fixture exited before the gate")
			}
			f.releaseGate(t)
			waitUntil(t, "automatic tree cleanup", func() bool { return h.transport.reclaimed.Load() != nil })
			err := h.Close(context.Background())
			requireFailure(t, nil, err, tc.want, "")
			requireCleanupScope(t, err, tc.scope)
			if h.ReclaimScope() != tc.scope {
				t.Fatalf("ReclaimScope = %q, want %q", h.ReclaimScope(), tc.scope)
			}
			f.requests(t, "initialize", "session/new")
			f.checkExited(t)
			err = h.Close(context.Background())
			requireFailure(t, nil, err, tc.want, "")
			requireCleanupScope(t, err, tc.scope)
		})
	}
}

func TestCleanupHonorsUpstreamDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, idle string
		wrap       func(context.Context, time.Time) context.Context
		want       error
	}{
		{"value", "eof", proctree.WithTeardownDeadline, errStdoutEOF},
		{"source", "root-exit", func(ctx context.Context, deadline time.Time) context.Context {
			return proctree.WithTeardownDeadlineSource(ctx, func() time.Time { return deadline })
		}, errProcessExit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, scenario{Idle: tc.idle})
			// Neither the root nor the tree has exited at this upstream cutoff.
			work := tc.wrap(t.Context(), time.Now())
			h := f.open(t, work)
			f.waitEvent(t, "descendant", "")
			f.releaseGate(t)
			waitForResult(t, h.transport.stopping)
			err := h.Close(context.Background())
			requireFailure(t, nil, err, tc.want, "")
			requireCleanupScope(t, err, proctree.Unconfirmed)
			if h.ReclaimScope() != proctree.Unconfirmed {
				t.Fatalf("ReclaimScope = %q after expired upstream deadline", h.ReclaimScope())
			}
			f.requests(t, "initialize", "session/new")
			f.checkExited(t)
		})
	}
	for _, tc := range []struct {
		name string
		wrap func(context.Context, time.Time) context.Context
	}{
		{"close-value", proctree.WithTeardownDeadline},
		{"close-source", func(ctx context.Context, deadline time.Time) context.Context {
			return proctree.WithTeardownDeadlineSource(ctx, func() time.Time { return deadline })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, scenario{Idle: "descendant"})
			h := f.open(t, t.Context())
			f.waitEvent(t, "descendant", "")
			err := h.Close(tc.wrap(context.Background(), time.Now()))
			requireCleanupScope(t, err, proctree.Unconfirmed)
			if h.ReclaimScope() != proctree.Unconfirmed {
				t.Fatalf("ReclaimScope = %q after expired Close upstream deadline", h.ReclaimScope())
			}
			f.requests(t, "initialize", "session/new")
			f.checkExited(t)
		})
	}
}

func TestBindingFailureReportsIncompleteReclaim(t *testing.T) {
	f := newFixture(t, scenario{Bind: "root-exit"})
	cutoff := &cutoffOnCleanup{Context: t.Context()}
	work := proctree.WithTeardownContextSource(t.Context(), func() context.Context { return cutoff })
	done := f.bindAsync(work, "")
	f.waitEvent(t, "descendant", "")
	f.releaseGate(t)
	result := waitForResult(t, done)
	requireFailure(t, result.h, result.err, errProcessExit, "session/new")
	requireCleanupScope(t, result.err, proctree.RootOnly)
	f.requests(t, "initialize", "session/new")
	f.checkExited(t)
}

func requireCleanupScope(t *testing.T, err error, scope string) {
	t.Helper()
	var cleanup *proctree.CleanupError
	if !errors.As(err, &cleanup) || !errors.Is(err, context.DeadlineExceeded) || cleanup.Result.Scope != scope {
		t.Fatalf("cleanup = %v, want DeadlineExceeded with scope %q", err, scope)
	}
}
