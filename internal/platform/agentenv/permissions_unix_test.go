//go:build !windows

package agentenv

import (
	"fmt"
	"os"
	"syscall"
	"testing"
)

func checkPrivateDirectory(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		t.Fatalf("expected a private directory owned by effective UID, got %s", info.Mode())
	}
}

func checkCredentialInheritance(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		t.Fatalf("unexpected credential mode or owner: %s", info.Mode())
	}
}

func openDirectoryPermissions(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func openCredentialPermissions(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
}

func setForeignCredentialOwner(t *testing.T, path string) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("changing the owner of a fixture credential requires root")
	}
	if err := os.Chown(path, 1, -1); err != nil {
		t.Fatal(err)
	}
}

func entrySecurity(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%d:%d", info.Sys().(*syscall.Stat_t).Uid, info.Mode())
}

func expectedSystemEnv(*testing.T) []string { return nil }

func linkTestDirectory(t *testing.T, target, path string) { linkTestFile(t, target, path) }

func linkTestFile(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}
