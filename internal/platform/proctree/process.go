// Package proctree starts reaping and terminates managed subprocesses.
package proctree

import (
	"context"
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
	if source, ok := ctx.Value(deadlineKey{}).(teardownContextSource); ok {
		if cleanup := source(); cleanup != nil {
			return context.WithDeadline(cleanup, deadline)
		}
	}
	return context.WithDeadline(context.WithoutCancel(ctx), deadline)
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

// Process owns the wait for one successfully started command.
type Process struct {
	root    *os.Process
	exited  chan struct{}
	waited  chan struct{}
	state   *os.ProcessState
	waitErr error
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

// Done signals root exit. On Linux and Darwin the group can still be signaled
// until Wait, Release, or automatic reaping gives up its identity.
func (p *Process) Done() <-chan struct{} { return p.exited }

func (p *Process) Wait() (*os.ProcessState, error) {
	return p.WaitContext(context.Background())
}

// WaitContext requests the final reap and waits for the command's exit status.
// Reaping continues if ctx expires first.
func (p *Process) WaitContext(ctx context.Context) (*os.ProcessState, error) {
	p.allowWait()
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

func InputPipe() (parent, child *os.File, err error)  { return newPipe(false) }
func OutputPipe() (parent, child *os.File, err error) { return newPipe(true) }
