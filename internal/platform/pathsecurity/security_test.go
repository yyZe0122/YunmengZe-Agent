package pathsecurity

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestResolveExistingHandlesMissingSuffix(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "missing", "file.txt")
	resolved, err := ResolveExisting(target)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !ContainsResolved(root, resolved) {
		t.Fatalf("resolved path %q escaped %q", resolved, root)
	}
}

func TestContainsResolvedAllowsDotDotAfterMissingDirectory(t *testing.T) {
	root := t.TempDir()
	resolvedRoot, err := ResolveExisting(root)
	if err != nil {
		t.Fatal(err)
	}
	sep := string(filepath.Separator)
	target := root + sep + "missing" + sep + ".." + sep + "new.txt"
	resolved, err := ResolveExisting(target)
	if want := filepath.Join(resolvedRoot, "new.txt"); err != nil || resolved != want {
		t.Fatalf("resolve = %q, %v; want %q", resolved, err, want)
	}
	if !ContainsResolved(root, target) {
		t.Fatal("missing segment followed by '..' was rejected")
	}
}

func TestResolveExistingExpandsNestedLinkBeforeDotDot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows can normalize '..' while storing the reparse point")
	}
	root := t.TempDir()
	deep := filepath.Join(root, "ext", "deep")
	pkg := filepath.Join(root, "ext", "pkg")
	for _, dir := range []string{deep, pkg, filepath.Join(root, "pkg")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	createTestDirectoryLink(t, deep, filepath.Join(root, "hop"))
	createTestDirectoryLink(t, "hop/../pkg", filepath.Join(root, "alias"))
	resolvedPkg, err := ResolveExisting(pkg)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(resolvedPkg, "new.txt")
	target := filepath.Join(root, "alias", "new.txt")
	if resolved, err := ResolveExisting(target); err != nil || resolved != want {
		t.Fatalf("resolve with existing hop = %q, %v; want %q", resolved, err, want)
	}
	if err := os.Remove(deep); err != nil {
		t.Fatal(err)
	}
	if resolved, err := ResolveExisting(target); !errors.Is(err, os.ErrNotExist) || resolved != want {
		t.Fatalf("resolve with dangling hop = %q, %v; want %q and not-exist", resolved, err, want)
	}
}

func TestResolveMissingPathExpandsLinksBeforeDotDot(t *testing.T) {
	root := t.TempDir()
	hop := filepath.Join(root, "hop")
	alias := filepath.Join(root, "alias")
	for _, tc := range []struct {
		name      string
		hopExists bool
	}{{"hop target exists", true}, {"hop target deleted", false}} {
		t.Run(tc.name, func(t *testing.T) {
			eval := func(candidate string) (string, error) {
				switch {
				case candidate == hop && tc.hopExists:
					return filepath.Join(root, "ext", "deep"), nil
				case candidate == filepath.Join(root, "pkg"):
					return candidate, nil
				default:
					return "", os.ErrNotExist
				}
			}
			readLink := func(candidate string) (string, error) {
				switch candidate {
				case alias:
					return "hop/../pkg", nil
				case hop:
					return "ext/deep", nil
				default:
					return "", os.ErrNotExist
				}
			}
			links := 255
			resolved, err := resolveMissingPath(root, "alias/child", &links, eval, readLink)
			if want := filepath.Join(root, "ext", "pkg", "child"); resolved != want || !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("resolve = %q, %v; want %q and not-exist", resolved, err, want)
			}
		})
	}
}

func TestContainsResolvedRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "deep")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "outside-link")
	createTestDirectoryLink(t, outside, link)
	if ContainsResolved(root, filepath.Join(link, "new.txt")) {
		t.Fatal("symlink escape was allowed")
	}
	sep := string(filepath.Separator)
	if ContainsResolved(root, link+sep+".."+sep+"escape") {
		t.Fatal("symlink escape followed by '..' was allowed")
	}
}
func createTestDirectoryLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return
	} else if runtime.GOOS != "windows" {
		t.Skipf("symlink unavailable: %v", err)
	}
	output, err := exec.Command("cmd.exe", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("symlink and junction unavailable: %v: %s", err, output)
	}
}
