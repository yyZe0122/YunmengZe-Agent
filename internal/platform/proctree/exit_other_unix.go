//go:build !windows && !linux && !darwin

package proctree

import "errors"

func watchExit(int) error {
	return errors.New("non-reaping process exit notification is unavailable on this platform")
}
