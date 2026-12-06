//go:build windows || linux || darwin

package proctree

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type shortenableDeadline struct {
	context.Context
	mu sync.Mutex
	at time.Time
}

func (d *shortenableDeadline) Deadline() (time.Time, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.at, !d.at.IsZero()
}

func (d *shortenableDeadline) shorten(at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.at = at
}

type managedDeadlineTarget struct {
	soft, forced, closed chan struct{}
	forcedAt             time.Time
	confirm              func() bool
	holdClose            <-chan struct{}
}

func (f *managedDeadlineTarget) softStop() (bool, error) {
	close(f.soft)
	return true, nil
}

func (f *managedDeadlineTarget) forceStop() error {
	f.forcedAt = time.Now()
	close(f.forced)
	return nil
}

func (f *managedDeadlineTarget) treeGone() (bool, error) { return f.confirm(), nil }
func (f *managedDeadlineTarget) closeTarget() {
	close(f.closed)
	if f.holdClose != nil {
		<-f.holdClose
	}
}

func managedDeadlineFixture(pipes *interactivePipes, probe func() bool) (*Process, *managedDeadlineTarget) {
	target := &managedDeadlineTarget{
		soft: make(chan struct{}), forced: make(chan struct{}), closed: make(chan struct{}), confirm: probe,
	}
	p := &Process{exited: make(chan struct{}), waited: make(chan struct{})}
	p.managed = newManaged(target, pipes, nil)
	return p, target
}

func managedDeadlinePipes(t *testing.T) *interactivePipes {
	t.Helper()
	open := func() *processPipe {
		file, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		pipe := &processPipe{file: file, done: make(chan struct{})}
		t.Cleanup(func() { _ = pipe.Close() })
		return pipe
	}
	return &interactivePipes{stdin: open(), stdout: open(), stderr: open()}
}

func TestManagedDeadlineTighteningDuringGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		cleanup := &shortenableDeadline{Context: t.Context(), at: start.Add(3 * time.Second)}
		p, target := managedDeadlineFixture(nil, func() bool { return false })
		result := make(chan Termination, 1)
		go func() { result <- p.ShutdownContext(cleanup) }()
		<-target.soft
		cutoff := start.Add(120 * time.Millisecond)
		cleanup.shorten(cutoff)
		got := <-result
		if want := start.Add(60 * time.Millisecond); target.forcedAt != want {
			t.Fatalf("force time %v, want %v", target.forcedAt, want)
		}
		if got.Scope != Unconfirmed || !errors.Is(got.Err, context.DeadlineExceeded) || time.Now() != cutoff {
			t.Fatalf("result %+v at %v, cutoff %v", got, time.Now(), cutoff)
		}
	})
}

func TestManagedEarlierDeadlineDuringConfirmationKeepsRootOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		live := &shortenableDeadline{Context: t.Context(), at: start.Add(3 * time.Second)}
		work := WithTeardownContextSource(t.Context(), func() context.Context { return live })
		cleanup, cancel := TeardownContext(work, start.Add(3*time.Second))
		defer cancel()
		p, target := managedDeadlineFixture(nil, func() bool { return false })
		p.recordManagedExit()
		closed := make(chan Termination, 1)
		go func() { closed <- p.TerminateContext(cleanup) }()
		<-target.forced
		synctest.Wait()
		cutoff := start.Add(40 * time.Millisecond)
		live.shorten(cutoff)
		got := <-closed
		if got.Scope != RootOnly || !errors.Is(got.Err, context.DeadlineExceeded) || time.Now() != cutoff {
			t.Fatalf("result %+v at %v, cutoff %v", got, time.Now(), cutoff)
		}
		<-target.closed
		close(p.waited)
		target.confirm = func() bool { return true }
		if next := p.ShutdownContext(t.Context()); next != got {
			t.Fatalf("late confirmation changed %+v to %+v", got, next)
		}
	})
}

func TestManagedDeadlineTightensDuringOutputDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		cleanup := &shortenableDeadline{Context: t.Context(), at: start.Add(3 * time.Second)}
		pipes := managedDeadlinePipes(t)
		p, target := managedDeadlineFixture(pipes, func() bool { return true })
		closed := make(chan Termination, 1)
		go func() { closed <- p.TerminateContext(cleanup) }()
		<-target.closed
		synctest.Wait()
		cutoff := start.Add(30 * time.Millisecond)
		cleanup.shorten(cutoff)
		got := <-closed
		if got.Scope != Tree || !errors.Is(got.Err, context.DeadlineExceeded) || time.Now() != cutoff {
			t.Fatalf("result %+v at %v, cutoff %v", got, time.Now(), cutoff)
		}
		<-pipes.stdout.done
		<-pipes.stderr.done
		<-pipes.stdin.done
	})
}

func TestManagedExpiredCutoffStillForcesAndKeepsUnconfirmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, target := managedDeadlineFixture(nil, func() bool {
			t.Error("probed for new tree evidence past cutoff")
			return true
		})
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		p.beginManagedCleanup(ctx, false)
		got := p.ShutdownContext(t.Context())
		<-target.forced
		if got.Scope != Unconfirmed || !errors.Is(got.Err, context.DeadlineExceeded) || ready(target.soft) {
			t.Fatalf("expired initial cutoff: %+v", got)
		}
		p.recordManagedExit()
		if next := p.TerminateContext(t.Context()); next != got {
			t.Fatalf("late root exit changed %+v to %+v", got, next)
		}
	})
}

