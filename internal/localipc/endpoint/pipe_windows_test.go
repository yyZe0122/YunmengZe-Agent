package endpoint

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func mustListen(t *testing.T, ep Endpoint) *pipeListener {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	l, err := Listen(ctx, ep)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l.(*pipeListener)
}

func acceptAsync(l net.Listener) <-chan connResult {
	result := make(chan connResult, 1)
	go func() {
		c, err := l.Accept()
		result <- connResult{c, err}
	}()
	return result
}

func mustDial(t *testing.T, ep Endpoint) *pipeConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, ep)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*pipeConn)
}

func connectPair(t *testing.T, l net.Listener, ep Endpoint) (*pipeConn, *pipeConn) {
	t.Helper()
	accept := acceptAsync(l)
	client := mustDial(t, ep)
	server := receive(t, accept)
	if server.err != nil {
		t.Fatal(server.err)
	}
	t.Cleanup(func() { _ = server.conn.Close() })
	return client, server.conn.(*pipeConn)
}

func TestWindowsHandoffRetainsNameWhenClientLeaves(t *testing.T) {
	dir := t.TempDir()
	ep := mustResolve(t, dir)
	l := mustListen(t, ep)
	paused, release := make(chan struct{}), make(chan struct{})
	var unpause sync.Once
	defer unpause.Do(func() { close(release) })
	create := l.create
	l.create = func(first bool) (windows.Handle, error) {
		close(paused)
		<-release
		return create(first)
	}
	client := mustDial(t, ep) // Exercise ERROR_PIPE_CONNECTED before Accept.
	accept := acceptAsync(l)
	receive(t, paused)
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if h, err := openPipe(windows.StringToUTF16Ptr(ep.Address()), windows.CreateFile); err != windows.ERROR_PIPE_BUSY {
		if err == nil {
			_ = windows.CloseHandle(h)
		}
		t.Fatalf("open before successor: %v, want ERROR_PIPE_BUSY", err)
	}
	contender := startPipeProcess(t, "handoff", dir)
	contender.proceed(t)
	contender.expect(t, "waiting")
	var launches atomic.Int32
	busy, cancelBusy := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancelBusy()
	if c, err := DialOrLaunch(busy, ep, func(context.Context) error {
		launches.Add(1)
		return errors.New("unexpected launch while pipe is busy")
	}); c != nil || !errors.Is(err, context.DeadlineExceeded) || launches.Load() != 0 {
		t.Fatalf("DialOrLaunch during handoff = %v, %v, launches %d", c, err, launches.Load())
	}
	select {
	case line := <-contender.lines:
		t.Fatalf("competing helper returned during handoff: %q", line)
	case err := <-contender.done:
		t.Fatalf("competing helper exited during handoff: %v", err)
	default:
	}
	unpause.Do(func() { close(release) })
	got := receive(t, accept)
	if got.err == nil {
		_ = got.conn.Close()
	} else if !errors.Is(got.err, ErrIdentityMismatch) {
		t.Fatalf("Accept after client closed = %v", got.err)
	}
	contender.expect(t, "contended")
	if err := receive(t, contender.done); err != nil {
		t.Fatalf("competing helper failed after handoff: %v", err)
	}
}

func TestWindowsEarlyDisconnectAndSuccessorFailureRetainFirstInstance(t *testing.T) {
	ep := mustResolve(t, t.TempDir())
	l := mustListen(t, ep)
	first := l.handle
	client := mustDial(t, ep)
	_ = client.Close()
	create := l.create
	l.create = func(bool) (windows.Handle, error) { return windows.InvalidHandle, windows.ERROR_NOT_ENOUGH_MEMORY }
	if c, err := l.Accept(); c != nil || !errors.Is(err, windows.ERROR_NOT_ENOUGH_MEMORY) || l.handle != first {
		t.Fatalf("Accept with failed successor = %v, %v, retained = %v", c, err, l.handle == first)
	}
	l.create = create
	client, server := connectPair(t, l, ep)
	if server.handle == first {
		t.Fatal("early disconnect was handed off")
	}
	_ = client.Close()
	_ = server.Close()
}

