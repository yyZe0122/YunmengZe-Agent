//go:build darwin || linux

package endpoint

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"golang.org/x/sys/unix"
)

const unixTestTimeout = 10 * time.Second

func mustUnix(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func unixTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), unixTestTimeout)
	t.Cleanup(cancel)
	return ctx
}

func resolveUnixTest(t *testing.T, path string) Endpoint {
	t.Helper()
	ep, err := Resolve(path)
	mustUnix(t, err)
	return ep
}

// Reserve a private test name alongside the real runtime directory.
func unixTestDirectory(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(unixTempRoot, "starscode-test-")
	mustUnix(t, err)
	t.Cleanup(func() { mustUnix(t, os.RemoveAll(dir)) })
	mustUnix(t, os.Remove(dir))
	return dir
}

func unixTestAddress(ep Endpoint, dir string) Endpoint {
	ep.address = filepath.Join(dir, filepath.Base(ep.address))
	return ep
}

func unixTestEndpoint(t *testing.T) Endpoint {
	t.Helper()
	return unixTestAddress(resolveUnixTest(t, t.TempDir()), unixTestDirectory(t))
}

func unixTestSibling(ep Endpoint, extension string) string {
	return strings.TrimSuffix(ep.Address(), ".sock") + extension
}

func listenUnixTest(t *testing.T, ep Endpoint) net.Listener {
	t.Helper()
	ln, err := Listen(t.Context(), ep)
	mustUnix(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

func dialUnixTest(t *testing.T, ep Endpoint) *net.UnixConn {
	t.Helper()
	conn, err := Dial(unixTestContext(t), ep)
	mustUnix(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn.(*net.UnixConn)
}

func unixTestStat(t *testing.T, path string) unix.Stat_t {
	t.Helper()
	var stat unix.Stat_t
	mustUnix(t, unix.Lstat(path, &stat))
	return stat
}

func assertUnixEntry(t *testing.T, path string, before unix.Stat_t) {
	t.Helper()
	after := unixTestStat(t, path)
	if !sameUnixEntry(before, after) || before.Uid != after.Uid || before.Mode != after.Mode || before.Nlink != after.Nlink {
		t.Fatalf("entry changed at %s: before %+v after %+v", path, before, after)
	}
}

func assertUnixAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lstat %q = %v, want missing entry", path, err)
	}
}

func assertUnixMode(t *testing.T, path string, want uint32) {
	t.Helper()
	stat := unixTestStat(t, path)
	if got := uint32(stat.Mode) & (unix.S_IFMT | unixModeBits); got != want || stat.Uid != uint32(os.Geteuid()) {
		t.Fatalf("%s mode = %#o, UID = %d, want %#o, UID %d", path, got, stat.Uid, want, os.Geteuid())
	}
}

func assertUnixDialError(t *testing.T, ep Endpoint, want error) {
	t.Helper()
	conn, err := Dial(unixTestContext(t), ep)
	if conn != nil {
		_ = conn.Close()
	}
	if conn != nil || !errors.Is(err, want) {
		t.Fatalf("Dial = %v, %v, want %v", conn, err, want)
	}
}

func assertUnixNoLaunch(t *testing.T, ep Endpoint, check func(error) bool) {
	t.Helper()
	var calls atomic.Int32
	conn, err := DialOrLaunch(unixTestContext(t), ep, func(context.Context) error {
		calls.Add(1)
		return errors.New("unexpected launch")
	})
	if conn != nil {
		_ = conn.Close()
	}
	if conn != nil || !check(err) || calls.Load() != 0 {
		t.Fatalf("DialOrLaunch = %v, %v, launches = %d", conn, err, calls.Load())
	}
}

func assertUnixListenError(t *testing.T, ep Endpoint, want error) {
	t.Helper()
	ln, err := Listen(unixTestContext(t), ep)
	if ln != nil {
		_ = ln.Close()
	}
	if ln != nil || !errors.Is(err, want) {
		t.Fatalf("Listen = %v, %v, want %v", ln, err, want)
	}
}

func TestUnixEndpointConfigPaths(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	name := strings.Repeat("配置", 20) + "-ReadOnly"
	config := filepath.Join(root, name)
	nested := filepath.Join(config, "nested")
	mustUnix(t, os.MkdirAll(nested, 0o700))
	mustUnix(t, os.WriteFile(filepath.Join(config, "sentinel"), []byte("config"), 0o400))
	mustUnix(t, os.Symlink(config, "alias"))
	mustUnix(t, os.Symlink(nested, "jump"))
	mustUnix(t, os.Chmod(config, 0o500))
	t.Cleanup(func() { mustUnix(t, os.Chmod(config, 0o700)) })
	t.Setenv("TMPDIR", filepath.Join(root, "unused-tmp"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(root, "unused-xdg"))
	wantDir := filepath.Join(unixTempRoot, "starscode-"+strconv.Itoa(os.Geteuid()))
	_, priorDirErr := os.Lstat(wantDir)

	ep := resolveUnixTest(t, config)
	wantKey := endpointKey(strconv.Itoa(os.Geteuid()), ep.ConfigDir())
	wantAddress := filepath.Join(wantDir, "core-v1-"+wantKey[:32]+".sock")
	if len(ep.ConfigDir()) <= 104 || ep.Key() != wantKey || ep.Address() != wantAddress || len(ep.Address()) > 103 {
		t.Fatalf("Resolve = %q, %q, %q", ep.ConfigDir(), ep.Key(), ep.Address())
	}
	for _, path := range []string{name, "alias", "jump/..", root + "/jump/.."} {
		if alias := resolveUnixTest(t, path); alias != ep {
			t.Errorf("Resolve(%q) = %+v, want %+v", path, alias, ep)
		}
	}
	if runtime.GOOS == "linux" {
		real, err := filepath.EvalSymlinks(config)
		mustUnix(t, err)
		if ep.ConfigDir() != real {
			t.Fatalf("Linux config path = %q, want original spelling %q", ep.ConfigDir(), real)
		}
	}
	if errors.Is(priorDirErr, os.ErrNotExist) {
		assertUnixAbsent(t, wantDir)
	}
	mustUnix(t, os.Symlink(unixTempRoot, "temp-alias"))
	for _, path := range []string{"/", unixTempRoot, "temp-alias"} {
		if _, err := Resolve(path); !errors.Is(err, ErrInsecureEndpoint) {
			t.Errorf("Resolve(%q) = %v, want overlap rejection", path, err)
		}
	}
	assertUnixAbsent(t, filepath.Join(root, "unused-tmp"))
	assertUnixAbsent(t, filepath.Join(root, "unused-xdg"))

	t.Setenv("TMPDIR", root)
	other := resolveUnixTest(t, nested)
	if other.Key() == ep.Key() || other.Address() == ep.Address() {
		t.Fatal("distinct configuration directories share an endpoint")
	}
	dir := unixTestDirectory(t)
	ep, other = unixTestAddress(ep, dir), unixTestAddress(other, dir)
	assertUnixDialError(t, ep, ErrNotRunning)
	assertUnixAbsent(t, dir)
	ln := listenUnixTest(t, ep)
	listenUnixTest(t, other)
	if ln.Addr().Network() != "unix" || ln.Addr().String() != ep.Address() {
		t.Fatalf("published listener address = %s %q", ln.Addr().Network(), ln.Addr())
	}
	_ = dialUnixTest(t, ep).Close()
	_ = dialUnixTest(t, other).Close()
	assertUnixMode(t, dir, unix.S_IFDIR|0o700)
	assertUnixMode(t, ep.Address(), unix.S_IFSOCK|0o600)
	assertUnixMode(t, unixTestSibling(ep, ".lock"), unix.S_IFREG|0o600)
	assertUnixAbsent(t, unixTestSibling(ep, ".new"))
	files, err := os.ReadDir(config)
	mustUnix(t, err)
	if len(files) != 2 || files[0].Name() != "nested" || files[1].Name() != "sentinel" {
		t.Fatalf("configuration directory changed: %v", files)
	}
	nestedFiles, err := os.ReadDir(nested)
	mustUnix(t, err)
	if len(nestedFiles) != 0 {
		t.Fatalf("nested configuration directory changed: %v", nestedFiles)
	}
	content, err := os.ReadFile(filepath.Join(config, "sentinel"))
	mustUnix(t, err)
	if string(content) != "config" {
		t.Fatalf("configuration sentinel = %q", content)
	}
}

func TestUnixEndpointRuntimeAncestorsIncludeRootIdentity(t *testing.T) {
	// Exercise the identity check directly so lexical containment cannot
	// mask a skipped root comparison and no bind mount is required.
	dir := filepath.Join(unixTempRoot, "starscode-"+strconv.Itoa(os.Geteuid()))
	if !hasUnixAncestor(dir, unixTestStat(t, "/")) {
		t.Fatalf("runtime directory %q did not match the root inode", dir)
	}
}

func TestUnixEndpointInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	mustUnix(t, os.Symlink("missing", filepath.Join(dir, "dangling")))
	mustUnix(t, os.WriteFile(filepath.Join(dir, "file"), nil, 0o600))
	for _, name := range []string{"missing", "dangling", "file", "missing/.."} {
		path := dir + "/" + name
		ep, err := Resolve(path)
		if err == nil || !strings.Contains(err.Error(), "configuration directory") || errors.Is(err, ErrNotRunning) {
			t.Errorf("Resolve(%q) = %v, want configuration path error", path, err)
		}
		assertUnixNoLaunch(t, ep, func(err error) bool { return err != nil && !errors.Is(err, ErrNotRunning) })
	}
	assertUnixAbsent(t, filepath.Join(dir, "missing"))
	if os.Geteuid() != 0 {
		denied := filepath.Join(dir, "denied")
		mustUnix(t, os.Mkdir(denied, 0o700))
		mustUnix(t, os.Chmod(denied, 0))
		t.Cleanup(func() { mustUnix(t, os.Chmod(denied, 0o700)) })
		ep, err := Resolve(denied)
		if !errors.Is(err, unix.EACCES) {
			t.Fatalf("Resolve(%q) = %v, want EACCES", denied, err)
		}
		assertUnixNoLaunch(t, ep, func(err error) bool { return err != nil && !errors.Is(err, ErrNotRunning) })
	}
}

func TestUnixEndpointInsecureDirectories(t *testing.T) {
	for _, mode := range []string{"symlink", "world-writable", "foreign-owner"} {
		t.Run(mode, func(t *testing.T) {
			ep := unixTestEndpoint(t)
			dir := filepath.Dir(ep.Address())
			target := t.TempDir()
			if mode == "symlink" {
				mustUnix(t, os.Symlink(target, dir))
			} else {
				mustUnix(t, os.Mkdir(dir, 0o700))
				if mode == "world-writable" {
					mustUnix(t, os.Chmod(dir, 0o777))
				} else {
					err := os.Chown(dir, os.Geteuid()+1, -1)
					if errors.Is(err, unix.EPERM) {
						t.Skip("changing directory ownership requires root or CAP_CHOWN")
					}
					mustUnix(t, err)
				}
			}
			before := unixTestStat(t, dir)
			targetBefore := unixTestStat(t, target)
			assertUnixListenError(t, ep, ErrInsecureEndpoint)
			if mode == "world-writable" {
				assertUnixInsecureUnderRestrictiveUmask(t, ep)
			}
			assertUnixNoLaunch(t, ep, func(err error) bool { return errors.Is(err, ErrInsecureEndpoint) })
			assertUnixEntry(t, dir, before)
			assertUnixEntry(t, target, targetBefore)
			assertUnixAbsent(t, filepath.Join(target, filepath.Base(unixTestSibling(ep, ".lock"))))
		})
	}
}

func TestUnixEndpointRuntimeDirPublicationPreservesClaim(t *testing.T) {
	ep := unixTestEndpoint(t)
	dir := filepath.Dir(ep.Address())
	name := filepath.Base(dir)
	mustUnix(t, os.Mkdir(dir, 0o700))
	mustUnix(t, os.Chmod(dir, 0o777))
	before := unixTestStat(t, dir)
	parentFD, err := openUnixTempRoot()
	mustUnix(t, err)
	defer unix.Close(parentFD)

	// Enter publication directly as if the name were claimed after the initial open.
	lockName := filepath.Base(unixTestSibling(ep, ".lock"))
	mustUnix(t, createUnixRuntimeDir(parentFD, name, lockName, ep.identity.uid))
	assertUnixListenError(t, ep, ErrInsecureEndpoint)
	assertUnixEntry(t, dir, before)
	entries, err := os.ReadDir(dir)
	mustUnix(t, err)
	if len(entries) != 0 {
		t.Fatalf("claimed directory is no longer empty: %v", entries)
	}
	staged, err := filepath.Glob(filepath.Join(unixTempRoot, "."+name+unixTempSuffix+"*"))
	mustUnix(t, err)
	if len(staged) != 0 {
		t.Fatalf("staging directories remain after publication conflict: %v", staged)
	}
}

func TestUnixEndpointInsecureEntries(t *testing.T) {
	for _, extension := range []string{".lock", ".sock", ".new"} {
		for _, kind := range []string{"symlink", "file", "fifo", "directory", "hard-link"} {
			if kind == "hard-link" && extension != ".lock" {
				continue
			}
			t.Run(extension+"/"+kind, func(t *testing.T) {
				ep := unixTestEndpoint(t)
				mustUnix(t, os.Mkdir(filepath.Dir(ep.Address()), 0o700))
				path := unixTestSibling(ep, extension)
				target := filepath.Join(filepath.Dir(path), "target")
				mustUnix(t, os.WriteFile(target, []byte("preserve"), 0o600))
				switch kind {
				case "symlink":
					mustUnix(t, os.Symlink(target, path))
				case "file":
					mustUnix(t, os.WriteFile(path, []byte("unexpected file"), 0o600))
					mustUnix(t, os.Chmod(path, 0o644))
				case "fifo":
					mustUnix(t, unix.Mkfifo(path, 0o600))
				case "directory":
					mustUnix(t, os.Mkdir(path, 0o700))
				case "hard-link":
					mustUnix(t, os.Link(target, path))
				}
				before := unixTestStat(t, path)
				targetBefore := unixTestStat(t, target)
				assertUnixListenError(t, ep, ErrInsecureEndpoint)
				if kind == "hard-link" {
					assertUnixInsecureUnderRestrictiveUmask(t, ep)
				}
				if extension != ".new" {
					assertUnixNoLaunch(t, ep, func(err error) bool { return errors.Is(err, ErrInsecureEndpoint) })
				}
				assertUnixEntry(t, path, before)
				assertUnixEntry(t, target, targetBefore)
				for name, want := range map[string]string{target: "preserve", path: "unexpected file"} {
					if name == path && kind != "file" {
						continue
					}
					data, err := os.ReadFile(name)
					mustUnix(t, err)
					if string(data) != want {
						t.Fatalf("%q = %q, want %q", name, data, want)
					}
				}
			})
		}
	}
}

type unixEndpointChild struct {
	cmd      *exec.Cmd
	input    io.WriteCloser
	output   *bufio.Reader
	finished bool
}

func startUnixEndpointChild(t *testing.T, ep Endpoint, mode, umask string, startGate ...*os.File) *unixEndpointChild {
	t.Helper()
	exe, err := os.Executable()
	mustUnix(t, err)
	cmd := exec.CommandContext(unixTestContext(t), "/bin/sh", "-c", `umask "$1"; shift; exec "$@"`,
		"sh", umask, exe, "-test.run=^TestUnixEndpointChild$")
	cmd.ExtraFiles = startGate
	cmd.Env = append(cmd.Environ(),
		"STARSCODE_TEST_UNIX_MODE="+mode,
		"STARSCODE_TEST_UNIX_CONFIG="+ep.ConfigDir(),
		"STARSCODE_TEST_UNIX_DIR="+filepath.Dir(ep.Address()),
		"STARSCODE_TEST_UNIX_START_GATE="+strconv.FormatBool(len(startGate) != 0),
		"TMPDIR="+t.TempDir(),
		"XDG_RUNTIME_DIR="+t.TempDir(),
	)
	input, err := cmd.StdinPipe()
	mustUnix(t, err)
	output, err := cmd.StdoutPipe()
	mustUnix(t, err)
	cmd.Stderr = os.Stderr
	mustUnix(t, cmd.Start())
	child := &unixEndpointChild{cmd: cmd, input: input, output: bufio.NewReader(output)}
	t.Cleanup(func() {
		if !child.finished {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	fixed := resolveUnixTest(t, ep.ConfigDir())
	want := "resolved\t" + fixed.Key() + "\t" + fixed.Address()
	if got := child.line(t); got != want {
		t.Fatalf("child resolved %q, want %q", got, want)
	}
	return child
}

func (child *unixEndpointChild) line(t *testing.T) string {
	t.Helper()
	line, err := child.output.ReadString('\n')
	if err != nil {
		t.Fatalf("read child status (%q): %v", line, err)
	}
	return strings.TrimSuffix(line, "\n")
}

func (child *unixEndpointChild) start(t *testing.T) {
	t.Helper()
	_, err := fmt.Fprintln(child.input, "start")
	mustUnix(t, err)
}

func (child *unixEndpointChild) finish(t *testing.T, crash bool) {
	t.Helper()
	if crash {
		mustUnix(t, child.cmd.Process.Kill())
	} else {
		_ = child.input.Close()
	}
	err := child.cmd.Wait()
	child.finished = true
	if crash {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("killed child returned %v", err)
		}
	} else {
		mustUnix(t, err)
	}
}

func TestUnixEndpointChild(t *testing.T) {
	mode := os.Getenv("STARSCODE_TEST_UNIX_MODE")
	if mode == "" {
		return
	}
	ep := resolveUnixTest(t, os.Getenv("STARSCODE_TEST_UNIX_CONFIG"))
	fmt.Printf("resolved\t%s\t%s\n", ep.Key(), ep.Address())
	ep = unixTestAddress(ep, os.Getenv("STARSCODE_TEST_UNIX_DIR"))
	input := bufio.NewReader(os.Stdin)
	_, err := input.ReadString('\n')
	mustUnix(t, err)

	if os.Getenv("STARSCODE_TEST_UNIX_START_GATE") == "true" {
		gate := os.NewFile(3, "start gate")
		_, err := io.Copy(io.Discard, gate)
		mustUnix(t, err)
		mustUnix(t, gate.Close())
	}
	if mode == "dial" {
		for {
			conn, err := Dial(t.Context(), ep)
			if errors.Is(err, ErrNotRunning) {
				mustUnix(t, waitContext(t.Context(), time.Millisecond))
				continue
			}
			mustUnix(t, err)
			mustUnix(t, conn.Close())
			fmt.Println("connected")
			return
		}
	}
	if mode == "insecure" {
		assertUnixListenError(t, ep, ErrInsecureEndpoint)
		fmt.Println("insecure")
		return
	}
	if mode == "staged" || mode == "bound" {
		dirFD, err := openUnixRuntimeDir(ep, true)
		mustUnix(t, err)
		l := &unixListener{
			address: ep.Address(), dirFD: dirFD, lockFD: -1,
			lockName: filepath.Base(unixTestSibling(ep, ".lock")),
		}
		defer l.Close()
		l.lockFD, l.lockStat, err = lockUnixEndpoint(dirFD, l.lockName, ep.identity.uid)
		mustUnix(t, err)
		staging := unixTestSibling(ep, ".new")
		if mode == "bound" {
			rawUnixListener(t, staging)
		} else {
			mustUnix(t, l.stageUnixSocket(staging, filepath.Base(staging)))
		}
		fmt.Println(mode)
		_, err = io.Copy(io.Discard, input)
		mustUnix(t, err)
		return
	}
	ln, err := Listen(t.Context(), ep)
	if errors.Is(err, ErrAlreadyRunning) {
		fmt.Println("busy")
		return
	}
	mustUnix(t, err)
	fmt.Println("ready")
	_, err = io.Copy(io.Discard, input)
	mustUnix(t, err)
	mustUnix(t, ln.Close())
}

func assertUnixInsecureUnderRestrictiveUmask(t *testing.T, ep Endpoint) {
	t.Helper()
	child := startUnixEndpointChild(t, ep, "insecure", "0777")
	child.start(t)
	if state := child.line(t); state != "insecure" {
		t.Fatalf("child state = %q, want insecure", state)
	}
	child.finish(t, false)
}

func TestUnixEndpointCrossProcessElection(t *testing.T) {
	testUnixEndpointCrossProcessElection(t, unixTestEndpoint(t), "022")
}

func testUnixEndpointCrossProcessElection(t *testing.T, ep Endpoint, umask string) {
	t.Helper()
	gate, release, err := os.Pipe()
	mustUnix(t, err)
	defer gate.Close()
	defer release.Close()
	first := startUnixEndpointChild(t, ep, "listen", umask, gate)
	second := startUnixEndpointChild(t, ep, "listen", umask, gate)
	dialer := startUnixEndpointChild(t, ep, "dial", umask, gate)
	dialer.start(t)
	first.start(t)
	second.start(t)
	mustUnix(t, release.Close())
	firstState, secondState := first.line(t), second.line(t)
	winner, loser := first, second
	if firstState == "busy" {
		winner, loser = second, first
		firstState, secondState = secondState, firstState
	}
	if firstState != "ready" || secondState != "busy" {
		t.Fatalf("children returned %q and %q, want one ready and one busy", firstState, secondState)
	}
	loser.finish(t, false)
	if state := dialer.line(t); state != "connected" {
		t.Fatalf("dial child state = %q, want connected", state)
	}
	dialer.finish(t, false)
	lockPath := unixTestSibling(ep, ".lock")
	lock, socket := unixTestStat(t, lockPath), unixTestStat(t, ep.Address())
	if lock.Nlink != 1 {
		t.Fatalf("published lock has %d links, want one", lock.Nlink)
	}
	assertUnixMode(t, filepath.Dir(ep.Address()), unix.S_IFDIR|0o700)
	assertUnixMode(t, lockPath, unix.S_IFREG|0o600)
	assertUnixMode(t, ep.Address(), unix.S_IFSOCK|0o600)
	assertUnixListenError(t, ep, ErrAlreadyRunning)
	assertUnixEntry(t, ep.Address(), socket)
	_ = dialUnixTest(t, ep).Close()
	winner.finish(t, false)
	assertUnixAbsent(t, ep.Address())
	assertUnixEntry(t, lockPath, lock)

	ln := listenUnixTest(t, ep)
	_ = dialUnixTest(t, ep).Close()
	mustUnix(t, ln.Close())
	assertUnixEntry(t, lockPath, lock)
}

func TestUnixEndpointCrashRecovery(t *testing.T) {
	for _, test := range []struct {
		mode  string
		umask string
	}{
		{"bound", "022"},
		{"bound", "0111"},
		{"bound", "0777"},
		{"staged", "022"},
		{"published", "022"},
	} {
		name := test.mode
		if test.mode == "bound" {
			name += "/" + test.umask
		}
		t.Run(name, func(t *testing.T) {
			ep := unixTestEndpoint(t)
			child := startUnixEndpointChild(t, ep, test.mode, test.umask)
			child.start(t)
			entryPath, wantState := ep.Address(), "ready"
			if test.mode != "published" {
				entryPath, wantState = unixTestSibling(ep, ".new"), test.mode
			}
			if state := child.line(t); state != wantState {
				t.Fatalf("child state = %q, want %q", state, wantState)
			}
			before := unixTestStat(t, entryPath)
			if test.mode == "bound" {
				if test.umask == "0777" {
					assertUnixMode(t, entryPath, unix.S_IFSOCK)
				} else if before.Mode&unix.S_IFMT != unix.S_IFSOCK || before.Uid != uint32(os.Geteuid()) ||
					before.Mode&0o077 == 0 || before.Mode&0o600 != 0o600 {
					t.Fatalf("bound socket under umask %s has mode %#o and UID %d, want a socket with owner read/write and group or other permissions owned by UID %d",
						test.umask, before.Mode, before.Uid, os.Geteuid())
				}
			}
			lockPath := unixTestSibling(ep, ".lock")
			lock := unixTestStat(t, lockPath)
			assertUnixListenError(t, ep, ErrAlreadyRunning)
			assertUnixEntry(t, entryPath, before)
			if test.mode != "published" {
				assertUnixAbsent(t, ep.Address())
				assertUnixDialError(t, ep, ErrNotRunning)
			} else {
				_ = dialUnixTest(t, ep).Close()
			}

			child.finish(t, true)
			assertUnixEntry(t, entryPath, before)
			assertUnixEntry(t, lockPath, lock)
			assertUnixDialError(t, ep, ErrNotRunning)
			ln := listenUnixTest(t, ep)
			assertUnixAbsent(t, unixTestSibling(ep, ".new"))
			assertUnixMode(t, ep.Address(), unix.S_IFSOCK|0o600)
			assertUnixEntry(t, lockPath, lock)
			mustUnix(t, dialUnixTest(t, ep).Close())
			mustUnix(t, ln.Close())
			assertUnixEntry(t, lockPath, lock)
		})
	}
}

func TestUnixEndpointRestrictiveUmask(t *testing.T) {
	t.Run("new runtime directory", func(t *testing.T) {
		testUnixEndpointCrossProcessElection(t, unixTestEndpoint(t), "0777")
	})
	t.Run("existing runtime directory", func(t *testing.T) {
		ep := unixTestEndpoint(t)
		mustUnix(t, os.Mkdir(filepath.Dir(ep.Address()), 0o700))
		testUnixEndpointCrossProcessElection(t, ep, "0777")
	})
}

func TestUnixEndpointLockPublication(t *testing.T) {
	for _, test := range []struct {
		name     string
		links    uint64
		wantDial error
	}{
		{"two links", 2, ErrNotRunning},
		{"three links", 3, ErrInsecureEndpoint},
	} {
		t.Run(test.name, func(t *testing.T) {
			ep := unixTestEndpoint(t)
			mustUnix(t, os.Mkdir(filepath.Dir(ep.Address()), 0o700))
			lock := unixTestSibling(ep, ".lock")
			tmp := lock + unixTempSuffix + "test"
			f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
			mustUnix(t, err)
			defer f.Close()
			mustUnix(t, unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB))
			mustUnix(t, os.Link(tmp, lock))
			second := lock + unixTempSuffix + "second"
			if test.links == 3 {
				mustUnix(t, os.Link(tmp, second))
			}
			before := unixTestStat(t, lock)
			if uint64(before.Nlink) != test.links {
				t.Fatalf("lock link count = %d, want %d", before.Nlink, test.links)
			}
			assertUnixListenError(t, ep, ErrAlreadyRunning)
			assertUnixDialError(t, ep, test.wantDial)
			assertUnixEntry(t, lock, before)
			assertUnixEntry(t, tmp, before)
			if test.links == 3 {
				assertUnixEntry(t, second, before)
			}
			unrelated := lock + unixTempSuffix + "unrelated"
			mustUnix(t, os.WriteFile(unrelated, nil, 0o600))
			unrelatedBefore := unixTestStat(t, unrelated)

			mustUnix(t, unix.Flock(int(f.Fd()), unix.LOCK_UN))
			ln := listenUnixTest(t, ep)
			assertUnixAbsent(t, tmp)
			assertUnixAbsent(t, second)
			assertUnixEntry(t, unrelated, unrelatedBefore)
			before.Nlink = 1
			assertUnixEntry(t, lock, before)
			mustUnix(t, dialUnixTest(t, ep).Close())
			mustUnix(t, ln.Close())
			assertUnixEntry(t, lock, before)
		})
	}
	t.Run("external hard link", func(t *testing.T) {
		ep := unixTestEndpoint(t)
		mustUnix(t, os.Mkdir(filepath.Dir(ep.Address()), 0o700))
		lock := unixTestSibling(ep, ".lock")
		mustUnix(t, os.WriteFile(lock, nil, 0o600))
		external := filepath.Join(filepath.Dir(lock), "external")
		mustUnix(t, os.Link(lock, external))
		before := unixTestStat(t, lock)
		if before.Nlink != 2 {
			t.Fatalf("lock link count = %d, want 2", before.Nlink)
		}
		assertUnixListenError(t, ep, ErrInsecureEndpoint)
		assertUnixDialError(t, ep, ErrInsecureEndpoint)
		assertUnixEntry(t, lock, before)
		assertUnixEntry(t, external, before)
	})
}

func rawUnixListener(t *testing.T, path string) *net.UnixListener {
	t.Helper()
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	mustUnix(t, err)
	ln.SetUnlinkOnClose(false)
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

func TestUnixEndpointPreservesLiveSocketWithoutHeldLock(t *testing.T) {
	ep := unixTestEndpoint(t)
	mustUnix(t, os.Mkdir(filepath.Dir(ep.Address()), 0o700))
	rawUnixListener(t, ep.Address())
	before := unixTestStat(t, ep.Address())
	assertUnixListenError(t, ep, ErrAlreadyRunning)
	assertUnixEntry(t, ep.Address(), before)
	assertUnixAbsent(t, unixTestSibling(ep, ".new"))
	_ = dialUnixTest(t, ep).Close()
}

func TestUnixEndpointPreservesLiveStagingSocketWithoutHeldLock(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o755, 0o666, 0} {
		t.Run(fmt.Sprintf("%04o", mode), func(t *testing.T) {
			ep := unixTestEndpoint(t)
			mustUnix(t, os.Mkdir(filepath.Dir(ep.Address()), 0o700))
			path := unixTestSibling(ep, ".new")
			rawUnixListener(t, path)
			mustUnix(t, os.Chmod(path, mode))
			assertUnixMode(t, path, unix.S_IFSOCK|uint32(mode))
			before := unixTestStat(t, path)
			assertUnixListenError(t, ep, ErrAlreadyRunning)
			if mode == 0 {
				before.Mode = unix.S_IFSOCK | 0o600
			}
			assertUnixEntry(t, path, before)
			assertUnixAbsent(t, ep.Address())
			conn, err := connectUnix(unixTestContext(t), path)
			mustUnix(t, err)
			mustUnix(t, conn.Close())
		})
	}
}

func receiveUnix[T any](t *testing.T, ctx context.Context, result <-chan T) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-ctx.Done():
		t.Fatalf("waiting for result: %v", ctx.Err())
		var zero T
		return zero
	}
}

