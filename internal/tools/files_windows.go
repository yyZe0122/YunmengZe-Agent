package tools

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
	"golang.org/x/sys/windows"
)

func openReadFile(path string) (*os.File, error) { return os.Open(path) }

func openWorktreeFile(root *os.Root, path string) (*os.File, error) { return root.Open(path) }

func createStagedFile(dir string) (*os.File, error) {
	path := filepath.Join(dir, ".starscode-write-"+rand.Text())
	name, err := windows.UTF16PtrFromString(pathsecurity.Win32Path(path))
	if err != nil {
		return nil, err
	}
	// Acquire delete access before staging any bytes. Keep this handle for
	// both publication and cleanup even if a later name-based open is denied.
	handle, err := windows.CreateFile(name, windows.GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES|windows.DELETE,
		0, nil, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "create staged file", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

func publishStagedFile(f *os.File, target string, replace bool) (bool, error) {
	name, err := windows.UTF16FromString(pathsecurity.Win32Path(target))
	if err != nil {
		return false, err
	}
	// FILE_RENAME_INFO has a variable-length UTF-16 name after the header.
	type renameInfo struct {
		flags         uint32
		rootDirectory windows.Handle
		nameLength    uint32
		name          [1]uint16
	}
	var header renameInfo
	buf := make([]byte, int(unsafe.Offsetof(header.name))+2*len(name))
	info := (*renameInfo)(unsafe.Pointer(&buf[0]))
	if replace {
		info.flags = windows.FILE_RENAME_REPLACE_IF_EXISTS
	}
	info.nameLength = uint32(2 * (len(name) - 1))
	copy(unsafe.Slice(&info.name[0], len(name)), name)
	err = windows.SetFileInformationByHandle(windows.Handle(f.Fd()), windows.FileRenameInfo, &buf[0], uint32(len(buf)))
	if err != nil {
		return false, &os.LinkError{Op: "rename", Old: f.Name(), New: target, Err: err}
	}
	return true, nil
}

func finishStagedFile(f *os.File, consumed bool) error {
	var err error
	if !consumed {
		deleteFile := byte(1)
		handle := windows.Handle(f.Fd())
		err = windows.SetFileInformationByHandle(handle, windows.FileDispositionInfo, &deleteFile, 1)
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			// A failed replacement may have staged the original's read-only mode.
			if chmodErr := f.Chmod(0600); chmodErr == nil {
				err = windows.SetFileInformationByHandle(handle, windows.FileDispositionInfo, &deleteFile, 1)
			} else {
				err = errors.Join(err, chmodErr)
			}
		}
	}
	return errors.Join(err, f.Close())
}

func snapshotFileTarget(path string) (fileTarget, error) {
	if _, err := os.Lstat(path); err != nil {
		return fileTarget{}, err
	}
	volume, names := filePathParts(path)
	dir := strings.ToUpper(volume) + string(filepath.Separator)
	target := fileTarget{segments: make([]pathSegment, 0, len(names)), foldName: foldSimpleFileName}
	for _, name := range names {
		segment, err := findFileSegment(filepath.Join(dir, name))
		if err != nil {
			return fileTarget{}, err
		}
		segment.caseSensitive = directoryCaseSensitive(dir)
		target.segments = append(target.segments, segment)
		dir = filepath.Join(dir, segment.name)
	}
	target.exactPath = dir
	return target, nil
}

func findFileSegment(path string) (pathSegment, error) {
	if strings.ContainsAny(filepath.Base(path), "*?") {
		return pathSegment{}, &os.PathError{Op: "find file entry", Path: path, Err: windows.ERROR_INVALID_NAME}
	}
	name, err := windows.UTF16PtrFromString(pathsecurity.Win32Path(path))
	if err != nil {
		return pathSegment{}, err
	}
	// FindFirstFile gives both spellings of the entry without following a leaf
	// symlink. Wildcards must not participate in exact path resolution.
	var entry windows.Win32finddata
	handle, err := windows.FindFirstFile(name, &entry)
	if err != nil {
		return pathSegment{}, &os.PathError{Op: "find file entry", Path: path, Err: err}
	}
	windows.FindClose(handle)
	return pathSegment{
		name:      windows.UTF16ToString(entry.FileName[:]),
		shortName: windows.UTF16ToString(entry.AlternateFileName[:]),
	}, nil
}

func directoryCaseSensitive(dir string) bool {
	name, err := windows.UTF16PtrFromString(pathsecurity.Win32Path(dir))
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var flags [4]byte
	err = windows.GetFileInformationByHandleEx(h, windows.FileCaseSensitiveInfo, &flags[0], uint32(len(flags)))
	return err == nil && flags[0]&windows.FILE_CS_FLAG_CASE_SENSITIVE_DIR != 0
}
