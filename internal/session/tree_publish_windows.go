package session

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func ensureTreeRoot(dir string, _ func(string) error) error {
	info, err := os.Stat(dir)
	if err == nil {
		if !info.IsDir() {
			return &os.PathError{Op: "mkdir", Path: dir, Err: windows.ERROR_DIRECTORY}
		}
		return nil
	}
	parent := filepath.Dir(dir)
	if !errors.Is(err, fs.ErrNotExist) || parent == dir {
		return err
	}
	if err := ensureTreeRoot(parent, nil); err != nil {
		return err
	}
	staged, err := os.MkdirTemp(parent, ".init-*")
	if err != nil {
		return err
	}
	if err := publishDir(staged, dir); err != nil {
		cleanupErr := os.Remove(staged)
		if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
			return cleanupErr
		}
		return errors.Join(err, cleanupErr)
	}
	return nil
}

func replaceTreeCommit(from, to string) error {
	source, err := windowsPath(from)
	if err != nil {
		return err
	}
	target, err := windowsPath(to)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(source, target, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}
