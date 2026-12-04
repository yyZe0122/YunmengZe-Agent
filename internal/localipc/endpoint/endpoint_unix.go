//go:build darwin || linux

package endpoint

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
	"golang.org/x/sys/unix"
)

const (
	unixDirectoryFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	unixModeBits       = 0o7777
	unixSocketPathMax  = 103
	unixProbeTimeout   = 250 * time.Millisecond
	unixTempSuffix     = ".tmp-"
)

type endpointIdentity struct {
	uid uint32
}

func resolve(configDir string) (Endpoint, error) {
	canonical, config, err := resolveUnixConfig(configDir)
	if err != nil {
		return Endpoint{}, fmt.Errorf("endpoint: configuration directory %q: %w", configDir, err)
	}
	uid := os.Geteuid()
	user := strconv.Itoa(uid)
	dir := filepath.Join(unixTempRoot, "starscode-"+user)
	if pathsecurity.Contains(canonical, dir) || hasUnixAncestor(dir, config) {
		return Endpoint{}, insecureUnixPath(dir, "runtime directory is inside the configuration directory")
	}
	key := endpointKey(user, canonical)
	return Endpoint{
		address:   filepath.Join(dir, "core-v1-"+key[:32]+".sock"),
		configDir: canonical,
		key:       key,
		identity:  endpointIdentity{uid: uint32(uid)},
	}, nil
}

func hasUnixAncestor(dir string, entry unix.Stat_t) bool {
	// An alias can give an existing runtime directory or ancestor a different spelling.
	for path := dir; ; path = filepath.Dir(path) {
		var stat unix.Stat_t
		if unix.Lstat(path, &stat) == nil && sameUnixEntry(stat, entry) {
			return true
		}
		if path == "/" {
			return false
		}
	}
}

func resolveUnixConfig(path string) (string, unix.Stat_t, error) {
	var original, stat unix.Stat_t
	if !filepath.IsAbs(path) {
		// Abs cleans its argument. Keep the suffix intact so link/.. follows
		// the link before walking back to its parent.
		base, err := filepath.Abs(".")
		if err != nil {
			return "", stat, err
		}
		path = base + "/" + path
	}
	// ResolveExisting can append a missing suffix. Require the supplied OS
	// path itself to resolve, including any components preceding "..".
	if err := unix.Stat(path, &original); err != nil {
		return "", stat, err
	}
	canonical, err := pathsecurity.ResolveExisting(path)
	if err != nil {
		return "", stat, err
	}
	fd, err := unix.Open(canonical, unixDirectoryFlags, 0)
	if err != nil {
		return "", stat, err
	}
	defer unix.Close(fd)
	if err := unix.Fstat(fd, &stat); err != nil {
		return "", stat, err
	}
	if !sameUnixEntry(original, stat) {
		return "", stat, errors.New("directory changed while resolving its path")
	}
	if err := unix.Faccessat(fd, ".", unix.X_OK, unix.AT_EACCESS); err != nil {
		return "", stat, err
	}
	canonical, err = unixConfigSpelling(canonical, fd, stat)
	return canonical, stat, err
}

func insecureUnixPath(path, reason string) error {
	return fmt.Errorf("%w: %q: %s", ErrInsecureEndpoint, path, reason)
}

func statUnixAt(dirFD int, name string) (unix.Stat_t, error) {
	var stat unix.Stat_t
	err := unix.Fstatat(dirFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	return stat, err
}

func sameUnixEntry(first, second unix.Stat_t) bool {
	return first.Dev == second.Dev && first.Ino == second.Ino
}

func openUnixDirectoryAt(parentFD int, name string) (int, error) {
	fd, err := unix.Openat(parentFD, name, unixDirectoryFlags, 0)
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return -1, insecureUnixPath(name, "expected a real directory")
	}
	return fd, err
}

