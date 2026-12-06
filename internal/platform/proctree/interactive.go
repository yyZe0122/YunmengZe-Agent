package proctree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// InteractiveProcess owns all three stdio pipes of a managed command.
// Read stdout and stderr independently, through EOF or the teardown cutoff.
type InteractiveProcess struct {
	*Process
	Stdin          io.WriteCloser
	Stdout, Stderr io.ReadCloser
}

// StartInteractive starts cmd with its own stdio. Use ShutdownOnCancel to
// tie the process to work cancellation and its live cleanup deadline.
func StartInteractive(cmd *exec.Cmd) (*InteractiveProcess, error) {
	if cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil {
		return nil, errors.New("interactive command must leave stdin, stdout and stderr unset")
	}
	if cmd.Cancel != nil {
		return nil, errors.New("managed command must leave cmd.Cancel unset")
	}
	var pipes interactivePipes
	var child [3]*os.File
	for i, stream := range []**processPipe{&pipes.stdin, &pipes.stdout, &pipes.stderr} {
		parent, end, err := newPipe(i != 0)
		if err != nil {
			pipes.close()
			return nil, fmt.Errorf("open interactive %s pipe: %w", []string{"stdin", "stdout", "stderr"}[i], err)
		}
		*stream = &processPipe{file: parent, done: make(chan struct{})}
		child[i] = end
		defer end.Close()
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = child[0], child[1], child[2]
	// The managed worker owns the cutoff. There are no os/exec copy goroutines.
	waitDelay := cmd.WaitDelay
	cmd.WaitDelay = 0
	p, err := startTracked(cmd, &pipes, nil)
	if err != nil {
		cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = nil, nil, nil, waitDelay
		pipes.close()
		return nil, err
	}
	return &InteractiveProcess{Process: p, Stdin: pipes.stdin, Stdout: pipes.stdout, Stderr: pipes.stderr}, nil
}

// ShutdownOnCancel binds the live cleanup source before watching cancellation.
func (p *InteractiveProcess) ShutdownOnCancel(work context.Context) {
	if source, ok := work.Value(deadlineKey{}).(teardownContextSource); ok {
		m := p.managed
		m.mu.Lock()
		if !m.started {
			m.defaultLimit = source
		} else if !ready(m.done) {
			m.addLimitLocked(source())
			m.notifyLocked()
		}
		m.mu.Unlock()
	}
	go func() {
		select {
		case <-p.managed.done:
		case <-work.Done():
			if cleanup := liveTeardownContext(work); cleanup != nil {
				p.ShutdownContext(cleanup)
				return
			}
			cleanup, cancel := TeardownContext(work, TeardownDeadline(work))
			defer cancel()
			p.ShutdownContext(cleanup)
		}
	}()
}

type interactivePipes struct {
	stdin, stdout, stderr *processPipe
}

func (p *interactivePipes) close() {
	for _, pipe := range []*processPipe{p.stdin, p.stdout, p.stderr} {
		if pipe != nil {
			_ = pipe.Close()
		}
	}
}

type processPipe struct {
	file   *os.File
	done   chan struct{}
	doneAt time.Time // published by closing done
	once   sync.Once
	err    error
}

func (p *processPipe) Read(b []byte) (int, error) {
	n, err := p.file.Read(b)
	if err != nil {
		_ = p.Close()
	}
	return n, err
}

func (p *processPipe) Write(b []byte) (int, error) { return p.file.Write(b) }

func (p *processPipe) Close() error {
	p.once.Do(func() {
		p.err = p.file.Close()
		p.doneAt = time.Now()
		close(p.done)
	})
	return p.err
}

func (p *processPipe) closedBy(deadline time.Time) bool {
	return ready(p.done) && !p.doneAt.After(deadline)
}
