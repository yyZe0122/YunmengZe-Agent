//go:build windows || linux || darwin

package proctree

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestManagedRootExitReclaimsGrandchild(t *testing.T) {
	siblingListener := managedListener(t)
	sibling := managedCommand("hold", siblingListener.Addr().String())
	if err := sibling.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sibling.Process.Kill(); _ = sibling.Wait() })
	siblingPeer, _ := acceptManagedPeer(t, siblingListener)
	variants := []string{"inherited", "closed-stdio", "closed-sentinel", "no-sentinel"}
	if runtime.GOOS == "windows" {
		variants = []string{"inherited", "closed-stdio", "new-console"}
	}
	for _, variant := range variants {
		t.Run(variant, func(t *testing.T) {
			listener := managedListener(t)
			p := startInteractiveFixture(t, "tree", listener.Addr().String(), variant)
			peer, pid := acceptManagedPeer(t, listener)
			gone := observeManagedGrandchild(t, p.root.Pid, pid)
			if variant == "no-sentinel" {
				verifyManagedSentinelEOF(t, p.Process)
			}
			if _, err := p.Stdin.Write([]byte{'x'}); err != nil {
				t.Fatal(err)
			}
			takeManaged(t, p.Done())
			checkManagedExit(t, p.Process, 7)
			if ready(p.managed.done) {
				t.Fatal("cleanup completed before either output was drained")
			}
			stdout, stderr := readManaged(p.Stdout), readManaged(p.Stderr)
			requireManagedTree(t, closeManagedFixture(t, p.Process, true))
			gone()
			requireManagedPeerGone(t, peer)
			for _, output := range []<-chan managedOutput{stdout, stderr} {
				if got := takeManaged(t, output); got.err != nil {
					t.Fatal(got.err)
				}
			}
			_ = siblingPeer.SetDeadline(time.Now().Add(time.Second))
			if _, err := siblingPeer.Write([]byte{'x'}); err != nil {
				t.Fatal(err)
			}
			var reply [1]byte
			if _, err := io.ReadFull(siblingPeer, reply[:]); err != nil || reply[0] != 'x' {
				t.Fatalf("unrelated sibling stopped: %q, %v", reply, err)
			}
		})
	}
}

func TestManagedEOFAndBlockedIO(t *testing.T) {
	t.Run("cooperative", func(t *testing.T) {
		listener := managedListener(t)
		p := startInteractiveFixture(t, "eof", listener.Addr().String())
		peer, _ := acceptManagedPeer(t, listener)
		stdout, stderr := readManaged(p.Stdout), readManaged(p.Stderr)
		requireManagedTree(t, closeManagedFixture(t, p.Process, false))
		checkManagedExit(t, p.Process, 23)
		if got := takeManaged(t, stdout); got.text != "stdout tail" || got.err != nil {
			t.Fatalf("stdout = %+v", got)
		}
		if got := takeManaged(t, stderr); got.text != "stderr tail" || got.err != nil {
			t.Fatalf("stderr = %+v", got)
		}
		requireManagedPeerGone(t, peer)
	})
	t.Run("ignores EOF", func(t *testing.T) {
		listener := managedListener(t)
		p := startInteractiveFixture(t, "hold", listener.Addr().String())
		peer, _ := acceptManagedPeer(t, listener)
		stdout, stderr := readManaged(p.Stdout), readManaged(p.Stderr)
		write := make(chan error, 1)
		go func() {
			_, err := p.Stdin.Write(bytes.Repeat([]byte{'x'}, 1<<20))
			write <- err
		}()
		select {
		case got := <-stdout:
			t.Fatalf("stdout read returned early: %+v", got)
		case err := <-write:
			t.Fatalf("stdin write returned early: %v", err)
		case <-time.After(25 * time.Millisecond):
		}
		started := time.Now()
		requireManagedTree(t, closeManagedFixture(t, p.Process, false))
		elapsed := time.Since(started)
		if elapsed < maxGrace || elapsed > 2*time.Second {
			t.Fatalf("forced stop after %v", elapsed)
		}
		t.Logf("native force and reap took %v", elapsed.Round(time.Millisecond))
		if err := takeManaged(t, write); err == nil {
			t.Fatal("blocked write succeeded")
		}
		takeManaged(t, p.managed.pipes.stdin.done)
		takeManaged(t, stdout)
		takeManaged(t, stderr)
		wait, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if state, err := p.WaitContext(wait); state == nil || state.Success() || err == nil {
			t.Fatalf("forced root: state=%v err=%v", state, err)
		}
		requireManagedPeerGone(t, peer)
	})
}

