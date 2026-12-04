package endpoint

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

type ioResult struct {
	n   int
	err error
}

func runIO(f func([]byte) (int, error), data []byte) <-chan ioResult {
	result := make(chan ioResult, 1)
	go func() {
		n, err := f(data)
		result <- ioResult{n, err}
	}()
	return result
}

func mustDeadline(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func assertTimeout(t *testing.T, err error) {
	t.Helper()
	var timeout net.Error
	if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("expected a net timeout wrapping os.ErrDeadlineExceeded, got %v", err)
	}
}

func assertPending(t *testing.T, result <-chan ioResult) {
	t.Helper()
	select {
	case got := <-result:
		t.Fatalf("I/O returned before its barrier: %+v", got)
	default:
	}
}

func pendingOperations(c *pipeConn) <-chan *windows.Overlapped {
	submitted := make(chan *windows.Overlapped, 8)
	c.complete = func(h windows.Handle, ov *windows.Overlapped, done *uint32, wait bool) error {
		submitted <- ov
		return windows.GetOverlappedResult(h, ov, done, wait)
	}
	return submitted
}

func TestWindowsInFlightDeadlinesAreIndependentAndRecoverable(t *testing.T) {
	ep := mustResolve(t, t.TempDir())
	client, server := connectPair(t, mustListen(t, ep), ep)
	submitted := pendingOperations(client)
	canceled := make(chan uint32, 2)
	complete := client.complete
	client.complete = func(h windows.Handle, ov *windows.Overlapped, done *uint32, wait bool) error {
		err := complete(h, ov, done, wait)
		if err == windows.ERROR_OPERATION_ABORTED {
			t.Logf("native canceled completion: count %d, OVERLAPPED.InternalHigh %d", *done, ov.InternalHigh)
			canceled <- *done
		}
		return err
	}
	readBuf := make([]byte, 7)
	reading := runIO(client.Read, readBuf)
	readOp := receive(t, submitted)
	data := bytes.Repeat([]byte{'x'}, 8<<20)
	writing := runIO(client.Write, data)
	writeOp := receive(t, submitted)
	if readOp == writeOp || readOp.HEvent == writeOp.HEvent {
		t.Fatal("opposite directions share Windows operation state")
	}
	old := time.Now().Add(150 * time.Millisecond)
	mustDeadline(t, client.SetDeadline(old))
	mustDeadline(t, client.SetReadDeadline(old.Add(3*time.Second)))
	mustDeadline(t, client.SetWriteDeadline(time.Time{}))
	<-time.After(time.Until(old) + 20*time.Millisecond)
	assertPending(t, reading)
	assertPending(t, writing)

	mustDeadline(t, client.SetReadDeadline(time.Now().Add(10*time.Millisecond)))
	got := receive(t, reading)
	assertTimeout(t, got.err)
	_ = receive(t, canceled)
	if got.n != 0 {
		t.Fatalf("read with no peer data returned %d bytes", got.n)
	}
	assertPending(t, writing)
	mustDeadline(t, client.SetReadDeadline(time.Now().Add(-time.Second)))
	if n, err := client.Read(readBuf); n != 0 {
		t.Fatalf("expired read returned %d bytes, %v", n, err)
	} else {
		assertTimeout(t, err)
	}
	mustDeadline(t, client.SetReadDeadline(time.Time{}))
	reading = runIO(client.Read, readBuf)
	receive(t, submitted)
	if _, err := server.Write([]byte("reply")); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, reading); got.err != nil || got.n != 5 || string(readBuf[:got.n]) != "reply" {
		t.Fatalf("read after timeout = %+v, data %q", got, readBuf)
	}
	assertPending(t, writing)
	mustDeadline(t, server.SetReadDeadline(time.Now().Add(3*time.Second)))
	var prefix [1024]byte
	if _, err := io.ReadFull(server, prefix[:]); err != nil || !bytes.Equal(prefix[:], data[:len(prefix)]) {
		t.Fatalf("read partial pending write: %v", err)
	}
	assertPending(t, writing)
	mustDeadline(t, client.SetWriteDeadline(time.Now().Add(-time.Second)))
	partial := receive(t, writing)
	assertTimeout(t, partial.err)
	completed := int(receive(t, canceled))
	if n, err := client.Write([]byte("y")); n != 0 {
		t.Fatalf("expired write returned %d bytes, %v", n, err)
	} else {
		assertTimeout(t, err)
	}
	mustDeadline(t, client.SetWriteDeadline(time.Time{}))
	writing = runIO(client.Write, []byte("y"))
	received := len(prefix)
	for {
		n, err := server.Read(prefix[:])
		if err != nil {
			t.Fatalf("read after canceled partial write: %v", err)
		}
		if i := bytes.IndexByte(prefix[:n], 'y'); i >= 0 {
			if i != n-1 {
				t.Fatalf("canceled write continued after next marker: %q", prefix[i:n])
			}
			received += i
			break
		}
		received += n
	}
	if partial.n != completed || completed >= len(data) {
		t.Fatalf("partial write returned %d of %d bytes, Windows reported %d", partial.n, len(data), completed)
	}
	if completed == 0 {
		// NPFS can cancel the pending write with a zero completion count
		// after the peer has already read the prefix directly from it.
		if received != len(prefix) {
			t.Fatalf("peer received %d bytes for a zero completion, want only the %d bytes read before cancellation", received, len(prefix))
		}
	} else if partial.n != received || partial.n < len(prefix) {
		t.Fatalf("partial write returned %d bytes, peer received %d, including the %d-byte prefix", partial.n, received, len(prefix))
	}
	if got := receive(t, writing); got.err != nil || got.n != 1 {
		t.Fatalf("write after timeout = %+v", got)
	}
}