func openUnixTempRoot() (int, error) {
	// Each non-final ancestor must prevent other users from replacing the
	// next component. Only the final system temp directory can be shared.
	fd := unix.AT_FDCWD
	path := ""
	for _, name := range append([]string{"/"}, strings.Split(unixTempRoot[1:], "/")...) {
		next, err := openUnixDirectoryAt(fd, name)
		if fd != unix.AT_FDCWD {
			_ = unix.Close(fd)
		}
		path = filepath.Join(path, name)
		if err != nil {
			return -1, fmt.Errorf("endpoint: open temporary directory %q: %w", path, err)
		}
		fd = next
		var stat unix.Stat_t
		err = unix.Fstat(fd, &stat)
		if err == nil {
			if stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Uid != 0 ||
				(stat.Mode&0o022 != 0 && (path != unixTempRoot || stat.Mode&unix.S_ISVTX == 0)) {
				err = insecureUnixPath(path, "untrusted temporary directory")
			} else {
				err = checkUnixDirectoryACL(fd)
			}
		}
		if err != nil {
			_ = unix.Close(fd)
			return -1, fmt.Errorf("endpoint: verify temporary directory %q: %w", path, err)
		}
	}
	return fd, nil
}

func openUnixRuntimeDir(ep Endpoint, create bool) (int, error) {
	if ep.identity.uid != uint32(os.Geteuid()) {
		return -1, fmt.Errorf("%w: effective UID changed since Resolve", ErrIdentityMismatch)
	}
	dir := filepath.Dir(ep.address)
	name := filepath.Base(dir)
	parentFD, err := openUnixTempRoot()
	if err != nil {
		return -1, err
	}
	defer unix.Close(parentFD)

	fd, err := openUnixRuntimeDirAt(parentFD, name, ep.identity.uid)
	if !errors.Is(err, unix.ENOENT) {
		return fd, err
	}
	if !create {
		return -1, ErrNotRunning
	}
	lockName := unixLockName(filepath.Base(ep.address))
	if err := createUnixRuntimeDir(parentFD, name, lockName, ep.identity.uid); err != nil {
		return -1, fmt.Errorf("endpoint: create runtime directory %q: %w", dir, err)
	}
	return openUnixRuntimeDirAt(parentFD, name, ep.identity.uid)
}

func openUnixRuntimeDirAt(parentFD int, name string, uid uint32) (int, error) {
	entry, err := statUnixAt(parentFD, name)
	if err != nil {
		return -1, fmt.Errorf("endpoint: stat runtime directory %q: %w", name, err)
	}
	if entry.Mode&unix.S_IFMT != unix.S_IFDIR || entry.Uid != uid || entry.Mode&unixModeBits != 0o700 {
		return -1, insecureUnixPath(name, "expected a private directory owned by the effective UID with mode 0700")
	}
	fd, err := openUnixDirectoryAt(parentFD, name)
	if err != nil {
		return -1, fmt.Errorf("endpoint: open runtime directory %q: %w", name, err)
	}
	if err := verifyUnixRuntimeDir(fd, entry); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("endpoint: verify runtime directory %q: %w", name, err)
	}
	return fd, nil
}

