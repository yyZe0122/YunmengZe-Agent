package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

const (
	errWorktreeRoot       = localipc.CommandError("worktree_invalid_root")
	errWorktreeRepository = localipc.CommandError("worktree_invalid_repository")
	errWorktreeBase       = localipc.CommandError("worktree_invalid_base")
	errWorktreeCheckout   = localipc.CommandError("worktree_checkout_failed")
	errWorktreeLost       = localipc.CommandError("worktree_unavailable")
)

type worktreeTestHooks struct {
	systemDirectories func() []string
	command           func(*exec.Cmd)
	allocated         func(worktreeAllocationRecord)
	beforeRollback    func()
}

type worktreeProblem struct {
	key, status string
	cause       error
}

func (e worktreeProblem) CommandDetail() string { return "worktree " + e.key + ": " + e.status }
func (e worktreeProblem) Error() string         { return e.CommandDetail() + ": " + e.cause.Error() }
func (e worktreeProblem) Unwrap() error         { return e.cause }

func (c *Core) pinWorktree(ctx context.Context, r *turn, id string) (worktreeBinding, error) {
	b := worktreeBinding{Key: worktreeKey(r.tree.id, id), RepoRoot: r.workspace, RepoID: r.workspaceID}
	nested, err := c.inManagedWorktree(r.workspace)
	if err != nil {
		return b, commandError(errWorktreeRoot, err)
	}
	if nested {
		return b, selectionFailure(driver.WorktreeNested)
	}
	if _, err := c.worktreeRoot(); err != nil {
		return b, commandError(errWorktreeRoot, err)
	}
	repo, err := c.inspectGitCheckout(ctx, r.workspace)
	if err != nil {
		return b, commandError(errWorktreeRepository, err)
	}
	if repo.repoID != r.workspaceID {
		return b, commandError(errWorktreeRepository, workspaceChanged(r.workspace))
	}
	b.CommonDir, b.CommonID = repo.commonDir, repo.commonID
	dir, err := pathsecurity.RealPath(r.workspace)
	if err != nil {
		return b, commandError(errWorktreeRepository, err)
	}
	b.BaseCommit, err = c.gitHead(ctx, dir)
	if err != nil {
		return b, commandError(errWorktreeBase, fmt.Errorf("HEAD^{commit}: %w", err))
	}
	return b, nil
}

func (c *Core) verifyRetainedWorktree(ctx context.Context, n taskNode) (string, error) {
	b, saved := n.worktree, n.retained
	root, err := c.worktreeRoot()
	if err != nil {
		return "", commandError(errWorktreeRoot, err)
	}
	path := filepath.Join(root, b.Key)
	fail := func(err error) (string, error) {
		return "", commandError(errWorktreeLost, fmt.Errorf("%s: %w", b.Key, err))
	}
	if saved.AdmissionSeq == 0 {
		return fail(errors.New("allocation was never confirmed"))
	}
	oid, err := c.checkWorktreeCheckout(ctx, b, path, saved.DirectoryID, saved.RegistrationID)
	if err != nil {
		return fail(err)
	}
	if oid != b.BaseCommit {
		if _, err := c.worktreeGit(ctx, path, nil, "merge-base", "--is-ancestor", b.BaseCommit, oid); err != nil {
			return fail(fmt.Errorf("HEAD is outside the fixed base commit's history: %w", err))
		}
	}
	return path, nil
}

func (c *Core) checkWorktreeCheckout(ctx context.Context, b worktreeBinding, path, id, adminID string) (string, error) {
	_, actualID, err := directGitDirectory(path)
	if err != nil || actualID != id {
		return "", errors.Join(errors.New("checkout directory identity changed"), err)
	}
	entry := filepath.Join(path, ".git")
	admin := filepath.Join(b.CommonDir, "worktrees", b.Key)
	forward, err := readGitPath(entry, "gitdir: ")
	if err != nil {
		return "", err
	}
	_, commonID, err := directGitDirectory(b.CommonDir)
	if err != nil || commonID != b.CommonID {
		return "", errors.Join(errors.New("common Git directory identity changed"), err)
	}
	info, registrationID, err := directGitDirectory(admin)
	if err != nil || registrationID != adminID || !workspaceMatches(forward, info, adminID) {
		return "", errors.Join(errors.New("checkout registration identity changed"), err)
	}
	repo, err := c.inspectGitCheckout(ctx, path)
	if err != nil {
		return "", err
	}
	if repo.repoID != id || repo.commonID != b.CommonID || !sameWorktreePath(repo.commonDir, b.CommonDir) ||
		repo.registrationID != adminID || !sameWorktreePath(repo.gitDir, admin) {
		return "", errors.New("checkout no longer matches the fixed Git repository and registration")
	}
	_, err = c.worktreeGit(ctx, path, nil, "symbolic-ref", "-q", "HEAD")
	if err == nil {
		return "", errors.New("worktree HEAD must remain detached")
	}
	var status *exec.ExitError
	if errors.Is(err, errGitWritersUnconfirmed) || !errors.As(err, &status) || status.ExitCode() != 1 {
		return "", fmt.Errorf("check detached Git HEAD: %w", err)
	}
	return c.gitHead(ctx, path)
}