func TestWindowsPipeSecurityAndWin32Parameters(t *testing.T) {
	ep := mustResolve(t, t.TempDir())
	sd, err := ep.identity.pipeSecurity()
	if err != nil {
		t.Fatal(err)
	}
	name := windows.StringToUTF16Ptr(ep.Address())
	for _, first := range []bool{true, false} {
		h, err := createPipe(name, sd, first, func(name *uint16, flags, mode, instances, out, in, timeout uint32, sa *windows.SecurityAttributes) (windows.Handle, error) {
			wantFlags := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
			if first {
				wantFlags |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
			}
			if flags != wantFlags || mode != windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS ||
				sa.InheritHandle != 0 || sa.SecurityDescriptor != sd || sa.Length != uint32(unsafe.Sizeof(*sa)) ||
				instances != windows.PIPE_UNLIMITED_INSTANCES || out != in {
				t.Fatalf("unexpected CreateNamedPipe arguments: flags %#x, mode %#x, SA %+v, instances %d, buffers %d/%d", flags, mode, sa, instances, out, in)
			}
			return windows.CreateNamedPipe(name, flags, mode, instances, out, in, timeout, sa)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(h)
		if err := ep.identity.verifyPipeSecurity(h); err != nil {
			t.Fatalf("read back owner and DACL (first %v): %v", first, err)
		}
		assertPipeLabel(t, ep.identity, h)
	}
	client, err := openPipe(name, func(name *uint16, access, share uint32, sa *windows.SecurityAttributes, disposition, flags uint32, template windows.Handle) (windows.Handle, error) {
		if access != windows.FILE_READ_DATA|windows.FILE_WRITE_DATA|windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL|windows.SYNCHRONIZE ||
			disposition != windows.OPEN_EXISTING || flags != windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION || sa != nil {
			t.Fatalf("unexpected CreateFile arguments: access %#x, disposition %d, flags %#x, SA %+v", access, disposition, flags, sa)
		}
		return windows.CreateFile(name, access, share, sa, disposition, flags, template)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(client)
	if err := ep.identity.verifyPipeSecurity(client); err != nil {
		t.Fatalf("verify actual client handle: %v", err)
	}
	wrong := ep.identity
	wrong.user, err = windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatal(err)
	}
	if err := wrong.verifyPipeSecurity(client); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("owner check with another expected user = %v", err)
	}
	if err := ep.identity.verifyProcess(client, func(windows.Handle, *uint32) error { return windows.ERROR_ACCESS_DENIED }, processIdentity); !errors.Is(err, ErrIdentityMismatch) || !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("verify PID query failure = %v", err)
	}
}

func assertPipeLabel(t *testing.T, id endpointIdentity, h windows.Handle) {
	t.Helper()
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.LABEL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	sacl, _, err := sd.SACL()
	if err != nil || sacl == nil || sacl.AceCount != 1 {
		t.Fatalf("mandatory label ACL = %v, %v", sacl, err)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(sacl, 0, &ace); err != nil {
		t.Fatal(err)
	}
	const mandatoryLabelACE = 0x11
	const noWriteUp = 0x1
	if ace.Header.AceType != mandatoryLabelACE || ace.Mask != noWriteUp || !id.integrity.Equals((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
		t.Fatalf("unexpected label ACE: type %#x, policy %#x", ace.Header.AceType, ace.Mask)
	}
}

func TestWindowsDialRefusesIdentityAndPermissionsBeforeProtocol(t *testing.T) {
	for _, mode := range []string{"owner", "DACL", "access denied", "integrity", "elevation", "token query failure"} {
		t.Run(mode, func(t *testing.T) {
			ep := mustResolve(t, t.TempDir())
			sd, err := ep.identity.pipeSecurity()
			if err != nil {
				t.Fatal(err)
			}
			if mode == "DACL" || mode == "access denied" {
				sid := ep.identity.user.String()
				acl := "(A;;FA;;;" + sid + ")(A;;FR;;;WD)"
				if mode == "access denied" {
					acl = "(D;;0x03;;;" + sid + ")(A;;FA;;;" + sid + ")"
				}
				sd, err = windows.SecurityDescriptorFromString("O:" + sid + "D:P" + acl)
				if err != nil {
					t.Fatal(err)
				}
			}
			h, err := createPipe(windows.StringToUTF16Ptr(ep.Address()), sd, true, windows.CreateNamedPipe)
			if err != nil {
				t.Fatal(err)
			}
			server := newPipeConn(h, pipeAddr(ep.Address()))
			defer server.Close()
			switch mode {
			case "owner":
				ep.identity.user, err = windows.CreateWellKnownSid(windows.WinWorldSid)
			case "integrity":
				ep.identity.integrity, err = windows.StringToSid("S-1-16-0")
			case "elevation":
				ep.identity.elevated ^= 1
			}
			if err != nil {
				t.Fatal(err)
			}
			var launches, queries int
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			var group launchGroup
			dialer := Dial
			if mode == "token query failure" {
				dialer = func(ctx context.Context, ep Endpoint) (net.Conn, error) {
					return dialWithIdentity(ctx, ep, func(windows.Handle) (endpointIdentity, error) {
						queries++
						return processIdentity(0)
					})
				}
			}
			conn, err := group.dialOrLaunch(ctx, ep, dialer, func(context.Context) error { launches++; return nil })
			if conn != nil || launches != 0 || !errors.Is(err, ErrIdentityMismatch) || mode == "access denied" && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				t.Fatalf("DialOrLaunch mismatched peer = %v, %v, launches %d", conn, err, launches)
			}
			if mode == "token query failure" && (queries != 1 || !errors.Is(err, windows.ERROR_INVALID_HANDLE)) {
				t.Fatalf("failed token query lost its cause or retried: %v, queries %d", err, queries)
			}
			if mode != "access denied" {
				op, err := newOverlapped(nil)
				if err != nil {
					t.Fatal(err)
				}
				defer op.release()
				if err := windows.ConnectNamedPipe(h, &op.ov); err != windows.ERROR_NO_DATA {
					if err == windows.ERROR_IO_PENDING {
						_ = windows.CancelIoEx(h, &op.ov)
						_ = windows.GetOverlappedResult(h, &op.ov, &op.n, true)
					}
					t.Fatalf("the rejected client did not close its actual handle: %v", err)
				}
				if err := server.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				var data [1]byte
				if n, _ := server.Read(data[:]); n != 0 {
					t.Fatal("rejected client sent protocol data")
				}
			}
		})
	}
}

func TestWindowsAcceptRefusesMismatchedTokenAndKeepsListening(t *testing.T) {
	ep := mustResolve(t, t.TempDir())
	l := mustListen(t, ep)
	l.ep.identity.elevated ^= 1
	client := mustDial(t, ep)
	if c, err := l.Accept(); c != nil || !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("Accept wrong elevation = %v, %v", c, err)
	}
	if err := client.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var data [1]byte
	if n, err := client.Read(data[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("rejected connection received %d bytes, error %v", n, err)
	}
	l.ep.identity = ep.identity
	_, _ = connectPair(t, l, ep)
}

type testPipeProcess struct {
	cmd   *exec.Cmd
	input io.WriteCloser
	lines <-chan string
	done  <-chan error
}

func startPipeProcess(t *testing.T, mode, dir string) testPipeProcess {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestPipeHelper$", "--", mode, dir)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := make(chan string, 32)
	done := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(output)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
		done <- cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = input.Close()
		_ = cmd.Process.Kill()
		receive(t, done)
	})
	p := testPipeProcess{cmd, input, lines, done}
	p.expect(t, "ready")
	return p
}

