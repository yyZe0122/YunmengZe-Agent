package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsFileVersionShortNames(t *testing.T) {
	for _, scenario := range []string{"read long and write short", "read short and write long", "edit through a short name"} {
		t.Run(scenario, func(t *testing.T) {
			r := New()
			env := Env{Workspace: t.TempDir(), SessionID: "one"}
			dir := filepath.Join(env.Workspace, "a long directory name")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			long := filepath.Join(dir, "file with a long name.txt")
			writeFileFixture(t, long, "before")
			short := windowsFileShortPath(t, long)
			checkFileFixture(t, short, "before")
			readPath, writePath := long, short
			if scenario == "read short and write long" {
				readPath, writePath = short, long
			}
			callFileTool(t, r, env, "read", fmt.Sprintf(`{"path":%q}`, readPath), "")
			if scenario == "edit through a short name" {
				callFileTool(t, r, env, "edit", fileMutationArgs("edit", short, "before", "after"), "")
				checkFileFixture(t, long, "after")
				return
			}
			if err := os.Remove(long); err != nil {
				t.Fatal(err)
			}
			for _, tool := range []string{"write", "edit"} {
				callFileTool(t, r, env, tool, fileMutationArgs(tool, writePath, "before", "after"), "deletion conflict")
			}
			if _, err := os.Lstat(writePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("deleted path should stay absent: %v", err)
			}
			if writePath == short {
				literal := filepath.Join(dir, filepath.Base(short))
				callFileTool(t, r, env, "write", fileMutationArgs("write", literal, "", "after"), "deletion conflict")
				writeFileFixture(t, literal, "before")
				callFileTool(t, r, env, "write", fileMutationArgs("write", literal, "", "after"), "already exists")
				checkFileFixture(t, literal, "before")
			}
		})
	}
}

func TestWindowsFileDeletionConflictAfterShortParentDisappears(t *testing.T) {
	for _, proofTool := range []string{"read", "write"} {
		t.Run(proofTool, func(t *testing.T) {
			r := New()
			env := Env{Workspace: t.TempDir(), SessionID: "one"}
			dir := filepath.Join(env.Workspace, "Long Directory Name")
			long := filepath.Join(dir, "Long File Version Name.txt")
			if proofTool == "read" {
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				writeFileFixture(t, long, "before")
				callFileTool(t, r, env, "read", fmt.Sprintf(`{"path":%q}`, long), "")
			} else {
				callFileTool(t, r, env, "write", fileMutationArgs("write", long, "", "before"), "")
			}
			short := windowsFileShortPath(t, long)
			shortParent := filepath.Base(filepath.Dir(short))
			shortLeaf := filepath.Base(short)
			checkFileFixture(t, filepath.Join(env.Workspace, shortParent, shortLeaf), "before")
			for _, path := range []string{long, dir} {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			for _, leaf := range []string{shortLeaf, filepath.Base(long)} {
				path := filepath.Join(env.Workspace, shortParent, leaf)
				callFileTool(t, r, env, "write", fileMutationArgs("write", path, "", "after"), "deletion conflict")
				for _, absent := range []string{path, long, filepath.Dir(path), dir} {
					if _, err := os.Lstat(absent); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("deleted path %q should stay absent: %v", absent, err)
					}
				}
			}
		})
	}
}

func windowsFileShortPath(t *testing.T, long string) string {
	t.Helper()
	name, err := windows.UTF16PtrFromString(long)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, windows.MAX_PATH)
	n, err := windows.GetShortPathName(name, &buf[0], uint32(len(buf)))
	if err != nil || n >= uint32(len(buf)) {
		t.Fatalf("GetShortPathName = %d, %v", n, err)
	}
	short := windows.UTF16ToString(buf[:n])
	if strings.EqualFold(filepath.Base(short), filepath.Base(long)) ||
		strings.EqualFold(filepath.Base(filepath.Dir(short)), filepath.Base(filepath.Dir(long))) {
		t.Skip("the test volume does not generate 8.3 aliases for files and directories")
	}
	t.Logf("real directory and leaf aliases: %s", filepath.Join(filepath.Base(filepath.Dir(short)), filepath.Base(short)))
	return short
}

func TestWindowsStagedFileCleanupWithDeleteDenied(t *testing.T) {
	dir := t.TempDir()
	original, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	originalACL, _, err := original.DACL()
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := original.Control()
	if err != nil {
		t.Fatal(err)
	}
	restore := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.UNPROTECTED_DACL_SECURITY_INFORMATION)
	if control&windows.SE_DACL_PROTECTED != 0 {
		restore = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	// Inherit a deny ACE for DELETE and FILE_DELETE_CHILD. Grant the test
	// account other permissions, including create/write and ACL restoration.
	descriptor, err := windows.SecurityDescriptorFromString(fmt.Sprintf("D:P(D;OICI;0x10040;;;%s)(A;OICI;FA;;;%s)", sid, sid))
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := descriptor.DACL()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, restore, nil, nil, originalACL, nil); err != nil {
			t.Errorf("restore test ACL: %v", err)
		}
	})
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "file.txt")
	writeFileFixture(t, path, "before")
	if err := os.Remove(path); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("fixture permits creation but must deny deletion: %v", err)
	}
	r := New()
	env := Env{Workspace: dir, SessionID: "one"}
	args := fileMutationArgs("write", "file.txt", "", "private replacement", fileFixtureHash("before"))
	if _, err := r.Execute(t.Context(), env, "write", json.RawMessage(args)); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("replacement in delete-denied directory = %v", err)
	}
	checkFileFixture(t, path, "before")
	if stagedFileExists(t, dir) {
		t.Fatal("failed replacement left a .starscode-write-* file")
	}
	t.Log("real inherited ACL denied deletion; zero staged files remained")
}
