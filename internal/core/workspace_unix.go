//go:build darwin || linux

package core

import (
	"fmt"
	"os"
	"syscall"
)

func directoryID(_ *os.File, info os.FileInfo) (string, error) {
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("unix:%x:%x", uint64(st.Dev), uint64(st.Ino)), nil
}
