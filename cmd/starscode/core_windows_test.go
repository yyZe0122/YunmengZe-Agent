package main

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"unsafe"

	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
	"golang.org/x/sys/windows"
)

func rejectCoreTestEndpoint(t *testing.T, ep endpoint.Endpoint) error {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	coreTestCheck(t, err)
	sid := user.User.Sid.String()
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(D;;0x03;;;" + sid + ")(A;;FA;;;" + sid + ")")
	coreTestCheck(t, err)
	attrs := windows.SecurityAttributes{SecurityDescriptor: sd}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	name, err := windows.UTF16PtrFromString(ep.Address())
	coreTestCheck(t, err)
	pipe, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 4096, 4096, 0, &attrs)
	coreTestCheck(t, err)
	t.Cleanup(func() { coreTestCheck(t, windows.CloseHandle(pipe)) })
	return endpoint.ErrIdentityMismatch
}

func stopCoreTestProcess(pid int, executable string) error {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	state, err := windows.WaitForSingleObject(handle, 0)
	if err != nil || state == windows.WAIT_OBJECT_0 {
		return err
	}
	image := make([]uint16, 32768)
	n := uint32(len(image))
	if err := windows.QueryFullProcessImageName(handle, 0, &image[0], &n); err != nil {
		if state, _ := windows.WaitForSingleObject(handle, 0); state == windows.WAIT_OBJECT_0 {
			return nil
		}
		return err
	}
	actual, err := os.Stat(windows.UTF16ToString(image[:n]))
	if err != nil {
		return err
	}
	expected, err := os.Stat(executable)
	if err != nil {
		return err
	}
	if !os.SameFile(actual, expected) {
		return nil
	}
	// A detached process has no console for a console control event.
	if err := windows.TerminateProcess(handle, 0); err != nil && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return err
	}
	state, err = windows.WaitForSingleObject(handle, 5000)
	if err != nil {
		return err
	}
	if state != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("waiting for process exit: state %d", state)
	}
	return nil
}

func cleanCoreTestEndpoint(*testing.T, endpoint.Endpoint) {}

func denyReadCoreConfig(t *testing.T, path string) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	coreTestCheck(t, err)
	sid := user.User.Sid.String()
	restoreSD, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;;FA;;;" + sid + ")")
	coreTestCheck(t, err)
	restoreDACL, _, err := restoreSD.DACL()
	coreTestCheck(t, err)
	denySD, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(D;;FR;;;" + sid + ")(A;;FA;;;" + sid + ")")
	coreTestCheck(t, err)
	denyDACL, _, err := denySD.DACL()
	coreTestCheck(t, err)
	err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, denyDACL, nil)
	coreTestCheck(t, err)
	t.Cleanup(func() {
		_ = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
			nil, nil, restoreDACL, nil)
	})
}
