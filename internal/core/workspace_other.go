//go:build !windows && !darwin && !linux

package core

import (
	"errors"
	"os"
)

func directoryID(*os.File, os.FileInfo) (string, error) {
	return "", errors.ErrUnsupported
}
