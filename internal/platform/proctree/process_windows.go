package proctree

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const taskkillBudget = 1500 * time.Millisecond

type platformProcess struct {
	identity    *os.Process
	identityErr error
	job         windows.Handle
}

func Prepare(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}

func Start(cmd *exec.Cmd) (*Process, error) {
	Prepare(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return Reap(cmd), nil
}

// Reap takes ownership of cmd.Wait for an already started command. Call Release
// after the last tree operation.
func Reap(cmd *exec.Cmd) *Process {
	p := newProcess(cmd)
	// Keep the PID reserved even after Wait returns. taskkill addresses it by PID.
	p.identity, p.identityErr = os.FindProcess(cmd.Process.Pid)
	p.exited = p.waited
	go p.wait(cmd)
	return p
}

func (p *Process) allowWait() {} // Wait does not release the Windows identity.

// Release frees the handles retained for tree termination.
func (p *Process) Release() {
	if p.job != 0 {
		_ = windows.CloseHandle(p.job)
	}
	if p.identity != nil {
		_ = p.identity.Release()
	}
}

func (p *Process) TerminateContext(ctx context.Context) Termination {
	if p.job != 0 {
		return terminateJob(ctx, p.job)
	}
	return p.terminate(ctx, taskkillCommand)
}

func taskkillCommand(pid int) (*exec.Cmd, error) {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	return exec.Command(filepath.Join(dir, "taskkill.exe"), "/T", "/F", "/PID", strconv.Itoa(pid)), nil
}

func (p *Process) terminate(ctx context.Context, command func(int) (*exec.Cmd, error)) Termination {
	err := p.identityErr
	if err == nil {
		err = p.runTaskkill(ctx, command)
	}
	if err == nil {
		return Termination{Scope: Tree}
	}
	err = fmt.Errorf("taskkill process tree: %w", err)
	if rootErr := p.root.Kill(); rootErr != nil && !p.rootExited() {
		return Termination{Scope: Unconfirmed, Err: errors.Join(err, fmt.Errorf("kill root process: %w", rootErr))}
	}
	return Termination{Scope: RootOnly, Err: err}
}

func (p *Process) rootExited() bool {
	select {
	case <-p.Done():
		state, _ := p.Wait()
		return state != nil
	default:
	}
	var exited bool
	if p.identity != nil {
		_ = p.identity.WithHandle(func(handle uintptr) {
			status, err := windows.WaitForSingleObject(windows.Handle(handle), 0)
			exited = err == nil && status == windows.WAIT_OBJECT_0
		})
	}
	return exited
}

func (p *Process) runTaskkill(ctx context.Context, command func(int) (*exec.Cmd, error)) error {
	deadline := time.Now().Add(taskkillBudget)
	if stopAt, ok := ctx.Deadline(); ok && stopAt.Add(-50*time.Millisecond).Before(deadline) {
		// Leave time for the root fallback when the caller supplies a fixed deadline.
		deadline = stopAt.Add(-50 * time.Millisecond)
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		var runErr error
		err := p.identity.WithHandle(func(uintptr) {
			helper, err := command(p.root.Pid)
			if err != nil {
				runErr = err
				return
			}
			Prepare(helper)
			if err := context.Cause(ctx); err != nil {
				runErr = err
				return
			}
			if err := helper.Start(); err != nil {
				runErr = err
				return
			}
			stop := context.AfterFunc(ctx, func() { _ = helper.Process.Kill() })
			defer stop()
			runErr = helper.Wait()
		})
		done <- errors.Join(err, runErr)
	}()
	select {
	case err := <-done:
		if ctx.Err() == nil {
			return err
		}
	case <-ctx.Done():
	}
	return context.Cause(ctx)
}

// The parent uses overlapped I/O so Close can interrupt Read and Write. The
// child gets a synchronous handle suitable for inherited standard streams.
func newPipe(parentReads bool) (parent, child *os.File, err error) {
	mode, childAccess := uint32(windows.PIPE_ACCESS_OUTBOUND), uint32(windows.GENERIC_READ)
	if parentReads {
		mode, childAccess = windows.PIPE_ACCESS_INBOUND, windows.GENERIC_WRITE
	}
	return openPipe(`\\.\pipe\starscode-`+rand.Text(), mode, childAccess)
}

func openPipe(name string, mode, childAccess uint32) (parent, child *os.File, err error) {
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, nil, err
	}
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return nil, nil, err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, nil, err
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return nil, nil, err
	}
	security := windows.SecurityAttributes{SecurityDescriptor: descriptor}
	security.Length = uint32(unsafe.Sizeof(security))
	parentHandle, err := windows.CreateNamedPipe(path, mode|windows.FILE_FLAG_OVERLAPPED|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 0, 0, 0, &security)
	if err != nil {
		return nil, nil, err
	}
	childHandle, err := windows.CreateFile(path, childAccess, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		_ = windows.CloseHandle(parentHandle)
		return nil, nil, err
	}
	return os.NewFile(uintptr(parentHandle), name), os.NewFile(uintptr(childHandle), name), nil
}
