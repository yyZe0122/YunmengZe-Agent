//go:build !windows

package agentenv

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

type directoryPolicy struct{ uid uint32 }

func currentUserDirectories() (directoryPolicy, error) {
	return directoryPolicy{uid: uint32(os.Geteuid())}, nil
}

func (p directoryPolicy) createPrivateDirectory(path string) error {
	return os.Mkdir(path, 0o700)
}

func (p directoryPolicy) checkDirectory(path string, private bool) error {
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errors.New("expected a direct directory without links")
	}
	if !private {
		return nil
	}
	if stat.Uid != p.uid || stat.Mode&0o7777 != 0o700 {
		return errors.New("expected a directory owned by the effective UID with mode 0700")
	}
	return checkPrivateACL(path)
}

func (p directoryPolicy) checkCredential(path string) error {
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 {
		return errors.New("expected a regular authentication file without links")
	}
	if stat.Uid != p.uid || stat.Mode&0o077 != 0 {
		return errors.New("expected an authentication file owned by the effective UID without group or other permissions")
	}
	return checkPrivateACL(path)
}

func (p directoryPolicy) checkProductDirectory(path string) error {
	return p.checkDirectory(path, true)
}

func (p directoryPolicy) checkOAuthLock(path string) error {
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		return err
	}
	// Kimi creates an empty lock target and a .lock directory using the
	// default mode. The private parent denies other users access to both.
	if stat.Uid != p.uid || stat.Mode&0o022 != 0 {
		return errors.New("expected a refresh lock owned and writable only by the effective UID")
	}
	if strings.HasSuffix(path, ".lock") {
		if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
			return errors.New("expected a direct refresh lock directory")
		}
	} else if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 {
		return errors.New("expected a regular refresh lock target without links")
	}
	return checkPrivateACL(path)
}

func appendSystemEnv(env []string) ([]string, error) { return env, nil }

func checkProgramFile(_, path string, info os.FileInfo) ([]string, error) {
	if info.Mode().Perm()&0o111 == 0 {
		return nil, errors.New("file is not executable")
	}
	if err := unix.Faccessat(unix.AT_FDCWD, path, unix.X_OK, unix.AT_EACCESS); err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var prefix [256]byte
	n, err := io.ReadFull(file, prefix[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	if n == 0 {
		return nil, errors.New("executable file is empty")
	}
	shebang, script := bytes.CutPrefix(prefix[:n], []byte("#!"))
	if !script {
		if validNativeUnixImage(file) {
			return nil, nil
		}
		return nil, errors.New("file is not a Unix executable image or supported script")
	}
	line, _, complete := bytes.Cut(shebang, []byte("\n"))
	if !complete || bytes.ContainsAny(line, "\x00\r") {
		return nil, errors.New("invalid or unsupported shebang line")
	}
	words := strings.FieldsFunc(string(line), func(r rune) bool { return r == ' ' || r == '\t' })
	if len(words) == 0 || !filepath.IsAbs(words[0]) {
		return nil, errors.New("script requires an absolute interpreter path")
	}
	for _, word := range words {
		if isShellName(word) {
			return nil, errors.New("shell wrappers are not executable installations")
		}
	}
	return words, nil
}

func validNativeUnixImage(file *os.File) bool {
	if runtime.GOOS == "darwin" {
		if img, err := macho.NewFile(file); err == nil {
			_ = img.Close()
			return true
		}
		if fat, err := macho.NewFatFile(file); err == nil {
			_ = fat.Close()
			return true
		}
		return false
	}
	img, err := elf.NewFile(file)
	if err != nil {
		return false
	}
	_ = img.Close()
	return true
}
