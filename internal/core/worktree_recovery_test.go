package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestWorktreeGitFixtureProcess(t *testing.T) {
	separator := slices.Index(os.Args, "--")
	if separator < 0 || len(os.Args) <= separator+1 {
		return
	}
	args := os.Args[separator+2:]
	switch os.Args[separator+1] {
	case "worktree-writer-fixture":
		file, err := os.OpenFile(args[0], os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		conn, err := net.Dial("tcp", args[1])
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := file.WriteString("\ndescendant wrote"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(args[2], []byte("writer ready"), 0600); err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, conn)
		return
	case "partial-worktree-fixture":
	default:
		return
	}
	mode, marker, writerAddress, git := args[0], args[1], args[2], args[3]
	gitArgs := slices.Clone(args[4:])
	detach := slices.Index(gitArgs, "--detach")
	path := gitArgs[detach+1]
	gitArgs = slices.Insert(gitArgs, detach+1, "--no-checkout")
	cmd := exec.Command(git, gitArgs...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	partial := filepath.Join(path, "partial-checkout.txt")
	if err := os.WriteFile(partial, []byte("fixture checkout in progress"), 0600); err != nil {
		t.Fatal(err)
	}
	if mode == "fail with writer" {
		writerMarker := marker + ".writer"
		writer := exec.Command(os.Args[0], "-test.run=^TestWorktreeGitFixtureProcess$", "--",
			"worktree-writer-fixture", partial, writerAddress, writerMarker)
		if err := writer.Start(); err != nil {
			t.Fatal(err)
		}
		waitWorktreeMarker(t, writerMarker)
	}
	if err := os.WriteFile(marker, []byte(path), 0600); err != nil {
		t.Fatal(err)
	}
	if mode == "cancel" {
		time.Sleep(30 * time.Second)
	}
	fmt.Fprintln(os.Stderr, "fixture checkout failed after registration")
	os.Exit(19)
}

func waitWorktreeMarker(t *testing.T, marker string) string {
	t.Helper()
	end := time.Now().Add(10 * time.Second)
	for time.Now().Before(end) {
		raw, err := os.ReadFile(marker)
		if err == nil && len(raw) != 0 {
			return string(raw)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("partial checkout marker %s was not created", marker)
	return ""
}

func takeWorktreeNotice[T any](t *testing.T, notices <-chan T) T {
	t.Helper()
	select {
	case notice := <-notices:
		return notice
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for worktree test boundary")
		var zero T
		return zero
	}
}

func requireWorktreeAbsent(t *testing.T, repo, path, key string) {
	t.Helper()
	for _, name := range []string{path, filepath.Join(repo, ".git", "worktrees", key)} {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("rollback left %s: %v", name, err)
		}
	}
}

func cancelWorktreeCall(t *testing.T, c *Core, call *scheduledCall) time.Time {
	t.Helper()
	if err := c.CancelSubtree(call.ref); err != nil {
		t.Fatal(err)
	}
	deadline, ok := call.cleanup.Deadline()
	var signal driver.Cancellation
	if !ok || !errors.As(context.Cause(call.ctx), &signal) || !deadline.Equal(signal.At.Add(closeGrace)) {
		t.Fatalf("worktree cleanup cutoff %v differs from its cancellation: %v", deadline, context.Cause(call.ctx))
	}
	return deadline
}

func TestWorktreeTargetedRollbackAfterCheckoutFailureOrCancellation(t *testing.T) {
	for _, mode := range []string{"fail", "cancel", "fail with writer"} {
		t.Run(mode, func(t *testing.T) {
			config, repo, elsewhere := t.TempDir(), t.TempDir(), t.TempDir()
			base := worktreeFixtureRepo(t, repo, map[string]string{"fixture.txt": "base"})
			normal, stale := filepath.Join(elsewhere, "normal"), filepath.Join(elsewhere, "stale")
			for _, dir := range []string{normal, stale} {
				worktreeFixtureGit(t, repo, "worktree", "add", "--detach", dir, base)
			}
			if err := os.Rename(stale, filepath.Join(elsewhere, "missing")); err != nil {
				t.Fatal(err)
			}
			before := worktreeFixtureGit(t, repo, "worktree", "list", "--porcelain")
			var dispatched atomic.Int32
			provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, input string, last providerapi.Message) {
				if input == "root" && last.Role == providerapi.RoleUser {
					writeSelectionReply(w, "", worktreeTask("partial", `{"prompt":"never dispatch","worktree":true}`))
					return
				}
				if input == "never dispatch" {
					dispatched.Add(1)
				}
				writeSelectionReply(w, "done")
			})
			writeTaskTreeConfig(t, config, provider.URL, schedulerChat(1, 3, 8, 32))
			log := worktreeFixtureLog(t, config)
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(config, "partial-checkout-marker")
			var writerListener *net.TCPListener
			var writerAddress string
			if mode == "fail with writer" {
				writerListener, err = net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					t.Fatal(err)
				}
				defer writerListener.Close()
				writerAddress = writerListener.Addr().String()
				if err := writerListener.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			var writerConn atomic.Pointer[net.TCPConn]
			var writerClosedBeforeRollback atomic.Bool
			hooks := worktreeTestHooks{systemDirectories: worktreeTestDirectories, command: func(cmd *exec.Cmd) {
				if slices.Contains(cmd.Args, "worktree") && slices.Contains(cmd.Args, "add") {
					cmd.Args = append([]string{exe, "-test.run=^TestWorktreeGitFixtureProcess$", "--",
						"partial-worktree-fixture", mode, marker, writerAddress, cmd.Path}, cmd.Args[1:]...)
					cmd.Path = exe
				}
			}, beforeRollback: func() {
				if conn := writerConn.Load(); conn != nil {
					_ = conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
					var b [1]byte
					if _, err := conn.Read(b[:]); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
						writerClosedBeforeRollback.Store(true)
					}
				}
			}}
			c, l := startWorktreeFixtureCore(t, config, log, hooks)
			run := worktreeStart(t, c, repo, "root", nil)
			if writerListener != nil {
				conn, err := writerListener.AcceptTCP()
				if err != nil {
					t.Fatal(err)
				}
				writerConn.Store(conn)
				defer conn.Close()
			}
			path := waitWorktreeMarker(t, marker)
			admissions, _ := worktreeRows(t, log, run.TreeID)
			if len(admissions) != 1 {
				t.Fatalf("partial allocation admission: %+v", admissions)
			}
			key, id := admissions[0].Worktree.Key, admissions[0].TaskID
			if mode == "cancel" {
				call := activeWorktreeCall(t, c, run, id)
				deadline := cancelWorktreeCall(t, c, call)
				takeWorktreeNotice(t, call.done)
				if time.Now().After(deadline) {
					t.Fatal("checkout cancellation exceeded the first cleanup cutoff")
				}
			}
			awaitTurn(t, l, run, completed)
			_, allocations := worktreeRows(t, log, run.TreeID)
			store := nativeV2Store(t, config)
			result := worktreeResults(t, store, run.TreeID)["partial"]
			if len(allocations) != 0 || dispatched.Load() != 0 || !strings.Contains(result, string(errWorktreeCheckout)) {
				t.Fatalf("partial checkout outcome = %v, dispatches %d, parent result %s", allocations, dispatched.Load(), result)
			}
			if writerConn.Load() != nil {
				if !strings.Contains(result, "exit status 19") {
					t.Fatalf("fixture root failure was not observed: %s", result)
				}
				if !writerClosedBeforeRollback.Load() {
					t.Fatal("descendant writer was still alive when rollback started")
				}
			}
			if _, err := store.Get(t.Context(), id); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("failed checkout created a Native child session: %v", err)
			}
			requireWorktreeAbsent(t, repo, path, key)
			if after := worktreeFixtureGit(t, repo, "worktree", "list", "--porcelain"); after != before {
				t.Fatalf("rollback touched sibling or stale registrations:\n%s\n%s", before, after)
			}
		})
	}
}