func assertUnixBlocked(t *testing.T, ctx context.Context, result <-chan error) {
	t.Helper()
	mustUnix(t, waitContext(ctx, 50*time.Millisecond))
	select {
	case err := <-result:
		t.Fatalf("operation returned before Close: %v", err)
	default:
	}
}

func TestUnixEndpointClosePreservesReplacement(t *testing.T) {
	for _, replaced := range []string{"socket", "lock"} {
		t.Run(replaced, func(t *testing.T) {
			ctx := unixTestContext(t)
			ep := unixTestEndpoint(t)
			ln := listenUnixTest(t, ep)
			socket := unixTestStat(t, ep.Address())
			lockPath := unixTestSibling(ep, ".lock")
			lock := unixTestStat(t, lockPath)
			path := ep.Address()
			if replaced == "lock" {
				path = lockPath
			}
			old := unixTestSibling(ep, ".old")
			mustUnix(t, os.Rename(path, old))
			var replacement *net.UnixListener
			if replaced == "socket" {
				replacement = rawUnixListener(t, path)
			} else {
				mustUnix(t, os.WriteFile(path, nil, 0o600))
			}
			replacementEntry := unixTestStat(t, path)
			accepting := make(chan struct{})
			accepted := make(chan error, 1)
			go func() {
				close(accepting)
				conn, err := ln.Accept()
				if conn != nil {
					_ = conn.Close()
				}
				accepted <- err
			}()
			receiveUnix(t, ctx, accepting)
			assertUnixBlocked(t, ctx, accepted)

			closeCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			closed := make(chan error, 3)
			for range cap(closed) {
				go func() { closed <- ln.Close() }()
			}
			for range cap(closed) {
				if err := receiveUnix(t, closeCtx, closed); !errors.Is(err, ErrInsecureEndpoint) {
					t.Fatalf("Close after replacing %s = %v", replaced, err)
				}
			}
			if err := receiveUnix(t, closeCtx, accepted); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("blocked Accept = %v", err)
			}
			assertUnixEntry(t, path, replacementEntry)
			if replaced == "lock" {
				assertUnixEntry(t, ep.Address(), socket)
				assertUnixEntry(t, old, lock)
				fd, err := unix.Open(old, unix.O_RDWR|unix.O_CLOEXEC, 0)
				mustUnix(t, err)
				t.Cleanup(func() { _ = unix.Close(fd) })
				mustUnix(t, unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB))
			} else {
				assertUnixEntry(t, old, socket)
				assertUnixEntry(t, lockPath, lock)
				_ = dialUnixTest(t, ep).Close()
				mustUnix(t, replacement.Close())
			}
			next := listenUnixTest(t, ep)
			_ = dialUnixTest(t, ep).Close()
			mustUnix(t, next.Close())
		})
	}
}