func TestManagedRootExitKeepsGrandchildTailDuringGrace(t *testing.T) {
	listener := managedListener(t)
	p := startInteractiveFixture(t, "grace-root", listener.Addr().String())
	peer, _ := acceptManagedPeer(t, listener)
	stdout, stderr := readManaged(p.Stdout), readManaged(p.Stderr)
	result := make(chan Termination, 1)
	go func() { result <- closeManagedFixture(t, p.Process, false) }()
	takeManaged(t, p.Done())
	// Let the root-exit observer run while the grandchild still has more to write.
	time.Sleep(25 * time.Millisecond)
	if _, err := peer.Write([]byte{'x'}); err != nil {
		t.Fatalf("grandchild was terminated before its tail: %v", err)
	}
	requireManagedTree(t, takeManaged(t, result))
	checkManagedExit(t, p.Process, 7)
	if got := takeManaged(t, stdout); got.text != "stdout tail" || got.err != nil {
		t.Fatalf("stdout = %+v", got)
	}
	if got := takeManaged(t, stderr); got.text != "stderr tail" || got.err != nil {
		t.Fatalf("stderr = %+v", got)
	}
	requireManagedPeerGone(t, peer)
}

func TestManagedConcurrentWaitShutdownTerminateAndRelease(t *testing.T) {
	baseline := managedResourceCount(t)
	for i := range 12 {
		listener := managedListener(t)
		mode := "hold"
		if i%3 == 2 {
			mode = "eof"
		}
		p := startInteractiveFixture(t, mode, listener.Addr().String())
		peer, _ := acceptManagedPeer(t, listener)
		stdout, stderr := readManaged(p.Stdout), readManaged(p.Stderr)
		cleanup, stop := context.WithTimeout(t.Context(), 3*time.Second)
		switch i % 3 {
		case 0:
			wait, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
			state, err := p.WaitContext(wait)
			cancel()
			if state != nil || !errors.Is(err, context.DeadlineExceeded) || ready(p.Done()) {
				t.Fatalf("wait ended the process: %v, %v", state, err)
			}
		case 1:
			p.Release()
			takeManaged(t, p.managed.pipes.stdin.done)
		case 2:
			_ = p.Stdin.Close()
			takeManaged(t, p.Done())
		}

		var callers sync.WaitGroup
		start := make(chan struct{})
		closed, waited := make(chan Termination, 8), make(chan *os.ProcessState, 4)
		for j := range 16 {
			callers.Go(func() {
				<-start
				switch j % 4 {
				case 0:
					closed <- p.ShutdownContext(cleanup)
				case 1:
					closed <- p.TerminateContext(cleanup)
				case 2:
					state, _ := p.WaitContext(cleanup)
					waited <- state
				case 3:
					p.Release()
				}
			})
		}
		close(start)
		callers.Wait()
		stop()
		close(closed)
		close(waited)
		for got := range closed {
			requireManagedTree(t, got)
		}
		state := takeManaged(t, waited)
		if state == nil || mode == "eof" && state.ExitCode() != 23 {
			t.Fatalf("first root wait returned %v", state)
		}
		for got := range waited {
			if got != state {
				t.Fatalf("different root result: %v vs %v", got, state)
			}
		}
		verifyManagedReap(t, p.Process)
		requireManagedPeerGone(t, peer)
		takeManaged(t, stdout)
		takeManaged(t, stderr)
		_ = peer.Close()
		_ = listener.Close()
	}
	if after := managedResourceCount(t); after > baseline+2 {
		t.Fatalf("process resources grew from %d to %d", baseline, after)
	}
}

func TestStartInteractiveRejectsPrewiredStdioAndCancel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ran")
	for _, field := range []string{"stdin", "stdout", "stderr", "Cancel"} {
		args := managedCommand("mark", path).Args
		cmd := exec.Command(args[0], args[1:]...)
		switch field {
		case "stdin":
			cmd.Stdin = strings.NewReader("")
		case "stdout":
			cmd.Stdout = io.Discard
		case "stderr":
			cmd.Stderr = io.Discard
		case "Cancel":
			cmd = exec.CommandContext(t.Context(), args[0], args[1:]...)
		}
		p, err := StartInteractive(cmd)
		if p != nil || err == nil || cmd.Process != nil || !strings.Contains(err.Error(), field) {
			t.Fatalf("invalid %s: process=%v error=%v", field, p, err)
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("command ran: %v", err)
	}
}