func (p testPipeProcess) expect(t *testing.T, want string) {
	t.Helper()
	if got := receive(t, p.lines); got != want {
		t.Fatalf("helper reported %q, want %q", got, want)
	}
}

func (p testPipeProcess) proceed(t *testing.T) {
	t.Helper()
	if _, err := fmt.Fprintln(p.input, "go"); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsCrossProcessElection(t *testing.T) {
	dir := t.TempDir()
	a, b := startPipeProcess(t, "listen", dir), startPipeProcess(t, "listen", dir)
	a.proceed(t)
	b.proceed(t)
	x, y := receive(t, a.lines), receive(t, b.lines)
	if x == "contended" {
		a, b, x, y = b, a, y, x
	}
	if x != "owner" || y != "contended" {
		t.Fatalf("election results: %q and %q", x, y)
	}
}

func TestWindowsReelectionAfterOwnerExitAndLastHandleClose(t *testing.T) {
	dir := t.TempDir()
	ep := mustResolve(t, dir)
	owner := startPipeProcess(t, "hold", dir)
	owner.proceed(t)
	owner.expect(t, "owner")
	client := mustDial(t, ep)
	var serverHandle uintptr
	line := receive(t, owner.lines)
	if _, err := fmt.Sscanf(line, "accepted %d", &serverHandle); err != nil {
		t.Fatalf("read accepted handle from helper: %q, %v", line, err)
	}
	process, err := windows.OpenProcess(windows.PROCESS_DUP_HANDLE, false, uint32(owner.cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	// A client handle alone can outlive the server after Windows releases the
	// name. Retain the accepted server handle to exercise a still-busy name.
	var retained windows.Handle
	err = windows.DuplicateHandle(process, windows.Handle(serverHandle), windows.CurrentProcess(), &retained, 0, false, windows.DUPLICATE_SAME_ACCESS)
	_ = windows.CloseHandle(process)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if retained != 0 {
			_ = windows.CloseHandle(retained)
		}
	}()
	if err := owner.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, owner.done); err == nil {
		t.Fatal("listener helper did not terminate from forced exit")
	}
	if h, err := openPipe(windows.StringToUTF16Ptr(ep.Address()), windows.CreateFile); err != windows.ERROR_PIPE_BUSY {
		if err == nil {
			_ = windows.CloseHandle(h)
		}
		t.Fatalf("open with retained handles after owner exit = %v, want ERROR_PIPE_BUSY", err)
	}
	blocked, cancelBlocked := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancelBlocked()
	other, err := Listen(blocked, ep)
	if other != nil {
		_ = other.Close()
	}
	if other != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Listen with a client handle left open after owner exit = %v, %v", other, err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := windows.CloseHandle(retained); err != nil {
		t.Fatal(err)
	}
	retained = 0
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if c, err := Dial(ctx, ep); !errors.Is(err, ErrNotRunning) {
		if c != nil {
			_ = c.Close()
		}
		t.Fatalf("Dial after closing the remaining client = %v", err)
	}
	l := mustListen(t, ep)
	_, _ = connectPair(t, l, ep)
	if other, err := Listen(ctx, ep); other != nil || !errors.Is(err, ErrAlreadyRunning) {
		if other != nil {
			_ = other.Close()
		}
		t.Fatalf("Listen after re-election = %v, %v", other, err)
	}
}

