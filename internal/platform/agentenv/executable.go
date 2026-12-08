package agentenv

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
)

type executableFile struct {
	path    string
	shebang []string
}

func locateExecutable(program string, blocked []string, verifyNative func(string) error) (string, string, error) {
	absolute := filepath.IsAbs(program)
	var explicit executableFile
	if absolute {
		var err error
		explicit, err = checkExecutable(program, blocked)
		if err != nil {
			return "", "", err
		}
		if verifyNative != nil {
			if len(explicit.shebang) != 0 {
				return "", "", errors.New("requires a native executable image")
			}
			if err := verifyNative(explicit.path); err != nil {
				return "", "", err
			}
		}
	} else if runtime.GOOS == "windows" {
		program += ".exe"
	}
	type pathCandidate struct {
		file executableFile
		dir  string
	}
	var directories []string
	var candidates []pathCandidate
	for _, entry := range filepath.SplitList(startupPATH) {
		if !filepath.IsAbs(entry) || forbiddenProgramPath(entry, blocked) != nil {
			continue
		}
		real, err := realDirectory(entry)
		if err != nil || forbiddenProgramPath(real, blocked) != nil || strings.ContainsRune(real, os.PathListSeparator) {
			continue
		}
		if slices.Contains(directories, real) {
			continue
		}
		if !absolute {
			candidate, err := checkExecutable(filepath.Join(real, program), blocked)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				// Keep a rejected candidate off the child's own search path too.
				continue
			}
			if err == nil {
				candidates = append(candidates, pathCandidate{candidate, real})
			}
		}
		directories = append(directories, real)
	}
	if absolute {
		if len(directories) == 0 {
			// Some executable search APIs interpret an empty PATH as the cwd.
			parent := filepath.Dir(explicit.path)
			if strings.ContainsRune(parent, os.PathListSeparator) {
				return "", "", errors.New("no verified PATH directory can be represented")
			}
			directories = append(directories, parent)
		}
		if err := explicit.checkInterpreter(directories, blocked); err != nil {
			return "", "", err
		}
		return strings.Join(directories, string(os.PathListSeparator)), explicit.path, nil
	}
	// An env shebang must be checked after unusable installations have been
	// removed from the PATH that the child will actually receive.
	lastErr := errors.New("no executable installation found on verified PATH")
	for _, candidate := range candidates {
		if err := candidate.file.checkInterpreter(directories, blocked); err != nil {
			lastErr = err
			directories = slices.DeleteFunc(directories, func(dir string) bool { return dir == candidate.dir })
			continue
		}
		return strings.Join(directories, string(os.PathListSeparator)), candidate.file.path, nil
	}
	return "", "", lastErr
}

func checkExecutable(path string, blocked []string) (executableFile, error) {
	if err := forbiddenProgramPath(filepath.Dir(path), blocked); err != nil {
		return executableFile{}, err
	}
	real, err := pathsecurity.RealPath(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, entryErr := os.Lstat(path); !errors.Is(entryErr, os.ErrNotExist) {
				return executableFile{}, errors.New("executable entry has an unavailable target")
			}
		}
		return executableFile{}, err
	}
	if err := forbiddenProgramPath(filepath.Dir(real), blocked); err != nil {
		return executableFile{}, err
	}
	info, err := os.Stat(real)
	if err != nil {
		return executableFile{}, err
	}
	original, err := os.Stat(path)
	if err != nil {
		return executableFile{}, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, original) {
		return executableFile{}, errors.New("expected a regular executable at the resolved path")
	}
	shebang, err := checkProgramFile(path, real, info)
	if err != nil {
		return executableFile{}, err
	}
	return executableFile{path: real, shebang: shebang}, nil
}

func (file executableFile) checkInterpreter(directories, blocked []string) error {
	if len(file.shebang) == 0 {
		return nil
	}
	path := file.shebang[0]
	interpreter, err := checkNativeInterpreter(path, blocked)
	if err != nil {
		return fmt.Errorf("script interpreter: %w", err)
	}
	if !strings.EqualFold(filepath.Base(path), "env") && !strings.EqualFold(filepath.Base(interpreter), "env") {
		return nil
	}
	args := file.shebang[1:]
	if len(args) == 2 && args[0] == "-S" {
		args = args[1:]
	}
	const nameCharacters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._+-"
	if len(args) != 1 || args[0] == "." || args[0] == ".." || strings.HasPrefix(args[0], "-") || strings.Trim(args[0], nameCharacters) != "" {
		return errors.New("env shebang requires a simple interpreter name, optionally preceded by -S")
	}
	for _, dir := range directories {
		_, err := checkNativeInterpreter(filepath.Join(dir, args[0]), blocked)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("script interpreter on PATH: %w", err)
		}
		return nil
	}
	return errors.New("script interpreter not found on verified PATH")
}

func checkNativeInterpreter(path string, blocked []string) (string, error) {
	file, err := checkExecutable(path, blocked)
	if err != nil {
		return "", err
	}
	if len(file.shebang) != 0 || isShellName(file.path) {
		return "", errors.New("script requires a native non-shell interpreter")
	}
	return file.path, nil
}

func isShellName(path string) bool {
	name := strings.ToLower(filepath.Base(path))
	if strings.HasSuffix(name, "sh") {
		return true
	}
	switch name {
	case "nu", "nushell", "ion", "oil", "elvish", "xonsh", "murex":
		return true
	default:
		return false
	}
}

func forbiddenProgramPath(path string, blocked []string) error {
	if insideAny(blocked, path) {
		return errors.New("program location is in the workspace, authentication, desktop or temporary directories")
	}
	return pathsecurity.CheckOutsideGit(path)
}

func contains(root, target string) bool {
	// EvalSymlinks does not normalize the case on macOS. Block alternative
	// spellings on the usual case-insensitive volumes as well.
	if pathsecurity.Contains(root, target) ||
		(runtime.GOOS == "darwin" && pathsecurity.Contains(strings.ToLower(root), strings.ToLower(target))) {
		return true
	}
	rootInfo, err := os.Stat(root)
	if err != nil || !rootInfo.IsDir() {
		return false
	}
	for current := filepath.Clean(target); ; current = filepath.Dir(current) {
		if info, err := os.Stat(current); err == nil && info.IsDir() && os.SameFile(rootInfo, info) {
			return true
		}
		if filepath.Dir(current) == current {
			return false
		}
	}
}