func TestWindowsWriteDeadlinePreservesReportedPartialCompletion(t *testing.T) {
	ep := mustResolve(t, t.TempDir())
	client, _ := connectPair(t, mustListen(t, ep), ep)
	const completed = 1024
	submitted := make(chan struct{}, 1)
	client.complete = func(h windows.Handle, ov *windows.Overlapped, done *uint32, wait bool) error {
		submitted <- struct{}{}
		err := windows.GetOverlappedResult(h, ov, done, wait)
		if err == windows.ERROR_OPERATION_ABORTED {
			*done = completed
		}
		return err
	}
	writing := runIO(client.Write, make([]byte, 8<<20))
	receive(t, submitted)
	mustDeadline(t, client.SetWriteDeadline(time.Now().Add(-time.Second)))
	got := receive(t, writing)
	assertTimeout(t, got.err)
	if got.n != completed {
		t.Fatalf("canceled Write returned %d bytes, kernel completion reported %d", got.n, completed)
	}
}

func TestWindowsCancellationKeepsBufferUntilCompletionIsCollected(t *testing.T) {
	ep := mustResolve(t, t.TempDir())
	client, server := connectPair(t, mustListen(t, ep), ep)
	submitted := make(chan *windows.Overlapped, 1)
	collect := make(chan struct{})
	var allowCollect sync.Once
	defer allowCollect.Do(func() { close(collect) })
	client.complete = func(h windows.Handle, ov *windows.Overlapped, done *uint32, wait bool) error {
		submitted <- ov
		<-collect
		return windows.GetOverlappedResult(h, ov, done, wait)
	}
	requested := make(chan *windows.Overlapped, 2)
	kernelCancel := make(chan struct{})
	var allowCancel sync.Once
	defer allowCancel.Do(func() { close(kernelCancel) })
	canceled := make(chan error, 2)
	client.cancel = func(h windows.Handle, ov *windows.Overlapped) error {
		requested <- ov
		go func() {
			<-kernelCancel
			canceled <- windows.CancelIoEx(h, ov)
		}()
		return nil
	}
	buf := make([]byte, 12)
	read := runIO(client.Read, buf)
	op := receive(t, submitted)
	mustDeadline(t, client.SetReadDeadline(time.Now().Add(-time.Second)))
	if request := receive(t, requested); request != op {
		t.Fatal("cancellation selected a different operation")
	}
	if status, err := windows.WaitForSingleObject(op.HEvent, 0); err != nil || status != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("operation completed before cancellation barrier: status %d, error %v", status, err)
	}
	assertPending(t, read)
	allowCancel.Do(func() { close(kernelCancel) })
	if err := receive(t, canceled); err != nil {
		t.Fatal(err)
	}
	assertPending(t, read)
	allowCollect.Do(func() { close(collect) })
	got := receive(t, read)
	assertTimeout(t, got.err)
	if got.n != 0 {
		t.Fatalf("canceled read returned %d bytes", got.n)
	}
	copy(buf, "buffer reuse")
	mustDeadline(t, client.SetReadDeadline(time.Time{}))
	if _, err := server.Write([]byte("new")); err != nil {
		t.Fatal(err)
	}
	if n, err := client.Read(buf); err != nil || n != 3 || string(buf) != "newfer reuse" {
		t.Fatalf("reused buffer = %q, n = %d, error %v", buf, n, err)
	}
}