func TestUnixEndpointLaunchWaiters(t *testing.T) {
	ctx := unixTestContext(t)
	ep := unixTestEndpoint(t)
	leaderCtx, cancelLeader := context.WithCancel(ctx)
	defer cancelLeader()
	var launched atomic.Int32
	started := make(chan struct{})
	rivalReady := make(chan struct{})
	launch := func(ctx context.Context) error {
		if launched.Add(1) == 1 {
			close(started)
		}
		select {
		case <-rivalReady:
		case <-ctx.Done():
			return ctx.Err()
		}
		ln, err := Listen(ctx, ep)
		if ln != nil {
			_ = ln.Close()
			return errors.New("launch acquired the rival's endpoint")
		}
		return err
	}
	type outcome struct {
		conn net.Conn
		err  error
	}
	start := func(ctx context.Context) <-chan outcome {
		result := make(chan outcome, 1)
		go func() {
			conn, err := DialOrLaunch(ctx, ep, launch)
			result <- outcome{conn, err}
		}()
		return result
	}
	leader := start(leaderCtx)
	receiveUnix(t, ctx, started)
	second, third := start(ctx), start(ctx)
	for {
		launches.mu.Lock()
		attempt := launches.attempts[ep.Key()]
		joined := 0
		if attempt != nil {
			joined = attempt.joined
		}
		launches.mu.Unlock()
		if joined == 3 {
			break
		}
		mustUnix(t, waitContext(ctx, time.Millisecond))
	}
	cancelLeader()
	if result := receiveUnix(t, ctx, leader); result.conn != nil || result.err != context.Canceled {
		t.Fatalf("cancelled waiter = %+v", result)
	}

	winner := startUnixEndpointChild(t, ep, "listen", "022")
	winner.start(t)
	if state := winner.line(t); state != "ready" {
		t.Fatalf("rival state = %q, want ready", state)
	}
	close(rivalReady)
	a, b := receiveUnix(t, ctx, second), receiveUnix(t, ctx, third)
	if a.conn != nil {
		defer a.conn.Close()
	}
	if b.conn != nil {
		defer b.conn.Close()
	}
	if a.err != nil || b.err != nil || a.conn == nil || b.conn == nil || a.conn == b.conn || launched.Load() != 1 {
		t.Fatalf("waiters = %+v and %+v, launches = %d", a, b, launched.Load())
	}
	existing, err := DialOrLaunch(ctx, ep, launch)
	mustUnix(t, err)
	mustUnix(t, existing.Close())
	if launched.Load() != 1 {
		t.Fatalf("existing listener caused %d launches", launched.Load())
	}
	winner.finish(t, false)
}

