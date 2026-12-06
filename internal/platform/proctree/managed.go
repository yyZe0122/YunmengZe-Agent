package proctree

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"time"
)

const (
	maxGrace    = 250 * time.Millisecond
	processPoll = 10 * time.Millisecond
)

// StartTracked starts a command in a Job or in a new Unix process group.
func StartTracked(cmd *exec.Cmd) (*Process, error) {
	return StartTrackedWithCleanup(cmd, nil)
}

// StartTrackedWithCleanup supplies a cleanup context for automatic teardown on
// root exit or release. The source is called only if teardown has yet to start.
func StartTrackedWithCleanup(cmd *exec.Cmd, cleanup func() context.Context) (*Process, error) {
	return startTracked(cmd, nil, cleanup)
}

func startTracked(cmd *exec.Cmd, pipes *interactivePipes, cleanup func() context.Context) (*Process, error) {
	if cmd.Cancel != nil {
		return nil, errors.New("managed command must leave cmd.Cancel unset")
	}
	return startManagedCommand(cmd, pipes, cleanup)
}

// A single worker owns every operation on the Job or process group. The
// platform's root waiter observes exit independently of this worker.
type managedTarget interface {
	softStop() (bool, error)
	forceStop() error
	treeGone() (bool, error)
	closeTarget()
}

type managedProcess struct {
	target        managedTarget
	pipes         *interactivePipes
	defaultLimit  func() context.Context
	done, changed chan struct{}

	mu          sync.Mutex
	started     bool
	force       bool
	deadline    time.Time
	cancelCause error
	limits      []context.Context
	unwatch     []func() bool
	treeAt      time.Time
	confirmErr  error
	stopErr     error
	result      Termination
}

func newManaged(target managedTarget, pipes *interactivePipes, cleanup func() context.Context) *managedProcess {
	return &managedProcess{
		target: target, pipes: pipes, defaultLimit: cleanup,
		done: make(chan struct{}), changed: make(chan struct{}),
	}
}

// ShutdownContext requests a bounded graceful shutdown, escalating to a
// forced stop when the grace period expires. It returns the shared result.
func (p *Process) ShutdownContext(cleanup context.Context) Termination {
	if p.managed == nil {
		return p.terminateUntracked(cleanup)
	}
	return p.closeManaged(cleanup, false)
}

func (p *Process) closeManaged(cleanup context.Context, force bool) Termination {
	p.beginManagedCleanup(cleanup, force)
	<-p.managed.done
	return p.managed.result
}

func (p *Process) beginManagedCleanup(cleanup context.Context, force bool) {
	m := p.managed
	m.mu.Lock()
	defer m.mu.Unlock()
	if ready(m.done) {
		return
	}
	if !m.started {
		p.startManagedCleanupLocked(cleanup, force)
		return
	}
	m.addLimitLocked(cleanup)
	m.force = m.force || force
	m.notifyLocked()
}

// An idle tree must be reclaimed when its root exits. A root that exits during
// graceful shutdown leaves the worker's existing grace period in effect.
func (p *Process) cleanupAfterRootExit() {
	m := p.managed
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.started {
		p.startManagedCleanupLocked(nil, true)
	}
}

func (p *Process) startManagedCleanupLocked(cleanup context.Context, force bool) {
	m := p.managed
	if m.defaultLimit != nil {
		m.addLimitLocked(m.defaultLimit())
	}
	m.addLimitLocked(cleanup)
	m.updateCutoffLocked()
	m.started, m.force = true, force
	go p.runManagedCleanup()
	go p.publishAtCutoff()
}

func (m *managedProcess) addLimitLocked(cleanup context.Context) {
	if cleanup != nil {
		m.limits = append(m.limits, cleanup)
		m.unwatch = append(m.unwatch, context.AfterFunc(cleanup, m.wake))
	}
}

func (m *managedProcess) wake() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.notifyLocked()
}

func (m *managedProcess) notifyLocked() {
	close(m.changed)
	m.changed = make(chan struct{})
}

type managedCutoff struct {
	deadline time.Time
	err      error
	force    bool
	changed  <-chan struct{}
}

func (m *managedProcess) cutoff() managedCutoff {
	m.mu.Lock()
	defer m.mu.Unlock()
	err := m.updateCutoffLocked()
	return managedCutoff{m.deadline, err, m.force, m.changed}
}

// Sample the first live deadline before using the local budget. Subsequent
// changes to a live Core cleanup context can only tighten that cutoff.
func (m *managedProcess) updateCutoffLocked() error {
	haveDeadline := m.started
	for _, ctx := range m.limits {
		if deadline, ok := ctx.Deadline(); ok && (!haveDeadline || deadline.Before(m.deadline)) {
			m.deadline, m.cancelCause, haveDeadline = deadline, nil, true
		}
		if cause := context.Cause(ctx); cause != nil {
			if now := time.Now(); !haveDeadline || now.Before(m.deadline) {
				m.deadline, m.cancelCause, haveDeadline = now, cause, true
			}
		}
	}
	if !haveDeadline {
		m.deadline = time.Now().Add(defaultTeardownBudget)
	}
	if time.Now().Before(m.deadline) {
		return nil
	}
	if m.cancelCause != nil {
		return m.cancelCause
	}
	return context.DeadlineExceeded
}