func (c *Core) worktreeCleanup(call *scheduledCall) context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	if call.cleanup.deadline.IsZero() {
		call.cleanup.tightenLocked(time.Now().Add(closeGrace))
	}
	return call.cleanup
}

func (c *Core) confirmWorktree(call *scheduledCall, event session.TreeEvent) (session.TreeEvent, error) {
	cutoff := time.Now().Add(closeGrace)
	ctx, cancel := context.WithDeadline(call.cleanup, cutoff)
	defer cancel()
	confirmed, err := c.confirmTreeEvent(ctx, call.run.tree, event)
	if err != nil {
		c.mu.Lock()
		call.cleanup.tightenLocked(cutoff)
		trigger := call.cleanup.deadline.Add(-closeGrace)
		c.mu.Unlock()
		err = driver.Cancellation{At: trigger, Cause: err}
	}
	return confirmed, err
}

func (c *Core) bindTaskWorkspace(call *scheduledCall, admitted *AdmittedNode) error {
	t := call.run.tree
	t.mu.Lock()
	node := t.state.nodes[admitted.TaskID]
	owner := t.state.nodes[node.worktreeOwner]
	t.mu.Unlock()
	if node.worktreeOwner == "" {
		admitted.Workspace = call.run.workspace
		return nil
	}
	ctx := proctree.WithTeardownContextSource(call.ctx, func() context.Context { return c.worktreeCleanup(call) })
	var path string
	var err error
	if owner.retained.AdmissionSeq != 0 {
		path, err = c.verifyRetainedWorktree(ctx, owner)
	} else {
		path, err = c.allocateWorktree(ctx, call, owner.worktree)
	}
	if err == nil {
		admitted.Workspace, admitted.WorktreeKey, admitted.BaseCommit = path, owner.worktree.Key, owner.worktree.BaseCommit
	}
	return err
}

func (c *Core) allocateWorktree(ctx context.Context, call *scheduledCall, b worktreeBinding) (string, error) {
	root, err := c.worktreeRoot()
	if err != nil {
		return "", commandError(errWorktreeRoot, err)
	}
	fail := func(err error) (string, error) {
		err = fmt.Errorf("%s: %w", b.Key, err)
		if errors.Is(err, errStorage) {
			return "", err
		}
		return "", commandError(errWorktreeCheckout, err)
	}
	repo, err := c.inspectGitCheckout(ctx, b.RepoRoot)
	if err != nil {
		return fail(err)
	}
	if repo.repoID != b.RepoID || repo.commonID != b.CommonID || !sameWorktreePath(repo.commonDir, b.CommonDir) {
		return fail(errors.New("source checkout or common Git directory changed after admission"))
	}
	source, err := pathsecurity.RealPath(b.RepoRoot)
	if err != nil {
		return fail(err)
	}
	if err := c.checkCheckoutFilters(ctx, source, b.BaseCommit); err != nil {
		return fail(err)
	}
	adminRoot := filepath.Join(b.CommonDir, "worktrees")
	if _, _, err := directGitDirectory(adminRoot); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fail(err)
	}
	admin := filepath.Join(adminRoot, b.Key)
	if exists, err := existingEntry(admin); err != nil || exists {
		return fail(errors.Join(errors.New("Git worktree registration already exists or cannot be inspected"), err))
	}
	if !c.canExecute(call) {
		return fail(errors.Join(context.Canceled, context.Cause(call.ctx)))
	}
	_, currentRepo, repoErr := directoryInfo(source)
	_, currentCommon, commonErr := directGitDirectory(b.CommonDir)
	if repoErr != nil || commonErr != nil || currentRepo != b.RepoID || currentCommon != b.CommonID {
		return fail(errors.Join(errors.New("fixed repository directory changed before checkout"), repoErr, commonErr))
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return fail(err)
	}
	rootInfo, rootID, err := directGitDirectory(root)
	if err != nil {
		return fail(err)
	}
	path := filepath.Join(root, b.Key)
	// Reserve the exact path exclusively, even if an existing directory
	// would have been empty and accepted by Git.
	if err := os.Mkdir(path, 0700); err != nil {
		return fail(err)
	}
	_, id, err := directGitDirectory(path)
	if err != nil {
		return "", c.sealWorktree(call, b.Key, errors.Join(errors.New("new checkout directory identity is unconfirmed"), err))
	}

	args := []string{"--git-dir=" + repo.gitDir, "--work-tree=" + source}
	for _, name := range []string{"set", "unset", "unspecified"} {
		args = append(args, "-c", "filter."+name+".smudge=", "-c", "filter."+name+".process=", "-c", "filter."+name+".required=true")
	}
	args = append(args, "worktree", "add", "--detach", path, b.BaseCommit)
	_, err = c.runWorktreeGit(ctx, call, source, nil, args...)
	if errors.Is(err, errGitWritersUnconfirmed) {
		return "", c.sealWorktree(call, b.Key, err)
	}
	if err == nil && ctx.Err() == nil {
		var registrationID, oid string
		_, registrationID, err = directGitDirectory(admin)
		if err == nil {
			oid, err = c.checkWorktreeCheckout(ctx, b, path, id, registrationID)
		}
		if err == nil && oid != b.BaseCommit {
			err = errors.New("checkout does not match the pinned commit")
		}
		if err == nil {
			t := call.run.tree
			t.mu.Lock()
			if c.canExecute(call) && t.problem == nil {
				record := worktreeAllocationRecord{
					RunID: call.ref.RunID, TaskID: call.ref.TaskID, AdmissionSeq: call.ref.Seq,
					Key: b.Key, OID: oid, DirectoryID: id, RegistrationID: registrationID,
				}
				preserve, commitErr := c.commitTreeRecord(call.ctx, t, worktreeAllocated, record, func(event session.TreeEvent) (session.TreeEvent, error) {
					return c.confirmWorktree(call, event)
				})
				t.mu.Unlock()
				if commitErr == nil {
					if c.worktreeTests.allocated != nil {
						c.worktreeTests.allocated(record)
					}
					return path, nil
				}
				if preserve {
					return "", fmt.Errorf("%w: %s: checkout preserved, allocation could not be confirmed or published: %w", driver.WorktreeUnresolved, b.Key, commitErr)
				}
				err = commitErr
			} else {
				err = errors.Join(t.problem, context.Cause(ctx), context.Canceled)
				t.mu.Unlock()
			}
		}
	} else if err == nil {
		err = context.Cause(ctx)
	}
	if errors.Is(err, errGitWritersUnconfirmed) {
		return "", c.sealWorktree(call, b.Key, err)
	}
	cleanup := c.worktreeCleanup(call)
	if c.worktreeTests.beforeRollback != nil {
		c.worktreeTests.beforeRollback()
	}
	result := make(chan error, 1)
	go func() { result <- rollbackWorktree(cleanup, b, path, id, rootInfo, rootID) }()
	select {
	case cleanupErr := <-result:
		if cleanupErr != nil {
			return "", c.sealWorktree(call, b.Key, errors.Join(err, cleanupErr))
		}
	case <-cleanup.Done():
		return "", c.sealWorktree(call, b.Key, errors.Join(err, context.DeadlineExceeded))
	}
	return fail(err)
}

