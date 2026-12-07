package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

const (
	maxProtocolLine = 1 << 20
	maxVersionBytes = 512
	teardownWait    = 3 * time.Second
)

var (
	errProcessExit = errors.New("unexpected exit or EOF from Claude Code")
	errClosing     = errors.New("Claude Code session is closing")
)

func launchCommand(launch agentenv.Launch, args ...string) *exec.Cmd {
	cmd := exec.Command(launch.Path, args...)
	cmd.Dir, cmd.Env = launch.Dir, launch.Env
	return cmd
}

func startManaged(cmd *exec.Cmd) (*proctree.InteractiveProcess, error) {
	p, err := proctree.StartInteractive(cmd)
	if err != nil {
		return nil, errors.New("could not start managed Claude Code process")
	}
	// Drain stderr with bounded scratch space. Child diagnostics can contain secrets.
	go func() { _, _ = io.Copy(io.Discard, p.Stderr) }()
	return p, nil
}

func probeVersion(ctx context.Context, launch agentenv.Launch) (err error) {
	if err := workError(ctx); err != nil {
		return err
	}
	p, err := startManaged(launchCommand(launch, "--version"))
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := failureCleanup(ctx)
		defer cancel()
		err = errors.Join(err, reclaimError("Claude Code version probe", p.ShutdownContext(cleanup)))
	}()

	type output struct {
		data []byte
		err  error
	}
	out := make(chan output, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(p.Stdout, maxVersionBytes+1))
		out <- output{data, err}
		if len(data) > maxVersionBytes {
			_, _ = io.Copy(io.Discard, p.Stdout)
		}
	}()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case got := <-out:
		if got.err != nil || len(got.data) > maxVersionBytes {
			return errors.New("invalid or oversized version output")
		}
		if _, err := p.WaitContext(ctx); err != nil {
			if cause := workError(ctx); cause != nil {
				return cause
			}
			return errors.New("version probe exited unsuccessfully")
		}
		version := string(got.data)
		if line, ok := strings.CutSuffix(version, "\n"); ok {
			version = strings.TrimSuffix(line, "\r")
		}
		if version != PinnedVersion && version != PinnedVersion+" (Claude Code)" {
			return errors.New("expected Claude Code " + PinnedVersion)
		}
		return workError(ctx)
	}
}

type Handle struct {
	ref          string
	rules        driver.RuleBundle
	resuming     bool
	process      *proctree.InteractiveProcess
	work         context.Context
	stopping     chan struct{}
	stopOnce     sync.Once
	stopWork     func() bool
	ran          atomic.Bool
	userStarted  atomic.Bool
	turnUser     atomic.Pointer[userFrame]
	turnDone     chan struct{}
	turnFrames   chan streamFrame
	writeSlot    chan struct{}
	stdoutDone   chan struct{}
	streamFailed chan struct{}
	streamErr    error // published by closing streamFailed
	reclaimed    atomic.Pointer[proctree.Termination]
}

var _ driver.Handle = (*Handle)(nil)

func newHandle(work context.Context, process *proctree.InteractiveProcess, ref string) *Handle {
	h := &Handle{
		ref: ref, process: process, work: work, stopping: make(chan struct{}),
		turnDone: make(chan struct{}), turnFrames: make(chan streamFrame), writeSlot: make(chan struct{}, 1),
		stdoutDone: make(chan struct{}), streamFailed: make(chan struct{}),
	}
	// An already canceled work context can start the callback before AfterFunc returns.
	watchReady := make(chan struct{})
	h.stopWork = context.AfterFunc(work, func() {
		<-watchReady
		cleanup, cancel := failureCleanup(work)
		defer cancel()
		if h.ran.Load() {
			// RunTurn forwards binding cancellation and gives interrupt the first write.
			select {
			case <-h.turnDone:
			case <-h.stopping:
			case <-cleanup.Done():
			}
		}
		_ = h.shutdown(cleanup)
	})
	close(watchReady)
	return h
}

