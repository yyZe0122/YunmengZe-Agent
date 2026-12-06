//go:build !windows

package tools

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func openReadFile(path string) (*os.File, error) {
	// Let ReadFile reject a FIFO without waiting for a writer to open it.
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

func openWorktreeFile(root *os.Root, path string) (*os.File, error) {
	return root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

func snapshotFileTarget(path string) (fileTarget, error) {
	leaf, err := os.Lstat(path)
	if err != nil {
		return fileTarget{}, err
	}
	parent, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return fileTarget{}, err
	}
	leafStat := leaf.Sys().(*syscall.Stat_t)
	parentStat := parent.Sys().(*syscall.Stat_t)
	volume, names := filePathParts(path)
	target := fileTarget{
		exactPath: path,
		entryID: fileEntryID{
			parentDev: uint64(parentStat.Dev), parentIno: uint64(parentStat.Ino),
			leafDev: uint64(leafStat.Dev), leafIno: uint64(leafStat.Ino),
		},
		segments: make([]pathSegment, 0, len(names)),
		foldName: foldUnixFileName,
	}
	dir := volume + string(filepath.Separator)
	for _, name := range names {
		target.segments = append(target.segments, pathSegment{name: name, caseSensitive: directoryCaseSensitive(dir)})
		dir = filepath.Join(dir, name)
	}
	return target, nil
}

func createStagedFile(dir string) (*os.File, error) { return os.CreateTemp(dir, ".starscode-write-*") }

func publishStagedFile(f *os.File, target string, replace bool) (bool, error) {
	if err := f.Close(); err != nil {
		return false, err
	}
	if replace {
		err := os.Rename(f.Name(), target)
		return err == nil, err
	}
	return renameOrLinkNewFile(f.Name(), target, renameNewFile)
}

func finishStagedFile(f *os.File, consumed bool) error {
	err := f.Close()
	if errors.Is(err, os.ErrClosed) {
		err = nil
	}
	if !consumed {
		removeErr := os.Remove(f.Name())
		if !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	return err
}
