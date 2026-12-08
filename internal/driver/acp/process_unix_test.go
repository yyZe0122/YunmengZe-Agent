//go:build !windows

package acp

import (
	"errors"
	"syscall"
)

func processExited(pid int) (bool, error) {
	err := syscall.Kill(pid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return true, nil
	}
	return false, err
}
