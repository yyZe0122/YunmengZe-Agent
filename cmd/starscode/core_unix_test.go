//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
)

func rejectCoreTestEndpoint(t *testing.T, ep endpoint.Endpoint) error {
	t.Helper()
	listener, err := endpoint.Listen(t.Context(), ep)
	coreTestCheck(t, err)
	t.Cleanup(func() { cleanCoreTestEndpoint(t, ep) })
	coreTestCheck(t, listener.Close())
	coreTestCheck(t, os.WriteFile(ep.Address(), []byte("invalid endpoint"), 0o600))
	return endpoint.ErrInsecureEndpoint
}

func stopCoreTestProcess(pid int, executable string) error {
	if runtime.GOOS == "linux" {
		if !linuxMatchesExecutable(pid, executable) || linuxProcessZombie(pid) {
			return nil
		}
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer process.Release()
	if err := process.Signal(syscall.SIGTERM); errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
		return nil
	} else if err != nil {
		return err
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if runtime.GOOS == "linux" && (linuxProcessZombie(pid) || !linuxMatchesExecutable(pid, executable)) {
			return nil
		}
		err := process.Signal(syscall.Signal(0))
		if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
			return nil
		}
	}
	return errors.Join(errors.New("process did not exit on SIGTERM"), process.Kill())
}

func linuxMatchesExecutable(pid int, executable string) bool {
	target, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return false
	}
	actual, err := os.Stat(strings.TrimSuffix(target, " (deleted)"))
	if err != nil {
		return false
	}
	expected, err := os.Stat(executable)
	return err == nil && os.SameFile(actual, expected)
}

func linuxProcessZombie(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	right := strings.LastIndexByte(string(data), ')')
	if right < 0 || right+2 >= len(data) {
		return false
	}
	return data[right+2] == 'Z'
}

func cleanCoreTestEndpoint(t *testing.T, ep endpoint.Endpoint) {
	t.Helper()
	base := strings.TrimSuffix(ep.Address(), ".sock")
	for _, suffix := range []string{".sock", ".new", ".lock"} {
		if err := os.Remove(base + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	}
}

func denyReadCoreConfig(t *testing.T, path string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file read permissions")
	}
	coreTestCheck(t, os.Chmod(path, 0))
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
}