func createUnixRuntimeDir(parentFD int, name, lockName string, uid uint32) (err error) {
	tmp := "." + name + unixTempSuffix + rand.Text()
	if err := unix.Mkdirat(parentFD, tmp, 0o700); err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			if cleanupErr := unix.Unlinkat(parentFD, tmp, unix.AT_REMOVEDIR); cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
			}
		}
	}()
	// The owner and verified parent protect the staging name even under umask 0777.
	if err := unix.Fchmodat(parentFD, tmp, 0o700, 0); err != nil {
		return err
	}
	fd, err := openUnixRuntimeDirAt(parentFD, tmp, uid)
	if err != nil {
		return err
	}
	defer unix.Close(fd)

	// Publish the directory with its first persistent lock in place.
	defer func() {
		if !published {
			if cleanupErr := unix.Unlinkat(fd, lockName, 0); cleanupErr != nil && !errors.Is(cleanupErr, unix.ENOENT) {
				err = errors.Join(err, cleanupErr)
			}
		}
	}()
	lockFD, _, err := createUnixLock(fd, lockName, uid)
	if err != nil {
		return err
	}
	if err := unix.Close(lockFD); err != nil {
		return err
	}
	err = renameUnixNoReplace(parentFD, tmp, name)
	switch {
	case err == nil:
		published = true
		return nil
	case errors.Is(err, unix.EEXIST), errors.Is(err, unix.ENOTEMPTY),
		errors.Is(err, unix.EPERM), errors.Is(err, unix.EACCES):
		// Let the caller verify the entry that claimed the runtime name.
		if _, statErr := statUnixAt(parentFD, name); statErr == nil {
			return nil
		}
	}
	return err
}

func verifyUnixRuntimeDir(fd int, entry unix.Stat_t) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Uid != entry.Uid || !sameUnixEntry(stat, entry) {
		return fmt.Errorf("%w: runtime directory changed while opening it", ErrInsecureEndpoint)
	}
	if stat.Mode&unixModeBits != 0o700 {
		return fmt.Errorf("%w: runtime directory mode is not 0700", ErrInsecureEndpoint)
	}
	return checkUnixDirectoryACL(fd)
}

func validUnixLockFile(stat unix.Stat_t, uid uint32) bool {
	return stat.Mode&unix.S_IFMT == unix.S_IFREG && stat.Mode&unixModeBits == 0o600 && stat.Uid == uid
}

func unixLockName(socketName string) string {
	return strings.TrimSuffix(socketName, ".sock") + ".lock"
}

func verifyUnixLock(dirFD int, name string, locked unix.Stat_t) error {
	current, err := statUnixAt(dirFD, name)
	if errors.Is(err, unix.ENOENT) {
		return insecureUnixPath(name, "lock name disappeared")
	}
	if err != nil {
		return err
	}
	if !validUnixLockFile(current, locked.Uid) || current.Nlink != 1 || !sameUnixEntry(current, locked) {
		return insecureUnixPath(name, "lock directory entry changed")
	}
	return nil
}

const unixLockFlags = unix.O_RDWR | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK

func createUnixLock(dirFD int, name string, uid uint32) (_ int, stat unix.Stat_t, err error) {
	tmp := name + unixTempSuffix + rand.Text()
	fd, err := unix.Openat(dirFD, tmp, unixLockFlags|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return -1, stat, fmt.Errorf("endpoint: create staging lock: %w", err)
	}
	staged := true
	defer func() {
		if staged {
			if cleanupErr := unix.Unlinkat(dirFD, tmp, 0); cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
			}
		}
		if err != nil {
			_ = unix.Close(fd)
		}
	}()
	if err := unix.Fchmod(fd, 0o600); err != nil {
		return -1, stat, err
	}
	if err := unix.Fstat(fd, &stat); err != nil {
		return -1, stat, err
	}
	if !validUnixLockFile(stat, uid) {
		return -1, stat, insecureUnixPath(tmp, "expected an owned regular lock file with mode 0600")
	}
	if err := flockUnixEndpoint(fd); err != nil {
		return -1, stat, err
	}
	if err := unix.Linkat(dirFD, tmp, dirFD, name, 0); err != nil {
		return -1, stat, err
	}
	if err := unix.Unlinkat(dirFD, tmp, 0); err != nil {
		return -1, stat, err
	}
	staged = false
	return verifyLockedUnixFile(dirFD, name, fd, uid)
}

