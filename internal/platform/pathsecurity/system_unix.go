//go:build !windows

package pathsecurity

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// SystemDirectories returns desktop and temporary locations to exclude from
// host-owned storage and external executable lookup.
func SystemDirectories() ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	dirs := []string{os.TempDir(), "/tmp", "/var/tmp", filepath.Join(home, "Desktop")}
	if runtime.GOOS != "linux" {
		return dirs, nil
	}
	config, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(config, "user-dirs.dirs"))
	if errors.Is(err, os.ErrNotExist) {
		return dirs, nil
	}
	if err != nil {
		return nil, err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), `XDG_DESKTOP_DIR=`)
		if !ok {
			continue
		}
		desktop, quoted := strings.CutPrefix(value, `"`)
		desktop, closed := strings.CutSuffix(desktop, `"`)
		if !quoted || !closed {
			return nil, errors.New("invalid XDG desktop directory setting")
		}
		if desktop == "$HOME" || desktop == "$HOME/" {
			return dirs, nil // xdg-user-dirs disables the desktop at $HOME.
		}
		if relative, ok := strings.CutPrefix(desktop, "$HOME/"); ok {
			desktop = filepath.Join(home, relative)
		}
		return append(dirs, desktop), nil
	}
	return dirs, nil
}
