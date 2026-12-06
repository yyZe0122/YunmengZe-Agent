package proctree

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// StartTracked puts the root into a Job before it can spawn children. The Job
// keeps tracking descendants after the root exits and owns them until Release.
func StartTracked(cmd *exec.Cmd) (*Process, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create process job: %w", err)
	}
	var started bool
	defer func() {
		if !started {
			_ = windows.CloseHandle(job)
		}
	}()
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return nil, fmt.Errorf("configure process job: %w", err)
	}
	Prepare(cmd)
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	identity, err := os.FindProcess(cmd.Process.Pid)
	if err == nil {
		err = attachAndResume(job, cmd.Process)
	}
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if identity != nil {
			_ = identity.Release()
		}
		return nil, err
	}

	p := newProcess(cmd)
	p.job, p.identity = job, identity
	p.exited = make(chan struct{})
	// Observe root exit independently of any pipes still held by descendants.
	go func() {
		_ = identity.WithHandle(func(handle uintptr) {
			_, _ = windows.WaitForSingleObject(windows.Handle(handle), windows.INFINITE)
		})
		close(p.exited)
	}()
	go p.wait(cmd)
	started = true
	return p, nil
}

func attachAndResume(job windows.Handle, process *os.Process) error {
	var assignErr error
	if err := process.WithHandle(func(h uintptr) {
		assignErr = windows.AssignProcessToJobObject(job, windows.Handle(h))
	}); err != nil {
		return err
	}
	if assignErr != nil {
		return fmt.Errorf("attach process to job: %w", assignErr)
	}
	// os/exec closes the primary thread handle returned by CreateProcess.
	// The suspended process has one thread and hasn't run any user code yet.
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("find suspended process thread: %w", err)
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	for err := windows.Thread32First(snapshot, &entry); ; err = windows.Thread32Next(snapshot, &entry) {
		if err != nil {
			return fmt.Errorf("find suspended process thread: %w", err)
		}
		if entry.OwnerProcessID == uint32(process.Pid) {
			thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
			if err != nil {
				return fmt.Errorf("open suspended process thread: %w", err)
			}
			defer windows.CloseHandle(thread)
			if _, err := windows.ResumeThread(thread); err != nil {
				return fmt.Errorf("resume process in job: %w", err)
			}
			return nil
		}
	}
}

func terminateJob(ctx context.Context, job windows.Handle) Termination {
	if err := windows.TerminateJobObject(job, 1); err != nil {
		return Termination{Scope: Unconfirmed, Err: fmt.Errorf("terminate process job: %w", err)}
	}
	var accounting struct {
		times                                                            [4]int64
		pageFaults, totalProcesses, activeProcesses, terminatedProcesses uint32
	}
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation,
			uintptr(unsafe.Pointer(&accounting)), uint32(unsafe.Sizeof(accounting)), nil); err != nil {
			return Termination{Scope: Unconfirmed, Err: fmt.Errorf("query process job: %w", err)}
		}
		if accounting.activeProcesses == 0 {
			return Termination{Scope: Tree}
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			return Termination{Scope: Unconfirmed, Err: fmt.Errorf("wait for process job: %w", context.Cause(ctx))}
		}
	}
}
