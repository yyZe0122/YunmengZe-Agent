package acp

import (
	"context"
	"sync"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

const (
	teardownWait   = 3 * time.Second
	reclaimReserve = 500 * time.Millisecond
	cutoffPoll     = 10 * time.Millisecond
)

type cleanupLimit struct {
	source  context.Context
	close   bool
	context context.Context
	release context.CancelFunc
}

// The protocol and proctree sample the same monotonically tightening deadline.
// proctree also uses it if it starts reclaiming before the receiver sees EOF.
type cleanupBudget struct {
	context.Context
	mu       sync.Mutex
	at, by   time.Time
	limits   []cleanupLimit
	finished bool
}

func (b *cleanupBudget) addWork(ctx context.Context) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.finished {
		b.limits = append(b.limits, cleanupLimit{source: ctx})
	}
}

func (b *cleanupBudget) started() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.at.IsZero()
}

func (b *cleanupBudget) start(at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.startLocked(at)
}

func (b *cleanupBudget) closeAt(ctx context.Context, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.finished {
		b.limits = append(b.limits, cleanupLimit{source: ctx, close: true})
		b.startLocked(at)
	}
}

func (b *cleanupBudget) startLocked(at time.Time) {
	if !b.finished && (b.at.IsZero() || at.Before(b.at)) {
		b.at = at
		b.tighten(at.Add(teardownWait))
	}
}

func (b *cleanupBudget) tighten(deadline time.Time) {
	if !deadline.IsZero() && (b.by.IsZero() || deadline.Before(b.by)) {
		b.by = deadline
	}
}

func (b *cleanupBudget) Deadline() (time.Time, bool) {
	_, by := b.times()
	return by, true
}

func (b *cleanupBudget) times() (time.Time, time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.limits {
		limit := &b.limits[i]
		if limit.context == nil {
			limit.context, limit.release = proctree.TeardownContext(limit.source, b.by)
		}
		if by, ok := limit.context.Deadline(); ok {
			b.tighten(by)
		}
		b.tighten(proctree.TeardownDeadline(deadlineLookup{limit.source, b.by}))
		if limit.context.Err() != nil {
			b.tighten(time.Now())
		}
		if limit.close {
			if by, ok := limit.source.Deadline(); ok {
				b.tighten(by)
			}
			if limit.source.Err() != nil {
				b.tighten(time.Now())
			}
		}
	}
	return b.at, b.by
}

// Extract a carried deadline or a deadline function without starting proctree's
// fallback timer. The live context source is already represented by TeardownContext.
type deadlineLookup struct {
	context.Context
	fallback time.Time
}

func (ctx deadlineLookup) Value(key any) any {
	switch source := ctx.Context.Value(key).(type) {
	case time.Time:
		return source
	case func() time.Time:
		if deadline := source(); !deadline.IsZero() {
			return deadline
		}
	}
	return ctx.fallback
}

func (b *cleanupBudget) protocolDeadline() time.Time {
	at, by := b.times()
	return by.Add(-min(reclaimReserve, max(0, by.Sub(at)/2)))
}

func (b *cleanupBudget) protocolContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithDeadline(context.Background(), b.protocolDeadline())
	go func() {
		tick := time.NewTicker(cutoffPoll)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				if !now.Before(b.protocolDeadline()) {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}

func (b *cleanupBudget) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, limit := range b.limits {
		if limit.release != nil {
			limit.release()
		}
	}
	b.limits, b.finished = nil, true
}
