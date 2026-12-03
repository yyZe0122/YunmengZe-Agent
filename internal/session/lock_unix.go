//go:build darwin || linux

package session

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func lockFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := tryFileLock(file, true); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func openIOLock(path string, exclusive bool) (*os.File, error) {
	flags := os.O_RDONLY | unix.O_CLOEXEC
	if exclusive {
		flags = os.O_RDWR | os.O_CREATE | unix.O_CLOEXEC
	}
	return os.OpenFile(path, flags, 0o600)
}

func tryFileLock(file *os.File, exclusive bool) error {
	operation := unix.LOCK_SH
	if exclusive {
		operation = unix.LOCK_EX
	}
	err := unix.Flock(int(file.Fd()), operation|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EINTR) {
		return ErrBusy
	}
	if err != nil {
		return &os.PathError{Op: "lock", Path: file.Name(), Err: err}
	}
	return nil
}

func unlockFile(file *os.File) error {
	return errors.Join(unix.Flock(int(file.Fd()), unix.LOCK_UN), file.Close())
}

func syncDir(path string) error {
	dir, err := os.OpenFile(path, os.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func publishDir(src, dst string) error { return os.Rename(src, dst) }

func openRead(path string) (*os.File, error) { return os.Open(path) }

func replaceMeta(from, to string) error { return os.Rename(from, to) }
