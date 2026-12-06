package core

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func worktreeSystemDirectories() []string {
	home, _ := os.UserHomeDir()
	desktop, _ := windows.KnownFolderPath(windows.FOLDERID_Desktop, 0)
	publicDesktop, _ := windows.KnownFolderPath(windows.FOLDERID_PublicDesktop, 0)
	windowsDir, _ := windows.GetWindowsDirectory()
	return []string{os.TempDir(), filepath.Join(windowsDir, "Temp"), filepath.Join(home, "Desktop"), desktop, publicDesktop}
}
