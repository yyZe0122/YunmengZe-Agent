package core

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

// The scheduler and cancellation decisions use Core.mu. The committed tree
// uses turnTree.mu. A tree writer may take Core.mu, never the reverse.
type scheduledCall struct {
	run      *turn
	ref      driver.ParentRef
	parent   *scheduledCall
	ctx      *workContext
	cancel   context.CancelCauseFunc
	cleanup  *callCleanup
	deadline *time.Timer
	done     chan struct{}
	settle   func(driver.TaskResult) // protected by turnTree.mu
	wait     *interactionWait        // writes hold both locks; either lock allows reads
	clock    driver.InteractionClock // protected by turnTree.mu
	meter    driver.BudgetMeter      // protected by turnTree.mu

	resume            chan struct{}
	grantedAt         time.Time
	meterDeadline     time.Time
	effectiveDeadline time.Time
	pausedDuration    time.Duration
	pausedForHuman    bool
	held              bool
	launched          bool
	sealed            bool
	retired           bool
	reason            cancelReason
}

type slotGrant struct {
	call  *scheduledCall
	ready chan struct{}
}

type workContext struct {
	context.Context
	deadline time.Time
}

func (ctx *workContext) Deadline() (time.Time, bool) { return ctx.deadline, !ctx.deadline.IsZero() }

// The cutoff can tighten while a handle close or a commit is already waiting.
type callCleanup struct {
	core     *Core
	done     chan struct{}
	deadline time.Time
	timer    *time.Timer
	expired  bool
}

func (ctx *callCleanup) Deadline() (time.Time, bool) {
	ctx.core.mu.Lock()
	defer ctx.core.mu.Unlock()
	return ctx.deadline, !ctx.deadline.IsZero()
}

func (ctx *callCleanup) Done() <-chan struct{} { return ctx.done }
func (ctx *callCleanup) Value(any) any         { return nil }

func (ctx *callCleanup) Err() error {
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func (ctx *callCleanup) tightenLocked(deadline time.Time) {
	if !ctx.deadline.IsZero() && !deadline.Before(ctx.deadline) {
		return
	}
	ctx.deadline = deadline
	expire := func() {
		if !ctx.expired && !time.Now().Before(ctx.deadline) {
			ctx.expired = true
			close(ctx.done)
		}
	}
	if remaining := time.Until(deadline); remaining <= 0 {
		expire()
	} else if ctx.timer == nil {
		ctx.timer = time.AfterFunc(remaining, func() {
			ctx.core.mu.Lock()
			defer ctx.core.mu.Unlock()
			expire()
		})
	} else {
		ctx.timer.Reset(remaining)
	}
}

func (c *Core) newCallLocked(r *turn, ref driver.ParentRef, parent *scheduledCall, at time.Time, budget budgetRecord) *scheduledCall {
	cleanup := &callCleanup{core: c, done: make(chan struct{})}
	base := proctree.WithTeardownContextSource(context.Background(), func() context.Context { return cleanup })
	work, cancel := context.WithCancelCause(base)
	call := &scheduledCall{
		run: r, ref: ref, parent: parent, ctx: &workContext{Context: work, deadline: budget.Deadline}, cancel: cancel,
		cleanup: cleanup, done: make(chan struct{}),
		effectiveDeadline: at.Add(budget.Duration),
	}
	r.calls[ref.TaskID] = call
	if parent != nil && parent.reason != "" {
		call.reason = cancelSubtree
		call.cleanup.tightenLocked(parent.cleanup.deadline)
		cancel(context.Cause(parent.ctx))
	} else {
		c.armCallDeadlineLocked(call)
	}
	return call
}

func (call *scheduledCall) wallDeadline() time.Time {
	wall := call.ctx.deadline
	if !call.meterDeadline.IsZero() && (wall.IsZero() || call.meterDeadline.Before(wall)) {
		wall = call.meterDeadline
	}
	if w := call.wait; w != nil && !w.deadline.IsZero() && (wall.IsZero() || w.deadline.Before(wall)) {
		wall = w.deadline
	}
	return wall
}

func (call *scheduledCall) nextDeadline() time.Time {
	wall, effective := call.wallDeadline(), call.effectiveDeadline
	if !effective.IsZero() && (wall.IsZero() || effective.Before(wall)) {
		return effective
	}
	return wall
}

func (call *scheduledCall) remainingDuration(at time.Time) time.Duration {
	if call.effectiveDeadline.IsZero() {
		return call.pausedDuration
	}
	return max(0, call.effectiveDeadline.Sub(at))
}

// A Native meter can cover several calls in its own budget segment. Use the
// nearest meter that recognizes this exact admission. The tree lock is held.
func (call *scheduledCall) sampleMeter() (driver.BudgetSample, bool) {
	for owner := call; owner != nil; owner = owner.parent {
		if owner.meter != nil {
			if sample, ok := owner.meter(call.ref); ok {
				return sample, true
			}
		}
	}
	return driver.BudgetSample{}, false
}

// A legacy meter can narrow the active clock before the first human wait and
// always constrains the call's absolute wall deadline.
func (c *Core) tightenMeterBudgetLocked(call *scheduledCall, sample driver.BudgetSample) {
	changed := false
	if !sample.Remaining.Deadline.IsZero() && (call.meterDeadline.IsZero() || sample.Remaining.Deadline.Before(call.meterDeadline)) {
		call.meterDeadline = sample.Remaining.Deadline
		changed = true
	}
	if !call.pausedForHuman {
		at := sample.At
		if at.IsZero() {
			at = time.Now()
		}
		if deadline := at.Add(sample.Remaining.Duration); call.effectiveDeadline.IsZero() || deadline.Before(call.effectiveDeadline) {
			call.effectiveDeadline = deadline
			changed = true
		}
	}
	if changed {
		c.armCallDeadlineLocked(call)
	}
}

func (c *Core) armCallDeadlineLocked(call *scheduledCall) {
	if at := call.nextDeadline(); at.IsZero() {
		if call.deadline != nil {
			call.deadline.Stop()
		}
	} else if call.deadline != nil {
		call.deadline.Reset(time.Until(at))
	} else {
		call.deadline = time.AfterFunc(time.Until(at), func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.expireCallLocked(call, time.Now())
			c.grantSlotsLocked()
		})
	}
}

