package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
)

func (c *Core) worktreeRoot() (string, error) {
	config, err := pathsecurity.RealPath(c.endpoint.ConfigDir())
	if err != nil {
		return "", err
	}
	root := filepath.Join(config, "platform", "v2", "worktrees")
	for dir := root; ; dir = filepath.Dir(dir) {
		_, _, err := directGitDirectory(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if sameWorktreePath(dir, config) {
			break
		}
	}
	dirs := worktreeSystemDirectories
	if c.worktreeTests.systemDirectories != nil {
		dirs = c.worktreeTests.systemDirectories
	}
	if err := checkWorktreeRootLocation(root, dirs()); err != nil {
		return "", err
	}
	return root, nil
}

func checkWorktreeRootLocation(root string, blockedDirs []string) error {
	for _, blocked := range blockedDirs {
		if !filepath.IsAbs(blocked) {
			continue
		}
		resolved, err := pathsecurity.ResolveExisting(blocked)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if resolved != "" && pathsecurity.Contains(resolved, root) {
			return fmt.Errorf("worktree root is in a system desktop or temporary directory (%q)", blocked)
		}
	}
	for dir := root; ; dir = filepath.Dir(dir) {
		if strings.EqualFold(filepath.Base(dir), ".git") {
			return errors.New("worktree root is inside a Git administration directory")
		}
		hasEntry, err := existingEntry(filepath.Join(dir, ".git"))
		if err != nil {
			return err
		}
		if hasEntry {
			return errors.New("worktree root is inside a Git working tree")
		}
		head, err := existingEntry(filepath.Join(dir, "HEAD"))
		if err != nil {
			return err
		}
		if head {
			for _, name := range []string{"objects", "commondir"} {
				exists, err := existingEntry(filepath.Join(dir, name))
				if err != nil {
					return err
				}
				if exists {
					return errors.New("worktree root is inside a Git administration directory")
				}
			}
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}

func existingEntry(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (c *Core) inManagedWorktree(path string) (bool, error) {
	candidate, err := pathsecurity.RealPath(path)
	if err != nil {
		return false, err
	}
	config, err := pathsecurity.RealPath(c.endpoint.ConfigDir())
	if err != nil {
		return false, err
	}
	root := filepath.Join(config, "platform", "v2", "worktrees")
	if pathsecurity.Contains(root, candidate) {
		return true, nil
	}
	// Directory handles also compare mount and other names for the same root.
	_, info, id, err := gitDirectory(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	for dir := candidate; ; dir = filepath.Dir(dir) {
		if (info != nil && workspaceMatches(dir, info, id)) || managedLinkedCheckout(dir) {
			return true, nil
		}
		if filepath.Dir(dir) == dir {
			return false, nil
		}
	}
}

func managedLinkedCheckout(dir string) bool {
	admin, err := readGitPath(filepath.Join(dir, ".git"), "gitdir: ")
	if err != nil {
		return false
	}
	key := strings.ToLower(filepath.Base(admin))
	treeID, taskID, _ := strings.Cut(key, "-")
	common := filepath.Dir(filepath.Dir(admin))
	if !idPattern.MatchString(treeID) || !idPattern.MatchString(taskID) ||
		!sameWorktreePath(admin, filepath.Join(common, "worktrees", key)) {
		return false
	}
	back, err := readGitPath(filepath.Join(admin, "gitdir"), "")
	if err != nil {
		return false
	}
	backDir := filepath.Dir(back)
	real, info, id, err := gitDirectory(backDir)
	if err != nil || (!managedWorktreeLayout(backDir, key) && !managedWorktreeLayout(real, key) && !managedWorktreeLayout(dir, key)) ||
		!workspaceMatches(dir, info, id) {
		return false
	}
	return checkGitBacklink(admin, filepath.Join(real, ".git")) == nil
}

func managedWorktreeLayout(path, key string) bool {
	worktrees := filepath.Dir(path)
	platform := filepath.Dir(filepath.Dir(worktrees))
	config := filepath.Dir(platform)
	return sameWorktreePath(path, filepath.Join(config, "platform", "v2", "worktrees", key))
}
