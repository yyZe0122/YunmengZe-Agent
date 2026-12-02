// Package pathsecurity provides shared lexical and symlink-aware path checks.
package pathsecurity

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ResolveExisting resolves the existing portion of an absolute path and
// appends any missing suffix. For a dangling link it returns the prospective
// path and a not-exist error. Use the result promptly to limit TOCTOU races.
func ResolveExisting(value string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", errors.New("path is required")
	}
	if !filepath.IsAbs(value) {
		return "", errors.New("path must be absolute")
	}
	resolved, err := evalExistingPath(value)
	if !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	volume := filepath.VolumeName(value)
	linksLeft := 255
	return resolveMissingPath(volume+string(filepath.Separator), value[len(volume):], &linksLeft, evalExistingPath, os.Readlink)
}

// Once the OS reports a missing path, walk its components to recover a key
// for a deleted target. A link target must be expanded before processing '..'.
func resolveMissingPath(current, remainder string, linksLeft *int, eval, readLink func(string) (string, error)) (string, error) {
	sep := string(filepath.Separator)
	var unreachable error
	for _, component := range strings.Split(filepath.FromSlash(remainder), sep) {
		switch component {
		case "", ".":
			continue
		case "..":
			current = filepath.Dir(current)
			continue
		}
		candidate := filepath.Join(current, component)
		real, err := eval(candidate)
		if err == nil {
			current = real
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		target, readErr := readLink(candidate)
		if errors.Is(readErr, os.ErrNotExist) {
			current = candidate
			continue
		}
		if readErr != nil {
			return "", readErr
		}
		if *linksLeft == 0 {
			return "", errors.New("too many symbolic links")
		}
		*linksLeft -= 1
		volume := filepath.VolumeName(target)
		if volume != "" {
			current, target = volume+sep, target[len(volume):]
		} else if len(target) > 0 && os.IsPathSeparator(target[0]) {
			current = filepath.VolumeName(current) + sep
		}
		current, readErr = resolveMissingPath(current, target, linksLeft, eval, readLink)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return "", readErr
		}
		unreachable = fmt.Errorf("resolve symbolic link: %w", err)
	}
	return current, unreachable
}

// Contains reports whether target is root itself or a descendant of root.
func Contains(root, target string) bool {
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative))
}

// ContainsResolved performs containment after resolving symlinks in both
// paths, including when their final components do not yet exist.
func ContainsResolved(root, target string) bool {
	resolvedRoot, err := ResolveExisting(root)
	if err != nil {
		return false
	}
	resolvedTarget, err := ResolveExisting(target)
	if err != nil {
		return false
	}
	return Contains(resolvedRoot, resolvedTarget)
}
