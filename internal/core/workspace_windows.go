//go:build windows

package core

import (
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/windows"
)

func directoryID(dir *os.File, _ os.FileInfo) (string, error) {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(dir.Fd()), &info)
	runtime.KeepAlive(dir)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("win:%08x:%08x:%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow), nil
}
