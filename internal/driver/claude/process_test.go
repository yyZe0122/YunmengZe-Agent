package claude

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

func TestStartupTimeoutReclaimsUnboundSession(t *testing.T) {
	f := newFixture(t, "stall")
	started := time.Now()
	h, err := f.backend().Open(t.Context(), f.spec(""))
	requireFailure(t, h, err, context.DeadlineExceeded, "session binding")
	if elapsed := time.Since(started); elapsed < startupWait || elapsed > startupWait+teardownWait+500*time.Millisecond {
		t.Errorf("startup and teardown took %v", elapsed)
	}
	f.checkStopped(t, 1, 1)
}

func TestCancellationReclaimsProbeAndHandshake(t *testing.T) {
	for _, tt := range []struct {
		mode, ready string
		sessions    int
	}{
		{"probe-stall", "probe", 0},
		{"stall", "initialize", 1},
		{"blocked-stdin", "write_blocked", 1},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			f := newFixture(t, tt.mode)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(context.Canceled)
			type outcome struct {
				handle driver.Handle
				err    error
			}
			result := make(chan outcome, 1)
			go func() {
				h, err := f.backend().Open(ctx, f.spec(""))
				result <- outcome{h, err}
			}()
			f.waitEvent(t, tt.ready)
			select {
			case got := <-result:
				if got.handle != nil {
					_ = got.handle.Close(context.Background())
				}
				t.Fatalf("startup returned before cancellation: %v", got.err)
			default:
			}
			trigger := time.Now()
			cancel(driver.Cancellation{At: trigger, Cause: context.Canceled})
			select {
			case got := <-result:
				requireFailure(t, got.handle, got.err, context.Canceled, "")
			case <-time.After(teardownWait + 500*time.Millisecond):
				t.Fatal("startup did not return by the cleanup cutoff")
			}
			if elapsed := time.Since(trigger); elapsed > teardownWait+500*time.Millisecond {
				t.Errorf("cancelled process took %v to reclaim", elapsed)
			}
			f.checkStopped(t, 1, tt.sessions)
		})
	}
}

func TestWorkCancellationReclaimsBoundSession(t *testing.T) {
	f := newFixture(t, "descendant")
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(context.Canceled)
	handle, err := f.backend().Open(work, f.spec(""))
	if err != nil {
		t.Fatal(err)
	}
	h := handle.(*Handle)
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	f.waitEvent(t, "descendant")

	trigger := time.Now()
	cancel(driver.Cancellation{At: trigger, Cause: context.Canceled})
	for h.reclaimed.Load() == nil && time.Since(trigger) < teardownWait {
		time.Sleep(10 * time.Millisecond)
	}
	if result := h.reclaimed.Load(); result == nil || result.Scope != proctree.Tree || result.Err != nil || time.Since(trigger) > teardownWait {
		t.Fatalf("work cancellation did not reclaim the tree within %v: %+v", teardownWait, result)
	}
	f.checkStopped(t, 1, 1)
	closeTree(t, h)
}

func TestFramingAndRedaction(t *testing.T) {
	for _, tt := range []struct{ mode, errorText string }{
		{"malformed", "invalid Claude Code stdout frame"},
		{"truncated", "truncated Claude Code stdout frame"},
		{"oversized-line", "stdout line exceeds 1 MiB"},
		{"stderr-exit", "unexpected exit or EOF"},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			f := newFixture(t, tt.mode)
			h, err := f.backend().Open(t.Context(), f.spec(""))
			requireFailure(t, h, err, nil, tt.errorText)
			f.checkStopped(t, 1, 1)
		})
	}
	t.Run("exact line limit", func(t *testing.T) {
		f := newFixture(t, "max-line")
		closeTree(t, f.open(t))
		f.checkStopped(t, 1, 1)
	})
}

func TestCloseReportsBoundStdoutFault(t *testing.T) {
	f := newFixture(t, "malformed-after-binding")
	h := f.open(t)
	writeTestFile(t, filepath.Join(f.workspace, "fixture-emit-malformed"), nil, 0o600)
	f.waitEvent(t, "malformed_written")

	if err := h.Close(t.Context()); err == nil || !strings.Contains(err.Error(), "invalid Claude Code stdout frame") ||
		strings.Contains(err.Error(), wireSentinel) || h.ReclaimScope() != proctree.Tree {
		t.Fatalf("Close returned scope %q and error %v", h.ReclaimScope(), err)
	}
	f.checkStopped(t, 1, 1)
}

