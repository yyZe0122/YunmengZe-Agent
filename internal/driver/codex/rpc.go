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
	maxRPCLine = 1 << 20
	replyWait  = 75 * time.Millisecond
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

type transport struct {
	process   *proctree.InteractiveProcess
	incoming  chan rpcRead
	writeSlot chan struct{}
	nextID    atomic.Int64
	draining  chan struct{}
	drainOnce sync.Once
	reapOnce  sync.Once
	reaped    proctree.Termination
	stdoutEnd chan struct{}
	stderrEnd chan struct{}
	stdoutErr error                     // published by stdoutEnd
	stderrErr error                     // published by stderrEnd
	failTurn  func(driver.Cancellation) // owned by the RPC reader during RunTurn
}

func openTransport(cmd *exec.Cmd) (*transport, error) {
	process, err := proctree.StartInteractive(cmd)
	if err != nil {
		return nil, errors.New("could not start managed Codex app-server")
	}
	t := &transport{
		process: process, incoming: make(chan rpcRead), writeSlot: make(chan struct{}, 1),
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
	if len(m.ID) != 0 {
		var numeric int64
		var text string
		if string(m.ID) == "null" || (json.Unmarshal(m.ID, &numeric) != nil && json.Unmarshal(m.ID, &text) != nil) {
			return false
		}
	}
	if m.Method != "" {
		return m.Result == nil && m.Error == nil
	}
	return m.ID != nil && (m.Result == nil) != (m.Error == nil)
}

func (t *transport) send(ctx context.Context, message any, try bool) error {
	line, err := json.Marshal(message)
	if err != nil {
		return errors.New("encode Codex RPC message")
	}
	if len(line)+1 > maxRPCLine {
		return errors.New("Codex request exceeds the 1 MiB protocol line limit")
	}
	if try {
		select {
		case t.writeSlot <- struct{}{}:
		default:
			return errors.New("Codex stdin has a write in progress")
		}
	} else {
		select {
		case t.writeSlot <- struct{}{}:
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-t.draining:
			return errors.New("Codex transport is closing")
		}
	}
	if err := context.Cause(ctx); err != nil {
		<-t.writeSlot
		return err
	}
	result := make(chan error, 1)
	go func() {
		_, err := t.process.Stdin.Write(append(line, '\n'))
		<-t.writeSlot
		result <- err
	}()
	select {
	case err := <-result:
		if err != nil {
			return errors.New("write Codex stdin: pipe error")
		}
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-t.draining:
		return errors.New("Codex transport is closing")
	}
}

func (t *transport) next(ctx context.Context) (rpcMessage, error) {
	if err := context.Cause(ctx); err != nil {
		return rpcMessage{}, err
	}
	select {
	case <-ctx.Done():
		return rpcMessage{}, context.Cause(ctx)
	case <-t.draining:
		return rpcMessage{}, errors.New("Codex transport is closing")
	case read, ok := <-t.incoming:
		if !ok {
			return rpcMessage{}, errors.New("unexpected EOF from Codex app-server")
		}
		if read.message.Method != "" && read.message.ID != nil {
			return rpcMessage{}, t.rejectRequest(ctx, read.message)
		}
		return read.message, read.err
	}
}

func (t *transport) call(ctx context.Context, method string, params any, onNotification func(rpcMessage) error) (json.RawMessage, error) {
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

func (t *transport) rejectRequest(ctx context.Context, message rpcMessage) error {
	reply := rpcMessage{ID: message.ID}
	var reason error
	switch message.Method {
	case "item/commandExecution/requestApproval":
		reply.Result = json.RawMessage(`{"decision":"decline"}`)
		reason = errors.New("Codex requested command approval")
	case "item/fileChange/requestApproval":
		reply.Result = json.RawMessage(`{"decision":"decline"}`)
		reason = errors.New("Codex requested file approval")
	case "item/permissions/requestApproval":
		reply.Result = json.RawMessage(`{"permissions":{},"scope":"turn"}`)
		reason = errors.New("Codex requested additional permissions")
	default:
		reply.Error = json.RawMessage(`{"code":-32601,"message":"Unsupported server request"}`)
		reason = errors.New("Codex sent an unsupported server request")
	}
	at := time.Now()
	var write context.Context
	var cancel context.CancelFunc
	if t.failTurn != nil {
		// Fix the failure before the peer can observe the reply. The reply
		// uses the cleanup context because marking failure cancels work.
		t.failTurn(driver.Cancellation{At: at, Cause: reason})
		write, cancel = proctree.TeardownContext(ctx, at.Add(replyWait))
	} else {
		write, cancel = context.WithDeadline(ctx, at.Add(replyWait))
	}
	defer cancel()
	return errors.Join(reason, t.send(write, reply, true))
}

func (t *transport) shutdown(cleanup context.Context) proctree.Termination {
	t.drainOnce.Do(func() { close(t.draining) })
	result := t.process.ShutdownContext(cleanup)
	t.reapOnce.Do(func() {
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
		t.reaped.Err = errors.Join(result.Err, t.stdoutErr, t.stderrErr)
	})
	return t.reaped
}
