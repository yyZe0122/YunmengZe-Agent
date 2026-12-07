package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

const (
	maxRPCLine        = 1 << 20
	replyWait         = 75 * time.Millisecond
	turnTeardownGrace = 3 * time.Second
)

type rpcMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

type rpcRequest struct {
	ID     int64  `json:"id,omitempty"`
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

type rpcRead struct {
	message rpcMessage
	err     error
}

const (
	writeReady = iota
	writeSending
	writeWithdrawn
)

type pipeWrite struct {
	state     atomic.Uint32
	delimiter atomic.Bool
	done      atomic.Bool
	result    chan error
}

// Use a typed key to compare IDs but retain the original JSON in the reply.
type rpcID struct {
	integer int64
	text    string
	quoted  bool
}

func parseRPCID(raw json.RawMessage) (rpcID, bool) {
	var key rpcID
	if len(raw) == 0 || string(raw) == "null" {
		return key, false
	}
	if raw[0] == '"' {
		key.quoted = true
		err := json.Unmarshal(raw, &key.text)
		return key, err == nil
	}
	err := json.Unmarshal(raw, &key.integer)
	return key, err == nil
}

func (m rpcMessage) serverRequest() bool { return m.Method != "" && m.ID != nil }

var errAppServerExit = errors.New("unexpected EOF or exit from Codex app-server")

type transport struct {
	process         *proctree.InteractiveProcess
	incoming        chan rpcRead
	writeSlot       chan struct{}
	nextID          atomic.Int64
	draining        chan struct{}
	drainOnce       sync.Once
	reapOnce        sync.Once
	reaped          proctree.Termination
	stdoutEnd       chan struct{}
	stderrEnd       chan struct{}
	stdoutErr       error                     // published by stdoutEnd
	stderrErr       error                     // published by stderrEnd
	failTurn        func(driver.Cancellation) // owned by the RPC reader during RunTurn
	exitAt          atomic.Pointer[time.Time]
	stopExitCleanup atomic.Pointer[context.CancelFunc]
}

func openTransport(cmd *exec.Cmd) (*transport, error) {
	process, err := proctree.StartInteractive(cmd)
	if err != nil {
		return nil, errors.New("could not start managed Codex app-server")
	}
	t := &transport{
		process: process, incoming: make(chan rpcRead, 1), writeSlot: make(chan struct{}, 1),
		draining: make(chan struct{}), stdoutEnd: make(chan struct{}), stderrEnd: make(chan struct{}),
	}
	go t.readStdout()
	go func() {
		defer close(t.stderrEnd)
		if _, err := io.Copy(io.Discard, process.Stderr); err != nil {
			t.stderrErr = errors.New("read Codex stderr: pipe error")
		}
	}()
	return t, nil
}

func (t *transport) exitTime() time.Time {
	now := time.Now()
	t.exitAt.CompareAndSwap(nil, &now)
	return *t.exitAt.Load()
}

func (t *transport) exitFailure() error {
	return driver.Cancellation{At: t.exitTime(), Cause: errAppServerExit}
}

func (t *transport) bindTurnCleanup(ctx context.Context) {
	// The process may begin reclaiming its descendants as soon as its root
	// exits. Use the same cutoff the turn reader will report to Core. Work
	// cancellation is handled by the turn reader so interrupt comes first.
	passive := context.WithoutCancel(ctx)
	t.process.ShutdownOnCancel(proctree.WithTeardownContextSource(passive, func() context.Context {
		cleanup, stop := proctree.TeardownContext(ctx, t.exitTime().Add(turnTeardownGrace))
		t.stopExitCleanup.Store(&stop)
		return cleanup
	}))
}

func (t *transport) readStdout() {
	defer close(t.stdoutEnd)
	defer close(t.incoming)
	r := bufio.NewReaderSize(t.process.Stdout, maxRPCLine)
	drain := func() {
		if _, err := io.Copy(io.Discard, r); err != nil {
			t.stdoutErr = errors.New("drain Codex stdout: pipe error")
		}
	}
	for {
		select {
		case <-t.draining:
			drain()
			return
		default:
		}
		line, err := r.ReadSlice('\n')
		var read rpcRead
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			read.err = errors.New("Codex protocol line exceeds 1 MiB")
		case err == io.EOF && len(line) == 0:
			t.exitTime()
			return
		case err == io.EOF:
			read.err = errors.New("truncated Codex protocol line at EOF")
		case err != nil:
			t.stdoutErr = errors.New("read Codex stdout: pipe error")
			read.err = t.stdoutErr
		case !utf8.Valid(line) || json.Unmarshal(line, &read.message) != nil || !read.message.valid():
			read.err = errors.New("invalid Codex RPC message")
		}
		select {
		case t.incoming <- read:
		case <-t.draining:
			drain()
			return
		}
		if read.err != nil {
			if err == nil || errors.Is(err, bufio.ErrBufferFull) {
				drain()
			}
			return
		}
	}
}