func (h *Handle) Ref() string { return h.ref }

func (h *Handle) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	err := h.shutdown(ctx)
	select {
	case <-h.streamFailed:
		return errors.Join(err, h.streamErr)
	default:
		return err
	}
}

func (h *Handle) shutdown(cleanup context.Context) error {
	// Keep Claude's three-second limit and any earlier live upstream cutoff.
	upstream := proctree.WithTeardownContextSource(context.Background(), func() context.Context { return cleanup })
	bounded, cancel := proctree.TeardownContext(upstream, time.Now().Add(teardownWait))
	defer cancel()
	defer h.stopWork()
	h.stopOnce.Do(func() { close(h.stopping) })
	// The managed process owns the single cleanup worker and keeps the earliest cutoff.
	result := h.process.ShutdownContext(bounded)
	if result.Err == nil {
		// Pipe closure can be observed before the reader finishes its last frame.
		select {
		case <-h.stdoutDone:
		case <-bounded.Done():
		}
	}
	h.reclaimed.Store(&result)
	return reclaimError("Claude Code session", result)
}

// ReclaimScope reports the result once the managed shutdown has returned.
func (h *Handle) ReclaimScope() string {
	if result := h.reclaimed.Load(); result != nil {
		return result.Scope
	}
	return proctree.Unconfirmed
}

func (h *Handle) readStdout(binding chan<- streamFrame, bound <-chan struct{}) {
	defer close(h.stdoutDone)
	r := bufio.NewReaderSize(h.process.Stdout, maxProtocolLine)
	var userReplayed, deliveredResult bool
	for {
		line, readErr := r.ReadSlice('\n')
		frame, err := h.decodeFrame(line, readErr)
		if err != nil {
			if err != io.EOF && !(err == errProcessExit && deliveredResult) {
				h.failStream(err)
			}
			break
		}
		select {
		case binding <- frame:
			continue
		case <-bound:
		case <-h.stopping:
			continue
		}
		if frame.Type == "control_request" {
			h.failStream(errControlRequest)
			break
		}
		if !frame.rootOf(h.ref) {
			continue
		}
		if !userReplayed {
			user := h.turnUser.Load()
			if user == nil {
				continue
			}
			// A matching replay proves the peer read this user frame in full.
			// Keep draining pre-replay output while stdin may still be blocked.
			if frame.replays(user) {
				userReplayed = true
			} else if !h.resuming && !user.ClientComposed && h.userStarted.Load() &&
				(frame.Type == "stream_event" || frame.Type == "assistant" || frame.Type == "result") {
				// A fresh non-handoff session has no resumed background tasks;
				// do not silently drop turn output if the replay arrives later.
				userReplayed = true
			} else {
				if user.ClientComposed && (frame.Type == "stream_event" || frame.Type == "assistant" || frame.Type == "result") {
					h.failStream(errors.New("Claude Code sent turn output before replaying the handoff message"))
					break
				}
				continue
			}
		}
		select {
		case h.turnFrames <- frame:
			// EOF after the root terminal frame is an orderly end of stdout.
			deliveredResult = deliveredResult || frame.Type == "result"
		case <-h.turnDone:
		case <-h.stopping:
		}
	}
	_, _ = io.Copy(io.Discard, r)
}

func (h *Handle) failStream(err error) {
	h.streamErr = err
	close(h.streamFailed)
	if !h.isStopping() {
		go func() { _ = h.shutdown(context.Background()) }()
	}
}

