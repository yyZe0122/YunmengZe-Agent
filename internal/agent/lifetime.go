package agent

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

const teardownGrace = 3 * time.Second

type runLifetimeKey struct{}

// All work beneath one Engine entry point inherits this lifetime.
type runLifetime struct {
	ctx        context.Context
	callerCtx  context.Context
	cancel     context.CancelCauseFunc
	stopCaller func() bool

	mu       sync.Mutex
	trigger  time.Time
	cause    error
	cleanup  *runCleanup
	timer    *time.Timer
	finished bool
}

// Keep one cleanup context so a tighter deadline also applies to I/O that
// already started waiting with that context.
type runCleanup struct {
	context.Context
	run  *runLifetime
	done chan struct{}
	err  error
}

func (c *runCleanup) Deadline() (time.Time, bool) {
	c.run.mu.Lock()
	defer c.run.mu.Unlock()
	return c.run.trigger.Add(teardownGrace), true
}

func (c *runCleanup) Done() <-chan struct{} { return c.done }

func (c *runCleanup) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// The run lock serializes deadline expiry and normal finish.
func (c *runCleanup) close(err error) {
	if c.err == nil {
		c.err = err
		close(c.done)
	}
}

func lifetimeOf(ctx context.Context) *runLifetime {
	run, _ := ctx.Value(runLifetimeKey{}).(*runLifetime)
	return run
}

func newRunLifetime(ctx context.Context) (context.Context, *runLifetime) {
	base, cancel := context.WithCancelCause(ctx)
	run := &runLifetime{ctx: base, callerCtx: ctx, cancel: cancel}
	run.stopCaller = context.AfterFunc(ctx, func() {
		run.stop(cancellationTime(ctx), context.Cause(ctx))
	})
	return proctree.WithTeardownContextSource(context.WithValue(base, runLifetimeKey{}, run), run.cleanupContext), run
}

func teardownContext(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	ctx = proctree.WithTeardownDeadline(context.WithoutCancel(ctx), deadline)
	return context.WithDeadline(ctx, deadline)
}

// With an external deadline the trigger time is known even if its timer
// callback or a canceled worker was scheduled late.
func cancellationTime(ctx context.Context) time.Time {
	var signal driver.Cancellation
	if errors.As(context.Cause(ctx), &signal) {
		return signal.At
	}
	now := time.Now()
	if deadline, ok := ctx.Deadline(); ok && ctx.Err() == context.DeadlineExceeded && !deadline.After(now) {
		return deadline
	}
	return now
}

func observeTaskCancellation(ctx context.Context, hooks driver.TaskHooks) func() {
	if hooks.Cancel == nil {
		return func() {}
	}
	stop := context.AfterFunc(ctx, func() {
		hooks.Cancel(driver.Cancellation{At: cancellationTime(ctx), Cause: context.Cause(ctx)})
	})
	return func() { stop() }
}

func (r *runLifetime) cancellationContext() *runCleanup {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.finished {
		r.latchCaller()
	}
	return r.cleanup
}

func (r *runLifetime) cleanupContext() context.Context {
	if ctx := r.cancellationContext(); ctx != nil {
		return ctx
	}
	return nil
}

func (r *runLifetime) stop(trigger time.Time, cause error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished {
		return
	}
	r.latchCaller()
	r.latch(trigger, cause)
	r.cancel(cause)
}

// The absolute deadline can be observed before the caller publishes its cause.
// Record it for cleanup without canceling the run context with a guessed cause.
func (r *runLifetime) latchCaller() {
	if cause := context.Cause(r.callerCtx); cause != nil {
		r.latch(cancellationTime(r.callerCtx), cause)
	} else if deadline, ok := r.callerCtx.Deadline(); ok && !deadline.After(time.Now()) {
		r.latch(deadline, context.DeadlineExceeded)
	}
}

func (r *runLifetime) latch(trigger time.Time, cause error) {
	if !r.trigger.IsZero() && !trigger.Before(r.trigger) {
		if trigger.Equal(r.trigger) && r.cause == context.DeadlineExceeded {
			r.cause = cause
		}
		return
	}
	r.trigger, r.cause = trigger, cause
	if r.cleanup == nil {
		values := proctree.WithTeardownContextSource(context.WithoutCancel(r.ctx), r.cleanupContext)
		r.cleanup = &runCleanup{Context: values, run: r, done: make(chan struct{})}
	}
	remaining := time.Until(trigger.Add(teardownGrace))
	if remaining <= 0 {
		if r.timer != nil {
			r.timer.Stop()
		}
		r.cleanup.close(context.DeadlineExceeded)
	} else if r.timer == nil {
		r.timer = time.AfterFunc(remaining, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.cleanup.close(context.DeadlineExceeded)
		})
	} else {
		r.timer.Reset(remaining)
	}
}

func (r *runLifetime) finish() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finished = true
	r.stopCaller()
	if r.timer != nil {
		r.timer.Stop()
	}
	if r.cleanup != nil {
		r.cleanup.close(context.Canceled)
	}
	r.cancel(nil)
}

func (r *runLifetime) resultContext() context.Context {
	if ctx := r.cancellationContext(); ctx != nil {
		return ctx
	}
	// A child can hit its tool deadline while the root is still running.
	return r.ctx
}

func runExpired(ctx context.Context) bool { return runExpiry(ctx) != nil }

func runExpiry(ctx context.Context) error {
	if quota, ok := ctx.Value(taskBudgetKey{}).(*taskQuota); ok {
		quota.budget.mu.Lock()
		err := quota.pathExpiry(time.Now())
		quota.budget.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return contextExpiry(ctx)
}

func contextExpiry(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !deadline.After(time.Now()) {
		if run := lifetimeOf(ctx); run != nil {
			// A shorter deadline on a derived context only ends its local work.
			run.cancellationContext()
		}
		return context.DeadlineExceeded
	}
	return nil
}

func runContextError(ctx context.Context, err error) error {
	ctxCause := context.Cause(ctx)
	cause := ctxCause
	if run := lifetimeOf(ctx); run != nil {
		run.mu.Lock()
		if !run.finished {
			run.latchCaller()
		}
		if run.cause != nil {
			cause = run.cause
		}
		run.mu.Unlock()
	}
	if ctx.Err() == context.Canceled && ctxCause != nil && !errors.Is(ctxCause, cause) && !errors.Is(cause, ctxCause) {
		// A provider can wrap the cancellation that reached its context first.
		// Keep separate cleanup errors when the earlier trigger supersedes it.
		err = withoutRunCause(err, ctxCause)
		if !errors.Is(cause, context.Canceled) {
			err = withoutRunCause(err, context.Canceled)
		}
	}
	if cause == nil || errors.Is(err, cause) {
		return err
	}
	if err == nil || err == ctx.Err() || errors.Is(ctxCause, err) {
		return cause
	}
	return errors.Join(cause, err)
}

func withoutRunCause(err, cause error) error {
	if !errors.Is(err, cause) {
		return err
	}
	var joined interface{ Unwrap() []error }
	if !errors.As(err, &joined) {
		return nil
	}
	var kept []error
	for _, part := range joined.Unwrap() {
		kept = append(kept, withoutRunCause(part, cause))
	}
	return errors.Join(kept...)
}