func TestManagedLateTreeProofCannotCrossTheCutoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		probe, release := make(chan struct{}), make(chan struct{})
		defer func() {
			if !ready(release) {
				close(release)
			}
		}()
		p, target := managedDeadlineFixture(nil, func() bool {
			close(probe)
			<-release
			return true
		})
		p.recordManagedExit()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		cutoff, _ := ctx.Deadline()
		forced, graceful := make(chan Termination, 1), make(chan Termination, 1)
		go func() { forced <- p.TerminateContext(ctx) }()
		<-probe
		go func() { graceful <- p.ShutdownContext(t.Context()) }()
		var got Termination
		select {
		case got = <-forced:
		case <-time.After(25 * time.Millisecond):
			t.Fatal("termination crossed cutoff while the probe was blocked")
		}
		if next := <-graceful; next != got || time.Now() != cutoff || ready(target.closed) || got.Scope != RootOnly || !errors.Is(got.Err, context.DeadlineExceeded) {
			t.Fatalf("shared result %+v and %+v at %v, cutoff %v", got, next, time.Now(), cutoff)
		}
		close(release)
		<-target.closed
		if next := p.ShutdownContext(t.Context()); next != got {
			t.Fatalf("late confirmation changed %+v to %+v", got, next)
		}
	})
}

func TestManagedRootObservedAfterFinalCutoffStaysUnconfirmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		cleanup := &shortenableDeadline{Context: t.Context(), at: start.Add(3 * time.Second)}
		probe, release := make(chan struct{}), make(chan struct{})
		p, target := managedDeadlineFixture(nil, func() bool {
			close(probe)
			<-release
			return true
		})
		result := make(chan Termination, 1)
		go func() { result <- p.TerminateContext(cleanup) }()
		<-probe // Force was sent but neither root nor tree has been observed.
		time.Sleep(25 * time.Millisecond)
		p.recordManagedExit()
		cleanup.shorten(start.Add(20 * time.Millisecond))
		close(release)
		got := <-result
		<-target.closed
		if got.Scope != Unconfirmed || !errors.Is(got.Err, context.DeadlineExceeded) {
			t.Fatalf("late root evidence yielded %+v", got)
		}
	})
}

func TestManagedOutputClosedAfterFinalCutoffStaysTimedOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		cleanup := &shortenableDeadline{Context: t.Context(), at: start.Add(3 * time.Second)}
		pipes := managedDeadlinePipes(t)
		p, target := managedDeadlineFixture(pipes, func() bool { return true })
		release := make(chan struct{})
		target.holdClose = release
		result := make(chan Termination, 1)
		go func() { result <- p.TerminateContext(cleanup) }()
		<-target.closed // In-time tree proof has been recorded.
		_ = pipes.stdout.Close()
		time.Sleep(25 * time.Millisecond)
		_ = pipes.stderr.Close()
		cleanup.shorten(start.Add(20 * time.Millisecond))
		close(release) // Both pipe channels are ready when the worker resumes.
		got := <-result
		if got.Scope != Tree || !errors.Is(got.Err, context.DeadlineExceeded) || !strings.Contains(got.Err.Error(), "drain managed process output") {
			t.Fatalf("late stderr close yielded %+v", got)
		}
	})
}

type managedWorkCancelGate struct {
	context.Context
	release <-chan struct{}
}

func (work managedWorkCancelGate) Done() <-chan struct{} {
	<-work.release
	return work.Context.Done()
}

func TestManagedReleaseUsesBoundCutoffBeforeCancelCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cleanup := &shortenableDeadline{Context: t.Context()}
		work, cancel := context.WithCancel(WithTeardownContextSource(t.Context(), func() context.Context { return cleanup }))
		defer cancel()
		gate := make(chan struct{})
		defer close(gate)
		p, _ := managedDeadlineFixture(nil, func() bool { return false })
		interactive := &InteractiveProcess{Process: p}
		interactive.ShutdownOnCancel(managedWorkCancelGate{work, gate})
		synctest.Wait()
		cutoff := time.Now().Add(3 * time.Second)
		cleanup.shorten(cutoff)
		cancel()
		p.Release()
		got := p.ShutdownContext(t.Context())
		if got.Scope != Unconfirmed || !errors.Is(got.Err, context.DeadlineExceeded) || time.Now() != cutoff {
			t.Fatalf("automatic cleanup returned %+v at %v, published cutoff %v", got, time.Now(), cutoff)
		}
	})
}

func TestManagedExplicitForceEndsFirstGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		p, target := managedDeadlineFixture(nil, func() bool { return true })
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		grace := make(chan Termination, 1)
		go func() { grace <- p.ShutdownContext(ctx) }()
		<-target.soft
		time.Sleep(20 * time.Millisecond)
		result := p.TerminateContext(ctx)
		if result.Scope != Tree || result.Err != nil || <-grace != result || target.forcedAt != start.Add(20*time.Millisecond) {
			t.Fatalf("force did not share the first grace result: %+v at %v", result, target.forcedAt)
		}
	})
}
