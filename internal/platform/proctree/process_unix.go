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
)

type platformProcess struct {
	mu          sync.Mutex
	waitStarted bool
	autoReaped  bool
	watchErr    error
	reapOnce    sync.Once
	reap        chan struct{}
	releaseOnce sync.Once

	sentinel     *os.File
	sentinelDone chan struct{}
	sentinelErr  error
}

func Prepare(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// Start starts a managed command with a pipe to observe inherited handles.
func Start(cmd *exec.Cmd) (*Process, error) {
	return start(cmd, false, nil, nil)
}

func startManagedCommand(cmd *exec.Cmd, pipes *interactivePipes, cleanup func() context.Context) (*Process, error) {
	return start(cmd, true, pipes, cleanup)
}

func start(cmd *exec.Cmd, tracked bool, pipes *interactivePipes, cleanup func() context.Context) (*Process, error) {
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
	p := newUnixProcess(cmd, reader)
	if tracked {
		p.managed = newManaged(p, pipes, cleanup)
		go p.watchTracked(cmd)
	} else {
		go p.watch(cmd)
	}
	return p, nil
}

// Reap takes ownership of cmd.Wait for an already started command. Call Release
// after the last tree operation.
func Reap(cmd *exec.Cmd) *Process {
	p := newUnixProcess(cmd, nil)
	go p.watch(cmd)
	return p
}

func newUnixProcess(cmd *exec.Cmd, sentinel *os.File) *Process {
	p := newProcess(cmd)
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
	return p
}

func (p *Process) watch(cmd *exec.Cmd) {
	err := watchExit(p.root.Pid)
	autoReaped := false
	if err == nil {
		close(p.exited)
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

func (p *Process) releaseUntracked() {
	p.allowWait()
	p.releaseOnce.Do(p.closeTarget)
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

// The ordinary Shell/MCP path uses the inherited sentinel for its existing
// process cleanup behavior.
func (p *Process) terminateUntracked(ctx context.Context) Termination {
	groupErr := p.signalGroup()
	p.allowWait()
	if !await(ctx, p.exited) {
		return Termination{Scope: Unconfirmed, Err: errors.Join(groupErr, fmt.Errorf("wait for root exit: %w", context.Cause(ctx)))}
	}
	p.mu.Lock()
	watchErr := p.watchErr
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
	return Termination{Scope: Tree}
}

func (p *Process) watchTracked(cmd *exec.Cmd) {
	err := watchExit(p.root.Pid)
	if err == nil {
		p.recordManagedExit()
	}
	// A natural exit or an unavailable watcher both require the final group
	// signal. Only the cleanup worker can grant permission to reap.
	p.cleanupAfterRootExit()
	<-p.reap
	p.wait(cmd)
	if err != nil && p.state != nil {
		p.recordManagedExit()
	}
}

func (p *Process) softStop() (bool, error) {
	err := p.signalTrackedGroup(syscall.SIGTERM)
	return err == nil, err
}

func (p *Process) forceStop() error {
	err := p.signalTrackedGroup(syscall.SIGKILL)
	if err != nil {
		if killErr := p.root.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			err = errors.Join(err, fmt.Errorf("kill root process: %w", killErr))
		}
	}
	p.allowWait()
	return err
}

func (p *Process) signalTrackedGroup(signal syscall.Signal) error {
	if err := syscall.Kill(-p.root.Pid, signal); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("signal process group with %v: %w", signal, err)
	}
	return nil
}

func (p *Process) treeGone() (bool, error) {
	if !ready(p.waited) {
		return false, nil
	}
	err := syscall.Kill(-p.root.Pid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("check process group exit: %w", err)
	}
	return false, nil
}

func (p *Process) closeTarget() {
	if p.sentinel != nil {
		_ = p.sentinel.Close()
	}
}

func newPipe(parentReads bool) (parent, child *os.File, err error) {
	read, write, err := os.Pipe()
	if parentReads {
		return read, write, err
	}
	return write, read, err
}
