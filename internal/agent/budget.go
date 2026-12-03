package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/providerconfig"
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
	stopped       bool
	timer         *time.Timer
	cancel        context.CancelCauseFunc
	run           *runLifetime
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
	b.expireIfDue(time.Now())
	if err := runExpiry(ctx); err != nil {
		return runContextError(ctx, err)
	}
	if b.maxIterations > 0 {
		if b.stepsLeft == 0 {
			return fmt.Errorf("turn reached %w=%d; send another message to continue", errMaxIterations, b.maxIterations)
		}
		b.stepsLeft--
	}
	return nil
}

func (b *runBudget) pause(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.expireIfDue(now)
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if b.waiters == 0 {
		b.timeLeft = b.deadline.Sub(now)
		b.timer.Stop()
	}
	b.waiters++
	return nil
}

func (b *runBudget) resume() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.waiters--
	if b.waiters == 0 && !b.stopped {
		b.deadline = time.Now().Add(b.timeLeft)
		b.timer.Reset(b.timeLeft)
	}
}

func (b *runBudget) expire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expireIfDue(time.Now())
}

// A callback from before a pause can arrive after resume. Check the current deadline.
func (b *runBudget) expireIfDue(now time.Time) {
	if b.stopped || b.waiters > 0 || now.Before(b.deadline) {
		return
	}
	b.stopped = true
	b.timer.Stop()
	cause := fmt.Errorf("turn reached %w=%s: %w", errMaxDuration, b.maxDuration, context.DeadlineExceeded)
	if b.run != nil {
		b.run.stop(b.deadline, cause)
	}
	b.cancel(cause)
}

func (b *runBudget) finish(ctx context.Context, err error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expireIfDue(time.Now())
	b.stopped = true
	b.timer.Stop()
	err = runContextError(ctx, err)
	b.cancel(nil)
	return err
}

func isRunLimit(err error) bool {
	return errors.Is(err, errMaxIterations) || errors.Is(err, errMaxDuration)
}
