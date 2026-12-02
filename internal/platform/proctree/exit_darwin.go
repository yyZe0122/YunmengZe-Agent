package proctree

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func watchExit(pid int) error {
	syscall.ForkLock.RLock()
	queue, err := unix.Kqueue()
	if err == nil {
		unix.CloseOnExec(queue)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return err
	}
	defer unix.Close(queue)

	var change, event [1]unix.Kevent_t
	unix.SetKevent(&change[0], pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	change[0].Fflags = unix.NOTE_EXIT
	for {
		_, err = unix.Kevent(queue, change[:], nil, nil)
		if err != unix.EINTR {
			break
		}
	}
	if err == unix.ESRCH {
		return nil // The child exited before registration.
	}
	if err != nil {
		return err
	}
	for {
		n, err := unix.Kevent(queue, nil, event[:], nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if event[0].Flags&unix.EV_ERROR != 0 {
			if errno := syscall.Errno(event[0].Data); errno != unix.ESRCH {
				return errno
			}
			return nil
		}
		if event[0].Fflags&unix.NOTE_EXIT != 0 {
			return nil
		}
	}
}
