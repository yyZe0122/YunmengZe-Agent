package endpoint

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	pipeMode       = windows.PIPE_TYPE_BYTE | windows.PIPE_READMODE_BYTE | windows.PIPE_WAIT | windows.PIPE_REJECT_REMOTE_CLIENTS
	pipeBufferSize = 64 * 1024
	pipeWaitSlice  = 50 * time.Millisecond
	pipeReadWrite  = windows.FILE_READ_DATA | windows.FILE_WRITE_DATA | windows.FILE_READ_ATTRIBUTES | windows.READ_CONTROL | windows.SYNCHRONIZE
	pipeOpenFlags  = windows.FILE_FLAG_OVERLAPPED | windows.SECURITY_SQOS_PRESENT | windows.SECURITY_IDENTIFICATION
)

var waitNamedPipe = kernel32.NewProc("WaitNamedPipeW")

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

func createPipe(name *uint16, sd *windows.SECURITY_DESCRIPTOR, first bool,
	create func(*uint16, uint32, uint32, uint32, uint32, uint32, uint32, *windows.SecurityAttributes) (windows.Handle, error),
) (windows.Handle, error) {
	flags := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		flags |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	return create(name, flags, pipeMode, windows.PIPE_UNLIMITED_INSTANCES, pipeBufferSize, pipeBufferSize, 0, &sa)
}

func openPipe(name *uint16, open func(*uint16, uint32, uint32, *windows.SecurityAttributes, uint32, uint32, windows.Handle) (windows.Handle, error)) (windows.Handle, error) {
	return open(name, pipeReadWrite, 0, nil, windows.OPEN_EXISTING, pipeOpenFlags, 0)
}

func listen(ctx context.Context, ep Endpoint) (net.Listener, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sd, err := ep.identity.pipeSecurity()
	if err != nil {
		return nil, fmt.Errorf("endpoint: build pipe security: %w", err)
	}
	name := windows.StringToUTF16Ptr(ep.address)
	create := func(first bool) (windows.Handle, error) {
		return createPipe(name, sd, first, windows.CreateNamedPipe)
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err := create(true)
		switch err {
		case nil:
			if err := ctx.Err(); err != nil {
				_ = windows.CloseHandle(h)
				return nil, err
			}
			return &pipeListener{ep: ep, handle: h, create: create}, nil
		case windows.ERROR_ACCESS_DENIED, windows.ERROR_PIPE_BUSY, windows.ERROR_ALREADY_EXISTS:
			probe, err := dial(ctx, ep)
			if err == nil {
				_ = probe.Close()
				return nil, ErrAlreadyRunning
			}
			if !errors.Is(err, ErrNotRunning) {
				return nil, err
			}
			if err := waitContext(ctx, 10*time.Millisecond); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("endpoint: create first pipe instance: %w", err)
		}
	}
}

func dial(ctx context.Context, ep Endpoint) (net.Conn, error) {
	return dialWithIdentity(ctx, ep, processIdentity)
}

func dialWithIdentity(ctx context.Context, ep Endpoint, readIdentity func(windows.Handle) (endpointIdentity, error)) (net.Conn, error) {
	name := windows.StringToUTF16Ptr(ep.address)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err := openPipe(name, windows.CreateFile)
		switch err {
		case nil:
			err := ep.identity.verifyPipeSecurity(h)
			if err == nil {
				err = ep.identity.verifyProcess(h, windows.GetNamedPipeServerProcessId, readIdentity)
			}
			if err == nil {
				err = ctx.Err()
			}
			if err != nil {
				_ = windows.CloseHandle(h)
				return nil, err
			}
			return newPipeConn(h, pipeAddr(ep.address)), nil
		case windows.ERROR_FILE_NOT_FOUND:
			return nil, ErrNotRunning
		case windows.ERROR_PIPE_BUSY:
			if err := waitForPipe(ctx, name); err != nil {
				return nil, err
			}
		case windows.ERROR_ACCESS_DENIED, windows.ERROR_PRIVILEGE_NOT_HELD:
			return nil, fmt.Errorf("%w: open pipe: %w", ErrIdentityMismatch, err)
		default:
			return nil, fmt.Errorf("endpoint: open pipe: %w", err)
		}
	}
}

func waitForPipe(ctx context.Context, name *uint16) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	budget := pipeWaitSlice
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline))
	}
	millis := budget / time.Millisecond
	if millis <= 0 {
		// Zero would ask Windows to use the server's default wait.
		<-ctx.Done()
		return ctx.Err()
	}
	// Neither a signaled wait nor a failed wait determines whether a fresh
	// CreateFile will find an available instance.
	_, _, _ = waitNamedPipe.Call(uintptr(unsafe.Pointer(name)), uintptr(millis))
	return ctx.Err()
}

type pipeListener struct {
	ep     Endpoint
	create func(bool) (windows.Handle, error)

	acceptMu sync.Mutex
	handle   windows.Handle // owned by Accept or Close under acceptMu

	mu      sync.Mutex
	closed  bool
	pending *overlappedIO
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.ep.address) }

func (l *pipeListener) Accept() (net.Conn, error) {
	l.acceptMu.Lock()
	defer l.acceptMu.Unlock()
	for {
		old := l.handle
		err := l.connect(old)
		if err != nil && err != windows.ERROR_PIPE_CONNECTED && err != windows.ERROR_NO_DATA {
			return nil, err
		}
		next, createErr := l.create(false)
		if createErr != nil {
			// Keep the old instance even if its client has already gone.
			return nil, fmt.Errorf("endpoint: create successor pipe instance: %w", createErr)
		}
		l.handle = next
		if err == windows.ERROR_NO_DATA {
			_ = windows.CloseHandle(old)
			continue
		}
		err = l.ep.identity.verifyProcess(old, windows.GetNamedPipeClientProcessId, processIdentity)
		l.mu.Lock()
		if l.closed {
			err = net.ErrClosed
		}
		l.mu.Unlock()
		if err != nil {
			_ = windows.CloseHandle(old)
			return nil, err
		}
		return newPipeConn(old, pipeAddr(l.ep.address)), nil
	}
}

func (l *pipeListener) connect(h windows.Handle) error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return net.ErrClosed
	}
	op, err := newOverlapped(nil)
	if err != nil {
		l.mu.Unlock()
		return err
	}
	defer op.release()
	err = windows.ConnectNamedPipe(h, &op.ov)
	if err != windows.ERROR_IO_PENDING {
		l.mu.Unlock()
		return err
	}
	l.pending = op
	l.mu.Unlock()
	err = windows.GetOverlappedResult(h, &op.ov, &op.n, true)
	l.mu.Lock()
	l.pending = nil
	if l.closed {
		err = net.ErrClosed
	}
	l.mu.Unlock()
	return err
}

func (l *pipeListener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return net.ErrClosed
	}
	l.closed = true
	if l.pending != nil {
		_ = windows.CancelIoEx(l.handle, &l.pending.ov)
	}
	l.mu.Unlock()

	l.acceptMu.Lock()
	defer l.acceptMu.Unlock()
	return windows.CloseHandle(l.handle)
}
