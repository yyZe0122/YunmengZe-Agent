package proctree

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsTaskkillTimeoutKillsHelperAndRoot(t *testing.T) {
	root := startTaskkillTestRoot(t)
	ready := filepath.Join(t.TempDir(), "pid")
	result := make(chan Termination, 1)
	start := time.Now()
	ctx, cancel := context.WithDeadline(t.Context(), start.Add(time.Second))
	defer cancel()
	go func() {
		result <- root.terminate(ctx, func(int) (*exec.Cmd, error) {
			return taskkillTestCommand("block", ready), nil
		})
	}()

	pid := awaitTaskkillTestPID(t, ready)
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	select {
	case got := <-result:
		if got.Scope != RootOnly || !errors.Is(got.Err, context.DeadlineExceeded) || !strings.Contains(got.Err.Error(), "taskkill") {
			t.Fatalf("termination=%+v", got)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("hung tree helper exceeded its deadline")
	}
	if time.Since(start) > 1250*time.Millisecond {
		t.Fatalf("termination took %s", time.Since(start))
	}
	assertTaskkillHelperKilled(t, handle, 500)
	assertTaskkillTestRootKilled(t, root)
}

func TestWindowsTaskkillStopsWhenCleanupDeadlineTightens(t *testing.T) {
	root := startTaskkillTestRoot(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	ready := filepath.Join(t.TempDir(), "pid")
	result := make(chan Termination, 1)
	go func() {
		result <- root.terminate(ctx, func(int) (*exec.Cmd, error) {
			return taskkillTestCommand("block", ready), nil
		})
	}()
	pid := awaitTaskkillTestPID(t, ready)
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)

	start := time.Now()
	timer := time.AfterFunc(100*time.Millisecond, func() { cancel(context.DeadlineExceeded) })
	defer timer.Stop()
	select {
	case got := <-result:
		if got.Scope != RootOnly || !errors.Is(got.Err, context.DeadlineExceeded) {
			t.Fatalf("termination=%+v", got)
		}
	case <-time.After(600 * time.Millisecond):
		t.Fatal("tree helper ignored the shortened cleanup budget")
	}
	assertTaskkillHelperKilled(t, handle, 400)
	assertTaskkillTestRootKilled(t, root)
	elapsed := time.Since(start)
	if elapsed > 600*time.Millisecond {
		t.Fatalf("helper and root exited after %s", elapsed)
	}
	t.Logf("helper and root exited in %s", elapsed.Round(time.Millisecond))
}

func assertTaskkillHelperKilled(t *testing.T, handle windows.Handle, waitMillis uint32) {
	t.Helper()
	status, err := windows.WaitForSingleObject(handle, waitMillis)
	if status != windows.WAIT_OBJECT_0 || err != nil {
		t.Fatalf("helper still running: status=%d, error=%v", status, err)
	}
	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err != nil || code == 0 {
		t.Fatalf("helper exit code=%d, error=%v", code, err)
	}
}

func TestWindowsTaskkillFailureFallsBackToRoot(t *testing.T) {
	root := startTaskkillTestRoot(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	result := root.terminate(ctx, func(pid int) (*exec.Cmd, error) {
		if pid != root.root.Pid {
			return nil, errors.New("wrong root PID")
		}
		return taskkillTestCommand("fail", ""), nil
	})
	var exitErr *exec.ExitError
	if result.Scope != RootOnly || !errors.As(result.Err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("termination=%+v", result)
	}
	assertTaskkillTestRootKilled(t, root)
}

func TestWindowsPipeDACLAllowsOnlyCurrentUser(t *testing.T) {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	for name, makePipe := range map[string]func() (*os.File, *os.File, error){"input": InputPipe, "output": OutputPipe} {
		t.Run(name, func(t *testing.T) {
			parent, child, err := makePipe()
			if err != nil {
				t.Fatal(err)
			}
			defer parent.Close()
			defer child.Close()
			raw, err := parent.SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			var descriptor *windows.SECURITY_DESCRIPTOR
			var queryErr error
			if err := raw.Control(func(handle uintptr) {
				descriptor, queryErr = windows.GetSecurityInfo(windows.Handle(handle), windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
			}); err != nil || queryErr != nil {
				t.Fatal(errors.Join(err, queryErr))
			}
			dacl, _, err := descriptor.DACL()
			if err != nil {
				t.Fatal(err)
			}
			control, _, err := descriptor.Control()
			if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
				t.Fatalf("DACL control=%x, error=%v", control, err)
			}
			if dacl.AceCount != 1 {
				t.Fatalf("DACL has %d entries, want 1", dacl.AceCount)
			}
			var ace *windows.ACCESS_ALLOWED_ACE
			if err := windows.GetAce(dacl, 0, &ace); err != nil {
				t.Fatal(err)
			}
			sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || sid.String() == "S-1-1-0" || !sid.Equals(user.User.Sid) {
				t.Fatalf("ACE type=%d, SID=%s, want account %s", ace.Header.AceType, sid, user.User.Sid)
			}
		})
	}
}

func TestWindowsPipeConnectFailureClosesParentHandle(t *testing.T) {
	name := `\\.\pipe\starscode-test-` + rand.Text()
	// An inbound server cannot accept a read-only client.
	parent, child, err := openPipe(name, windows.PIPE_ACCESS_INBOUND, windows.GENERIC_READ)
	if err == nil || parent != nil || child != nil {
		if parent != nil {
			_ = parent.Close()
		}
		if child != nil {
			_ = child.Close()
		}
		t.Fatalf("unexpected result from incompatible client access: %v", err)
	}
	// FILE_FLAG_FIRST_PIPE_INSTANCE makes recreation fail if the first
	// server handle is still open.
	parent, child, err = openPipe(name, windows.PIPE_ACCESS_INBOUND, windows.GENERIC_WRITE)
	if err != nil {
		t.Fatalf("failed to recreate pipe after the client open failed: %v", err)
	}
	defer parent.Close()
	defer child.Close()
}

func startTaskkillTestRoot(t *testing.T) *Process {
	t.Helper()
	cmd := taskkillTestCommand("block", "")
	root, err := Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		root.Release()
	})
	return root
}

func assertTaskkillTestRootKilled(t *testing.T, root *Process) {
	t.Helper()
	select {
	case <-root.Done():
		state, _ := root.Wait()
		if state == nil || state.ExitCode() == 0 {
			t.Fatalf("unexpected root state %v", state)
		}
	case <-time.After(time.Second):
		t.Fatal("root fallback did not kill the process")
	}
}

func awaitTaskkillTestPID(t *testing.T, ready string) uint32 {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		raw, _ := os.ReadFile(ready)
		pid, err := strconv.ParseUint(string(raw), 10, 32)
		if err == nil {
			return uint32(pid)
		}
		if time.Now().After(deadline) {
			t.Fatal("test helper did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func taskkillTestCommand(mode, ready string) *exec.Cmd {
	return exec.Command(os.Args[0], "-test.run=^TestWindowsTaskkillHelperProcess$", "--", mode, ready)
}

func TestWindowsTaskkillHelperProcess(t *testing.T) {
	separator := slices.Index(os.Args, "--")
	if separator == -1 {
		return
	}
	args := os.Args[separator+1:]
	if args[0] == "fail" {
		os.Exit(7)
	}
	if args[1] != "" {
		if err := os.WriteFile(args[1], []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(10 * time.Second)
	os.Exit(0)
}
