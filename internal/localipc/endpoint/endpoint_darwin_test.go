//go:build darwin

package endpoint

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDarwinEndpointDirectorySpelling(t *testing.T) {
	for _, pair := range []struct {
		name  string
		first string
		alias string
	}{
		{"case", "ProjectConfig", "projectconfig"},
		{"Unicode", "Café", "Cafe\u0301"},
	} {
		t.Run(pair.name, func(t *testing.T) {
			dir := t.TempDir()
			first := filepath.Join(dir, pair.first)
			second := filepath.Join(dir, pair.alias)
			mustUnix(t, os.Mkdir(first, 0o700))
			err := os.Mkdir(second, 0o700)
			if err != nil && !errors.Is(err, os.ErrExist) {
				t.Fatal(err)
			}
			a := resolveUnixTest(t, second)
			b := resolveUnixTest(t, first)
			one, err := os.Stat(first)
			mustUnix(t, err)
			two, err := os.Stat(second)
			mustUnix(t, err)
			if os.SameFile(one, two) {
				if a != b {
					t.Fatalf("aliases of the same directory resolved to %+v and %+v", a, b)
				}
			} else {
				if a.Key() == b.Key() || a.Address() == b.Address() {
					t.Fatalf("distinct directories share an endpoint: %+v and %+v", a, b)
				}
				runtimeDir := unixTestDirectory(t)
				a, b = unixTestAddress(a, runtimeDir), unixTestAddress(b, runtimeDir)
				listenUnixTest(t, a)
				listenUnixTest(t, b)
			}
		})
	}
}

func TestDarwinEndpointRejectsUnknownCredentialVersion(t *testing.T) {
	testUnixPeerRejection(t, func() func() {
		original := readUnixXucred
		readUnixXucred = func(_ int, level, opt int) (*unix.Xucred, error) {
			if level != unix.SOL_LOCAL || opt != unix.LOCAL_PEERCRED {
				t.Fatalf("getsockopt called with %d, %d", level, opt)
			}
			return &unix.Xucred{Version: 1, Uid: uint32(os.Geteuid())}, nil
		}
		return func() { readUnixXucred = original }
	}, func(err error) bool {
		return err != nil && strings.Contains(err.Error(), "unsupported LOCAL_PEERCRED version 1") &&
			!errors.Is(err, ErrNotRunning)
	})
}

func TestDarwinEndpointRejectsWritableDirectoryACL(t *testing.T) {
	ep := unixTestEndpoint(t)
	dir := filepath.Dir(ep.Address())
	mustUnix(t, os.Mkdir(dir, 0o700))
	output, err := exec.CommandContext(unixTestContext(t), "/bin/chmod", "+a", "everyone allow add_file,delete_child", dir).CombinedOutput()
	if err != nil {
		t.Fatalf("set directory ACL: %v: %s", err, output)
	}
	assertUnixMode(t, dir, unix.S_IFDIR|0o700)
	before := unixTestStat(t, dir)
	assertUnixListenError(t, ep, ErrInsecureEndpoint)
	assertUnixNoLaunch(t, ep, func(err error) bool { return errors.Is(err, ErrInsecureEndpoint) })
	assertUnixEntry(t, dir, before)
	assertUnixAbsent(t, unixTestSibling(ep, ".lock"))
}
