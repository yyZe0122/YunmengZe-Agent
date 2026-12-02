//go:build !windows

package pathsecurity

import "path/filepath"

func evalExistingPath(path string) (string, error) { return filepath.EvalSymlinks(path) }
