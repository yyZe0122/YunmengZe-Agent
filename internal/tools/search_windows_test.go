package tools

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func denySearchRead(t *testing.T, path string) bool {
	t.Helper()
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := syscall.CreateFile(name, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := syscall.CloseHandle(handle); err != nil {
			t.Error(err)
		}
	})
	return true
}

func makeSearchJunction(t *testing.T, junction, target string) {
	t.Helper()
	command := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", junction, target)
	if output, err := command.CombinedOutput(); err != nil {
		t.Skipf("cannot create junction: %v\n%s", err, output)
	}
	t.Cleanup(func() {
		if err := os.Remove(junction); err != nil {
			t.Error(err)
		}
	})
}

func TestSearchWindowsJunction(t *testing.T) {
	workspace, outside := t.TempDir(), t.TempDir()
	writeSearchFixture(t, workspace, "found.txt", "needle\n")
	writeSearchFixture(t, workspace, ".cache/kept.txt", "needle\n")
	writeSearchFixture(t, outside, "secret.txt", "needle\n")
	for _, name := range []string{"junction", ".cache/junction"} {
		makeSearchJunction(t, filepath.Join(workspace, filepath.FromSlash(name)), outside)
	}

	reg := New()
	for _, respect := range []bool{true, false} {
		args := fmt.Sprintf(`{"pattern":"needle","respect_gitignore":%t}`, respect)
		_, got := executeSearch(t, reg, workspace, "grep", args)
		checkSearchReport(t, got, completeSearchReport(searchReport{
			Matches:      []string{filepath.Join(workspace, "found.txt") + ":1:needle"},
			ScannedFiles: 1, SkippedNonRegular: 1, SkippedIgnored: 1,
		}))
		for _, path := range []string{
			"junction", "junction/secret.txt", "junction/../found.txt",
			".cache/junction", ".cache/junction/secret.txt", ".cache/junction/../kept.txt",
		} {
			args := fmt.Sprintf(`{"pattern":"**","path":%q,"respect_gitignore":%t}`, path, respect)
			assertSearchError(t, reg, workspace, "glob", args, "contains a link")
		}
	}
}

func TestSearchWindowsAbsoluteShortPath(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "Long Workspace Directory", "Repo")
	writeSearchFixture(t, workspace, "found.txt", "needle\n")
	name, err := syscall.UTF16PtrFromString(workspace)
	if err != nil {
		t.Fatal(err)
	}
	size, err := syscall.GetShortPathName(name, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	buffer := make([]uint16, size)
	n, err := syscall.GetShortPathName(name, &buffer[0], size)
	if err != nil || n >= size {
		t.Fatalf("GetShortPathNameW returned %d for a %d-unit buffer: %v", n, size, err)
	}
	shortPath := syscall.UTF16ToString(buffer[:n])
	if strings.EqualFold(filepath.Base(filepath.Dir(shortPath)), filepath.Base(filepath.Dir(workspace))) {
		t.Skip("temporary volume did not allocate an 8.3 alias for the long directory")
	}
	args := fmt.Sprintf(`{"pattern":".","path":%q}`, filepath.Join(shortPath, "found.txt"))
	_, got := executeSearch(t, New(), workspace, "glob", args)
	checkSearchReport(t, got, completeSearchReport(searchReport{
		Matches: searchPaths(workspace, "found.txt"), ScannedFiles: 1,
	}))
}

func TestSearchWindowsAbsoluteJunctionOutsideWorkspace(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "Real", "Repo")
	writeSearchFixture(t, workspace, "found.txt", "needle\n")
	junction := filepath.Join(parent, "Alias")
	makeSearchJunction(t, junction, filepath.Dir(workspace))
	path := filepath.Join(junction, "Repo", "found.txt")
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	args := fmt.Sprintf(`{"pattern":".","path":%q}`, path)
	assertSearchError(t, New(), workspace, "glob", args, "outside the workspace")
}

func TestSearchWindowsWorkspaceRootPruneWithoutParentListing(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "node_modules")
	alias := filepath.Join(parent, "NODE_MODULES")
	writeSearchFixture(t, workspace, "found.txt", "needle\n")
	if _, err := os.Stat(alias); os.IsNotExist(err) {
		t.Skip("requires a case-insensitive filesystem")
	} else if err != nil {
		t.Fatal(err)
	}
	denySearchRead(t, parent)
	if _, err := os.ReadDir(parent); err == nil {
		t.Fatal("parent directory can still be listed")
	}

	reg := New()
	_, got := executeSearch(t, reg, alias, "glob", `{"pattern":"**","path":"."}`)
	checkSearchReport(t, got, completeSearchReport(searchReport{SkippedIgnored: 1}))
	assertSearchError(t, reg, alias, "glob", `{"pattern":"**","path":"missing.txt"}`, "missing.txt")
}