func (h *Handle) decodeFrame(line []byte, err error) (frame streamFrame, _ error) {
	switch {
	case errors.Is(err, bufio.ErrBufferFull):
		return frame, errors.New("Claude Code stdout line exceeds 1 MiB")
	case err != nil && h.isStopping():
		return frame, io.EOF
	case errors.Is(err, io.EOF) && len(line) == 0:
		return frame, errProcessExit
	case errors.Is(err, io.EOF):
		return frame, errors.New("truncated Claude Code stdout frame")
	case err != nil:
		return frame, errors.New("could not read Claude Code stdout")
	case !utf8.Valid(line) || json.Unmarshal(line, &frame) != nil || frame.Type == "":
		return frame, errors.New("invalid Claude Code stdout frame")
	default:
		return frame, nil
	}
}

func (h *Handle) send(ctx context.Context, message any, startTurn bool) error {
	if err := h.checkLive(ctx); err != nil {
		return err
	}
	line, err := json.Marshal(message)
	if err != nil || len(line)+1 > maxProtocolLine {
		return errors.New("invalid or oversized Claude Code input frame")
	}
	line = append(line, '\n')
	select {
	case h.writeSlot <- struct{}{}:
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-h.streamFailed:
		return h.streamErr
	case <-h.stopping:
		return h.checkLive(ctx)
	}
	finished := make(chan error, 1)
	go func() {
		defer func() { <-h.writeSlot }()
		if err := h.checkLive(ctx); err != nil {
			finished <- err
			return
		}
		if startTurn {
			h.userStarted.Store(true)
		}
		// Shutdown may need to terminate the child to free a blocked native write.
		if n, err := h.process.Stdin.Write(line); err != nil || n != len(line) {
			finished <- errors.New("could not write Claude Code stdin")
			return
		}
		finished <- nil
	}()
	select {
	case err := <-finished:
		if err != nil {
			if cause := h.checkLive(ctx); cause != nil {
				return cause
			}
		}
		return err
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-h.streamFailed:
		return h.streamErr
	case <-h.stopping:
		return h.checkLive(ctx)
	}
}

func (h *Handle) next(ctx context.Context, frames <-chan streamFrame) (streamFrame, error) {
	if err := h.checkLive(ctx); err != nil {
		return streamFrame{}, err
	}
	select {
	case frame := <-frames:
		return frame, nil
	case <-ctx.Done():
		return streamFrame{}, context.Cause(ctx)
	case <-h.streamFailed:
		return streamFrame{}, h.streamErr
	case <-h.process.Done():
		return streamFrame{}, errProcessExit
	}
}

func (h *Handle) nextTurn(ctx context.Context) (streamFrame, error) {
	if err := workError(ctx); err != nil {
		return streamFrame{}, err
	}
	// The reader publishes EOF after delivering the last frame. Root exit can
	// race with the last result still being read from the managed pipe.
	select {
	case frame := <-h.turnFrames:
		return frame, workError(ctx)
	case <-ctx.Done():
		return streamFrame{}, context.Cause(ctx)
	case <-h.streamFailed:
		return streamFrame{}, h.streamErr
	case <-h.stopping:
		return streamFrame{}, h.checkLive(ctx)
	}
}

func (h *Handle) checkLive(ctx context.Context) error {
	if err := workError(ctx); err != nil {
		return err
	}
	select {
	case <-h.streamFailed:
		return h.streamErr
	default:
	}
	select {
	case <-h.stopping:
		return errClosing
	case <-h.process.Done():
		return errProcessExit
	default:
		return nil
	}
}

func (h *Handle) isStopping() bool {
	select {
	case <-h.stopping:
		return true
	default:
		return false
	}
}

func workError(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func failureCleanup(ctx context.Context) (context.Context, context.CancelFunc) {
	trigger := time.Now()
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(trigger) {
		trigger = deadline
	}
	var signal driver.Cancellation
	if errors.As(context.Cause(ctx), &signal) && !signal.At.IsZero() && signal.At.Before(trigger) {
		trigger = signal.At
	}
	return proctree.TeardownContext(ctx, trigger.Add(teardownWait))
}

func reclaimError(process string, result proctree.Termination) error {
	if result.Err == nil {
		return nil
	}
	return &proctree.CleanupError{Process: process, Result: result}
}