func (m rpcMessage) valid() bool {
	if m.ID != nil {
		if _, ok := parseRPCID(m.ID); !ok {
			return false
		}
	}
	if m.Method != "" {
		return m.Result == nil && m.Error == nil
	}
	return m.ID != nil && (m.Result == nil) != (m.Error == nil)
}

func (t *transport) send(ctx context.Context, message any, try bool) error {
	write, err := t.beginSend(ctx, message, try)
	if err != nil {
		return err
	}
	select {
	case err := <-write.result:
		return err
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-t.process.Done():
		return t.exitFailure()
	case <-t.draining:
		return errors.New("Codex transport is closing")
	}
}

func workError(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return driver.Cancellation{At: deadline, Cause: context.DeadlineExceeded}
	}
	return nil
}

func (t *transport) beginSend(ctx context.Context, message any, try bool) (*pipeWrite, error) {
	line, err := json.Marshal(message)
	if err != nil {
		return nil, errors.New("encode Codex RPC message")
	}
	if len(line)+1 > maxRPCLine {
		return nil, errors.New("Codex request exceeds the 1 MiB protocol line limit")
	}
	if try {
		select {
		case t.writeSlot <- struct{}{}:
		default:
			return nil, errors.New("Codex stdin has a write in progress")
		}
	} else {
		select {
		case t.writeSlot <- struct{}{}:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-t.draining:
			return nil, errors.New("Codex transport is closing")
		}
	}
	write := &pipeWrite{result: make(chan error, 1)}
	_, response := message.(rpcResult)
	go func() {
		err := workError(ctx)
		if err == nil {
			select {
			case <-t.process.Done():
				err = t.exitFailure()
			case <-t.draining:
				err = errors.New("Codex transport is closing")
			default:
				if !write.state.CompareAndSwap(writeReady, writeSending) {
					err = errors.New("Codex server response was withdrawn before writing")
				} else {
					err = t.writeLine(write, line, response)
				}
			}
		}
		write.done.Store(true)
		<-t.writeSlot
		write.result <- err
	}()
	return write, nil
}

func (t *transport) writeLine(write *pipeWrite, line []byte, response bool) error {
	if response {
		// The peer can only acknowledge the frame after reading its newline.
		// Mark that phase separately from a potentially blocked response body.
		if n, err := t.process.Stdin.Write(line); err != nil || n != len(line) {
			return errors.New("write Codex stdin: pipe error")
		}
		write.delimiter.Store(true)
		line = []byte{'\n'}
	} else {
		line = append(line, '\n')
	}
	if n, err := t.process.Stdin.Write(line); err != nil || n != len(line) {
		return errors.New("write Codex stdin: pipe error")
	}
	return nil
}

func (t *transport) next(ctx context.Context) (rpcMessage, error) {
	if err := workError(ctx); err != nil {
		return rpcMessage{}, err
	}
	select {
	case read, ok := <-t.incoming:
		return t.received(read, ok)
	default:
	}
	select {
	case <-ctx.Done():
		return rpcMessage{}, context.Cause(ctx)
	case <-t.draining:
		return rpcMessage{}, errors.New("Codex transport is closing")
	case <-t.process.Done():
		return rpcMessage{}, t.exitFailure()
	case read, ok := <-t.incoming:
		return t.received(read, ok)
	}
}

func (t *transport) received(read rpcRead, ok bool) (rpcMessage, error) {
	if !ok {
		return rpcMessage{}, t.exitFailure()
	}
	return read.message, read.err
}

func (t *transport) call(ctx context.Context, method string, params any, onNotification func(rpcMessage) error, onRequest func(rpcMessage) error) (json.RawMessage, error) {
	id := t.nextID.Add(1)
	if err := t.send(ctx, rpcRequest{ID: id, Method: method, Params: params}, false); err != nil {
		return nil, fmt.Errorf("Codex %s: %w", method, err)
	}
	want := strconv.FormatInt(id, 10)
	for {
		message, err := t.next(ctx)
		if err != nil {
			return nil, fmt.Errorf("Codex %s: %w", method, err)
		}
		if message.serverRequest() {
			if onRequest == nil {
				return nil, fmt.Errorf("Codex %s: %w", method, t.rejectRequest(ctx, message, nil))
			}
			if err := onRequest(message); err != nil {
				return nil, err
			}
			continue
		}
		if message.Method != "" {
			if onNotification != nil {
				if err := onNotification(message); err != nil {
					return nil, err
				}
			}
			continue
		}
		if string(message.ID) == want {
			if message.Error != nil {
				return nil, fmt.Errorf("Codex rejected %s", method)
			}
			return message.Result, nil
		}
	}
}