func (c managedCutoff) pause(until time.Time, event <-chan struct{}) {
	timer := time.NewTimer(min(processPoll, time.Until(until)))
	defer timer.Stop()
	select {
	case <-event:
	case <-c.changed:
	case <-timer.C:
	}
}

// The cutoff can publish while the worker is inside a platform operation.
// Only the worker touches the Job, process group and owned pipes.
func (p *Process) publishAtCutoff() {
	m := p.managed
	for !ready(m.done) {
		cutoff := m.cutoff()
		if cutoff.err != nil {
			p.publishManagedResult()
			return
		}
		cutoff.pause(cutoff.deadline, m.done)
	}
}

func (p *Process) runManagedCleanup() {
	m := p.managed
	graceStart, cutoff := time.Now(), m.cutoff()
	var treeAt time.Time
	grace := m.pipes != nil
	if m.pipes != nil {
		// A close can wait for an in-flight Windows write to finish. The
		// worker must be able to kill the child and free its end of the pipe.
		go func() { _ = m.pipes.stdin.Close() }()
	} else if cutoff.err == nil && !cutoff.force {
		var softErr error
		grace, softErr = m.target.softStop()
		m.recordStopError(softErr)
	}
	if grace {
		treeAt = m.waitGrace(graceStart, p.exited)
	}
	var confirmErr error
	if treeAt.IsZero() {
		// Initiate the safe final stop even at an already expired cutoff.
		m.recordStopError(m.target.forceStop())
		treeAt, confirmErr = m.confirmTree()
	}
	m.mu.Lock()
	m.treeAt, m.confirmErr = treeAt, confirmErr
	m.mu.Unlock()
	m.target.closeTarget()

	if m.pipes != nil {
		m.waitForPipes()
	}
	p.publishManagedResult()
	if m.pipes != nil {
		// Publish the drain evidence before forcing any remaining pipes closed.
		_ = m.pipes.stdout.Close()
		_ = m.pipes.stderr.Close()
	}
}

func (m *managedProcess) recordStopError(err error) {
	if err == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopErr = errors.Join(m.stopErr, err)
}

func (p *Process) publishManagedResult() {
	m := p.managed
	m.mu.Lock()
	defer m.mu.Unlock()
	if ready(m.done) {
		return
	}
	cutoffErr := m.updateCutoffLocked()
	scope := Unconfirmed
	var scopeErr error
	switch {
	case !m.treeAt.IsZero() && !m.treeAt.After(m.deadline):
		scope = Tree
	case ready(p.exited) && !p.exitedAt.After(m.deadline):
		scope = RootOnly
	}
	if scope != Tree {
		cause := m.confirmErr
		if cutoffErr != nil && !errors.Is(cause, cutoffErr) {
			cause = errors.Join(cause, cutoffErr)
		}
		scopeErr = fmt.Errorf("confirm managed process tree exit: %w", cause)
	}
	var finishErr error
	if cutoffErr != nil {
		if m.pipes != nil && (!m.pipes.stdout.closedBy(m.deadline) || !m.pipes.stderr.closedBy(m.deadline)) {
			finishErr = fmt.Errorf("drain managed process output: %w", cutoffErr)
		} else if scope == Tree {
			finishErr = fmt.Errorf("finish managed process cleanup: %w", cutoffErr)
		}
	}
	m.result = Termination{Scope: scope, Err: errors.Join(scopeErr, m.stopErr, finishErr)}
	for _, stop := range m.unwatch {
		stop()
	}
	m.unwatch, m.limits, m.defaultLimit = nil, nil, nil
	close(m.done)
}

func (m *managedProcess) waitGrace(start time.Time, exited <-chan struct{}) time.Time {
	for {
		cutoff := m.cutoff()
		grace := start.Add(min(maxGrace, max(0, cutoff.deadline.Sub(start))/2))
		if cutoff.force || cutoff.err != nil || !time.Now().Before(grace) {
			return time.Time{}
		}
		wakeOn := exited
		if ready(exited) {
			wakeOn = nil
			// On Unix the exited group leader is retained until the final
			// signal, so its tree cannot be confirmed during grace.
			if gone, err := m.target.treeGone(); err == nil && gone {
				if at := time.Now(); !at.After(m.cutoff().deadline) {
					return at
				}
			}
		}
		cutoff.pause(grace, wakeOn)
	}
}

func (m *managedProcess) confirmTree() (time.Time, error) {
	for {
		cutoff := m.cutoff()
		if cutoff.err != nil {
			return time.Time{}, cutoff.err
		}
		gone, err := m.target.treeGone()
		if err != nil {
			return time.Time{}, err
		}
		if gone {
			return time.Now(), nil
		}
		cutoff.pause(cutoff.deadline, nil)
	}
}

func (m *managedProcess) waitForPipes() {
	for _, pipe := range []*processPipe{m.pipes.stdout, m.pipes.stderr, m.pipes.stdin} {
		for !ready(pipe.done) {
			cutoff := m.cutoff()
			if cutoff.err != nil {
				return
			}
			cutoff.pause(cutoff.deadline, pipe.done)
		}
	}
}

func ready(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}
