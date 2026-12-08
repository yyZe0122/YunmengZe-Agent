package acp

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

const (
	maxProtocolLine  = 1 << 20
	maxRequestID     = 1<<53 - 1
	maxStderrCapture = 4 << 10
	teardownWait     = 3 * time.Second
	replyWait        = 250 * time.Millisecond
)

var (
	errProcessExit   = errors.New("unexpected ACP process exit")
	errStdoutEOF     = errors.New("unexpected ACP stdout EOF")
	errClosing       = errors.New("ACP session is closing")
	errInvalidFrame  = errors.New("invalid ACP JSON-RPC frame")
	errClientRequest = errors.New("ACP Agent requested an unsupported client operation")
)

type transport struct {
	process *proctree.InteractiveProcess
	// The binder and then the idle watcher each own the stream in turn.
	incoming chan rpcMessage
	usedIDs  map[int64]struct{} // owned by the binder
	pending  atomic.Int64

	failed   chan struct{}
	stopping chan struct{}
	stop     sync.Once
	terminal atomic.Pointer[driver.Cancellation] // first peer fault or local close

	cancelDefault atomic.Pointer[context.CancelFunc]
	reclaimed     atomic.Pointer[proctree.Termination]
	stderr        atomic.Pointer[stderrCapture]
}

func startTransport(work context.Context, launch agentenv.Launch) (*transport, error) {
	cmd := exec.Command(launch.Path, launch.ArgsPrefix...)
	cmd.Dir, cmd.Env = launch.Dir, launch.Env
	p, err := proctree.StartInteractive(cmd)
	if err != nil {
		return nil, errors.New("could not start managed ACP process")
	}
	t := newTransport(work, p)
	go t.readStdout()
	go t.drainStderr()
	return t, nil
}

type stderrCapture struct {
	data [maxStderrCapture]byte
	size int
}

func (c *stderrCapture) Write(p []byte) (int, error) {
	c.size += copy(c.data[c.size:], p)
	return len(p), nil
}

func (t *transport) drainStderr() {
	var capture stderrCapture
	_, _ = io.Copy(&capture, t.process.Stderr)
	t.stderr.Store(&capture)
}

func newTransport(work context.Context, p *proctree.InteractiveProcess) *transport {
	t := &transport{
		process: p, incoming: make(chan rpcMessage), usedIDs: make(map[int64]struct{}),
		failed: make(chan struct{}), stopping: make(chan struct{}),
	}
	// proctree can begin cleanup on root exit before the stdout reader
	// returns. Give that path the same bounded, live upstream deadline.
	passive := proctree.WithTeardownContextSource(context.WithoutCancel(work), func() context.Context {
		var cause error
		if terminal := t.terminal.Load(); terminal != nil {
			cause = *terminal
		}
		cleanup, cancel := cleanupContext(work, cause)
		t.cancelDefault.Store(&cancel)
		return cleanup
	})
	p.ShutdownOnCancel(passive)
	return t
}

func (t *transport) readStdout() {
	reader := bufio.NewReaderSize(t.process.Stdout, maxProtocolLine)
	defer func() { _, _ = io.Copy(io.Discard, reader) }()
	for {
		select {
		case <-t.stopping:
			return
		default:
		}
		line, err := reader.ReadSlice('\n')
		switch {
		case err == bufio.ErrBufferFull:
			t.failRead(errors.New("ACP stdout line exceeds 1 MiB"))
		case err == io.EOF && len(line) == 0:
			t.failRead(t.rootError(errStdoutEOF))
		case err == io.EOF:
			t.failRead(errors.New("truncated ACP stdout frame"))
		case err != nil:
			t.failRead(t.rootError(errors.New("could not read ACP stdout")))
		default:
			m, ok := decodeMessage(line)
			if !ok {
				t.failRead(errInvalidFrame)
				return
			}
			if m.method == "" && (m.numberID <= 0 || m.numberID != t.pending.Load()) {
				continue
			}
			select {
			case t.incoming <- m:
				continue
			case <-t.stopping:
				return
			}
		}
		return
	}
}

func (t *transport) failRead(err error) {
	t.recordTerminal(err)
	close(t.failed)
}

func (t *transport) recordTerminal(cause error) {
	t.terminal.CompareAndSwap(nil, &driver.Cancellation{At: time.Now(), Cause: cause})
}

func (t *transport) requestID() int64 {
	// A reply buffered before the next request must not know its ID.
	for {
		var random [8]byte
		rand.Read(random[:])
		id := int64(binary.LittleEndian.Uint64(random[:]) & maxRequestID)
		if _, used := t.usedIDs[id]; id != 0 && !used {
			t.usedIDs[id] = struct{}{}
			return id
		}
	}
}

func (t *transport) call(ctx context.Context, method string, params any, ref string) (json.RawMessage, error) {
	id := t.requestID()
	t.pending.Store(id)
	defer t.pending.Store(0)
	if err := t.send(ctx, rpcRequest{Version: rpcVersion, ID: id, Method: method, Params: params}); err != nil {
		return nil, err
	}
	for {
		m, err := t.next(ctx)
		if err != nil {
			return nil, err
		}
		switch {
		case m.method != "" && m.id != nil:
			return nil, t.reject(ctx, m.id)
		case m.method != "":
			if err := discardUpdate(m, ref); err != nil {
				return nil, err
			}
		case m.numberID == id:
			if m.code == nil {
				return m.result, nil
			}
			switch *m.code {
			case authRequired:
				return nil, ErrAuthRequired
			case unknownSession:
				return nil, ErrUnknownSession
			default:
				return nil, errors.New("ACP Agent rejected the request")
			}
		}
	}
}