func (c *Core) expireCallLocked(call *scheduledCall, now time.Time) {
	if call.parent != nil {
		c.expireCallLocked(call.parent, now)
	}
	if deadline := call.nextDeadline(); !call.retired && call.reason == "" && !deadline.IsZero() && !deadline.After(now) {
		if deadline.Equal(call.wallDeadline()) {
			c.cancelCallLocked(call, cancelDeadline, driver.Cancellation{At: deadline, Cause: context.DeadlineExceeded})
		} else {
			c.cancelCallLocked(call, cancelFailure, driver.Cancellation{At: deadline, Cause: driver.TaskBudgetExceeded})
		}
	}
}

func withinCall(candidate, ancestor *scheduledCall) bool {
	for ; candidate != nil; candidate = candidate.parent {
		if candidate == ancestor {
			return true
		}
	}
	return false
}

func (c *Core) cancelCallLocked(call *scheduledCall, reason cancelReason, signal driver.Cancellation) {
	if call.retired {
		return
	}
	first := !call.sealed && call.reason == ""
	for _, member := range call.run.calls {
		if member.retired || !withinCall(member, call) {
			continue
		}
		local := signal
		if deadline := member.nextDeadline(); !deadline.IsZero() && deadline.Before(signal.At) {
			local = driver.Cancellation{At: deadline, Cause: driver.TaskBudgetExceeded}
			if deadline.Equal(member.wallDeadline()) {
				local.Cause = context.DeadlineExceeded
			}
		}
		member.cleanup.tightenLocked(local.At.Add(closeGrace))
		if !member.sealed && member.reason == "" {
			member.reason = cancelSubtree
			if member == call {
				member.reason = reason
			}
			member.cancel(local)
		}
	}
	c.ready = slices.DeleteFunc(c.ready, func(entry slotGrant) bool { return withinCall(entry.call, call) })
	if first {
		r := call.run
		r.cancellations = append(r.cancellations, call)
		c.workers.Go(func() {
			t := r.tree
			if !t.mu.lockUntil(call.cleanup) {
				return
			}
			defer t.mu.Unlock()
			c.writeCancellations(t, r)
			c.finishCancelledAdmissions(t, r)
		})
	}
}

func (c *Core) allowedLocked(call *scheduledCall) bool {
	return c.allowedAtLocked(call, time.Now())
}

func (c *Core) allowedAtLocked(call *scheduledCall, at time.Time) bool {
	if c.closing || call.retired || call.sealed || call.reason != "" {
		return false
	}
	c.expireCallLocked(call, at)
	return call.reason == ""
}

func (c *Core) grantSlotsLocked() {
	for !c.closing && c.slots < c.slotLimit && len(c.ready) != 0 {
		entry := c.ready[0]
		c.ready[0] = slotGrant{}
		c.ready = c.ready[1:]
		call := entry.call
		at := time.Now()
		if c.allowedAtLocked(call, at) {
			call.held, call.grantedAt = true, at
			if call.wait != nil {
				// Cover the running append while the driver's own clock is paused.
				call.effectiveDeadline = at.Add(call.pausedDuration)
				call.pausedDuration = 0
				c.armCallDeadlineLocked(call)
			}
			c.slots++
			close(entry.ready)
		}
	}
}

