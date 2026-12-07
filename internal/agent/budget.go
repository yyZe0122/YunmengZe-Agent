package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

var (
	errMaxIterations = errors.New("max_iterations")
	errMaxDuration   = errors.New("max_duration")
)

type runBudget struct {
	mu            sync.Mutex
	maxIterations int
	stepsLeft     int
	maxDuration   time.Duration
	timeLeft      time.Duration
	deadline      time.Time
	waiters       int
	rootPaused    bool
	stopCause     error
	timer         *time.Timer
	cancel        context.CancelCauseFunc
	run           *runLifetime
	tasks         map[driver.ParentRef]*taskQuota
}

type taskBudgetKey struct{}

// A child ceiling narrows claims on the same root meter. Each request still
// consumes the root's actual remainder under the same lock.
type taskQuota struct {
	budget       *runBudget
	parent       *taskQuota
	ctx          context.Context
	cancel       context.CancelCauseFunc
	stepsLeft    int
	limitedSteps bool
	timeLeft     time.Duration
	deadline     time.Time
	timer        *time.Timer
}

func (b *runBudget) taskContext(ctx, parent context.Context, call driver.ParentRef, limit driver.TaskBudget) (context.Context, context.CancelFunc) {
	stopDeadline := func() {}
	if deadline, ok := ctx.Deadline(); !limit.Deadline.IsZero() && (!ok || limit.Deadline.Before(deadline)) {
		ctx, stopDeadline = context.WithDeadline(ctx, limit.Deadline)
	}
	ancestor, _ := parent.Value(taskBudgetKey{}).(*taskQuota)
	ctx, cancel := context.WithCancelCause(ctx)
	quota := &taskQuota{
		budget: b, parent: ancestor, ctx: ctx, cancel: cancel, stepsLeft: limit.Steps,
		limitedSteps: limit.LimitedSteps, timeLeft: limit.Duration,
	}
	b.mu.Lock()
	b.tasks[call] = quota
	if b.waiters == 0 {
		quota.resume(time.Now())
	}
	b.mu.Unlock()
	return context.WithValue(ctx, taskBudgetKey{}, quota), func() {
		b.mu.Lock()
		delete(b.tasks, call)
		quota.stopTimer()
		cancel(nil)
		b.mu.Unlock()
		stopDeadline()
	}
}

// Quota state and timers share the root budget's lock and pause boundary.
func (q *taskQuota) remainingTime(at time.Time) time.Duration {
	if q.deadline.IsZero() {
		return q.timeLeft
	}
	return max(0, q.deadline.Sub(at))
}

func (q *taskQuota) pause(at time.Time) {
	q.expireIfDue(at)
	q.timeLeft = q.remainingTime(at)
	q.deadline = time.Time{}
	q.stopTimer()
}

func (q *taskQuota) resume(at time.Time) {
	if q.ctx.Err() != nil {
		return
	}
	q.deadline = at.Add(q.timeLeft)
	if q.timer == nil {
		q.timer = time.AfterFunc(time.Until(q.deadline), q.expire)
	} else {
		q.timer.Reset(time.Until(q.deadline))
	}
}

func (q *taskQuota) stopTimer() {
	if q.timer != nil {
		q.timer.Stop()
	}
}

func (q *taskQuota) expire() {
	q.budget.mu.Lock()
	defer q.budget.mu.Unlock()
	q.expireIfDue(time.Now())
}

func (q *taskQuota) expireIfDue(at time.Time) {
	if q.deadline.IsZero() || at.Before(q.deadline) || q.ctx.Err() != nil {
		return
	}
	q.stopTimer()
	q.cancel(driver.Cancellation{At: q.deadline, Cause: fmt.Errorf("%w: %w", driver.TaskBudgetExceeded, errMaxDuration)})
}

// The root budget lock covers every ancestor's effective clock.
func (q *taskQuota) pathExpiry(at time.Time) error {
	for current := q; current != nil; current = current.parent {
		current.expireIfDue(at)
		if cause := context.Cause(current.ctx); cause != nil {
			return cause
		}
	}
	return nil
}

func (b *runBudget) remainingTime(at time.Time) time.Duration {
	if b.waiters > 0 || b.rootPaused {
		return b.timeLeft
	}
	return max(0, b.deadline.Sub(at))
}

// The host's synchronous wait freezes just this invocation's clock. Both
// path checks and clock updates run under the same lock as step claims.
func (b *runBudget) interactionClock(bound driver.ParentRef, root bool) driver.InteractionClock {
	return func(call driver.ParentRef, at time.Time, pause bool) error {
		b.mu.Lock()
		defer b.mu.Unlock()
		if call != bound {
			return driver.TaskParentMismatch
		}
		now := time.Now()
		b.expireIfDue(now)
		if b.stopCause != nil {
			return b.stopCause
		}
		if root {
			if pause {
				b.pauseRoot(at)
			} else {
				b.resumeRoot(at)
				b.expireIfDue(now)
			}
			return b.stopCause
		}
		q, found := b.tasks[call]
		if !found {
			return driver.TaskParentMismatch
		}
		if err := q.pathExpiry(now); err != nil {
			return err
		}
		if pause {
			q.pause(at)
		} else {
			q.resume(at)
		}
		return q.pathExpiry(now)
	}
}

