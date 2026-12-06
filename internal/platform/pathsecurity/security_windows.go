package pathsecurity

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func evalExistingPath(path string) (string, error) {
	return finalPath(path, strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`))
}

// RealPath resolves an existing path with a DOS drive or UNC spelling for
// consumers such as Git that do not use the endpoint's volume GUID spelling.
func RealPath(path string) (string, error) { return finalPath(path, false) }

func finalPath(path string, keepPrefix bool) (string, error) {
	name, err := windows.UTF16PtrFromString(Win32Path(path))
	if err != nil {
		return "", err
	}
	// The handle follows Windows reparse points, including directory junctions.
	handle, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", &os.PathError{Op: "resolve", Path: path, Err: err}
	}
	defer windows.CloseHandle(handle)
	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", &os.PathError{Op: "resolve", Path: path, Err: err}
		}
		if n < uint32(len(buf)) {
			resolved := windows.UTF16ToString(buf[:n])
			if keepPrefix {
				return resolved, nil
			}
			if share, ok := strings.CutPrefix(resolved, `\\?\UNC\`); ok {
				return `\\` + share, nil
			}
			if drive, ok := strings.CutPrefix(resolved, `\\?\`); ok && len(drive) >= 2 && drive[1] == ':' {
				return drive, nil
			}
			return resolved, nil
		}
		buf = make([]uint16, n+1)
	}
}

// Win32Path converts an absolute path for Win32 file APIs, including long paths.
func Win32Path(path string) string {
	path = filepath.FromSlash(path)
	if len(path) >= 248 && !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) {
		if share, ok := strings.CutPrefix(path, `\\`); ok {
			path = `\\?\UNC\` + share
		} else {
			path = `\\?\` + path
		}
	}
	return path
}