func TestWindowsCancellationLosesToRealCompletion(t *testing.T) {
	ep := mustResolve(t, t.TempDir())
	client, server := connectPair(t, mustListen(t, ep), ep)
	submitted := make(chan *windows.Overlapped, 1)
	collect := make(chan struct{})
	var allowCollect sync.Once
	defer allowCollect.Do(func() { close(collect) })
	client.complete = func(h windows.Handle, ov *windows.Overlapped, done *uint32, wait bool) error {
		submitted <- ov
		<-collect
		return windows.GetOverlappedResult(h, ov, done, wait)
	}
	canceled := make(chan error, 2)
	client.cancel = func(h windows.Handle, ov *windows.Overlapped) error {
		err := windows.CancelIoEx(h, ov)
		canceled <- err
		return err
	}
	buf := make([]byte, 20)
	read := runIO(client.Read, buf)
	op := receive(t, submitted)
	if n, err := server.Write([]byte("done")); err != nil || n != 4 {
		t.Fatalf("peer write = %d, %v", n, err)
	}
	if status, err := windows.WaitForSingleObject(op.HEvent, 1000); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("kernel completion barrier = %d, %v", status, err)
	}
	mustDeadline(t, client.SetReadDeadline(time.Now().Add(-time.Second)))
	if err := receive(t, canceled); err != windows.ERROR_NOT_FOUND {
		t.Fatalf("CancelIoEx after completion = %v", err)
	}
	assertPending(t, read)
	allowCollect.Do(func() { close(collect) })
	if got := receive(t, read); got.n != 4 || got.err != nil || string(buf[:4]) != "done" {
		t.Fatalf("result after losing cancellation = %+v, data %q", got, buf)
	}
}

func TestWindowsBothDirectionsDeadlineAndCloseWakeBlockedIO(t *testing.T) {
	ep := mustResolve(t, t.TempDir())
	client, _ := connectPair(t, mustListen(t, ep), ep)
	submitted := pendingOperations(client)
	buf := make([]byte, 8<<20)
	read := runIO(client.Read, make([]byte, 1))
	write := runIO(client.Write, buf)
	receive(t, submitted)
	receive(t, submitted)
	mustDeadline(t, client.SetDeadline(time.Now().Add(-time.Second)))
	assertTimeout(t, receive(t, read).err)
	assertTimeout(t, receive(t, write).err)
	mustDeadline(t, client.SetDeadline(time.Time{}))
	read = runIO(client.Read, make([]byte, 1))
	write = runIO(client.Write, buf)
	receive(t, submitted)
	receive(t, submitted)
	closed := make(chan error, 1)
	go func() { closed <- client.Close() }()
	for _, result := range []<-chan ioResult{read, write} {
		if got := receive(t, result); !errors.Is(got.err, net.ErrClosed) {
			t.Fatalf("Close woke I/O with %+v", got)
		}
	}
	if err := receive(t, closed); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("repeated Close = %v", err)
	}
}

func TestWindowsPeerAndListenerClose(t *testing.T) {
	ep := mustResolve(t, t.TempDir())
	l := mustListen(t, ep)
	client, server := connectPair(t, l, ep)
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := client.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("read after peer closed = %d, %v", n, err)
	}
	if n, err := client.Write([]byte("x")); n != 0 || !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write after peer closed = %d, %v", n, err)
	}
	a, b := acceptAsync(l), acceptAsync(l)
	waitUntil(t, func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.pending != nil
	})
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	for _, accept := range []<-chan connResult{a, b} {
		if got := receive(t, accept); got.conn != nil || !errors.Is(got.err, net.ErrClosed) {
			t.Fatalf("closed listener returned %+v", got)
		}
	}
	if err := l.Close(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("repeated Listener.Close = %v", err)
	}
}
