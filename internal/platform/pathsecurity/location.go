package pathsecurity

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

var (
	ErrGitWorkingTree = errors.New("inside a Git working tree")
	ErrGitAdmin       = errors.New("inside a Git administration directory")
)

// CheckOutsideGit checks a resolved path and its ancestors using Git's layout
// markers. A .git entry also covers linked worktrees and separate Git dirs.
func CheckOutsideGit(path string) error {
	for dir := path; ; dir = filepath.Dir(dir) {
		if strings.EqualFold(filepath.Base(dir), ".git") {
			return ErrGitAdmin
		}
		exists, err := entryExists(filepath.Join(dir, ".git"))
		if err != nil {
			return err
		}
		if exists {
			return ErrGitWorkingTree
		}
		head, err := entryExists(filepath.Join(dir, "HEAD"))
		if err != nil {
			return err
		}
		if head {
			for _, marker := range []string{"objects", "commondir"} {
				exists, err := entryExists(filepath.Join(dir, marker))
				if err != nil {
					return err
				}
				if exists {
					return ErrGitAdmin
				}
			}
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}

func entryExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
