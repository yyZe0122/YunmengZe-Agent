package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

var errGitWritersUnconfirmed = errors.New("Git process tree exit was not confirmed")

type gitCheckout struct {
	repoID, gitDir, commonDir, commonID, registrationID string
}

func (c *Core) worktreeGit(ctx context.Context, dir string, input []byte, args ...string) ([]byte, error) {
	return c.runWorktreeGit(ctx, nil, dir, input, args...)
}

func (c *Core) runWorktreeGit(ctx context.Context, checkout *scheduledCall, dir string, input []byte, args ...string) (_ []byte, err error) {
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	cmd := exec.Command("git", append([]string{
		"--no-pager", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.attributesFile=" + os.DevNull,
		"-c", "core.fsmonitor=false", "-c", "core.longpaths=true", "-c", "submodule.recurse=false",
		"-c", "maintenance.auto=false", "-c", "gc.auto=0", "-c", "protocol.allow=never",
	}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{
		"LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1",
		"GIT_ALLOW_PROTOCOL=", "GIT_OPTIONAL_LOCKS=0", "GIT_CEILING_DIRECTORIES=" + filepath.Dir(dir),
	}
	if runtime.GOOS == "windows" {
		cmd.Env = append(cmd.Env, "SystemRoot="+os.Getenv("SystemRoot"))
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	if c.worktreeTests.command != nil {
		c.worktreeTests.command(cmd)
	}
	var owner context.Context = c.cutoff
	if checkout != nil {
		owner = checkout.cleanup
	}
	var cutoff time.Time
	cleanup := sync.OnceValues(func() (context.Context, context.CancelFunc) {
		cutoff = time.Now().Add(closeGrace)
		work := proctree.WithTeardownContextSource(ctx, func() context.Context { return owner })
		return proctree.TeardownContext(work, cutoff)
	})
	p, err := proctree.StartTrackedWithCleanup(cmd, func() context.Context {
		limit, _ := cleanup()
		return limit
	})
	if err != nil {
		return nil, err
	}
	defer p.Release()
	terminateProbe := sync.OnceValue(func() proctree.Termination { return terminateCanceledGit(ctx, p) })
	if checkout == nil {
		// A probe may be in a running call. Take its live cutoff when that
		// call is canceled, including during confirmation of a natural exit.
		stopOnCancel := context.AfterFunc(ctx, func() { terminateProbe() })
		defer stopOnCancel()
	}
	select {
	case <-p.Done():
	case <-ctx.Done():
	}
	waitCtx, cancel := cleanup()
	defer cancel()
	if checkout != nil {
		// A failed checkout and its rollback share the first cleanup cutoff.
		// Successful preparation leaves the running call's budget untouched.
		defer func() {
			if err != nil {
				c.mu.Lock()
				checkout.cleanup.tightenLocked(cutoff)
				c.mu.Unlock()
			}
		}()
	}
	var termination proctree.Termination
	if checkout == nil && ctx.Err() != nil {
		termination = terminateProbe()
	} else {
		termination = p.TerminateContext(waitCtx)
	}
	if termination.Scope != proctree.Tree {
		return nil, errors.Join(errGitWritersUnconfirmed, context.Cause(ctx), termination.Err)
	}
	if checkout == nil {
		// With the tree confirmed, a canceled probe has no remaining writes
		// to settle. Only a checkout must obtain the Git exit status here.
		wait, stop := context.WithCancel(waitCtx)
		defer stop()
		stopOnCancel := context.AfterFunc(ctx, stop)
		defer stopOnCancel()
		waitCtx = wait
	}
	state, waitErr := p.WaitContext(waitCtx)
	if cause := context.Cause(ctx); checkout == nil && cause != nil {
		return nil, cause
	}
	if state == nil || errors.Is(waitErr, exec.ErrWaitDelay) {
		return nil, errors.Join(errGitWritersUnconfirmed, context.Cause(ctx), termination.Err, waitErr)
	}
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	if waitErr != nil {
		detail := strings.TrimSpace(stderr.String())
		return nil, fmt.Errorf("git: %w: %s", waitErr, detail[:min(len(detail), 512)])
	}
	return stdout.Bytes(), nil
}

func terminateCanceledGit(work context.Context, p *proctree.Process) proctree.Termination {
	cleanup, cancel := proctree.TeardownContext(work, proctree.TeardownDeadline(work))
	defer cancel()
	return p.TerminateContext(cleanup)
}

func (c *Core) inspectGitCheckout(ctx context.Context, root string) (gitCheckout, error) {
	var checkout gitCheckout
	real, info, id, err := gitDirectory(root)
	if err != nil {
		return checkout, err
	}
	entry := filepath.Join(real, ".git")
	gitInfo, err := os.Lstat(entry)
	if err != nil {
		return checkout, fmt.Errorf("the workspace itself must contain a .git entry: %w", err)
	}
	var registration string
	switch {
	case gitInfo.IsDir():
		if _, _, err := directGitDirectory(entry); err != nil {
			return checkout, err
		}
	case gitInfo.Mode().IsRegular():
		registration, err = readGitPath(entry, "gitdir: ")
		if err != nil {
			return checkout, err
		}
		if err := checkGitBacklink(registration, entry); err != nil {
			return checkout, err
		}
	default:
		return checkout, errors.New("the workspace .git entry is not a directory or a linked checkout")
	}
	raw, err := c.worktreeGit(ctx, real, nil, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir", "--absolute-git-dir")
	if err != nil {
		return checkout, err
	}
	names := strings.Split(gitLine(raw), "\n")
	if len(names) != 3 {
		return checkout, errors.New("invalid Git repository paths")
	}
	for i := range names {
		names[i] = filepath.Clean(strings.TrimSuffix(names[i], "\r"))
		if !filepath.IsAbs(names[i]) {
			return checkout, errors.New("Git returned a nonabsolute repository path")
		}
	}
	if !workspaceMatches(names[0], info, id) {
		return checkout, errors.New("Git top level does not match the workspace")
	}
	common, commonInfo, commonID, err := gitDirectory(names[1])
	if err != nil {
		return checkout, err
	}
	checkout = gitCheckout{repoID: id, gitDir: common, commonDir: common, commonID: commonID}
	if registration == "" {
		if !workspaceMatches(entry, commonInfo, commonID) || !workspaceMatches(names[2], commonInfo, commonID) {
			return checkout, errors.New("the workspace .git directory does not own this repository")
		}
		return checkout, nil
	}
	admin, adminInfo, adminID, err := gitDirectory(registration)
	if err != nil {
		return checkout, err
	}
	worktrees := filepath.Join(common, "worktrees")
	rel, err := filepath.Rel(worktrees, admin)
	if err != nil || rel == "." || rel == ".." || filepath.Base(rel) != rel ||
		!workspaceMatches(names[2], adminInfo, adminID) {
		return checkout, errors.New("linked checkout is outside its common Git registration directory")
	}
	backCommon, err := readGitPath(filepath.Join(admin, "commondir"), "")
	if err != nil || !workspaceMatches(backCommon, commonInfo, commonID) {
		return checkout, errors.Join(errors.New("linked checkout common directory does not match its registration"), err)
	}
	checkout.gitDir, checkout.registrationID = admin, adminID
	return checkout, nil
}

func (c *Core) gitHead(ctx context.Context, root string) (string, error) {
	raw, err := c.worktreeGit(ctx, root, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	oid := gitLine(raw)
	if !objectIDPattern.MatchString(oid) {
		return "", errors.New("Git HEAD did not resolve to a full commit ID")
	}
	return oid, nil
}

// Inspect the pinned tree's effective attributes before checkout. A named
// filter belongs to an external program, which the host must never start.
func (c *Core) checkCheckoutFilters(ctx context.Context, repo, base string) error {
	files, err := c.worktreeGit(ctx, repo, nil, "ls-tree", "-r", "-z", "--name-only", base)
	if err != nil || len(files) == 0 {
		return err
	}
	raw, err := c.worktreeGit(ctx, repo, files, "check-attr", "--source="+base, "-z", "--stdin", "filter")
	if err != nil {
		return err
	}
	fields := bytes.Split(raw, []byte{0})
	if len(fields) != 3*bytes.Count(files, []byte{0})+1 || len(fields[len(fields)-1]) != 0 {
		return errors.New("Git returned invalid checkout attributes")
	}
	for i := 2; i < len(fields); i += 3 {
		switch string(fields[i]) {
		case "unspecified", "set", "unset":
			// Git prints the same text for these states and for a filter
			// with that literal name. The add command disables those names.
		default:
			return errors.New("the pinned checkout requires an external Git filter")
		}
	}
	return nil
}

func gitLine(raw []byte) string {
	return strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
}

func readGitFile(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("expected a regular Git registration file")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 1<<16))
	if err != nil {
		return "", err
	}
	line := gitLine(raw)
	if line == "" || strings.ContainsAny(line, "\x00\n\r") {
		return "", errors.New("invalid Git registration file")
	}
	return line, nil
}

func readGitPath(file, prefix string) (string, error) {
	line, err := readGitFile(file)
	if err != nil {
		return "", err
	}
	name, ok := strings.CutPrefix(line, prefix)
	if !ok || name == "" {
		return "", errors.New("invalid Git registration path")
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(filepath.Dir(file), name)
	}
	return filepath.Clean(name), nil
}

func checkGitBacklink(admin, entry string) error {
	back, err := readGitPath(filepath.Join(admin, "gitdir"), "")
	if err != nil {
		return fmt.Errorf("linked checkout has no valid Git backlink: %w", err)
	}
	info, err := os.Lstat(entry)
	if err != nil {
		return err
	}
	actual, err := os.Lstat(back)
	if err != nil || !actual.Mode().IsRegular() || !os.SameFile(actual, info) {
		return errors.Join(errors.New("Git backlink does not name this checkout's .git file"), err)
	}
	real, err := pathsecurity.RealPath(back)
	if err != nil || !sameWorktreePath(real, entry) {
		return errors.Join(errors.New("Git backlink redirects to a different .git entry"), err)
	}
	return nil
}

func gitDirectory(path string) (string, os.FileInfo, string, error) {
	real, err := pathsecurity.RealPath(path)
	if err != nil {
		return "", nil, "", err
	}
	info, id, err := directoryInfo(real)
	if err != nil {
		return "", nil, "", err
	}
	if !workspaceMatches(path, info, id) {
		return "", nil, "", workspaceChanged(path)
	}
	return real, info, id, nil
}

func directGitDirectory(path string) (os.FileInfo, string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, "", err
	}
	if !info.IsDir() {
		return nil, "", fmt.Errorf("%q is not a direct directory", path)
	}
	real, opened, id, err := gitDirectory(path)
	if err != nil {
		return nil, "", err
	}
	if !os.SameFile(info, opened) || !sameWorktreePath(real, path) {
		return nil, "", fmt.Errorf("directory %q is redirected", path)
	}
	return opened, id, nil
}

func sameWorktreePath(a, b string) bool {
	rel, err := filepath.Rel(b, a)
	return err == nil && rel == "."
}