func (c *Core) releaseSlotLocked(call *scheduledCall) {
	if call.held {
		call.held = false
		c.slots--
	}
}

func (c *Core) canExecute(call *scheduledCall) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return call.held && c.allowedLocked(call)
}

func (c *Core) waitSlot(call *scheduledCall, ready <-chan struct{}) bool {
	select {
	case <-call.ctx.Done():
		return false
	case <-ready:
		return c.canExecute(call)
	}
}

func (c *Core) writeCancellations(t *turnTree, r *turn) {
	for t.problem == nil && t.lease.Load() == r {
		c.mu.Lock()
		if len(r.cancellations) == 0 {
			c.mu.Unlock()
			return
		}
		call := r.cancellations[0]
		r.cancellations[0] = nil
		r.cancellations = r.cancellations[1:]
		reason := call.reason
		c.mu.Unlock()
		// A clean root interruption is journaled by run.finished. A scope
		// with pending work needs a cancellation marker to retire that work.
		if reason == cancelBackendInterrupted && call.parent == nil &&
			t.state.calls[call.ref.TaskID].state == running && !t.state.liveChildren(call.ref.TaskID) {
			continue
		}
		row := taskCancelRecord{RunID: r.id, TaskID: call.ref.TaskID, Seq: call.ref.Seq, Reason: reason}
		if _, err := c.commitCleanup(call, taskCancel, row); err != nil && err != errAppendDeadline {
			c.stopTree(t, err)
		}
	}
}

// CancelSubtree seals one invocation without taking the tree writer's lock.
func (c *Core) CancelSubtree(ref driver.ParentRef) error {
	if !idPattern.MatchString(ref.TreeID) || !idPattern.MatchString(ref.TaskID) || ref.Seq <= 0 {
		return selectionFailure(driver.TaskParentMismatch)
	}
	if !c.beginActivity() {
		return errClosing
	}
	defer c.endActivity()
	t := c.tree(ref.TreeID)
	defer c.releaseTree(t)
	r := t.lease.Load()
	c.mu.Lock()
	if r != nil && r.id == ref.RunID {
		if call := r.calls[ref.TaskID]; call != nil && call.ref == ref {
			if !call.sealed {
				now := time.Now()
				c.expireCallLocked(call, now)
				c.cancelCallLocked(call, cancelSubtree, driver.Cancellation{At: now, Cause: context.Canceled})
				c.grantSlotsLocked()
			}
			c.mu.Unlock()
			return nil
		}
	}
	c.mu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := t.state; s != nil && s.active == "" && s.lastRun == ref.RunID && s.calls[ref.TaskID].seq == ref.Seq {
		return nil
	}
	return selectionFailure(driver.TaskParentMismatch)
}

const errTeardownDeadline = localipc.CommandError("deadline_exceeded")

func (c *Core) runningCommand(t *turnTree, id string, cancel bool) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := t.lease.Load()
	if r == nil || r.id != id || r.root == nil || r.root.retired {
		return false, nil
	}
	if cancel {
		if r.root.sealed && r.root.reason == "" {
			return false, nil // A natural terminal write still determines the result.
		}
		// A sealed cancellation still owns teardown until the lease is released.
		now := time.Now()
		c.expireCallLocked(r.root, now)
		c.cancelCallLocked(r.root, cancelRun, driver.Cancellation{At: now, Cause: context.Canceled})
		c.grantSlotsLocked()
		return true, nil
	}
	for _, call := range r.calls {
		if d := call.cleanup.deadline; !call.retired && !d.IsZero() && !time.Now().Before(d) {
			return true, commandError(errTeardownDeadline, context.DeadlineExceeded)
		}
	}
	return false, nil
}

func (c *Core) sealCallLocked(call *scheduledCall, err error) string {
	c.expireCallLocked(call, time.Now())
	var signal driver.Cancellation
	if call.reason == "" && errors.As(err, &signal) {
		c.cancelCallLocked(call, cancelFailure, signal)
	}
	call.sealed = true
	switch {
	case call.reason == cancelFailure:
		return failed
	case call.reason != "":
		return cancelled
	case err != nil:
		return failed
	default:
		return completed
	}
}

func (c *Core) retireCallLocked(call *scheduledCall) {
	call.retired = true
	if call.deadline != nil {
		call.deadline.Stop()
	}
	if call.cleanup.timer != nil {
		call.cleanup.timer.Stop()
	}
	call.cancel(nil)
	c.releaseSlotLocked(call)
	close(call.done)
}
