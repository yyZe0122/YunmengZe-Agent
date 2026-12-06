package pathsecurity

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// SystemDirectories returns desktop and temporary locations to exclude from
// host-owned storage and external executable lookup.
func SystemDirectories() ([]string, error) {
	dirs := []string{os.TempDir()}
	root, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return nil, err
	}
	dirs = append(dirs, filepath.Join(root, "Temp"))
	for _, id := range []*windows.KNOWNFOLDERID{windows.FOLDERID_Desktop, windows.FOLDERID_PublicDesktop, windows.FOLDERID_LocalAppData} {
		path, err := windows.KnownFolderPath(id, windows.KF_FLAG_DONT_VERIFY)
		if err != nil {
			return nil, err
		}
		if id == windows.FOLDERID_LocalAppData {
			path = filepath.Join(path, "Temp")
		}
		dirs = append(dirs, path)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return append(dirs, filepath.Join(home, "Desktop")), nil
}
