package endpoint

import (
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

type overlappedIO struct {
	ov       windows.Overlapped
	pins     runtime.Pinner
	n        uint32
	timedOut bool // protected by pipeConn.mu
}

func newOverlapped(data []byte) (*overlappedIO, error) {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, err
	}
	op := &overlappedIO{ov: windows.Overlapped{HEvent: event}}
	op.pins.Pin(&op.ov)
	if len(data) != 0 {
		op.pins.Pin(&data[0])
	}
	return op, nil
}

func (op *overlappedIO) release() {
	op.pins.Unpin()
	_ = windows.CloseHandle(op.ov.HEvent)
}

type pipeDirection struct {
	serial   sync.Mutex
	deadline time.Time
	pending  *overlappedIO
	timer    *time.Timer
}

type pipeConn struct {
	handle   windows.Handle
	addr     pipeAddr
	complete func(windows.Handle, *windows.Overlapped, *uint32, bool) error
	cancel   func(windows.Handle, *windows.Overlapped) error

	mu     sync.Mutex
	closed bool
	active sync.WaitGroup
	read   pipeDirection
	write  pipeDirection
}

func newPipeConn(h windows.Handle, addr pipeAddr) *pipeConn {
	return &pipeConn{handle: h, addr: addr, complete: windows.GetOverlappedResult, cancel: windows.CancelIoEx}
}

func (c *pipeConn) LocalAddr() net.Addr  { return c.addr }
func (c *pipeConn) RemoteAddr() net.Addr { return c.addr }

func (c *pipeConn) Read(p []byte) (int, error) {
	n, err := c.transfer(&c.read, p, windows.ReadFile)
	switch err {
	case windows.ERROR_BROKEN_PIPE, windows.ERROR_PIPE_NOT_CONNECTED:
		return n, io.EOF
	}
	return n, err
}

func (c *pipeConn) Write(p []byte) (int, error) {
	n, err := c.transfer(&c.write, p, windows.WriteFile)
	switch err {
	case windows.ERROR_BROKEN_PIPE, windows.ERROR_PIPE_NOT_CONNECTED, windows.ERROR_NO_DATA:
		return n, net.ErrClosed
	case nil:
		if n < len(p) {
			return n, io.ErrShortWrite
		}
	}
	return n, err
}

func (c *pipeConn) transfer(dir *pipeDirection, p []byte, submit func(windows.Handle, []byte, *uint32, *windows.Overlapped) error) (int, error) {
	dir.serial.Lock()
	defer dir.serial.Unlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, net.ErrClosed
	}
	if !dir.deadline.IsZero() && !time.Now().Before(dir.deadline) {
		c.mu.Unlock()
		return 0, os.ErrDeadlineExceeded
	}
	if len(p) == 0 {
		c.mu.Unlock()
		return 0, nil
	}
	op, err := newOverlapped(p)
	if err != nil {
		c.mu.Unlock()
		return 0, err
	}
	c.active.Add(1)
	defer c.active.Done()
	defer op.release()
	err = submit(c.handle, p, &op.n, &op.ov)
	if err != windows.ERROR_IO_PENDING {
		c.mu.Unlock()
		return int(op.n), err
	}
	dir.pending = op
	c.armDeadline(dir)
	c.mu.Unlock()

	// CancelIoEx requests cancellation only. The handle and memory remain
	// owned here until the result arrives, including when cancellation loses.
	err = c.complete(c.handle, &op.ov, &op.n, true)
	c.mu.Lock()
	dir.pending = nil
	c.armDeadline(dir)
	if err != nil && c.closed {
		err = net.ErrClosed
	} else if err == windows.ERROR_OPERATION_ABORTED && op.timedOut {
		err = os.ErrDeadlineExceeded
	}
	c.mu.Unlock()
	return int(op.n), err
}

func (c *pipeConn) armDeadline(dir *pipeDirection) {
	if dir.timer != nil {
		dir.timer.Stop()
		dir.timer = nil
	}
	op := dir.pending
	if op == nil || op.timedOut || dir.deadline.IsZero() {
		return
	}
	delay := time.Until(dir.deadline)
	if delay <= 0 {
		c.expire(op)
		return
	}
	dir.timer = time.AfterFunc(delay, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if !c.closed && dir.pending == op && !op.timedOut && !dir.deadline.IsZero() && !time.Now().Before(dir.deadline) {
			c.expire(op)
		}
	})
}

func (c *pipeConn) expire(op *overlappedIO) {
	op.timedOut = true
	_ = c.cancel(c.handle, &op.ov)
}

func (c *pipeConn) SetDeadline(t time.Time) error {
	return c.setDeadline(t, &c.read, &c.write)
}

func (c *pipeConn) SetReadDeadline(t time.Time) error  { return c.setDeadline(t, &c.read) }
func (c *pipeConn) SetWriteDeadline(t time.Time) error { return c.setDeadline(t, &c.write) }

func (c *pipeConn) setDeadline(t time.Time, dirs ...*pipeDirection) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	for _, dir := range dirs {
		dir.deadline = t
		c.armDeadline(dir)
	}
	return nil
}

func (c *pipeConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return net.ErrClosed
	}
	c.closed = true
	for _, dir := range []*pipeDirection{&c.read, &c.write} {
		if dir.timer != nil {
			dir.timer.Stop()
		}
		if dir.pending != nil {
			_ = c.cancel(c.handle, &dir.pending.ov)
		}
	}
	c.mu.Unlock()

	c.active.Wait()
	return windows.CloseHandle(c.handle)
}
