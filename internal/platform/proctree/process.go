// Package proctree starts reaping and terminates managed subprocesses.
package proctree

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"
)

const defaultTeardownBudget = 2 * time.Second

type deadlineKey struct{}
type teardownContextSource func() context.Context

// WithTeardownDeadline carries a shared cleanup deadline without canceling work.
func WithTeardownDeadline(ctx context.Context, deadline time.Time) context.Context {
	return context.WithValue(ctx, deadlineKey{}, deadline)
}

// WithTeardownDeadlineSource lets running work look up its cleanup deadline
// when cancellation occurs. A zero time leaves the local cleanup budget in effect.
func WithTeardownDeadlineSource(ctx context.Context, deadline func() time.Time) context.Context {
	return context.WithValue(ctx, deadlineKey{}, deadline)
}

// WithTeardownContextSource supplies the live cleanup context once teardown starts.
func WithTeardownContextSource(ctx context.Context, source func() context.Context) context.Context {
	return context.WithValue(ctx, deadlineKey{}, teardownContextSource(source))
}

// TeardownDeadline returns the carried deadline or starts the default budget.
func TeardownDeadline(ctx context.Context) time.Time {
	switch source := ctx.Value(deadlineKey{}).(type) {
	case time.Time:
		return source
	case func() time.Time:
		if deadline := source(); !deadline.IsZero() {
			return deadline
		}
	case teardownContextSource:
		if cleanup := source(); cleanup != nil {
			if deadline, ok := cleanup.Deadline(); ok {
				return deadline
			}
		}
	}
	return time.Now().Add(defaultTeardownBudget)
}

// TeardownContext bounds cleanup by deadline and any live teardown cancellation.
func TeardownContext(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if cleanup := liveTeardownContext(ctx); cleanup != nil {
		bounded, cancel := context.WithDeadline(cleanup, deadline)
		return boundedTeardownContext{Context: bounded, live: cleanup}, cancel
	}
	return context.WithDeadline(context.WithoutCancel(ctx), deadline)
}

type boundedTeardownContext struct {
	context.Context
	live context.Context
}

func (ctx boundedTeardownContext) Deadline() (time.Time, bool) {
	bound, _ := ctx.Context.Deadline()
	if deadline, ok := ctx.live.Deadline(); ok && deadline.Before(bound) {
		return deadline, true
	}
	return bound, true
}

func liveTeardownContext(ctx context.Context) context.Context {
	if source, ok := ctx.Value(deadlineKey{}).(teardownContextSource); ok {
		return source()
	}
	return nil
}

const (
	Tree        = "tree"
	RootOnly    = "root_only"
	Unconfirmed = "unconfirmed"
)

// Termination describes the scope of the termination operation and any failure.
type Termination struct {
	Scope string
	Err   error
}

// CleanupError carries the managed teardown evidence across a startup boundary.
type CleanupError struct {
	Process string
	Result  Termination
}

func (e *CleanupError) Error() string {
	return fmt.Sprintf("reclaim %s (%s): %v", e.Process, e.Result.Scope, e.Result.Err)
}

func (e *CleanupError) Unwrap() error { return e.Result.Err }

// Process owns the wait for one successfully started command.
type Process struct {
	root     *os.Process
	exited   chan struct{}
	exitedAt time.Time // published by closing exited for a managed process
	waited   chan struct{}
	state    *os.ProcessState
	waitErr  error
	managed  *managedProcess
	platformProcess
}

func newProcess(cmd *exec.Cmd) *Process {
	return &Process{root: cmd.Process, waited: make(chan struct{})}
}

func (p *Process) wait(cmd *exec.Cmd) {
	p.waitErr = cmd.Wait()
	p.state = cmd.ProcessState
	close(p.waited)
}

func (p *Process) recordManagedExit() {
	p.exitedAt = time.Now()
	close(p.exited)
}

// Done signals root exit independently of managed tree cleanup.
func (p *Process) Done() <-chan struct{} { return p.exited }

func (p *Process) Wait() (*os.ProcessState, error) {
	return p.WaitContext(context.Background())
}

// WaitContext waits for the command's exit status. Managed commands retain
// their Unix group identity until teardown has sent its last signal.
func (p *Process) WaitContext(ctx context.Context) (*os.ProcessState, error) {
	if p.managed == nil {
		p.allowWait()
	}
	if !await(ctx, p.waited) {
		return nil, context.Cause(ctx)
	}
	return p.state, p.waitErr
}

func await(ctx context.Context, done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-ctx.Done():
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
}

func (p *Process) Terminate(deadline time.Time) Termination {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	return p.TerminateContext(ctx)
}

func (p *Process) TerminateContext(cleanup context.Context) Termination {
	if p.managed == nil {
		return p.terminateUntracked(cleanup)
	}
	return p.closeManaged(cleanup, true)
}

// Release drops ownership. Managed cleanup continues even without a caller waiting.
func (p *Process) Release() {
	if p.managed == nil {
		p.releaseUntracked()
		return
	}
	p.beginManagedCleanup(nil, false)
}

func InputPipe() (parent, child *os.File, err error)  { return newPipe(false) }
func OutputPipe() (parent, child *os.File, err error) { return newPipe(true) }
