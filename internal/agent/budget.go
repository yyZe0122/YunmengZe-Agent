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
}

func newRunBudget(ctx context.Context, config providerconfig.ChatConfig) (context.Context, *runBudget) {
	duration := config.MaxDuration
	if duration <= 0 {
		duration = providerconfig.DefaultMaxDuration
	}
	ctx, cancel := context.WithCancelCause(ctx)
	b := &runBudget{
		maxIterations: config.MaxIterations, stepsLeft: config.MaxIterations,
		maxDuration: duration, deadline: time.Now().Add(duration), cancel: cancel,
	}
	b.mu.Lock()
	b.timer = time.AfterFunc(duration, b.expire)
	b.mu.Unlock()
	return ctx, b
}

// claim admits one logical model request. Standalone compaction has no turn budget.
func (b *runBudget) claim(ctx context.Context) error {
	if b == nil {
		return ctx.Err()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expireIfDue(time.Now())
	if err := context.Cause(ctx); err != nil {
		return err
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
	b.cancel(fmt.Errorf("turn reached %w=%s", errMaxDuration, b.maxDuration))
}

func (b *runBudget) finish() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expireIfDue(time.Now())
	b.stopped = true
	b.timer.Stop()
	b.cancel(nil)
}

func isRunLimit(err error) bool {
	return errors.Is(err, errMaxIterations) || errors.Is(err, errMaxDuration)
}

func runBudgetError(ctx context.Context, err error) error {
	cause := context.Cause(ctx)
	if !errors.Is(cause, errMaxDuration) || errors.Is(err, errMaxDuration) {
		return err
	}
	if err == nil || err == context.Canceled {
		return cause
	}
	return errors.Join(cause, err)
}
