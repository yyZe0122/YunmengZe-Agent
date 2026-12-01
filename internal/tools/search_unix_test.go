//go:build !windows

package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func denySearchRead(t *testing.T, path string) bool {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(path, info.Mode().Perm()); err != nil {
			t.Error(err)
		}
	})
	file, err := os.Open(path)
	if err == nil {
		file.Close()
		t.Logf("current account can open %s with mode 0000", info.Name())
		return false
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatal(err)
	}
	return true
}

func TestSearchUnixFIFO(t *testing.T) {
	workspace := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(workspace, "a.pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSearchFixture(t, workspace, "found.txt", "needle\n")
	reg := New()
	_, got := executeSearch(t, reg, workspace, "grep", `{"pattern":"needle"}`)
	checkSearchReport(t, got, completeSearchReport(searchReport{
		Matches:      []string{filepath.Join(workspace, "found.txt") + ":1:needle"},
		ScannedFiles: 1, SkippedNonRegular: 1,
	}))
	assertSearchError(t, reg, workspace, "glob", `{"pattern":".","path":"a.pipe"}`, "special file")
}

func restrictSearchDirectory(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(path, 0o700); err != nil {
			t.Error(err)
		}
	})
}

func TestSearchUnixParentTraversalPermissions(t *testing.T) {
	workspace := t.TempDir()
	writeSearchFixture(t, workspace, "visible.txt", "needle\n")
	reg := New()
	for _, test := range []struct {
		name string
		mode fs.FileMode
	}{
		{".cache", 0o600},
		{"nox", 0o600},
		{"execute-only", 0o111},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(workspace, test.name)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			restrictSearchDirectory(t, dir, test.mode)
			want := searchReport{SkippedUnreadable: 1}
			if test.mode == 0o111 {
				if _, err := os.ReadDir(dir); err == nil {
					t.Skip("current account can list the execute-only directory")
				} else if !errors.Is(err, fs.ErrPermission) {
					t.Fatal(err)
				}
				want = searchReport{Matches: searchPaths(workspace, "visible.txt"), ScannedFiles: 1}
			} else if _, err := os.Lstat(dir + "/."); err == nil {
				t.Skip("current account can traverse the directory without execute permission")
			} else if !errors.Is(err, fs.ErrPermission) {
				t.Fatal(err)
			}
			args := fmt.Sprintf(`{"pattern":".","path":%q}`, test.name+"/../visible.txt")
			_, got := executeSearch(t, reg, workspace, "glob", args)
			checkSearchReport(t, got, completeSearchReport(want))
		})
	}
}

func TestSearchUnixWorkspaceRootPruneWithoutParentListing(t *testing.T) {
	parent := t.TempDir()
	workspace, upper := filepath.Join(parent, "node_modules"), filepath.Join(parent, "NODE_MODULES")
	writeSearchFixture(t, workspace, "found.txt", "needle\n")
	_, err := os.Stat(upper)
	upperIsAlias := err == nil
	if errors.Is(err, fs.ErrNotExist) {
		writeSearchFixture(t, upper, "found.txt", "needle\n")
	} else if err != nil {
		t.Fatal(err)
	}
	restrictSearchDirectory(t, parent, 0o111)
	if _, err := os.ReadDir(parent); err == nil {
		t.Skip("current account can list the execute-only parent")
	} else if !errors.Is(err, fs.ErrPermission) {
		t.Fatal(err)
	}

	reg := New()
	const args = `{"pattern":"**","path":"."}`
	_, got := executeSearch(t, reg, workspace, "glob", args)
	checkSearchReport(t, got, completeSearchReport(searchReport{SkippedIgnored: 1}))
	assertSearchError(t, reg, workspace, "glob", `{"pattern":"**","path":"missing.txt"}`, "missing.txt")
	_, got = executeSearch(t, reg, upper, "glob", args)
	if upperIsAlias {
		checkSearchReport(t, got, completeSearchReport(searchReport{SkippedIgnored: 1}))
		assertSearchError(t, reg, upper, "glob", `{"pattern":"**","path":"missing.txt"}`, "missing.txt")
	} else {
		checkSearchReport(t, got, completeSearchReport(searchReport{
			Matches: searchPaths(upper, "found.txt"), ScannedFiles: 1,
		}))
	}
}
