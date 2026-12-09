package acp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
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
	replyWait        = 250 * time.Millisecond
)

var (
	errProcessExit   = errors.New("unexpected ACP process exit")
	errStdoutEOF     = errors.New("unexpected ACP stdout EOF")
	errClosing       = errors.New("ACP session is closing")
	errInvalidFrame  = errors.New("invalid ACP JSON-RPC frame")
	errClientRequest = errors.New("ACP Agent requested an unsupported client operation")
	errStdin         = errors.New("could not write ACP stdin")
)

type transport struct {
	process  *proctree.InteractiveProcess
	work     context.Context
	closing  context.Context
	closeNow context.CancelCauseFunc

	// The binder and Handle.serve run on the same receiver goroutine.
	incoming     chan rpcMessage
	usedIDs      map[int64]struct{}
	rpcIDs       inboundRPCIDs
	promptWindow atomic.Int64
	failed       chan struct{} // publishes readFailure
	readFailure  driver.Cancellation
	stopping     chan struct{}
	cleaned      chan struct{} // publishes idleFault and reclaim result
	idleFault    error

	budget    cleanupBudget
	reclaimed atomic.Pointer[proctree.Termination]
	stderr    atomic.Pointer[stderrCapture]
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
	closing, closeNow := context.WithCancelCause(context.Background())
	t := &transport{
		process: p, work: work, closing: closing, closeNow: closeNow,
		incoming: make(chan rpcMessage), usedIDs: make(map[int64]struct{}),
		rpcIDs: make(inboundRPCIDs),
		failed: make(chan struct{}), stopping: make(chan struct{}), cleaned: make(chan struct{}),
		budget: cleanupBudget{Context: context.Background()},
	}
	t.budget.addWork(work)
	// Root exit can start proctree cleanup before the receiver sees EOF.
	// Anchor the same budget without preempting a response already on stdout.
	passive := proctree.WithTeardownContextSource(context.Background(), func() context.Context {
		t.budget.start(cleanupStart(work, nil))
		return &t.budget
	})
	p.ShutdownOnCancel(passive)
	return t
}