func lockUnixEndpoint(dirFD int, name string, uid uint32) (_ int, stat unix.Stat_t, err error) {
	entry, err := statUnixAt(dirFD, name)
	if errors.Is(err, unix.ENOENT) {
		fd, locked, createErr := createUnixLock(dirFD, name, uid)
		if createErr != unix.EEXIST {
			return fd, locked, createErr
		}
		entry, err = statUnixAt(dirFD, name)
	}
	if err != nil {
		return -1, stat, err
	}
	if !validUnixLockFile(entry, uid) {
		return -1, stat, insecureUnixPath(name, "expected an owned regular lock file with mode 0600")
	}
	fd, err := unix.Openat(dirFD, name, unixLockFlags, 0)
	if errors.Is(err, unix.ELOOP) {
		return -1, stat, insecureUnixPath(name, "lock is a symbolic link")
	}
	if err != nil {
		return -1, stat, err
	}
	defer func() {
		if err != nil {
			_ = unix.Close(fd)
		}
	}()
	if err := unix.Fstat(fd, &stat); err != nil {
		return -1, stat, err
	}
	if !validUnixLockFile(stat, uid) || !sameUnixEntry(stat, entry) {
		return -1, stat, insecureUnixPath(name, "lock changed while opening it")
	}
	// A creator holds the flock while its temporary name is still linked.
	// Check the link count after the flock to report a competing listener as busy.
	if err := flockUnixEndpoint(fd); err != nil {
		return -1, stat, err
	}
	if err := unix.Fstat(fd, &stat); err != nil {
		return -1, stat, err
	}
	if stat.Nlink > 1 && validUnixLockFile(stat, uid) {
		// A publisher that exited after Linkat may have left staging aliases.
		aliases, err := unixLockAliases(dirFD, name, stat)
		if err != nil {
			return -1, stat, err
		}
		for _, alias := range aliases {
			if err := unix.Unlinkat(dirFD, alias, 0); err != nil {
				return -1, stat, err
			}
		}
	}
	return verifyLockedUnixFile(dirFD, name, fd, uid)
}

func flockUnixEndpoint(fd int) error {
	for {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EWOULDBLOCK), errors.Is(err, unix.EAGAIN):
			return ErrAlreadyRunning
		default:
			return err
		}
	}
}

func verifyLockedUnixFile(dirFD int, name string, fd int, uid uint32) (int, unix.Stat_t, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return -1, stat, err
	}
	if !validUnixLockFile(stat, uid) || stat.Nlink != 1 {
		return -1, stat, insecureUnixPath(name, "expected an owned, single-link regular lock file with mode 0600")
	}
	if err := verifyUnixLock(dirFD, name, stat); err != nil {
		return -1, stat, err
	}
	return fd, stat, nil
}

func checkUnixDialLock(dirFD int, name string, uid uint32) error {
	lock, err := statUnixAt(dirFD, name)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	if !validUnixLockFile(lock, uid) || (lock.Nlink != 1 && lock.Nlink != 2) {
		return insecureUnixPath(name, "expected an owned, single-link regular lock file with mode 0600")
	}
	if lock.Nlink == 1 {
		return nil
	}

	// The publisher may briefly have both names. Verify the extra link in
	// the private directory without taking a flock that could block a listener.
	aliases, err := unixLockAliases(dirFD, name, lock)
	if err != nil {
		return err
	}
	if len(aliases) != 0 {
		return nil
	}
	// Recheck the named inode in case publication finished during the scan.
	return verifyUnixLock(dirFD, name, lock)
}

func unixLockAliases(dirFD int, name string, lock unix.Stat_t) ([]string, error) {
	fd, err := openUnixDirectoryAt(dirFD, ".")
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(fd), ".")
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var aliases []string
	prefix := name + unixTempSuffix
	for _, tmp := range names {
		if !strings.HasPrefix(tmp, prefix) {
			continue
		}
		entry, err := statUnixAt(dirFD, tmp)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if sameUnixEntry(entry, lock) && validUnixLockFile(entry, lock.Uid) && entry.Nlink == lock.Nlink {
			aliases = append(aliases, tmp)
		}
	}
	return aliases, nil
}