func (t *transport) sealTurn(ctx context.Context, reason error) error {
	var signal driver.Cancellation
	if !errors.As(reason, &signal) {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		signal = driver.Cancellation{At: time.Now(), Cause: reason}
		reason = signal
	}
	if t.failTurn != nil && context.Cause(ctx) == nil {
		t.failTurn(signal)
	}
	return reason
}

var invalidServerRequest = json.RawMessage(`{"code":-32602,"message":"Invalid server request"}`)

func (t *transport) rejectRequest(ctx context.Context, message rpcMessage, reason error) error {
	reply := rpcMessage{ID: message.ID, Error: invalidServerRequest}
	var defaultReason error
	switch message.Method {
	case commandApproval:
		var params commandRequest
		if json.Unmarshal(message.Params, &params) == nil && params.allows("decline") {
			reply.Result = json.RawMessage(`{"decision":"decline"}`)
		}
		defaultReason = errors.New("Codex sent an invalid command approval request")
	case fileApproval:
		reply.Result = json.RawMessage(`{"decision":"decline"}`)
		defaultReason = errors.New("Codex sent an invalid file approval request")
	case mcpApproval:
		reply.Result = declineMCPElicitation
		defaultReason = errMCPApproval
	case userInput:
		defaultReason = errors.New("Codex sent an invalid user input request")
	case taskCall:
		if reason == nil || errors.Is(reason, errUnsupportedRequest) {
			reply.Error = json.RawMessage(`{"code":-32601,"message":"Unsupported server request"}`)
		}
		defaultReason = errUnsupportedRequest
	case permissionApproval:
		reply.Result = emptyPermissionGrant
		defaultReason = errors.New("Codex requested additional permissions outside a confirmed turn")
	default:
		reply.Error = json.RawMessage(`{"code":-32601,"message":"Unsupported server request"}`)
		defaultReason = errUnsupportedRequest
	}
	if reply.Result != nil {
		reply.Error = nil
	}
	if reason == nil {
		reason = defaultReason
	}
	return t.rejectReply(ctx, reply, reason)
}

func (t *transport) rejectReply(ctx context.Context, reply rpcMessage, reason error) error {
	at := time.Now()
	var write context.Context
	var cancel context.CancelFunc
	if t.failTurn != nil {
		// Fix the failure before the peer can observe the reply. The reply
		// uses the cleanup context because marking failure cancels work.
		reason = t.sealTurn(ctx, driver.Cancellation{At: at, Cause: reason})
		write, cancel = proctree.TeardownContext(ctx, at.Add(replyWait))
	} else {
		write, cancel = context.WithDeadline(ctx, at.Add(replyWait))
	}
	defer cancel()
	return errors.Join(reason, t.send(write, reply, false))
}

func (t *transport) shutdown(cleanup context.Context) proctree.Termination {
	t.drainOnce.Do(func() { close(t.draining) })
	result := t.process.ShutdownContext(cleanup)
	t.reapOnce.Do(func() {
		if stop := t.stopExitCleanup.Load(); stop != nil {
			defer (*stop)()
		}
		t.reaped = result
		if errors.Is(result.Err, context.DeadlineExceeded) {
			return
		}
		// The process reports pipe closure. Also collect any error noticed
		// by each reader as it completes that last read.
		for _, end := range []<-chan struct{}{t.stdoutEnd, t.stderrEnd} {
			select {
			case <-end:
			case <-cleanup.Done():
				t.reaped.Err = errors.Join(result.Err, fmt.Errorf("finish Codex output drainage: %w", context.Cause(cleanup)))
				return
			}
		}
		// A canceled sender can return while its system write is unwinding.
		select {
		case t.writeSlot <- struct{}{}:
			<-t.writeSlot
		case <-cleanup.Done():
			t.reaped.Err = errors.Join(result.Err, fmt.Errorf("finish Codex stdin write: %w", context.Cause(cleanup)))
			return
		}
		t.reaped.Err = errors.Join(result.Err, t.stdoutErr, t.stderrErr)
	})
	return t.reaped
}