func TestUnixEndpointLaunchFailureAndDeadline(t *testing.T) {
	ep := unixTestEndpoint(t)
	launchErr := errors.New("launcher failed")
	var calls atomic.Int32
	conn, err := DialOrLaunch(unixTestContext(t), ep, func(context.Context) error {
		calls.Add(1)
		return launchErr
	})
	if conn != nil || !errors.Is(err, launchErr) || calls.Load() != 1 {
		t.Fatalf("launch failure = %v, %v, launches = %d", conn, err, calls.Load())
	}

	ctx, cancel := context.WithCancel(unixTestContext(t))
	cancel()
	conn, err = DialOrLaunch(ctx, ep, func(context.Context) error {
		calls.Add(1)
		return nil
	})
	if conn != nil || err != context.Canceled || calls.Load() != 1 {
		t.Fatalf("pre-cancelled launch = %v, %v, launches = %d", conn, err, calls.Load())
	}

	ctx, cancel = context.WithTimeout(unixTestContext(t), 200*time.Millisecond)
	defer cancel()
	conn, err = DialOrLaunch(ctx, ep, func(context.Context) error {
		calls.Add(1)
		return nil
	})
	if conn != nil || err != context.DeadlineExceeded || calls.Load() != 2 {
		t.Fatalf("absent listener at deadline = %v, %v, launches = %d", conn, err, calls.Load())
	}
	assertUnixAbsent(t, filepath.Dir(ep.Address()))
}

