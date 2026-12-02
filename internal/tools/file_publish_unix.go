//go:build !windows && !linux && !darwin

package tools

import "syscall"

func renameNewFile(_, _ string) error { return syscall.ENOSYS }
