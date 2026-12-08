package agentenv

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
)

var errKimiGitRoot = errors.New("cannot verify the Git root from its .git entry")

func (p directoryPolicy) kimiProjectRoots(workspace string) (root, main string, err error) {
	for dir := workspace; ; dir = filepath.Dir(dir) {
		marker := filepath.Join(dir, ".git")
		info, err := os.Lstat(marker)
		switch {
		case err == nil && info.IsDir():
			if p.checkDirectory(marker, false) != nil {
				return "", "", errKimiGitRoot
			}
			return dir, "", nil
		case err == nil:
			main, err := p.kimiMainCheckout(marker)
			return dir, main, err
		case !errors.Is(err, os.ErrNotExist):
			return "", "", errKimiGitRoot
		}
		if filepath.Dir(dir) == dir {
			return workspace, "", nil
		}
	}
}

func (p directoryPolicy) kimiMainCheckout(marker string) (string, error) {
	admin, common, err := p.kimiGitRegistration(marker)
	if err != nil {
		return "", err
	}
	if isKimiLinkedWorktree(admin, common) {
		return filepath.Dir(common), nil
	}
	if p.kimiSubmoduleLayout(filepath.Dir(marker), admin, common) {
		return "", nil
	}
	return "", errKimiGitRoot
}

func (p directoryPolicy) kimiGitRegistration(marker string) (string, string, error) {
	admin, err := readKimiGitPath(marker, "gitdir: ")
	if err != nil || p.checkDirectory(admin, false) != nil || !hasKimiGitHead(admin) {
		return "", "", errKimiGitRoot
	}
	common, err := readKimiGitPath(filepath.Join(admin, "commondir"), "")
	objectRoot := admin
	switch {
	case err == nil:
		if p.checkDirectory(common, false) != nil || !hasKimiGitHead(common) {
			return "", "", errKimiGitRoot
		}
		back, err := readKimiGitPath(filepath.Join(admin, "gitdir"), "")
		if err != nil || !sameKimiGitPath(back, marker) {
			return "", "", errKimiGitRoot
		}
		objectRoot = common
	case !errors.Is(err, os.ErrNotExist):
		return "", "", errKimiGitRoot
	}
	if p.checkDirectory(filepath.Join(objectRoot, "objects"), false) != nil {
		return "", "", errKimiGitRoot
	}
	return admin, common, nil
}

func isKimiLinkedWorktree(admin, common string) bool {
	// Git registers a linked checkout under <main>/.git/worktrees/<name>.
	return common != "" && sameKimiGitPath(common, filepath.Join(filepath.Dir(common), ".git")) &&
		sameKimiGitPath(filepath.Dir(admin), filepath.Join(common, "worktrees"))
}

func (p directoryPolicy) kimiSubmoduleLayout(checkout, admin, common string) bool {
	// Module names can themselves be paths, including nested modules.
	moduleParent := filepath.Dir(admin)
	for dir := filepath.Dir(checkout); dir != checkout; dir = filepath.Dir(dir) {
		marker := filepath.Join(dir, ".git")
		if common == "" && pathsecurity.Contains(filepath.Join(marker, "modules"), moduleParent) &&
			p.checkDirectory(marker, false) == nil {
			return true
		}
		superAdmin, superCommon, err := p.kimiGitRegistration(marker)
		if err == nil && isKimiLinkedWorktree(superAdmin, superCommon) &&
			pathsecurity.Contains(filepath.Join(superAdmin, "modules"), moduleParent) &&
			(common == "" || pathsecurity.Contains(filepath.Join(superCommon, "modules"), filepath.Dir(common))) {
			return true
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	return false
}

func hasKimiGitHead(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, "HEAD"))
	return err == nil && info.Mode().IsRegular()
}

func readKimiGitPath(file, prefix string) (string, error) {
	info, err := os.Lstat(file)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 128<<10 {
		return "", errKimiGitRoot
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", errKimiGitRoot
	}
	line := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	names, ok := strings.CutPrefix(line, prefix)
	if !ok || strings.TrimSpace(names) == "" || strings.ContainsAny(names, "\x00\r\n") {
		return "", errKimiGitRoot
	}
	path := filepath.FromSlash(names)
	if !filepath.IsAbs(path) {
		if filepath.VolumeName(path) != "" || os.IsPathSeparator(path[0]) {
			return "", errKimiGitRoot
		}
		// Resolve before cleaning to detect redirects in relative components.
		path = filepath.Dir(file) + string(filepath.Separator) + path
	}
	real, err := pathsecurity.RealPath(path)
	if err != nil || !sameKimiGitPath(real, path) {
		return "", errKimiGitRoot
	}
	return real, nil
}

func sameKimiGitPath(a, b string) bool {
	rel, err := filepath.Rel(a, b)
	return err == nil && rel == "."
}
