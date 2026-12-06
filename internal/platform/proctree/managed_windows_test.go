package proctree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsManagedParentJobs(t *testing.T) {
	for _, mode := range []string{"nested", "rejected", "parent at capacity"} {
		t.Run(mode, func(t *testing.T) {
			outer, err := createKillJob()
			if err != nil {
				t.Fatal(err)
			}
			defer windows.CloseHandle(outer)
			if mode == "parent at capacity" {
				limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
				limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS
				limits.BasicLimitInformation.ActiveProcessLimit = 1
				if _, err := windows.SetInformationJobObject(outer, windows.JobObjectExtendedLimitInformation,
					uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
					t.Fatal(err)
				}
			}
			marker := filepath.Join(t.TempDir(), "ran")
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			args := []string{"-test.run=^TestWindowsManagedJobFixture$", "--", mode, marker}
			var incompatible windows.Handle
			if mode == "rejected" {
				incompatible = incompatibleFixtureJob(t)
				args = append(args, strconv.FormatUint(uint64(incompatible), 10))
			}
			parent := exec.CommandContext(ctx, os.Args[0], args...)
			var output bytes.Buffer
			parent.Stdout, parent.Stderr = &output, &output
			Prepare(parent)
			if incompatible != 0 {
				parent.SysProcAttr.AdditionalInheritedHandles = []syscall.Handle{syscall.Handle(incompatible)}
			}
			launchFixtureInJob(t, parent, outer)
			if err := parent.Wait(); err != nil {
				t.Fatalf("parent Job fixture: %v\n%s", err, &output)
			}
			_, err = os.Stat(marker)
			if mode == "nested" && err != nil || mode != "nested" && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("user-code marker under %s Job: %v", mode, err)
			}
		})
	}
}

func incompatibleFixtureJob(t *testing.T) windows.Handle {
	t.Helper()
	job, err := createKillJob()
	if err != nil {
		t.Fatal(err)
	}
	// This sibling of the parent fixture is outside the parent's Job. As
	// long as it is alive, the two Jobs cannot form a nesting hierarchy.
	sibling := taskkillTestCommand("block", "")
	Prepare(sibling)
	t.Cleanup(func() {
		_ = windows.CloseHandle(job)
		if sibling.Process != nil && sibling.ProcessState == nil {
			_ = sibling.Wait()
		}
	})
	launchFixtureInJob(t, sibling, job)
	if err := windows.SetHandleInformation(job, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		t.Fatal(err)
	}
	return job
}

func launchFixtureInJob(t *testing.T, cmd *exec.Cmd, job windows.Handle) {
	t.Helper()
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := attachAndResume(job, cmd.Process, windows.ResumeThread); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal(err)
	}
}

func TestWindowsManagedFailedResumeClosesJobThreadAndRoot(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	before := managedResourceCount(t)
	for range 6 {
		cmd := managedCommand("mark", marker)
		injected := errors.New("injected resume failure")
		var root, thread windows.Handle
		p, err := startJobCommand(cmd, nil, nil, func(handle windows.Handle) (uint32, error) {
			root = openManagedFixtureHandle(t, cmd.Process.Pid)
			thread = handle
			return 0, injected
		})
		if p != nil || !errors.Is(err, injected) || !strings.Contains(err.Error(), "resume process in job") {
			t.Fatalf("resume failure: process=%v error=%v", p, err)
		}
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() == 31 {
			t.Fatalf("suspended process not reaped: %v", cmd.ProcessState)
		}
		requireWindowsProcessExited(t, root, 0)
		_ = windows.CloseHandle(root)
		var duplicate windows.Handle
		current := windows.CurrentProcess()
		if err := windows.DuplicateHandle(current, thread, current, &duplicate, 0, false, windows.DUPLICATE_SAME_ACCESS); !errors.Is(err, windows.ERROR_INVALID_HANDLE) {
			if err == nil {
				_ = windows.CloseHandle(duplicate)
			}
			t.Fatalf("suspended thread handle %v remained valid: %v", thread, err)
		}
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("suspended process ran user code: %v", err)
	}
	if after := managedResourceCount(t); after > before+2 {
		t.Fatalf("startup failures leaked handles: %d -> %d", before, after)
	}
}