func unixSocketAt(dirFD int, name string, uid uint32) (unix.Stat_t, error) {
	stat, err := statUnixAt(dirFD, name)
	if err == nil && (stat.Mode&unix.S_IFMT != unix.S_IFSOCK || stat.Uid != uid) {
		err = insecureUnixPath(name, "expected a socket owned by the effective UID")
	}
	return stat, err
}

func checkUnixSocketPath(path string) error {
	if strings.ContainsRune(path, 0) || len(path) > unixSocketPathMax {
		return insecureUnixPath(path, "invalid Unix socket path")
	}
	return nil
}

func connectUnix(ctx context.Context, path string) (*net.UnixConn, error) {
	if err := checkUnixSocketPath(path); err != nil {
		return nil, err
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	return conn.(*net.UnixConn), nil
}

var readUnixPeerUID = unixPeerUID

func verifyUnixPeer(conn *net.UnixConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return fmt.Errorf("endpoint: access peer socket: %w", err)
	}
	var uid uint32
	var readErr error
	if err := raw.Control(func(fd uintptr) {
		uid, readErr = readUnixPeerUID(int(fd))
	}); err != nil {
		return fmt.Errorf("endpoint: inspect peer socket: %w", err)
	}
	if readErr != nil {
		return fmt.Errorf("endpoint: read peer credentials: %w", readErr)
	}
	if uid != uint32(os.Geteuid()) {
		return fmt.Errorf("%w: peer UID %d differs from effective UID %d", ErrIdentityMismatch, uid, os.Geteuid())
	}
	return nil
}

