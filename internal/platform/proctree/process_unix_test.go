//go:build linux || darwin

package proctree

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestUnixExitWatchKeepsExitedGroupLeaderUntilSignal(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 10 & exit 7")
	process := startUnixTestRoot(t, cmd)
	awaitUnixTestExit(t, process)
	if cmd.ProcessState != nil {
		t.Fatal("exit notification reaped the group leader")
	}
	select {
	case <-process.sentinelDone:
		t.Fatal("the descendant did not inherit the sentinel")
	default:
	}
	got := process.Terminate(time.Now().Add(time.Second))
	if got.Scope != Tree || got.Err != nil {
		t.Fatalf("termination = %+v", got)
	}
	state, err := process.Wait()
	if state == nil || state.ExitCode() != 7 {
		t.Fatalf("state = %v, error = %v", state, err)
	}
}

func TestUnixTerminationDoesNotSignalReapedGroup(t *testing.T) {
	testUnixReapedGroup(t, RootOnly)
}

func TestUnixAutomaticallyReapsNaturalExit(t *testing.T) {
	testUnixReapedGroup(t, Tree)
}

func testUnixReapedGroup(t *testing.T, scope string) {
	t.Helper()
	input, unblock, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer unblock.Close()
	cmd := exec.Command("sh", "-c", "read line; exit 7")
	cmd.Stdin = input
	process := startUnixTestRoot(t, cmd)

	// An unrelated member without the sentinel makes a group signal observable.
	child := exec.Command("sh", "-c", "exec sleep 10")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: cmd.Process.Pid}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	childDone := make(chan struct{})
	go func() {
		_ = child.Wait()
		close(childDone)
	}()
	defer func() {
		_ = child.Process.Kill()
		<-childDone
	}()
	if scope == RootOnly {
		process.Release()
	}
	_ = unblock.Close()
	awaitUnixTestExit(t, process)
	select {
	case <-process.waited:
	case <-time.After(time.Second):
		t.Fatal("the root was not reaped without an explicit wait")
	}
	if _, err := syscall.Wait4(cmd.Process.Pid, nil, syscall.WNOHANG, nil); err != syscall.ECHILD {
		t.Fatalf("wait on the reaped root: %v, want ECHILD", err)
	}
	if state, err := process.Wait(); state == nil || state.ExitCode() != 7 {
		t.Fatalf("state = %v, error = %v", state, err)
	}

	got := process.Terminate(time.Now().Add(time.Second))
	if got.Scope != scope {
		t.Fatalf("termination = %+v, want %s", got, scope)
	}
	if scope == Tree && got.Err != nil || scope == RootOnly && (got.Err == nil || !strings.Contains(got.Err.Error(), "identity released")) {
		t.Fatalf("termination = %+v", got)
	}
	select {
	case <-childDone:
		t.Fatal("termination signaled the group after reaping the leader")
	case <-time.After(100 * time.Millisecond):
	}
}

func startUnixTestRoot(t *testing.T, cmd *exec.Cmd) *Process {
	t.Helper()
	process, err := Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = process.Terminate(time.Now().Add(time.Second))
		process.Release()
	})
	return process
}

func awaitUnixTestExit(t *testing.T, process *Process) {
	t.Helper()
	select {
	case <-process.Done():
	case <-time.After(time.Second):
		t.Fatal("root did not report exit")
	}
}

func TestUnixTrackedTerminationConfirmsGroupWithoutSentinel(t *testing.T) {
	cmd := exec.Command("sh", "-c", "(exec 3>&-; sleep 10) & exit 7")
	process, err := StartTracked(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = process.Terminate(time.Now().Add(time.Second))
		process.Release()
	})
	awaitUnixTestExit(t, process)
	select {
	case <-process.sentinelDone:
	case <-time.After(time.Second):
		t.Fatal("sentinel stayed open after descendant closed fd 3")
	}
	if err := syscall.Kill(-cmd.Process.Pid, 0); err != nil {
		t.Fatalf("descendant group member exited early: %v", err)
	}
	got := process.Terminate(time.Now().Add(time.Second))
	if got.Scope != Tree || got.Err != nil {
		t.Fatalf("termination = %+v", got)
	}
	if err := syscall.Kill(-cmd.Process.Pid, 0); err != syscall.ESRCH {
		t.Fatalf("group probe after tracked termination = %v, want ESRCH", err)
	}
}