func TestCloseHonorsTightenedCleanupDeadline(t *testing.T) {
	f := newFixture(t, "descendant")
	h := f.open(t)
	f.waitEvent(t, "descendant")
	base, cancel := context.WithCancelCause(t.Context())
	defer cancel(context.Canceled)
	cleanup := &liveCleanupDeadline{Context: base}
	result := make(chan error, 1)
	go func() { result <- h.Close(cleanup) }()
	f.waitEvent(t, "stdin_closed")

	deadline := time.Now().Add(150 * time.Millisecond)
	cleanup.deadline.Store(&deadline)
	timer := time.AfterFunc(time.Until(deadline), func() { cancel(context.DeadlineExceeded) })
	defer timer.Stop()
	if err := waitClose(t, result); err != nil || h.ReclaimScope() != proctree.Tree {
		t.Fatalf("Close missed the tightened cutoff: scope %q, error %v", h.ReclaimScope(), err)
	}
	f.checkStopped(t, 1, 1)
}

type liveCleanupDeadline struct {
	context.Context
	deadline atomic.Pointer[time.Time]
}

func (ctx *liveCleanupDeadline) Deadline() (time.Time, bool) {
	if deadline := ctx.deadline.Load(); deadline != nil {
		return *deadline, true
	}
	return time.Time{}, false
}

func TestConcurrentCloseReclaimsPipeHoldingDescendant(t *testing.T) {
	f := newFixture(t, "descendant")
	h := f.open(t)
	child := f.waitEvent(t, "descendant")
	if gone, err := processExited(child.PID); err != nil || gone {
		t.Fatalf("descendant did not remain alive with inherited pipes: %v", err)
	}
	started := time.Now()
	results := concurrentClose(h, 8)
	for i := 0; i < cap(results); i++ {
		if err := waitClose(t, results); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(started); elapsed > teardownWait+500*time.Millisecond {
		t.Errorf("concurrent Close took %v", elapsed)
	}
	closeTree(t, h)
	f.checkStopped(t, 1, 1)
}

func TestConcurrentCloseKeepsFirstCutoff(t *testing.T) {
	f := newFixture(t, "")
	launch, err := agentenv.Prepare(f.instance, f.configDir, f.workspace, false)
	if err != nil {
		t.Fatal(err)
	}
	p, err := proctree.StartInteractive(launchCommand(launch, "--fixture-undrained"))
	if err != nil {
		t.Fatal(err)
	}
	// Leave both owned output pipes unread so cleanup must reach its cutoff.
	h := newHandle(t.Context(), p, "")
	t.Cleanup(func() {
		_ = p.Stdout.Close()
		_ = p.Stderr.Close()
		_ = h.Close(context.Background())
	})
	started := time.Now()
	first := concurrentClose(h, 1)
	root := f.waitEvent(t, "stdin_closed")
	time.Sleep(900 * time.Millisecond)
	others := concurrentClose(h, 6)
	firstErr := waitClose(t, first)
	var reclaim *proctree.CleanupError
	if !errors.Is(firstErr, context.DeadlineExceeded) || !errors.As(firstErr, &reclaim) || reclaim.Result.Scope != proctree.Tree {
		t.Fatalf("undrained Close did not preserve the confirmed tree result: %v", firstErr)
	}
	for i := 0; i < cap(others); i++ {
		err := waitClose(t, others)
		if err == nil || err.Error() != firstErr.Error() {
			t.Errorf("concurrent Close = %v, first Close = %v", err, firstErr)
		}
	}
	if elapsed := time.Since(started); elapsed < teardownWait-100*time.Millisecond || elapsed > teardownWait+500*time.Millisecond {
		t.Errorf("first 3s cleanup cutoff moved: %v elapsed", elapsed)
	}
	if scope := h.ReclaimScope(); scope != proctree.Tree {
		t.Errorf("Close reports scope %q", scope)
	}
	if gone, err := processExited(root.PID); err != nil || !gone {
		t.Errorf("fixture root still active or unconfirmed: %v", err)
	}
}

func concurrentClose(h *Handle, count int) <-chan error {
	results, start := make(chan error, count), make(chan struct{})
	for range count {
		go func() {
			<-start
			results <- h.Close(context.Background())
		}()
	}
	close(start)
	return results
}

func waitClose(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(teardownWait + time.Second):
		t.Fatal("timed out waiting for Close")
		return nil
	}
}

func (f fixture) waitEvent(t *testing.T, kind string) fixtureEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, event := range f.events(t) {
			if event.Kind == kind {
				return event
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for fixture event %q", kind)
	return fixtureEvent{}
}