func (c *Core) sealWorktree(call *scheduledCall, key string, cause error) error {
	t := call.run.tree
	err := worktreeProblem{key: key, status: "checkout or Git registration cleanup unconfirmed", cause: errors.Join(driver.WorktreeUnresolved, cause)}
	cutoff, _ := c.worktreeCleanup(call).Deadline()
	signal := driver.Cancellation{At: cutoff.Add(-closeGrace), Cause: err}
	c.mu.Lock()
	c.cancelCallLocked(call.run.root, cancelFailure, signal)
	c.grantSlotsLocked()
	c.mu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	c.stopTree(t, signal)
	return err
}

func rollbackWorktree(ctx context.Context, b worktreeBinding, path, id string, rootInfo os.FileInfo, rootID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root := filepath.Dir(path)
	_, commonID, err := directGitDirectory(b.CommonDir)
	if err != nil || commonID != b.CommonID || !workspaceMatches(root, rootInfo, rootID) {
		return errors.Join(errors.New("checkout or common directory parent changed before rollback"), err)
	}
	target, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer target.Close()
	entry := filepath.Join(path, ".git")
	adminRoot := filepath.Join(b.CommonDir, "worktrees")
	admin := filepath.Join(adminRoot, b.Key)
	_, actualID, err := directGitDirectory(path)
	if !errors.Is(err, os.ErrNotExist) && (err != nil || actualID != id) {
		return errors.Join(errors.New("checkout directory changed before rollback"), err)
	}
	if forward, err := readGitPath(entry, "gitdir: "); !errors.Is(err, os.ErrNotExist) &&
		(err != nil || !sameWorktreePath(forward, admin)) {
		return errors.Join(errors.New("checkout points to a different registration during rollback"), err)
	}
	// Git may fail before its gitdir or worktree .git file is written. The
	// reserved host key and previously absent registration identify this entry.
	_, registrationID, err := directGitDirectory(admin)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var registrations *os.Root
	if registrationID != "" {
		back, err := readGitPath(filepath.Join(admin, "gitdir"), "")
		if !errors.Is(err, os.ErrNotExist) && (err != nil || !sameWorktreePath(back, entry)) {
			return errors.Join(errors.New("registration points to a different checkout during rollback"), err)
		}
		registrations, err = os.OpenRoot(adminRoot)
		if err != nil {
			return err
		}
		defer registrations.Close()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := target.RemoveAll(b.Key); err != nil {
		return err
	}
	if registrations != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, current, err := directGitDirectory(admin)
		if err != nil || current != registrationID {
			return errors.Join(errors.New("registration directory changed during rollback"), err)
		}
		return registrations.RemoveAll(b.Key)
	}
	return nil
}