func TestWorktreeAllocationCommitBoundaryAndUnknownReceipt(t *testing.T) {
	for _, mode := range []string{"cancel before append", "cancel before confirmed unknown", "cancel after confirmation", "confirmed while running", "child fails after confirmation", "unresolved at cutoff"} {
		t.Run(mode, func(t *testing.T) {
			config, repo := t.TempDir(), t.TempDir()
			worktreeFixtureRepo(t, repo, map[string]string{"fixture.txt": "base"})
			started := make(chan struct{}, 1)
			finishChild := make(chan struct{})
			finish := sync.OnceFunc(func() { close(finishChild) })
			defer finish()
			var dispatched atomic.Int32
			provider := worktreeProvider(t, func(w http.ResponseWriter, r *http.Request, _ selectionWireRequest, input string, last providerapi.Message) {
				if input == "root" && last.Role == providerapi.RoleUser {
					writeSelectionReply(w, "", worktreeTask("allocate", `{"prompt":"child","worktree":true}`))
					return
				}
				if input == "child" {
					dispatched.Add(1)
					started <- struct{}{}
					if mode == "child fails after confirmation" {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					select {
					case <-finishChild:
					case <-r.Context().Done():
						return
					}
				}
				writeSelectionReply(w, "done")
			})
			writeTaskTreeConfig(t, config, provider.URL, schedulerChat(1, 3, 8, 32))
			log := worktreeFixtureLog(t, config)
			pending, confirmations := make(chan worktreeAllocationRecord, 1), make(chan time.Time, 1)
			held := make(chan struct{})
			release := sync.OnceFunc(func() { close(held) })
			defer release()
			wrapped := logHook{
				TreeLog: log,
				append: func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
					if typ != worktreeAllocated {
						return log.AppendEvent(ctx, id, seq, typ, raw)
					}
					var allocation worktreeAllocationRecord
					if err := json.Unmarshal(raw, &allocation); err != nil {
						return session.TreeEvent{}, err
					}
					if mode == "cancel before append" {
						pending <- allocation
						<-ctx.Done()
						return session.TreeEvent{}, ctx.Err()
					}
					row, err := log.AppendEvent(ctx, id, seq, typ, raw)
					pending <- allocation
					if err != nil || mode == "cancel after confirmation" || mode == "child fails after confirmation" {
						return row, err
					}
					<-held
					return row, session.ErrTreeCommitUnknown
				},
				confirm: func(ctx context.Context, id string, candidate session.TreeEvent) (session.TreeEvent, error) {
					if candidate.Type == worktreeAllocated {
						cutoff, _ := ctx.Deadline()
						select {
						case confirmations <- cutoff:
						default:
						}
						if mode == "unresolved at cutoff" {
							<-ctx.Done()
							return session.TreeEvent{}, ctx.Err()
						}
					}
					return log.ConfirmEvent(ctx, id, candidate)
				},
			}
			c, l := startWorktreeFixtureCore(t, config, wrapped, worktreeTestHooks{systemDirectories: worktreeTestDirectories})
			run := worktreeStart(t, c, repo, "root", nil)
			allocation := takeWorktreeNotice(t, pending)
			call := activeWorktreeCall(t, c, run, allocation.TaskID)
			if mode == "cancel after confirmation" {
				takeWorktreeNotice(t, started)
			}
			var cutoff time.Time
			if mode != "confirmed while running" && mode != "child fails after confirmation" {
				cutoff = cancelWorktreeCall(t, c, call)
			}
			release()
			if mode == "confirmed while running" {
				takeWorktreeNotice(t, started)
				if deadline, ok := call.cleanup.Deadline(); ok {
					t.Errorf("successful confirmation prematurely set a running child's cleanup deadline to %v", deadline)
				}
				finish()
			}
			if mode == "unresolved at cutoff" || mode == "cancel before confirmed unknown" {
				if got := takeWorktreeNotice(t, confirmations); !got.Equal(cutoff) {
					t.Errorf("confirmation cutoff = %v, original cancellation cutoff = %v", got, cutoff)
				}
			}
			takeWorktreeNotice(t, call.done)
			dir := worktreePath(config, allocation.Key)
			store := nativeV2Store(t, config)
			_, childErr := store.Get(t.Context(), allocation.TaskID)
			switch mode {
			case "unresolved at cutoff":
				state := c.tree(run.TreeID)
				state.mu.Lock()
				problem := state.problem
				published := state.state.nodes[allocation.TaskID].retained
				state.mu.Unlock()
				c.releaseTree(state)
				if !errors.Is(problem, errStorage) || !strings.Contains(problem.Error(), allocation.Key) || published.AdmissionSeq != 0 ||
					dispatched.Load() != 0 || !errors.Is(childErr, os.ErrNotExist) {
					t.Fatalf("unconfirmed outcome: %v, published %+v, dispatches %d, child %v", problem, published, dispatched.Load(), childErr)
				}
				var detail localipc.DetailedError
				if !errors.As(problem, &detail) || !strings.Contains(detail.CommandDetail(), allocation.Key) ||
					!strings.Contains(detail.CommandDetail(), "checkout preserved") {
					t.Errorf("unresolved checkout diagnostic = %v", problem)
				}
			case "cancel before append":
				awaitTurn(t, l, run, completed)
				requireWorktreeAbsent(t, repo, dir, allocation.Key)
			default:
				awaitTurn(t, l, run, completed)
				result := worktreeResultBody(t, worktreeResults(t, store, run.TreeID)["allocate"])
				if result["worktree_key"] != allocation.Key || result["base_commit"] != allocation.OID {
					t.Errorf("retained allocation receipt = %+v", result)
				}
				if mode == "child fails after confirmation" && result["error"] == "" {
					t.Errorf("parent missed child failure: %+v", result)
				}
			}
			if mode != "cancel before append" {
				if got := worktreeFixtureGit(t, dir, "rev-parse", "HEAD"); got != allocation.OID {
					t.Errorf("retained or unconfirmed checkout changed from %s to %s", allocation.OID, got)
				}
			}
			executed := mode == "cancel after confirmation" || mode == "confirmed while running" || mode == "child fails after confirmation"
			if !executed && (dispatched.Load() != 0 || !errors.Is(childErr, os.ErrNotExist)) {
				t.Errorf("Native ran before allocation was known: requests %d, child %v", dispatched.Load(), childErr)
			}
			if executed && (dispatched.Load() != 1 || childErr != nil) {
				t.Errorf("confirmed checkout did not reach Native: requests %d, child %v", dispatched.Load(), childErr)
			}
		})
	}
}