func TestManagedProcessFixture(t *testing.T) {
	sep := slices.Index(os.Args, "--")
	if sep < 0 {
		return
	}
	args := os.Args[sep+1:]
	mode, addr := args[0], args[1]
	switch mode {
	case "mark":
		if err := os.WriteFile(addr, []byte("ran"), 0600); err != nil {
			t.Fatal(err)
		}
		os.Exit(31)
	case "grace-root", "grace-child":
		childMode := "grace-child"
		if mode == "grace-child" {
			childMode = "grace-grandchild"
		}
		child := managedCommand(childMode, addr)
		child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
		setupManagedChild(t, child, true, false)
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		if mode == "grace-root" {
			if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
				t.Fatal(err)
			}
			os.Exit(7)
		}
		checkManagedFixtureChild(t, child, 23)
		os.Exit(0)
	case "tree", "tree-hold", "child":
		variant := args[2]
		child := managedCommand("child", addr, variant)
		if mode == "child" {
			child = managedCommand("grandchild", addr, variant)
		}
		child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
		setupManagedChild(t, child, variant != "no-sentinel", mode == "child" && variant == "new-console")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		if mode == "tree" {
			if variant == "no-sentinel" {
				closeManagedSentinel(t)
			}
			var unblock [1]byte
			if _, err := io.ReadFull(os.Stdin, unblock[:]); err != nil {
				t.Fatal(err)
			}
			os.Exit(7)
		}
		time.Sleep(30 * time.Second)
		os.Exit(90)
	}
	if mode == "grandchild" {
		if args[2] == "closed-stdio" {
			_ = os.Stdin.Close()
			_ = os.Stdout.Close()
			_ = os.Stderr.Close()
		}
		if args[2] == "closed-sentinel" {
			closeManagedSentinel(t)
		}
	}
	var term chan os.Signal
	if mode == "sigterm" {
		term = make(chan os.Signal, 1)
		signal.Notify(term, syscall.SIGTERM)
	} else if mode == "ignore-sigterm" {
		signal.Ignore(syscall.SIGTERM)
	}
	conn, err := net.Dial("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(conn, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	switch mode {
	case "eof":
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
	case "sigterm":
		<-term
	case "grace-grandchild":
		var unblock [1]byte
		if _, err := io.ReadFull(conn, unblock[:]); err != nil {
			t.Fatal(err)
		}
	default:
		_, _ = io.Copy(conn, conn)
		os.Exit(0)
	}
	fmt.Fprint(os.Stdout, "stdout tail")
	fmt.Fprint(os.Stderr, "stderr tail")
	os.Exit(23)
}

func checkManagedFixtureChild(t *testing.T, cmd *exec.Cmd, code int) {
	t.Helper()
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) || exitErr.ExitCode() != code {
		t.Fatalf("descendant exit: %v, want code %d", err, code)
	}
}

func managedCommand(mode string, args ...string) *exec.Cmd {
	return exec.Command(os.Args[0], append([]string{"-test.run=^TestManagedProcessFixture$", "--", mode}, args...)...)
}

func startInteractiveFixture(t *testing.T, mode string, args ...string) *InteractiveProcess {
	t.Helper()
	p, err := StartInteractive(managedCommand(mode, args...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Release() })
	return p
}

func managedListener(t *testing.T) *net.TCPListener {
	t.Helper()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	_ = listener.SetDeadline(time.Now().Add(6 * time.Second))
	return listener
}

func acceptManagedPeer(t *testing.T, listener *net.TCPListener) (*net.TCPConn, int) {
	t.Helper()
	conn, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	return conn, pid
}

func requireManagedPeerGone(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	var b [1]byte
	if n, err := conn.Read(b[:]); n != 0 || err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("helper still connected: read %d bytes, error %v", n, err)
	}
}

type managedOutput struct {
	text string
	err  error
}

func readManaged(stream io.Reader) <-chan managedOutput {
	done := make(chan managedOutput, 1)
	go func() {
		b, err := io.ReadAll(stream)
		done <- managedOutput{string(b), err}
	}()
	return done
}

func takeManaged[T any](t *testing.T, done <-chan T) T {
	t.Helper()
	select {
	case out := <-done:
		return out
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for managed fixture")
		var zero T
		return zero
	}
}

func checkManagedExit(t *testing.T, p *Process, code int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	state, err := p.WaitContext(ctx)
	var exitErr *exec.ExitError
	if state == nil || state.ExitCode() != code || !errors.As(err, &exitErr) || exitErr.ProcessState != state {
		t.Fatalf("root state=%v error=%v; want exit %d", state, err, code)
	}
}

func closeManagedFixture(t *testing.T, p *Process, force bool) Termination {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if force {
		return p.TerminateContext(ctx)
	}
	return p.ShutdownContext(ctx)
}

func requireManagedTree(t *testing.T, result Termination) {
	t.Helper()
	if result.Scope != Tree || result.Err != nil {
		t.Fatalf("termination = %+v", result)
	}
}