func (b *runBudget) bindTaskHooks(hooks driver.TaskHooks, root bool) {
	if hooks.BindMeter != nil {
		var budgetRoot driver.ParentRef
		if root {
			budgetRoot = hooks.Parent
		}
		hooks.BindMeter(func(call driver.ParentRef) (driver.BudgetSample, bool) {
			return b.sample(budgetRoot, call)
		})
	}
	if hooks.BindInteractionClock != nil {
		hooks.BindInteractionClock(b.interactionClock(hooks.Parent, root))
	}
}

func (b *runBudget) pauseRoot(at time.Time) {
	b.timeLeft = b.remainingTime(at)
	b.rootPaused = true
	b.timer.Stop()
}

func (b *runBudget) resumeRoot(at time.Time) {
	b.rootPaused = false
	b.deadline = at.Add(b.timeLeft)
	b.timer.Reset(time.Until(b.deadline))
}

func (b *runBudget) remaining() driver.BudgetSample {
	b.mu.Lock()
	defer b.mu.Unlock()
	at := time.Now()
	left := b.remainingTime(at)
	if b.stopCause != nil {
		left = 0
	}
	return driver.BudgetSample{At: at, Remaining: driver.TaskBudget{
		Steps: b.stepsLeft, LimitedSteps: b.maxIterations > 0, Duration: left,
	}}
}

func (b *runBudget) sample(root, call driver.ParentRef) (driver.BudgetSample, bool) {
	if call == root {
		return b.remaining(), true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	quota, ok := b.tasks[call]
	if !ok {
		return driver.BudgetSample{}, false
	}
	at := time.Now()
	left := quota.remainingTime(at)
	if quota.ctx.Err() != nil {
		left = 0
	}
	deadline, _ := quota.ctx.Deadline()
	return driver.BudgetSample{At: at, Remaining: driver.TaskBudget{
		Steps: quota.stepsLeft, LimitedSteps: quota.limitedSteps, Duration: left, Deadline: deadline,
	}}, true
}

func newRunBudget(ctx context.Context, config providerconfig.ChatConfig) (context.Context, *runBudget) {
	duration := config.MaxDuration
	if duration <= 0 {
		duration = providerconfig.DefaultMaxDuration
	}
	ctx, cancel := context.WithCancelCause(ctx)
	b := &runBudget{
		maxIterations: config.MaxIterations, stepsLeft: config.MaxIterations,
		maxDuration: duration, deadline: time.Now().Add(duration), cancel: cancel, run: lifetimeOf(ctx),
		tasks: make(map[driver.ParentRef]*taskQuota),
	}
	b.mu.Lock()
	b.timer = time.AfterFunc(time.Until(b.deadline), b.expire)
	b.mu.Unlock()
	return ctx, b
}

// claim admits one logical model request. Standalone compaction has no turn budget.
func (b *runBudget) claim(ctx context.Context) error {
	if b == nil {
		return runExpiry(ctx)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.expireIfDue(now)
	if b.stopCause != nil {
		return b.stopCause
	}
	quota, _ := ctx.Value(taskBudgetKey{}).(*taskQuota)
	if err := contextExpiry(ctx); err != nil {
		return runContextError(ctx, err)
	}
	if b.maxIterations > 0 && b.stepsLeft == 0 {
		return fmt.Errorf("turn reached %w=%d; send another message to continue", errMaxIterations, b.maxIterations)
	}
	if err := quota.pathExpiry(now); err != nil {
		return err
	}
	for current := quota; current != nil; current = current.parent {
		if current.limitedSteps && current.stepsLeft == 0 {
			return fmt.Errorf("%w: %w", driver.TaskBudgetExceeded, errMaxIterations)
		}
	}
	for current := quota; current != nil; current = current.parent {
		if current.limitedSteps {
			current.stepsLeft--
		}
	}
	if b.maxIterations > 0 {
		b.stepsLeft--
	}
	return nil
}

func (b *runBudget) pause(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.expireIfDue(now)
	if b.stopCause != nil {
		return b.stopCause
	}
	if quota, ok := ctx.Value(taskBudgetKey{}).(*taskQuota); ok {
		if err := quota.pathExpiry(now); err != nil {
			return err
		}
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if b.waiters == 0 {
		b.pauseRoot(now)
		for _, quota := range b.tasks {
			quota.pause(now)
		}
	}
	b.waiters++
	return nil
}

func (b *runBudget) resume() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.waiters--
	if b.waiters == 0 && b.stopCause == nil {
		now := time.Now()
		b.resumeRoot(now)
		for _, quota := range b.tasks {
			quota.resume(now)
		}
	}
}

func (b *runBudget) expire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expireIfDue(time.Now())
}

// A callback from before a pause can arrive after resume. Check the current deadline.
func (b *runBudget) expireIfDue(now time.Time) {
	if b.stopCause != nil || b.waiters > 0 || b.rootPaused || now.Before(b.deadline) {
		return
	}
	b.timer.Stop()
	cause := fmt.Errorf("turn reached %w=%s: %w", errMaxDuration, b.maxDuration, context.DeadlineExceeded)
	signal := driver.Cancellation{At: b.deadline, Cause: cause}
	b.stopCause = signal
	if b.run != nil {
		b.run.stop(b.deadline, signal)
	}
	b.cancel(signal)
}

func (b *runBudget) finish(ctx context.Context, err error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expireIfDue(time.Now())
	if b.stopCause == nil {
		b.stopCause = context.Canceled
	}
	b.timer.Stop()
	err = runContextError(ctx, err)
	b.cancel(nil)
	return err
}

func isRunLimit(err error) bool {
	return errors.Is(err, errMaxIterations) || errors.Is(err, errMaxDuration)
}