func TestWindowsCrossProcessDialOrLaunch(t *testing.T) {
	dir := t.TempDir()
	a, b := startPipeProcess(t, "launch", dir), startPipeProcess(t, "launch", dir)
	a.proceed(t)
	b.proceed(t)
	a.expect(t, "launch")
	b.expect(t, "launch")
	a.proceed(t)
	b.proceed(t)
	x, y := receive(t, a.lines), receive(t, b.lines)
	if x == "contended" {
		x, y = y, x
	}
	if x != "owner" || y != "contended" {
		t.Fatalf("launch elections: %q and %q", x, y)
	}
	a.expect(t, "connected")
	b.expect(t, "connected")
}

func TestWindowsLaunchWaitersGetIndependentPipeConnections(t *testing.T) {
	ep := mustResolve(t, t.TempDir())
	var group launchGroup
	var count atomic.Int32
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	launch := func(ctx context.Context) error {
		count.Add(1)
		started <- ctx
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
		}
		l, err := Listen(ctx, ep)
		if err != nil {
			return err
		}
		t.Cleanup(func() { _ = l.Close() })
		go echoPipe(l)
		return nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	first := startDial(firstCtx, &group, ep, Dial, launch)
	shared := receive(t, started)
	a, b := startDial(ctx, &group, ep, Dial, launch), startDial(ctx, &group, ep, Dial, launch)
	waitForJoin(t, &group, ep, 3)
	cancelFirst()
	if got := receive(t, first); got.conn != nil || !errors.Is(got.err, context.Canceled) || shared.Err() != nil {
		t.Fatalf("leader = %+v, shared error = %v", got, shared.Err())
	}
	close(release)
	x, y := receive(t, a), receive(t, b)
	if x.err != nil || y.err != nil || x.conn == nil || y.conn == nil || x.conn == y.conn || count.Load() != 1 {
		t.Fatalf("first = %+v, second = %+v, launches = %d", x, y, count.Load())
	}
	defer x.conn.Close()
	defer y.conn.Close()
	for i, conn := range []net.Conn{x.conn, y.conn} {
		mustDeadline(t, conn.SetDeadline(time.Now().Add(time.Second)))
		want := byte('a' + i)
		if n, err := conn.Write([]byte{want}); n != 1 || err != nil {
			t.Fatalf("pipe %d write = %d, %v", i, n, err)
		}
		var echo [1]byte
		if _, err := io.ReadFull(conn, echo[:]); err != nil || echo[0] != want {
			t.Fatalf("pipe %d echo = %q, %v", i, echo, err)
		}
	}
}