func TestWindowsManagedFailedResumeDoesNotReadBlockedStdin(t *testing.T) {
	reader, producer := io.Pipe()
	defer reader.Close()
	defer producer.Close()
	marker := filepath.Join(t.TempDir(), "ran")
	cmd := managedCommand("mark", marker)
	cmd.Stdin = reader
	injected := errors.New("injected resume failure")
	done := make(chan error, 1)
	go func() {
		_, err := startJobCommand(cmd, nil, nil, func(windows.Handle) (uint32, error) { return 0, injected })
		done <- err
	}()
	// The producer stays open with no writes until StartTracked has returned.
	if err := takeManaged(t, done); !errors.Is(err, injected) || cmd.ProcessState == nil || cmd.Stdin != reader {
		t.Fatalf("resume with blocked stdin: state=%v error=%v", cmd.ProcessState, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("suspended process ran user code: %v", err)
	}
}

func TestWindowsManagedHostCrashClosesLastJobHandle(t *testing.T) {
	hostListener, grandListener := managedListener(t), managedListener(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestWindowsManagedJobFixture$", "--", "crash",
		hostListener.Addr().String(), grandListener.Addr().String())
	Prepare(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	_, rootPID := acceptManagedPeer(t, hostListener)
	grandPeer, grandPID := acceptManagedPeer(t, grandListener)
	root := openManagedFixtureHandle(t, rootPID)
	defer windows.CloseHandle(root)
	grand := openManagedFixtureHandle(t, grandPID)
	defer windows.CloseHandle(grand)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState == nil {
		t.Fatalf("host did not terminate abruptly: %v", err)
	}
	requireWindowsProcessExited(t, root, 1500)
	requireWindowsProcessExited(t, grand, 1500)
	requireManagedPeerGone(t, grandPeer)
}

func TestWindowsManagedJobFixture(t *testing.T) {
	sep := slices.Index(os.Args, "--")
	if sep < 0 {
		return
	}
	args := os.Args[sep+1:]
	switch args[0] {
	case "nested":
		cmd := managedCommand("mark", args[1])
		p, err := StartTracked(cmd)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Release()
		checkManagedExit(t, p, 31)
		requireManagedTree(t, closeManagedFixture(t, p, true))
	case "rejected":
		raw, err := strconv.ParseUint(args[2], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		externalJob := windows.Handle(raw)
		defer windows.CloseHandle(externalJob)
		current := windows.CurrentProcess()
		before := managedResourceCount(t)
		for range 6 {
			var inner windows.Handle
			if err := windows.DuplicateHandle(current, externalJob, current, &inner, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
				t.Fatal(err)
			}
			cmd := managedCommand("mark", args[1])
			p, err := startInJob(cmd, inner, nil, nil, windows.ResumeThread)
			if p != nil || err == nil || !strings.Contains(err.Error(), "attach process to job") {
				t.Fatalf("incompatible nested Job: process=%v error=%v", p, err)
			}
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() == 31 {
				t.Fatalf("rejected suspended process not reaped: %v", cmd.ProcessState)
			}
		}
		if after := managedResourceCount(t); after > before+2 {
			t.Fatalf("binding failures leaked handles: %d -> %d", before, after)
		}
	case "parent at capacity":
		cmd := managedCommand("mark", args[1])
		p, err := StartTracked(cmd)
		if p != nil || err == nil || cmd.Process != nil {
			t.Fatalf("parent Job capacity: process=%v error=%v", p, err)
		}
	case "crash":
		p, err := StartInteractive(managedCommand("tree-hold", args[2], "inherited"))
		if err != nil {
			t.Fatal(err)
		}
		conn, err := net.Dial("tcp4", args[1])
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintln(conn, p.root.Pid)
		_, _ = io.Copy(io.Discard, conn)
	}
}

func setupManagedChild(t *testing.T, cmd *exec.Cmd, _, newConsole bool) {
	t.Helper()
	if newConsole {
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE, HideWindow: true}
	}
}

func closeManagedSentinel(t *testing.T) { t.Fatal("Windows fixture has no Unix sentinel") }

func verifyManagedSentinelEOF(t *testing.T, _ *Process) {
	t.Fatal("Windows fixture has no Unix sentinel")
}

func openManagedFixtureHandle(t *testing.T, pid int) windows.Handle {
	t.Helper()
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	return handle
}

func requireWindowsProcessExited(t *testing.T, handle windows.Handle, millis uint32) {
	t.Helper()
	if status, err := windows.WaitForSingleObject(handle, millis); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("independent process handle wait = %d, %v", status, err)
	}
}

func observeManagedGrandchild(t *testing.T, _, pid int) func() {
	t.Helper()
	handle := openManagedFixtureHandle(t, pid)
	t.Cleanup(func() { _ = windows.CloseHandle(handle) })
	return func() { requireWindowsProcessExited(t, handle, 0) }
}

func verifyManagedReap(t *testing.T, p *Process) {
	t.Helper()
	if err := p.root.WithHandle(func(uintptr) {}); err == nil {
		t.Fatal("cmd.Wait retained the original process handle")
	}
}

func managedResourceCount(t *testing.T) int {
	t.Helper()
	job, err := createKillJob()
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(job)
	process := openManagedFixtureHandle(t, os.Getpid())
	defer windows.CloseHandle(process)
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	// Compare only resource types owned by the process layer. Go may add
	// thread, timer and event handles while dispatching concurrent syscalls.
	type handleEntry struct {
		handle, handleCount, pointerCount uintptr
		access, kind, attributes, unused  uint32
	}
	entrySize := uint32(unsafe.Sizeof(handleEntry{}))
	wordSize := uint32(unsafe.Sizeof(uintptr(0)))
	for size := uint32(4096); ; size *= 2 {
		buf := make([]uintptr, size/wordSize)
		err := windows.NtQueryInformationProcess(windows.CurrentProcess(), windows.ProcessHandleInformation,
			unsafe.Pointer(&buf[0]), size, nil)
		if errors.Is(err, windows.STATUS_INFO_LENGTH_MISMATCH) || errors.Is(err, windows.STATUS_BUFFER_TOO_SMALL) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if buf[0] > uintptr((size-2*wordSize)/entrySize) {
			t.Fatalf("invalid process handle snapshot count %d", buf[0])
		}
		entries := unsafe.Slice((*handleEntry)(unsafe.Pointer(&buf[2])), buf[0])
		kinds := make(map[uint32]bool)
		for _, entry := range entries {
			switch entry.handle {
			case uintptr(job), uintptr(process), file.Fd():
				kinds[entry.kind] = true
			}
		}
		if len(kinds) != 3 {
			t.Fatalf("process handle snapshot did not contain all reference types: %v", kinds)
		}
		count := 0
		for _, entry := range entries {
			if kinds[entry.kind] {
				count++
			}
		}
		return count
	}
}