func TestUnixEndpointConnectPermission(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can connect to sockets with mode 000")
	}
	ep := unixTestEndpoint(t)
	mustUnix(t, os.Mkdir(filepath.Dir(ep.Address()), 0o700))
	rawUnixListener(t, ep.Address())
	mustUnix(t, os.Chmod(ep.Address(), 0))
	before := unixTestStat(t, ep.Address())
	assertUnixNoLaunch(t, ep, func(err error) bool { return errors.Is(err, unix.EACCES) })
	assertUnixListenError(t, ep, unix.EACCES)
	assertUnixEntry(t, ep.Address(), before)
}

func assertUnixPeerClosed(t *testing.T, peer *net.UnixConn) {
	t.Helper()
	mustUnix(t, peer.SetReadDeadline(time.Now().Add(unixTestTimeout)))
	var data [1]byte
	if n, err := peer.Read(data[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("rejected peer read = %d, %v, want clean EOF before any protocol data", n, err)
	}
}

func testUnixPeerRejection(t *testing.T, install func() func(), check func(error) bool) {
	t.Helper()
	for _, side := range []string{"accept", "dial"} {
		t.Run(side, func(t *testing.T) {
			ep := unixTestEndpoint(t)
			ln := listenUnixTest(t, ep).(*unixListener)
			mustUnix(t, ln.listener.SetDeadline(time.Now().Add(unixTestTimeout)))
			restore := install()
			t.Cleanup(restore)
			var peer *net.UnixConn
			var err error
			if side == "accept" {
				peer, err = net.DialUnix("unix", nil, &net.UnixAddr{Name: ep.Address(), Net: "unix"})
				mustUnix(t, err)
				defer peer.Close()
				conn, acceptErr := ln.Accept()
				if conn != nil {
					_ = conn.Close()
				}
				if conn != nil || !check(acceptErr) {
					t.Fatalf("Accept = %v, %v", conn, acceptErr)
				}
			} else {
				assertUnixNoLaunch(t, ep, check)
				peer, err = ln.listener.AcceptUnix()
				mustUnix(t, err)
				defer peer.Close()
			}
			assertUnixPeerClosed(t, peer)
			restore()

			_ = dialUnixTest(t, ep)
			accepted, err := ln.Accept()
			mustUnix(t, err)
			defer accepted.Close()
			if _, ok := accepted.(*net.UnixConn); !ok {
				t.Fatalf("Accept returned %T", accepted)
			}
		})
	}
}

func TestUnixEndpointPeerRejection(t *testing.T) {
	cases := []struct {
		name string
		uid  uint32
		err  error
		want error
	}{
		{"foreign UID", uint32(os.Geteuid()) + 1, nil, ErrIdentityMismatch},
		{"credential permission error", 0, unix.EPERM, unix.EPERM},
		{"credential connection refused", 0, unix.ECONNREFUSED, unix.ECONNREFUSED},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testUnixPeerRejection(t, func() func() {
				original := readUnixPeerUID
				calls := 0
				readUnixPeerUID = func(int) (uint32, error) {
					calls++
					return tc.uid, tc.err
				}
				return func() {
					readUnixPeerUID = original
					if calls != 1 {
						t.Errorf("rejected connection triggered %d credential reads", calls)
					}
				}
			}, func(err error) bool {
				return errors.Is(err, tc.want) && !errors.Is(err, ErrNotRunning)
			})
		})
	}
}

