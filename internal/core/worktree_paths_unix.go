//go:build !windows

package core

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func worktreeSystemDirectories() []string {
	home, _ := os.UserHomeDir()
	dirs := []string{os.TempDir(), "/tmp", "/var/tmp", filepath.Join(home, "Desktop")}
	if runtime.GOOS == "linux" {
		config, err := os.UserConfigDir()
		if err == nil {
			if data, err := os.ReadFile(filepath.Join(config, "user-dirs.dirs")); err == nil {
				for line := range strings.SplitSeq(string(data), "\n") {
					if desktop, ok := strings.CutPrefix(strings.TrimSpace(line), `XDG_DESKTOP_DIR="`); ok {
						desktop, ok = strings.CutSuffix(desktop, `"`)
						if ok {
							if rest, relative := strings.CutPrefix(desktop, "$HOME/"); relative {
								desktop = filepath.Join(home, rest)
							}
							dirs = append(dirs, desktop)
							break
						}
					}
				}
			}
		}
	}
	return dirs
}
