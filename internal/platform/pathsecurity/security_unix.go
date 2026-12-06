//go:build !windows

package pathsecurity

import "path/filepath"

func evalExistingPath(path string) (string, error) { return RealPath(path) }

// RealPath resolves an existing file or directory to a native path.
func RealPath(path string) (string, error) { return filepath.EvalSymlinks(path) }
