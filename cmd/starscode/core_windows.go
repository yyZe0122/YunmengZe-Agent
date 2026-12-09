package main

import (
	"syscall"

	"golang.org/x/sys/windows"
)

func detachedCoreProcess() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP}
}
