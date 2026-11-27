package session

import (
	"errors"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

func lockFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	var region windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &region); err != nil {
		_ = file.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, ErrBusy
		}
		return nil, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	return file, nil
}

func lockIO(path string, exclusive bool) (*os.File, error) {
	access, disposition, flags := uint32(windows.GENERIC_READ), uint32(windows.OPEN_EXISTING), uint32(0)
	if exclusive {
		access |= windows.GENERIC_WRITE
		disposition, flags = windows.OPEN_ALWAYS, windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	file, err := openShared(path, access, disposition)
	if err != nil {
		return nil, err
	}
	var region windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(file.Fd()), flags, 0, 1, 0, &region); err != nil {
		_ = file.Close()
		return nil, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	return file, nil
}

func unlockFile(file *os.File) error {
	var region windows.Overlapped
	return errors.Join(windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &region), file.Close())
}

func syncDir(string) error { return nil }

func publishDir(src, dst string) error {
	source, err := windowsPath(src)
	if err != nil {
		return err
	}
	target, err := windowsPath(dst)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(source, target, windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	return nil
}

func openRead(path string) (*os.File, error) {
	return openShared(path, windows.GENERIC_READ, windows.OPEN_EXISTING)
}

func openShared(path string, access, disposition uint32) (*os.File, error) {
	name, err := windowsPath(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, disposition, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

func replaceMeta(from, to string) error {
	source, err := windowsPath(from)
	if err != nil {
		return err
	}
	target, err := windowsPath(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(source, target, windows.MOVEFILE_REPLACE_EXISTING)
}

// Paths passed to direct Win32 calls are already absolute. Use the extended
// form for long paths, including those rooted at a network share.
func windowsPath(path string) (*uint16, error) {
	if len(path) >= 248 && !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) {
		if share, ok := strings.CutPrefix(path, `\\`); ok {
			path = `\\?\UNC\` + share
		} else {
			path = `\\?\` + path
		}
	}
	return windows.UTF16PtrFromString(path)
}