func TestWorktreeConfirmedBeforeNativeSessionCanResume(t *testing.T) {
	config, repo := t.TempDir(), t.TempDir()
	worktreeFixtureRepo(t, repo, map[string]string{"fixture.txt": "base"})
	var taskID atomic.Value
	var childRequests atomic.Int32
	server := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, input string, last providerapi.Message) {
		if last.Role == providerapi.RoleUser {
			switch input {
			case "first":
				writeSelectionReply(w, "", worktreeTask("allocate", `{"prompt":"never start","worktree":true}`))
				return
			case "retry", "lost":
				args := fmt.Sprintf(`{"prompt":"child","task_id":%q}`, taskID.Load().(string))
				writeSelectionReply(w, "", worktreeTask(input, args))
				return
			case "never start":
				t.Error("cancelled child reached Native inference")
			case "child":
				childRequests.Add(1)
				writeSelectionReply(w, "", worktreeTool("edit", "retained-edit",
					fmt.Sprintf(`{"path":"fixture.txt","old_text":"base","new_text":"resumed","expected_sha256":"%x"}`, sha256.Sum256([]byte("base")))))
				return
			}
		}
		writeSelectionReply(w, "done")
	})
	writeTaskTreeConfig(t, config, server.URL, schedulerChat(1, 3, 8, 32))
	log := worktreeFixtureLog(t, config)
	boundary := make(chan worktreeAllocationRecord, 1)
	held := make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	defer release()
	hooks := worktreeTestHooks{systemDirectories: worktreeTestDirectories}
	c, l := startWorktreeFixtureCore(t, config, log, worktreeTestHooks{
		systemDirectories: worktreeTestDirectories,
		allocated: func(row worktreeAllocationRecord) {
			boundary <- row
			<-held
		},
	})
	first := worktreeStart(t, c, repo, "first", nil)
	allocation := takeWorktreeNotice(t, boundary)
	_, projected, _ := worktreeProjection(t, c, first.TreeID)
	if node := projected[allocation.TaskID]; node.retained != allocation || node.started {
		t.Fatalf("cancellation boundary did not follow allocation confirmation: %+v", node)
	}
	cancelWorktreeCall(t, c, activeWorktreeCall(t, c, first, allocation.TaskID))
	release()
	awaitTurn(t, l, first, completed)
	store := nativeV2Store(t, config)
	if _, err := store.Get(t.Context(), allocation.TaskID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Native session existed before its first start: %v", err)
	}
	receipt := worktreeResultBody(t, worktreeResults(t, store, first.TreeID)["allocate"])
	if receipt["task_id"] != allocation.TaskID || receipt["worktree_key"] != allocation.Key || receipt["base_commit"] != allocation.OID {
		t.Fatalf("cancelled allocation receipt = %+v", receipt)
	}
	taskID.Store(receipt["task_id"])
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c, l = startWorktreeFixtureCore(t, config, log, hooks)
	retry := worktreeStart(t, c, repo, "retry", &first.TreeID)
	awaitTurn(t, l, retry, completed)
	got := worktreeResultBody(t, worktreeResults(t, store, first.TreeID)["retry"])
	_, projected, _ = worktreeProjection(t, c, first.TreeID)
	_, retained := worktreeRows(t, log, first.TreeID)
	if got["task_id"] != receipt["task_id"] || got["worktree_key"] != allocation.Key || got["error"] != "" ||
		len(projected) != 2 || !projected[allocation.TaskID].started || len(retained) != 1 || childRequests.Load() != 1 {
		t.Fatalf("resume changed the allocation or failed to start: %+v / %+v / %+v", got, projected, retained)
	}
	dir := worktreePath(config, allocation.Key)
	child, err := store.Get(t.Context(), allocation.TaskID)
	if err != nil || child.ParentID != first.TreeID || !sameWorktreePath(child.Workspace, dir) ||
		worktreeFile(t, filepath.Join(dir, "fixture.txt")) != "resumed" || worktreeFile(t, filepath.Join(repo, "fixture.txt")) != "base" {
		t.Fatalf("resumed private session did not edit the original checkout: %+v, %v", child, err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(config, "platform", "v2", "native-sessions", fmt.Sprintf("%x", sha256.Sum256([]byte(allocation.TaskID))))
	if err := os.Rename(private, filepath.Join(config, "saved-child-session")); err != nil {
		t.Fatal(err)
	}
	c, l = startWorktreeFixtureCore(t, config, log, hooks)
	lost := worktreeStart(t, c, repo, "lost", &first.TreeID)
	awaitTurn(t, l, lost, completed)
	failure := worktreeResults(t, store, first.TreeID)["lost"]
	if !strings.Contains(failure, "private task session "+allocation.TaskID+" is missing") || childRequests.Load() != 1 {
		t.Fatalf("missing started session was not reported: %s", failure)
	}
	if _, err := store.Get(t.Context(), allocation.TaskID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("started session was recreated: %v", err)
	}
}

func TestWorktreeRefusesExistingTargetAndExternalCheckoutFilter(t *testing.T) {
	for _, mode := range []string{"existing target", "external filter"} {
		t.Run(mode, func(t *testing.T) {
			config, repo := t.TempDir(), t.TempDir()
			files := map[string]string{"fixture.txt": "base"}
			if mode == "external filter" {
				files[".gitattributes"] = "fixture.txt filter=fixture\n"
			}
			worktreeFixtureRepo(t, repo, files)
			if mode == "external filter" {
				worktreeFixtureGit(t, repo, "config", "filter.fixture.smudge", "exit 77")
			}
			var unexpected atomic.Int32
			provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, input string, last providerapi.Message) {
				if input == "root" && last.Role == providerapi.RoleUser {
					writeSelectionReply(w, "", worktreeTask("rejected", `{"prompt":"never","worktree":true}`))
					return
				}
				if input == "never" {
					unexpected.Add(1)
				}
				writeSelectionReply(w, "done")
			})
			writeTaskTreeConfig(t, config, provider.URL, schedulerChat(1, 3, 8, 32))
			log := worktreeFixtureLog(t, config)
			wrapped := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
				if mode == "existing target" && typ == taskAdmitted {
					var record taskAdmissionRecord
					if err := json.Unmarshal(raw, &record); err != nil {
						return session.TreeEvent{}, err
					}
					dir := worktreePath(config, record.Worktree.Key)
					if err := os.MkdirAll(dir, 0700); err != nil {
						return session.TreeEvent{}, err
					}
					if err := os.WriteFile(filepath.Join(dir, "user.txt"), []byte("owned by user"), 0600); err != nil {
						return session.TreeEvent{}, err
					}
				}
				return log.AppendEvent(ctx, id, seq, typ, raw)
			}}
			c, l := startWorktreeFixtureCore(t, config, wrapped, worktreeTestHooks{
				systemDirectories: worktreeTestDirectories,
				command: func(cmd *exec.Cmd) {
					if slices.Contains(cmd.Args, "worktree") && slices.Contains(cmd.Args, "add") {
						unexpected.Add(1)
					}
				},
			})
			run := worktreeStart(t, c, repo, "root", nil)
			awaitTurn(t, l, run, completed)
			admitted, allocated := worktreeRows(t, log, run.TreeID)
			result := worktreeResults(t, nativeV2Store(t, config), run.TreeID)["rejected"]
			if len(admitted) != 1 || len(allocated) != 0 || unexpected.Load() != 0 || !strings.Contains(result, string(errWorktreeCheckout)) {
				t.Fatalf("precheckout refusal = %s / %+v / %+v / %d calls", result, admitted, allocated, unexpected.Load())
			}
			key := admitted[0].Worktree.Key
			dir := worktreePath(config, key)
			if mode == "existing target" {
				if worktreeFile(t, filepath.Join(dir, "user.txt")) != "owned by user" {
					t.Error("existing checkout directory was altered")
				}
				if _, err := os.Stat(filepath.Join(repo, ".git", "worktrees", key)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("existing target acquired a Git registration: %v", err)
				}
			} else {
				if !strings.Contains(result, "external Git filter") {
					t.Errorf("checkout filter refusal = %s", result)
				}
				requireWorktreeAbsent(t, repo, dir, key)
			}
		})
	}
}
