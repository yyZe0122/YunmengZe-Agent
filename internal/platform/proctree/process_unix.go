//go:build !windows

package proctree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type platformProcess struct {
	mu          sync.Mutex
	retainGroup bool
	waitStarted bool
	autoReaped  bool
	watchErr    error
	reapOnce    sync.Once
	reap        chan struct{}

	sentinel     *os.File
	sentinelDone chan struct{}
	sentinelErr  error
}

func Prepare(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// Start starts a managed command with a pipe to observe inherited handles.
func Start(cmd *exec.Cmd) (*Process, error) {
	return start(cmd, false)
}

// StartTracked keeps the group identity until the caller completes teardown.
func StartTracked(cmd *exec.Cmd) (*Process, error) {
	return start(cmd, true)
}

func start(cmd *exec.Cmd, retainGroup bool) (*Process, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	Prepare(cmd)
	extra := cmd.ExtraFiles
	cmd.ExtraFiles = append(extra, writer)
	err = cmd.Start()
	cmd.ExtraFiles = extra
	_ = writer.Close()
	if err != nil {
		_ = reader.Close()
		return nil, err
	}
	return reap(cmd, reader, retainGroup), nil
}

// Reap takes ownership of cmd.Wait for an already started command. Call Release
// after the last tree operation.
func Reap(cmd *exec.Cmd) *Process { return reap(cmd, nil, false) }

func reap(cmd *exec.Cmd, sentinel *os.File, retainGroup bool) *Process {
	p := newProcess(cmd)
	p.retainGroup = retainGroup
	p.exited = make(chan struct{})
	p.reap = make(chan struct{})
	p.sentinel = sentinel
	if sentinel != nil {
		p.sentinelDone = make(chan struct{})
		go func() {
			_, p.sentinelErr = io.Copy(io.Discard, sentinel)
			close(p.sentinelDone)
		}()
	}
	go p.watch(cmd, retainGroup)
	return p
}

func (p *Process) watch(cmd *exec.Cmd, retainGroup bool) {
	err := watchExit(p.root.Pid)
	autoReaped := false
	if err == nil {
		close(p.exited)
		if retainGroup {
			<-p.reap
		} else {
			select {
			case <-p.reap:
			case <-p.sentinelDone:
				// An explicit wait may already have released the group identity.
				select {
				case <-p.reap:
				default:
					autoReaped = p.sentinelErr == nil
				}
			}
		}
	}
	// Disable numeric group signaling before Wait can give the PID back to
	// the kernel, including when an exit watcher is unavailable.
	p.mu.Lock()
	p.waitStarted, p.autoReaped, p.watchErr = true, autoReaped, err
	p.mu.Unlock()
	p.wait(cmd)
	if err != nil {
		close(p.exited)
	}
}

func (p *Process) allowWait() { p.reapOnce.Do(func() { close(p.reap) }) }

// Release drops the sentinel and arranges to reap the command on exit.
func (p *Process) Release() {
	p.allowWait()
	if p.sentinel != nil {
		_ = p.sentinel.Close()
	}
}

func (p *Process) signalGroup() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.waitStarted {
		if p.autoReaped {
			return nil
		}
		if p.watchErr == nil {
			return errors.New("process group identity released")
		}
		err := fmt.Errorf("process group identity unavailable: %w", p.watchErr)
		if killErr := p.root.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			return errors.Join(err, fmt.Errorf("kill root process: %w", killErr))
		}
		return err
	}
	if err := syscall.Kill(-p.root.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill process group: %w", err)
	}
	return nil
}

// TerminateContext attempts group termination and checks that the root and the
// inherited sentinel closed within ctx.
func (p *Process) TerminateContext(ctx context.Context) Termination {
	groupErr := p.signalGroup()
	p.allowWait()
	if !await(ctx, p.exited) {
		return Termination{Scope: Unconfirmed, Err: errors.Join(groupErr, fmt.Errorf("wait for root exit: %w", context.Cause(ctx)))}
	}
	p.mu.Lock()
	watchErr, autoReaped, retainGroup := p.watchErr, p.autoReaped, p.retainGroup
	p.mu.Unlock()
	if watchErr != nil && p.state == nil {
		return Termination{Scope: Unconfirmed, Err: errors.Join(groupErr, p.waitErr)}
	}
	if groupErr != nil {
		return Termination{Scope: RootOnly, Err: groupErr}
	}
	if p.sentinel != nil {
		if !await(ctx, p.sentinelDone) {
			return Termination{Scope: RootOnly, Err: fmt.Errorf("wait for process sentinel: %w", context.Cause(ctx))}
		}
		if p.sentinelErr != nil {
			return Termination{Scope: RootOnly, Err: fmt.Errorf("read process sentinel: %w", p.sentinelErr)}
		}
	}
	if retainGroup && !autoReaped {
		if !await(ctx, p.waited) {
			return Termination{Scope: Unconfirmed, Err: fmt.Errorf("wait for root reap: %w", context.Cause(ctx))}
		}
		if err := waitGroupGone(ctx, p.root.Pid); err != nil {
			return Termination{Scope: RootOnly, Err: err}
		}
	}
	return Termination{Scope: Tree}
}

func waitGroupGone(ctx context.Context, pgid int) error {
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		err := syscall.Kill(-pgid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("check process group exit: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for process group exit: %w", context.Cause(ctx))
		case <-poll.C:
		}
	}
}

func newPipe(parentReads bool) (parent, child *os.File, err error) {
	read, write, err := os.Pipe()
	if parentReads {
		return read, write, err
	}
	return write, read, err
}
