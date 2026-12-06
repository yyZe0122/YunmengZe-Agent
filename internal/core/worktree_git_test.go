package core

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestWorktreeNeverRollsBackUnconfirmedGitWriters(t *testing.T) {
	config, repo := t.TempDir(), t.TempDir()
	worktreeFixtureRepo(t, repo, map[string]string{"fixture.txt": "base"})
	provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, input string, last providerapi.Message) {
		if input == "root" && last.Role == providerapi.RoleUser {
			writeSelectionReply(w, "", worktreeTask("partial", `{"prompt":"no dispatch","worktree":true}`))
			return
		}
		writeSelectionReply(w, "done")
	})
	writeTaskTreeConfig(t, config, provider.URL, schedulerChat(1, 3, 8, 32))
	log := worktreeFixtureLog(t, config)
	marker := filepath.Join(config, "started-checkout")
	var rollback atomic.Bool
	c, _ := startWorktreeFixtureCore(t, config, log, worktreeTestHooks{
		systemDirectories: worktreeTestDirectories,
		command: func(cmd *exec.Cmd) {
			if slices.Contains(cmd.Args, "worktree") && slices.Contains(cmd.Args, "add") {
				cmd.Args = append([]string{os.Args[0], "-test.run=^TestWorktreeGitFixtureProcess$", "--",
					"partial-worktree-fixture", "cancel", marker, "", cmd.Path}, cmd.Args[1:]...)
				cmd.Path = os.Args[0]
			}
		},
		beforeRollback: func() { rollback.Store(true) },
	})
	run := worktreeStart(t, c, repo, "root", nil)
	path := waitWorktreeMarker(t, marker)
	admissions, _ := worktreeRows(t, log, run.TreeID)
	if len(admissions) != 1 {
		t.Fatalf("checkout admissions: %+v", admissions)
	}
	call := activeWorktreeCall(t, c, run, admissions[0].TaskID)
	// Deliver a deadline after its entire cleanup window has elapsed. Git
	// has already registered and written the checkout and is still running.
	c.mu.Lock()
	c.cancelCallLocked(call, cancelDeadline, driver.Cancellation{
		At: time.Now().Add(-closeGrace - time.Second), Cause: context.DeadlineExceeded,
	})
	c.mu.Unlock()
	takeWorktreeNotice(t, call.done)
	if rollback.Load() {
		t.Fatal("rollback started without in-budget process tree evidence")
	}
	for _, preserved := range []string{
		filepath.Join(path, "partial-checkout.txt"),
		filepath.Join(repo, ".git", "worktrees", admissions[0].Worktree.Key),
	} {
		if _, err := os.Stat(preserved); err != nil {
			t.Fatalf("unconfirmed checkout state %s: %v", preserved, err)
		}
	}
	call.run.tree.mu.Lock()
	problem := call.run.tree.problem
	call.run.tree.mu.Unlock()
	if !errors.Is(problem, driver.WorktreeUnresolved) || !errors.Is(problem, errGitWritersUnconfirmed) || !errors.Is(problem, context.DeadlineExceeded) {
		t.Fatalf("tree problem = %v", problem)
	}
}
