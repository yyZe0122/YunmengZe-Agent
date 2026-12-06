package proctree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

func startManagedCommand(cmd *exec.Cmd, pipes *interactivePipes, cleanup func() context.Context) (*Process, error) {
	return startJobCommand(cmd, pipes, cleanup, windows.ResumeThread)
}

func createKillJob() (windows.Handle, error) {
	// A nil security descriptor/attribute argument makes the handle non-inheritable.
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("create process job: %w", err)
	}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("configure process job: %w", err)
	}
	return job, nil
}

func startJobCommand(cmd *exec.Cmd, pipes *interactivePipes, cleanup func() context.Context, resume func(windows.Handle) (uint32, error)) (*Process, error) {
	job, err := createKillJob()
	if err != nil {
		return nil, err
	}
	return startInJob(cmd, job, pipes, cleanup, resume)
}

// os/exec can start its copy goroutine while the child is suspended. Keep it
// from entering the caller's reader until the child can run inside the Job.
type suspendedJobInput struct {
	ready  chan struct{}
	reader io.Reader
}

func (in *suspendedJobInput) Read(buf []byte) (int, error) {
	<-in.ready
	if in.reader == nil {
		return 0, io.EOF
	}
	return in.reader.Read(buf)
}

func (in *suspendedJobInput) WriteTo(dst io.Writer) (int64, error) {
	<-in.ready
	if in.reader == nil {
		return 0, nil
	}
	return io.Copy(dst, in.reader)
}

// startInJob takes ownership of job, including on failure.
func startInJob(cmd *exec.Cmd, job windows.Handle, pipes *interactivePipes, cleanup func() context.Context, resume func(windows.Handle) (uint32, error)) (*Process, error) {
	Prepare(cmd)
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	stdin := cmd.Stdin
	var input *suspendedJobInput
	if _, file := stdin.(*os.File); stdin != nil && !file {
		input = &suspendedJobInput{ready: make(chan struct{})}
		cmd.Stdin = input
	}
	if err := cmd.Start(); err != nil {
		cmd.Stdin = stdin
		_ = windows.CloseHandle(job)
		return nil, err
	}
	if err := attachAndResume(job, cmd.Process, resume); err != nil {
		if input != nil {
			close(input.ready)
		}
		_ = windows.CloseHandle(job)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		cmd.Stdin = stdin
		return nil, err
	}
	if input != nil {
		input.reader = stdin
		close(input.ready)
	}

	p := newProcess(cmd)
	p.job = job
	p.exited = make(chan struct{})
	p.managed = newManaged(p, pipes, cleanup)
	go p.watchTracked(cmd)
	return p, nil
}

func (p *Process) watchTracked(cmd *exec.Cmd) {
	var exited bool
	// Borrow the original handle. cmd.Wait is its sole owner and runs after
	// the observer drops its borrow, independently of descendants' output.
	_ = p.root.WithHandle(func(handle uintptr) {
		status, err := windows.WaitForSingleObject(windows.Handle(handle), windows.INFINITE)
		exited = err == nil && status == windows.WAIT_OBJECT_0
	})
	if exited {
		p.recordManagedExit()
	}
	p.cleanupAfterRootExit()
	p.wait(cmd)
	if !exited && p.state != nil {
		p.recordManagedExit()
	}
}

func attachAndResume(job windows.Handle, process *os.Process, resume func(windows.Handle) (uint32, error)) error {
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
			count, err := resume(thread)
			if err != nil {
				return fmt.Errorf("resume process in job: %w", err)
			}
			if count != 1 {
				return fmt.Errorf("resume process in job: unexpected suspend count %d", count)
			}
			return nil
		}
	}
}

func (p *Process) softStop() (bool, error) { return false, nil }

func (p *Process) forceStop() error {
	// Job accounting can drop a killed process before its native wait handle
	// signals. Retain those handles while the members still appear in the Job.
	if p.managed.cutoff().err == nil {
		p.memberErr = p.retainJobMembers()
	}
	if err := windows.TerminateJobObject(p.job, 1); err != nil {
		return fmt.Errorf("terminate process job: %w", err)
	}
	return nil
}

func (p *Process) retainJobMembers() error {
	type processIDList struct {
		assigned, listed uint32
		first            uintptr
	}
	const header = int(unsafe.Offsetof(processIDList{}.first) / unsafe.Sizeof(uintptr(0)))
	for size := 16; ; size *= 2 {
		if err := p.managed.cutoff().err; err != nil {
			return err
		}
		buf := make([]uintptr, header+size)
		list := (*processIDList)(unsafe.Pointer(&buf[0]))
		err := windows.QueryInformationJobObject(p.job, windows.JobObjectBasicProcessIdList,
			uintptr(unsafe.Pointer(list)), uint32(len(buf))*uint32(unsafe.Sizeof(uintptr(0))), nil)
		if errors.Is(err, windows.ERROR_MORE_DATA) || err == nil && list.listed < list.assigned {
			continue
		}
		if err != nil {
			return fmt.Errorf("list processes in job: %w", err)
		}
		for _, pid := range buf[header : header+int(list.listed)] {
			if err := p.managed.cutoff().err; err != nil {
				return err
			}
			handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
			if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
				continue // The process exited between the snapshot and open.
			}
			if err != nil {
				return fmt.Errorf("open job member %d for exit confirmation: %w", pid, err)
			}
			p.jobMembers = append(p.jobMembers, handle)
		}
		return nil
	}
}

func (p *Process) treeGone() (bool, error) {
	if p.memberErr != nil {
		return false, p.memberErr
	}
	var accounting struct {
		times                                                            [4]int64
		pageFaults, totalProcesses, activeProcesses, terminatedProcesses uint32
	}
	if err := windows.QueryInformationJobObject(p.job, windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&accounting)), uint32(unsafe.Sizeof(accounting)), nil); err != nil {
		return false, fmt.Errorf("query process job: %w", err)
	}
	if accounting.activeProcesses != 0 {
		return false, nil
	}
	for _, member := range p.jobMembers {
		if err := p.managed.cutoff().err; err != nil {
			return false, err
		}
		status, err := windows.WaitForSingleObject(member, 0)
		if err != nil {
			return false, fmt.Errorf("confirm job member exit: %w", err)
		}
		if status != windows.WAIT_OBJECT_0 {
			return false, nil
		}
	}
	return true, nil
}

func (p *Process) closeTarget() {
	for _, member := range p.jobMembers {
		_ = windows.CloseHandle(member)
	}
	_ = windows.CloseHandle(p.job)
}
