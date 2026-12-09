//go:build unix

package main

import "syscall"

func detachedCoreProcess() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