func dial(ctx context.Context, ep Endpoint) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dirFD, err := openUnixRuntimeDir(ep, false)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dirFD)
	name := filepath.Base(ep.address)
	if err := checkUnixDialLock(dirFD, unixLockName(name), ep.identity.uid); err != nil {
		return nil, err
	}
	if _, err := unixSocketAt(dirFD, name, ep.identity.uid); errors.Is(err, unix.ENOENT) {
		return nil, ErrNotRunning
	} else if err != nil {
		return nil, err
	}
	conn, err := connectUnix(ctx, ep.address)
	switch {
	case errors.Is(err, unix.ECONNREFUSED):
		return nil, ErrNotRunning
	case errors.Is(err, unix.ENOENT):
		// The owner may have closed between stat and connect. Only absence
		// confirmed inside the verified directory can trigger a launch.
		if _, statErr := unixSocketAt(dirFD, name, ep.identity.uid); errors.Is(statErr, unix.ENOENT) {
			return nil, ErrNotRunning
		} else if statErr != nil {
			return nil, statErr
		}
		return nil, err
	case err != nil:
		return nil, err
	}
	if err := verifyUnixPeer(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

type unixListener struct {
	listener   *net.UnixListener
	address    string
	dirFD      int
	lockFD     int
	lockName   string
	lockStat   unix.Stat_t
	socketName string
	socketStat unix.Stat_t
	closeOnce  sync.Once
	closeErr   error
}

func listen(ctx context.Context, ep Endpoint) (_ net.Listener, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, sock := filepath.Split(ep.address)
	staging := strings.TrimSuffix(sock, ".sock") + ".new"
	path := dir + staging
	for _, socketPath := range []string{ep.address, path} {
		if err := checkUnixSocketPath(socketPath); err != nil {
			return nil, err
		}
	}
	dirFD, err := openUnixRuntimeDir(ep, true)
	if err != nil {
		return nil, err
	}
	l := &unixListener{address: ep.address, dirFD: dirFD, lockFD: -1, lockName: unixLockName(sock)}
	defer func() {
		if err != nil {
			if closeErr := l.Close(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}()
	l.lockFD, l.lockStat, err = lockUnixEndpoint(dirFD, l.lockName, ep.identity.uid)
	if err != nil {
		return nil, fmt.Errorf("endpoint: lock %q: %w", dir+l.lockName, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := l.reapUnixSocket(ctx, sock, l.address); err != nil {
		return nil, err
	}
	if err := l.reapUnixSocket(ctx, staging, path); err != nil {
		return nil, err
	}
	if err := l.stageUnixSocket(path, staging); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := verifyUnixLock(dirFD, l.lockName, l.lockStat); err != nil {
		return nil, err
	}
	if err := unix.Renameat(dirFD, staging, dirFD, sock); err != nil {
		return nil, fmt.Errorf("endpoint: publish %q: %w", ep.address, err)
	}
	l.socketName = sock
	return l, nil
}

func (l *unixListener) reapUnixSocket(ctx context.Context, name, address string) error {
	stat, err := unixSocketAt(l.dirFD, name, l.lockStat.Uid)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.HasSuffix(name, ".new") && stat.Mode&0o600 != 0o600 {
		// A crash after bind under a restrictive umask can leave the socket
		// inaccessible to its owner. Restore access before probing it.
		if err := l.setUnixSocketMode(name, address, stat); err != nil {
			return err
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, unixProbeTimeout)
	defer cancel()
	conn, err := connectUnix(probeCtx, address)
	if err == nil {
		defer conn.Close()
		if err := verifyUnixPeer(conn); err != nil {
			return err
		}
		return ErrAlreadyRunning
	}
	if !errors.Is(err, unix.ECONNREFUSED) {
		return err
	}
	if err := probeCtx.Err(); err != nil {
		return err
	}
	return l.unlinkUnixSocket(name, stat)
}

func (l *unixListener) stageUnixSocket(path, name string) error {
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	ln.SetUnlinkOnClose(false)
	l.listener = ln
	stat, err := unixSocketAt(l.dirFD, name, l.lockStat.Uid)
	if err != nil {
		return err
	}
	l.socketName, l.socketStat = name, stat
	return l.setUnixSocketMode(name, path, stat)
}

func (l *unixListener) setUnixSocketMode(name, path string, stat unix.Stat_t) error {
	// The verified private directory and held lock protect this staging name.
	if err := unix.Fchmodat(l.dirFD, name, 0o600, 0); err != nil {
		return fmt.Errorf("endpoint: set socket mode %q: %w", path, err)
	}
	current, err := unixSocketAt(l.dirFD, name, l.lockStat.Uid)
	if err != nil {
		return err
	}
	if current.Mode&unixModeBits != 0o600 || !sameUnixEntry(current, stat) {
		return insecureUnixPath(path, "socket directory entry or mode changed while setting permissions")
	}
	return nil
}

func (l *unixListener) unlinkUnixSocket(name string, previous unix.Stat_t) error {
	current, err := unixSocketAt(l.dirFD, name, l.lockStat.Uid)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	if !sameUnixEntry(current, previous) {
		return insecureUnixPath(name, "socket directory entry changed")
	}
	return unix.Unlinkat(l.dirFD, name, 0)
}

func (l *unixListener) Addr() net.Addr {
	return &net.UnixAddr{Name: l.address, Net: "unix"}
}

func (l *unixListener) Accept() (net.Conn, error) {
	conn, err := l.listener.AcceptUnix()
	if err != nil {
		return nil, err
	}
	if err := verifyUnixPeer(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (l *unixListener) Close() error {
	l.closeOnce.Do(func() {
		if l.socketName != "" {
			l.closeErr = verifyUnixLock(l.dirFD, l.lockName, l.lockStat)
			if l.closeErr == nil {
				l.closeErr = l.unlinkUnixSocket(l.socketName, l.socketStat)
			}
		}
		if l.listener != nil {
			l.closeErr = errors.Join(l.closeErr, l.listener.Close())
		}
		if l.lockFD >= 0 {
			l.closeErr = errors.Join(l.closeErr, unix.Close(l.lockFD))
		}
		l.closeErr = errors.Join(l.closeErr, unix.Close(l.dirFD))
	})
	return l.closeErr
}
