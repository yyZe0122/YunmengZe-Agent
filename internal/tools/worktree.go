package tools

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
)

// FilePath checks an isolated file's parent and read target while preserving
// the leaf directory entry used for proofs and publication.
func (e Env) FilePath(name string) (string, error) {
	if e.Worktree == nil {
		return Path(e.Workspace, name)
	}
	if strings.TrimSpace(name) == "" || !safeWorktreeRelative(name) {
		return "", errors.New("isolated worktree requires a relative user file path without traversal or .git")
	}
	root := e.Worktree.Name()
	bound, err := e.Worktree.Stat(".")
	if err != nil {
		return "", err
	}
	current, err := os.Stat(root)
	if err != nil || !os.SameFile(current, bound) {
		return "", errors.Join(errors.New("isolated worktree directory changed"), err)
	}
	path, err := resolveFileTarget(filepath.Join(root, name))
	if err != nil && (!errors.Is(err, os.ErrNotExist) || path == "") {
		return "", err
	}
	if _, err := worktreeRelativeFile(root, path); err != nil {
		return "", err
	}
	if target, err := resolveWorktreeReadPath(root, path); err != nil && (target == "" || !errors.Is(err, os.ErrNotExist)) {
		return "", err
	}
	return path, nil
}

func worktreeRelativeFile(root, path string) (string, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil || !safeWorktreeRelative(rel) {
		return "", errors.New("path is outside isolated worktree user files")
	}
	return rel, nil
}

func resolveWorktreeReadPath(root, path string) (string, error) {
	resolved, err := pathsecurity.ResolveExisting(path)
	if err != nil && (!errors.Is(err, os.ErrNotExist) || resolved == "") {
		return "", err
	}
	rel, boundaryErr := worktreeRelativeFile(root, resolved)
	if boundaryErr != nil {
		return "", boundaryErr
	}
	return rel, err
}

func safeWorktreeRelative(path string) bool {
	if !filepath.IsLocal(path) {
		return false
	}
	for part := range strings.FieldsFuncSeq(path, func(r rune) bool { return r < 128 && os.IsPathSeparator(byte(r)) }) {
		if runtime.GOOS == "windows" {
			if strings.ContainsRune(part, ':') {
				return false
			}
			if part != "." && part != ".." && strings.TrimRight(part, ". ") != part {
				return false
			}
		}
		if part == ".." || worktreeGitEntry(part) {
			return false
		}
	}
	return true
}

func worktreeGitEntry(name string) bool { return strings.EqualFold(name, ".git") }

func (e Env) displayFilePath(path string) string {
	if e.Worktree == nil {
		return path
	}
	rel, _ := filepath.Rel(e.Worktree.Name(), path)
	return rel
}

func (e Env) openUserFile(path string) (*os.File, error) {
	if e.Worktree == nil {
		return openReadFile(path)
	}
	rel, err := resolveWorktreeReadPath(e.Worktree.Name(), path)
	if err != nil {
		return nil, err
	}
	return openWorktreeFile(e.Worktree, rel)
}

func (e Env) publishUserFile(ctx context.Context, path string, data []byte, replace bool) (published bool, err error) {
	root := e.Worktree
	if root == nil {
		return atomicWrite(ctx, path, data, replace)
	}
	rel, err := worktreeRelativeFile(root.Name(), path)
	if err != nil {
		return false, err
	}
	parent, mode := filepath.Dir(rel), os.FileMode(0644)
	if replace {
		source, err := resolveWorktreeReadPath(root.Name(), path)
		if err != nil {
			return false, err
		}
		info, err := root.Stat(source)
		if errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("file deletion conflict: %w", err)
		}
		if err != nil {
			return false, err
		}
		mode = info.Mode().Perm()
	} else if err := root.MkdirAll(parent, 0755); err != nil {
		return false, err
	}
	staged := filepath.Join(parent, ".starscode-write-"+rand.Text())
	file, err := root.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return false, err
	}
	var consumed bool
	defer func() {
		if !consumed {
			if cleanup := root.Remove(staged); cleanup != nil {
				err = errors.Join(err, fmt.Errorf("clean up staged file: %w", cleanup))
			}
		}
	}()
	if err := file.Chmod(mode); err != nil {
		return false, errors.Join(err, file.Close())
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if replace {
		err = root.Rename(staged, rel)
		consumed = err == nil
	} else if err = root.Link(staged, rel); errors.Is(err, os.ErrExist) {
		err = fmt.Errorf("file creation conflict: %w", err)
	}
	return err == nil, err
}