type pipeWaitContext struct {
	context.Context
	waiting sync.Once
}

func (c *pipeWaitContext) Deadline() (time.Time, bool) {
	// Listen first asks for the deadline inside waitForPipe on a busy name.
	c.waiting.Do(func() { fmt.Println("waiting") })
	return c.Context.Deadline()
}

func TestPipeHelper(t *testing.T) {
	if len(os.Args) < 4 || os.Args[len(os.Args)-3] != "--" {
		return
	}
	mode, dir := os.Args[len(os.Args)-2], os.Args[len(os.Args)-1]
	ep := mustResolve(t, dir)
	input := bufio.NewScanner(os.Stdin)
	fmt.Println("ready")
	if !input.Scan() || input.Text() != "go" {
		t.Fatal("helper missed start barrier")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	acquire := func(ctx context.Context) error {
		l, err := Listen(ctx, ep)
		if errors.Is(err, ErrAlreadyRunning) {
			fmt.Println("contended")
			return err
		}
		if err != nil {
			return err
		}
		t.Cleanup(func() { _ = l.Close() })
		fmt.Println("owner")
		go echoPipe(l)
		return nil
	}
	switch mode {
	case "listen":
		if err := acquire(ctx); err != nil && !errors.Is(err, ErrAlreadyRunning) {
			t.Fatal(err)
		}
	case "handoff":
		if err := acquire(&pipeWaitContext{Context: ctx}); !errors.Is(err, ErrAlreadyRunning) {
			t.Fatalf("competing Listen = %v, want ErrAlreadyRunning", err)
		}
		return
	case "hold":
		l := mustListen(t, ep)
		fmt.Println("owner")
		c, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		fmt.Println("accepted", c.(*pipeConn).handle)
	case "launch":
		c, err := DialOrLaunch(ctx, ep, func(ctx context.Context) error {
			fmt.Println("launch")
			if !input.Scan() || input.Text() != "go" {
				return errors.New("helper missed launch barrier")
			}
			return acquire(ctx)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.WriteString(c, "x"); err != nil {
			t.Fatal(err)
		}
		var echo [1]byte
		if _, err := io.ReadFull(c, echo[:]); err != nil || string(echo[:]) != "x" {
			t.Fatalf("Core echo = %q, %v", echo, err)
		}
		fmt.Println("connected")
	default:
		t.Fatal("unknown helper mode", mode)
	}
	for input.Scan() {
		if strings.TrimSpace(input.Text()) == "stop" {
			break
		}
	}
}

func echoPipe(l net.Listener) {
	for {
		c, err := l.Accept()
		if errors.Is(err, ErrIdentityMismatch) {
			continue
		}
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(3 * time.Second))
			var b [1]byte
			if _, err := io.ReadFull(c, b[:]); err == nil {
				_, _ = c.Write(b[:])
			}
		}(c)
	}
}