func (t *transport) reject(ctx context.Context, id json.RawMessage) error {
	at := time.Now()
	writeCtx, cancel := context.WithDeadline(ctx, at.Add(replyWait))
	defer cancel()
	err := t.send(writeCtx, rpcRejection{
		Version: rpcVersion, ID: id, Error: rpcError{Code: methodNotFound, Message: "Method not found"},
	})
	return driver.Cancellation{At: at, Cause: errors.Join(errClientRequest, err)}
}

func (t *transport) send(ctx context.Context, frame any) error {
	if err := t.checkLive(ctx); err != nil {
		return err
	}
	// There is one writer. If it is blocked, the caller immediately moves
	// to managed teardown, which can close stdin or stop its pipe holder.
	done := make(chan error, 1)
	go func() {
		enc := json.NewEncoder(t.process.Stdin)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(frame); err != nil {
			done <- errors.New("could not write ACP stdin")
			return
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if cause := contextError(ctx); cause != nil {
			return cause
		}
		return err
	case <-ctx.Done():
	case <-t.failed:
	case <-t.stopping:
	}
	return t.checkLive(ctx)
}

func (t *transport) next(ctx context.Context) (rpcMessage, error) {
	if err := contextError(ctx); err != nil {
		return rpcMessage{}, err
	}
	// Root exit starts teardown in proctree. Let the stream deliver a reply
	// the Agent already wrote before reporting its ordered stdout failure.
	select {
	case m := <-t.incoming:
		return m, contextError(ctx)
	case <-ctx.Done():
	case <-t.failed:
	case <-t.stopping:
	}
	return rpcMessage{}, t.checkLive(ctx)
}

func (t *transport) checkLive(ctx context.Context) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	select {
	case <-t.stopping:
		return *t.terminal.Load()
	case <-t.failed:
		return *t.terminal.Load()
	default:
	}
	return t.rootError(nil)
}

func (t *transport) rootError(fallback error) error {
	select {
	case <-t.process.Done():
		return errProcessExit
	default:
		return fallback
	}
}

func (t *transport) watchBound(work context.Context, ref string) {
	for {
		m, err := t.next(work)
		if err == nil {
			if m.id != nil && m.method != "" {
				t.recordTerminal(errClientRequest)
				err = t.reject(work, m.id)
			} else if err = discardUpdate(m, ref); err != nil {
				t.recordTerminal(err)
			}
		}
		if err != nil {
			if !errors.Is(err, errClosing) {
				_ = t.reclaimAfter(work, err)
			}
			return
		}
	}
}

func contextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func cleanupStart(ctx context.Context, cause error) time.Time {
	at := time.Now()
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(at) {
		at = deadline
	}
	for _, err := range []error{cause, context.Cause(ctx)} {
		var signal driver.Cancellation
		if errors.As(err, &signal) && !signal.At.IsZero() && signal.At.Before(at) {
			at = signal.At
		}
	}
	return at
}

func (t *transport) reclaimAfter(ctx context.Context, cause error) error {
	cleanup, cancel := cleanupContext(ctx, cause)
	defer cancel()
	return t.reclaim(cleanup)
}

// Only TeardownDeadline uses this lookup. ACP supplies its own default budget,
// and TeardownContext below uses the original context for a live source.
type teardownDeadlineLookup struct {
	context.Context
	fallback time.Time
}

func (ctx teardownDeadlineLookup) Value(key any) any {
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

func bindTeardownContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	var zero time.Time
	if upstream := proctree.TeardownDeadline(teardownDeadlineLookup{ctx, zero}); !upstream.IsZero() {
		return context.WithDeadline(ctx, upstream)
	}
	return ctx, func() {}
}

func cleanupContext(ctx context.Context, cause error) (context.Context, context.CancelFunc) {
	deadline := cleanupStart(ctx, cause).Add(teardownWait)
	if upstream := proctree.TeardownDeadline(teardownDeadlineLookup{ctx, deadline}); upstream.Before(deadline) {
		deadline = upstream
	}
	return proctree.TeardownContext(ctx, deadline)
}

func (t *transport) reclaim(cleanup context.Context) error {
	t.stop.Do(func() {
		if err := t.rootError(nil); err != nil {
			t.recordTerminal(err)
		} else {
			t.recordTerminal(errClosing)
		}
		close(t.stopping)
	})
	result := t.process.ShutdownContext(cleanup)
	if cancel := t.cancelDefault.Load(); cancel != nil {
		(*cancel)()
	}
	switch {
	case result.Err == nil:
	case errors.Is(result.Err, context.DeadlineExceeded):
		result.Err = context.DeadlineExceeded
	case errors.Is(result.Err, context.Canceled):
		result.Err = context.Canceled
	default:
		result.Err = errors.New("ACP process cleanup failed")
	}
	t.reclaimed.Store(&result)
	if result.Err == nil {
		return nil
	}
	return &proctree.CleanupError{Process: "ACP Agent", Result: result}
}

// ReclaimScope reports the process tree evidence once managed cleanup returns.
func (h *Handle) ReclaimScope() string {
	if result := h.transport.reclaimed.Load(); result != nil {
		return result.Scope
	}
	return proctree.Unconfirmed
}