// Ping is handled by the protocol itself.
type unixPingHost struct{ localipc.Host }

func TestUnixEndpointProtocol(t *testing.T) {
	ctx := unixTestContext(t)
	ep := unixTestEndpoint(t)
	ln := listenUnixTest(t, ep)
	const instanceID = "0123456789abcdef0123456789abcdef"
	server, err := localipc.NewServer(instanceID, nil, unixPingHost{})
	mustUnix(t, err)
	served := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			err = server.Serve(conn)
		}
		served <- err
	}()
	conn := dialUnixTest(t, ep)
	client, err := localipc.NewClient(conn, localipc.Hello{Major: localipc.ProtocolMajor})
	mustUnix(t, err)
	if ack := client.Negotiated(); ack.InstanceID != instanceID || ack.Major != localipc.ProtocolMajor {
		t.Fatalf("negotiated = %+v", ack)
	}
	mustUnix(t, client.Send("ping", "ping", localipc.Empty{}))
	reply, err := client.Read()
	mustUnix(t, err)
	result, ok := reply.(localipc.Result)
	_, empty := result.Value.(localipc.Empty)
	if !ok || result.RequestID != "ping" || !empty {
		t.Fatalf("ping reply = %#v", reply)
	}

	mustUnix(t, conn.SetReadDeadline(time.Now().Add(20*time.Millisecond)))
	var data [1]byte
	if n, err := conn.Read(data[:]); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read deadline = %d, %v", n, err)
	}
	mustUnix(t, conn.SetWriteDeadline(time.Now().Add(-time.Second)))
	if n, err := conn.Write(data[:]); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("write deadline = %d, %v", n, err)
	}
	mustUnix(t, conn.SetDeadline(time.Time{}))

	reading := make(chan struct{})
	read := make(chan error, 1)
	go func() {
		close(reading)
		_, err := client.Read()
		read <- err
	}()
	receiveUnix(t, ctx, reading)
	assertUnixBlocked(t, ctx, read)

	closeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- client.Close() }()
	mustUnix(t, receiveUnix(t, closeCtx, closed))
	if err := receiveUnix(t, closeCtx, read); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("blocked client read = %v", err)
	}
	if err := receiveUnix(t, ctx, served); !errors.Is(err, io.EOF) {
		t.Fatalf("server exit = %v", err)
	}
}
