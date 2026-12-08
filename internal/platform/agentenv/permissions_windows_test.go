package agentenv

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
	"golang.org/x/sys/windows"
)

func testDACL(t *testing.T, path string) (*windows.SECURITY_DESCRIPTOR, *windows.SID, *windows.ACL) {
	t.Helper()
	identity, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetNamedSecurityInfo(pathsecurity.Win32Path(path), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		t.Fatalf("directory or file has no DACL: %v", err)
	}
	return sd, identity.User.Sid, dacl
}

func checkPrivateDirectory(t *testing.T, path string) {
	t.Helper()
	sd, user, dacl := testDACL(t, path)
	owner, _, err := sd.Owner()
	if err != nil || !user.Equals(owner) {
		t.Fatalf("unexpected directory owner: %v", err)
	}
	control, _, err := sd.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("directory DACL is not protected: %v", err)
	}
	ace := singleUserACE(t, dacl, user)
	if ace.Header.AceFlags != windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE {
		t.Fatal("directory ACE does not apply to files and subdirectories")
	}
}

func checkCredentialInheritance(t *testing.T, path string) {
	t.Helper()
	_, user, dacl := testDACL(t, path)
	ace := singleUserACE(t, dacl, user)
	if ace.Header.AceFlags&windows.INHERITED_ACE == 0 {
		t.Fatal("credential file did not inherit the directory ACE")
	}
}

func singleUserACE(t *testing.T, dacl *windows.ACL, user *windows.SID) *windows.ACCESS_ALLOWED_ACE {
	t.Helper()
	var ace *windows.ACCESS_ALLOWED_ACE
	if dacl.AceCount != 1 {
		t.Fatalf("unexpected ACE count: %d", dacl.AceCount)
	}
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		t.Fatal(err)
	}
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Mask != 0x1f01ff || !user.Equals((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
		t.Fatal("DACL grants unexpected access")
	}
	return ace
}

func openDirectoryPermissions(t *testing.T, path string) {
	t.Helper()
	_, user, _ := testDACL(t, path)
	setFixtureDACL(t, path, "D:P(A;OICI;FA;;;"+user.String()+")(A;OICI;FR;;;WD)")
}

func openCredentialPermissions(t *testing.T, path string) {
	t.Helper()
	_, user, _ := testDACL(t, path)
	setFixtureDACL(t, path, "D:P(A;;FA;;;"+user.String()+")(A;;FR;;;WD)")
}

func setForeignCredentialOwner(t *testing.T, path string) {
	t.Helper()
	owner, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	err = windows.SetNamedSecurityInfo(pathsecurity.Win32Path(path), windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION, owner, nil, nil, nil)
	if errors.Is(err, windows.ERROR_INVALID_OWNER) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Skip("the current Windows token cannot set the fixture owner to Administrators")
	}
	if err != nil {
		t.Fatal(err)
	}
}

func setFixtureDACL(t *testing.T, path, sddl string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(pathsecurity.Win32Path(path), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareAcceptsExplicitOwnerOnlyCredentialDACL(t *testing.T) {
	f := newFixture(t)
	useStartupPATH(t, f.install)
	snapshot := f.snapshot(t, `"alpha":{"driver":"codex","executable":"codex"}`)
	a := instance(t, snapshot, "codex", "alpha")
	if _, err := Prepare(a, f.config, f.workspace, false); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(f.auth("codex", "alpha"), "auth.json")
	writeFixture(t, marker, "login-marker")
	_, user, _ := testDACL(t, marker)
	setFixtureDACL(t, marker, "D:P(A;;FRFW;;;"+user.String()+")")
	before := entrySecurity(t, marker)
	if _, err := Prepare(a, f.config, f.workspace, false); err != nil {
		t.Fatalf("an explicit owner-only credential DACL was rejected: %v", err)
	}
	if entrySecurity(t, marker) != before {
		t.Fatal("preparation changed the credential DACL")
	}
}

func entrySecurity(t *testing.T, path string) string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(pathsecurity.Win32Path(path), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	return sd.String()
}

func expectedSystemEnv(t *testing.T) []string {
	t.Helper()
	root, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		t.Fatal(err)
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	return []string{"SystemRoot=" + root, "ComSpec=" + filepath.Join(system, "cmd.exe"), "PATHEXT=.EXE"}
}

func linkTestDirectory(t *testing.T, target, path string) {
	t.Helper()
	system, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), filepath.Join(system, "cmd.exe"), "/d", "/c", "mklink", "/j", path, target)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create fixture junction: %v\n%s", err, out)
	}
}

func linkTestFile(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
			t.Skip("Windows file symlinks require Developer Mode or the symbolic link privilege")
		}
		t.Fatal(err)
	}
}