func (t *transport) readStdout() {
	source := &stdoutWindow{Reader: t.process.Stdout, active: &t.promptWindow}
	reader := bufio.NewReaderSize(source, maxProtocolLine)
	defer func() { _, _ = io.Copy(io.Discard, reader) }()
	for {
		select {
		case <-t.stopping:
			return
		default:
		}
		source.first = reader.Buffered() == 0
		source.frame = source.batch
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
			m.window = source.frame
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

// Keep already buffered idle bytes in their original window, even if the
// receiver starts a prompt before we decode the remaining lines in that read.
type stdoutWindow struct {
	io.Reader
	active       *atomic.Int64
	batch, frame int64
	first        bool
}

func (r *stdoutWindow) Read(buf []byte) (int, error) {
	n, err := r.Reader.Read(buf)
	if n > 0 {
		r.batch = r.active.Load()
		if r.first {
			r.frame, r.first = r.batch, false
		}
	}
	return n, err
}

func (t *transport) failRead(err error) {
	t.readFailure = driver.Cancellation{At: time.Now(), Cause: err}
	t.budget.start(t.readFailure.At)
	close(t.failed)
}

func (t *transport) requestID() int64 {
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

func (t *transport) call(ctx context.Context, method string, params any, checkUpdate func(rpcMessage) error) (json.RawMessage, error) {
	id := t.requestID()
	if _, err := t.send(ctx, rpcRequest{Version: rpcVersion, ID: id, Method: method, Params: params}); err != nil {
		return nil, err
	}
	for {
		m, err := t.next(ctx)
		if err != nil {
			return nil, err
		}
		switch {
		case m.method != "" && (m.id != nil || m.method == permissionMethod):
			return nil, t.reject(m)
		case m.method != "":
			if err := checkUpdate(m); err != nil {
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

func (t *transport) reject(m rpcMessage) error {
	failure := driver.Cancellation{At: time.Now(), Cause: errClientRequest}
	t.budget.start(failure.At)
	if !t.rpcIDs.claim(m) {
		return failure
	}
	ctx, cancel := t.budget.protocolContext()
	defer cancel()
	_, err := t.replyError(ctx, m.id, func(rpcMessage) {})
	if err != nil {
		failure.Cause = errors.Join(errClientRequest, err)
	}
	return failure
}

func (t *transport) replyError(ctx context.Context, id json.RawMessage, receive func(rpcMessage)) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, replyWait)
	defer cancel()
	return t.write(ctx, rpcRejection{
		Version: rpcVersion, ID: id, Error: rpcError{Code: methodNotFound, Message: "Method not found"},
	}, receive)
}

func (t *transport) send(ctx context.Context, frame any) (bool, error) {
	return t.write(ctx, frame, nil)
}

func (t *transport) write(ctx context.Context, frame any, receive func(rpcMessage)) (bool, error) {
	return t.writeWhile(ctx, receive, func() error {
		wire, err := encodeFrame(frame)
		if err != nil {
			return err
		}
		if err := t.checkLive(ctx); err != nil {
			return err
		}
		if request, ok := frame.(rpcRequest); ok && request.Method == "session/prompt" {
			// A peer can speak while reading the body. A complete ACP frame only
			// becomes available to it once it can read the final newline.
			body, delimiter := wire[:len(wire)-1], wire[len(wire)-1:]
			if err := t.writeStdin(body); err != nil {
				return err
			}
			if err := t.checkLive(ctx); err != nil {
				return err
			}
			// Tag possible prompt frames before the last byte reaches the pipe.
			// The receiver holds them until delivery is confirmed.
			t.promptWindow.Store(request.ID)
			wire = delimiter
		}
		return t.writeStdin(wire)
	})
}

func encodeFrame(frame any) ([]byte, error) {
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(frame); err != nil {
		return nil, errStdin
	}
	return data.Bytes(), nil
}

// An unconfirmed write cannot be followed by any other frame. Control writes
// keep receiving while in flight: a peer can fill stdout before reading stdin.
func (t *transport) writeWhile(ctx context.Context, receive func(rpcMessage), write func() error) (bool, error) {
	if err := t.checkLive(ctx); err != nil {
		return false, err
	}
	done := make(chan error, 1)
	go func() {
		if err := t.checkLive(ctx); err != nil {
			done <- err
			return
		}
		done <- write()
	}()
	var incoming <-chan rpcMessage
	if receive != nil {
		incoming = t.incoming
	}
wait:
	for contextError(ctx) == nil {
		select {
		case err := <-done:
			return err == nil, err
		case m := <-incoming:
			receive(m)
		case <-ctx.Done():
			break wait
		case <-t.failed:
			break wait
		case <-t.stopping:
			break wait
		}
	}
	// A completed write is safe to follow with a cancellation notification.
	select {
	case err := <-done:
		if err == nil {
			return true, contextError(ctx)
		}
		return false, err
	default:
		return false, t.checkLive(ctx)
	}
}

func (t *transport) writeStdin(wire []byte) error {
	if n, err := t.process.Stdin.Write(wire); err != nil || n != len(wire) {
		return errStdin
	}
	return nil
}

func (t *transport) next(ctx context.Context) (rpcMessage, error) {
	if err := contextError(ctx); err != nil {
		return rpcMessage{}, err
	}
	select {
	case m := <-t.incoming:
		return m, nil
	case <-ctx.Done():
		return rpcMessage{}, contextError(ctx)
	case <-t.failed:
		return rpcMessage{}, t.readFailure
	case <-t.stopping:
		return rpcMessage{}, errClosing
	}
}

func (t *transport) poll(ctx context.Context) (rpcMessage, bool) {
	if contextError(ctx) == nil {
		select {
		case m := <-t.incoming:
			return m, true
		default:
		}
	}
	return rpcMessage{}, false
}

func (t *transport) checkLive(ctx context.Context) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	select {
	case <-t.stopping:
		return errClosing
	case <-t.failed:
		return t.readFailure
	default:
		return t.rootError(nil)
	}
}

func (t *transport) rootError(fallback error) error {
	select {
	case <-t.process.Done():
		return errProcessExit
	default:
		return fallback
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
	t.budget.start(cleanupStart(ctx, cause))
	err := t.reclaimProcess()
	t.finishCleanup()
	return err
}

func (t *transport) reclaimProcess() error {
	close(t.stopping)
	result := t.process.ShutdownContext(&t.budget)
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
	return reclaimError(result)
}

func (t *transport) finishCleanup() {
	t.budget.release()
	close(t.cleaned)
}

func reclaimError(result proctree.Termination) error {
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
