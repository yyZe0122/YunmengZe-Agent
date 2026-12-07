package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestInteractionCancellationClosesScopeAtEveryStage(t *testing.T) {
	for _, kind := range []string{localipc.ApprovalKind, localipc.QuestionKind} {
		for _, stage := range []string{"committing", "pending", "queued"} {
			for _, trigger := range []cancelReason{cancelSubtree, cancelRun, cancelDeadline, cancelClosing} {
				t.Run(fmt.Sprintf("%s/%s/%s", kind, stage, trigger), func(t *testing.T) {
					config, dir := t.TempDir(), t.TempDir()
					writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(1, 3, 16, 32))
					synctest.Test(t, func(t *testing.T) {
						log := session.NewMemoryTreeLog()
						committing, releaseCommit := make(chan struct{}), make(chan struct{})
						hook := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, typ string, payload json.RawMessage) (session.TreeEvent, error) {
							row, err := log.AppendEvent(ctx, id, seq, typ, payload)
							if stage == "committing" && typ == interactionRequested && err == nil {
								close(committing)
								<-releaseCommit
							}
							return row, err
						}}
						c, l, d := startInteractionFixture(t, config, hook)
						start, root := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
						child, good := make(chan ParentRef, 1), make(chan struct{}, 1)
						result, batch := make(chan interactionOutcome, 1), make(chan []driver.TaskResult, 1)
						releaseSibling := make(chan struct{})
						spec := taskSpec("ledger", driver.Agent)
						if trigger == cancelDeadline {
							spec.Budget.Deadline = new(time.Now().Add(time.Second))
						}
						go func() {
							batch <- dispatchTaskResults(root.opts.Tasks, root.ctx, []driver.TaskWork{
								{Spec: spec, Run: func(ctx context.Context, node AdmittedNode, opts driver.TurnOptions) (string, error) {
									child <- node.ParentRef
									out := makeInteraction(ctx, opts, kind)
									result <- out
									return out.value, out.err
								}},
								{Spec: taskSpec("ledger", driver.Agent), Run: func(ctx context.Context, _ AdmittedNode, _ driver.TurnOptions) (string, error) {
									good <- struct{}{}
									select {
									case <-ctx.Done():
										return "", context.Cause(ctx)
									case <-releaseSibling:
										return "healthy sibling", nil
									}
								}},
							})
						}()
						ref := <-child
						var p localipc.InteractionParams
						if stage == "committing" {
							<-committing
						} else {
							<-good
							p = wantPending(t, c, ref, kind)
							if stage == "queued" {
								if err := answerFixture(c, p, "allow"); err != nil {
									t.Fatal(err)
								}
							}
						}
						closed := make(chan error, 1)
						var err error
						switch trigger {
						case cancelSubtree:
							err = c.CancelSubtree(ref)
						case cancelRun:
							err = c.CancelRun(localipc.RunParams(start))
						case cancelDeadline:
							time.Sleep(time.Second)
							synctest.Wait()
						case cancelClosing:
							go func() { closed <- c.Close() }()
							<-l.closed
						}
						if err != nil {
							t.Fatal(err)
						}
						close(releaseCommit)
						out := <-result
						if out.err == nil || out.value != "" || trigger == cancelDeadline && !errors.Is(out.err, context.DeadlineExceeded) {
							t.Fatalf("cancelled request delivered %+v", out)
						}
						close(releaseSibling)
						outcomes := <-batch
						if trigger == cancelSubtree || trigger == cancelDeadline {
							if outcomes[1].Text != "healthy sibling" || outcomes[1].Err != nil {
								t.Fatalf("local cancellation affected sibling: %+v", outcomes[1])
							}
							root.finish <- struct{}{}
						}
						synctest.Wait()
						if trigger == cancelClosing {
							if err := <-closed; err != nil {
								t.Fatal(err)
							}
						} else if stage == "pending" || stage == "queued" {
							requireCode(t, answerFixture(c, p, "allow"), errInteractionNotPending)
						}
						rows := readTree(t, log, start.TreeID)
						var examined []taskCancelRecord
						for _, row := range rows {
							if row.Type == taskCancel {
								v, err := decodeTreeRecord(row)
								if err != nil {
									t.Fatal(err)
								}
								examined = append(examined, v.(taskCancelRecord))
							}
						}
						kinds := eventKinds(rows)
						wantTask := start.TreeID
						if trigger == cancelSubtree || trigger == cancelDeadline {
							wantTask = ref.TaskID
						}
						if len(examined) != 1 || examined[0].Reason != trigger || examined[0].TaskID != wantTask ||
							!slices.Contains(kinds, interactionRequested) || slices.Contains(kinds, interactionAnswered) != (stage == "queued") {
							t.Fatalf("cancellation lost the confirmed boundary: markers=%v rows=%v", examined, kinds)
						}
						cold, _, _ := startInteractionFixture(t, config, log)
						if snapshot := taskTreeView(t, cold, start.TreeID); len(snapshot.Pending) != 0 || liveTaskState(snapshot.TreeState[0].State) {
							t.Fatalf("cold tree retained a live task or pending request: %+v", snapshot)
						}
					})
				})
			}
		}
	}
}

func TestInteractionOneRootMarkerClosesAllPendingKinds(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(2, 3, 16, 32))
	synctest.Test(t, func(t *testing.T) {
		log := session.NewMemoryTreeLog()
		c, _, d := startInteractionFixture(t, config, log)
		start, root := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
		batch := make(chan []driver.TaskResult, 1)
		work := func(kind string) driver.TaskWork {
			return driver.TaskWork{
				Spec: taskSpec("ledger", driver.Agent),
				Run: func(ctx context.Context, _ AdmittedNode, opts driver.TurnOptions) (string, error) {
					out := makeInteraction(ctx, opts, kind)
					return out.value, out.err
				},
			}
		}
		go func() {
			batch <- dispatchTaskResults(root.opts.Tasks, root.ctx, []driver.TaskWork{work(localipc.ApprovalKind), work(localipc.QuestionKind)})
		}()
		synctest.Wait()
		if view := taskTreeView(t, c, start.TreeID); len(view.Pending) != 2 {
			t.Fatalf("expected both interactions pending, got %v", view.Pending)
		}
		if err := c.CancelRun(localipc.RunParams(start)); err != nil {
			t.Fatal(err)
		}
		for _, out := range <-batch {
			if out.Text != "" || !errors.Is(out.Err, context.Canceled) {
				t.Fatalf("cancelled branch result = %+v", out)
			}
		}
		synctest.Wait()
		state := emptyTree(start.TreeID)
		markers := 0
		for _, row := range readTree(t, log, start.TreeID) {
			record, err := decodeTreeRecord(row)
			if err != nil {
				t.Fatal(err)
			}
			view, err := state.project(row.Seq, record, c.drivers)
			if err != nil {
				t.Fatal(err)
			}
			if row.Type == taskCancel {
				markers++
				if len(state.view.Pending) != 2 || len(view.Pending) != 0 {
					t.Fatalf("one marker projected pending state from %v to %v", state.view.Pending, view.Pending)
				}
			}
			state.apply(view, record)
		}
		if markers != 1 {
			t.Fatalf("wrote %d cancellation markers", markers)
		}
	})
}

func TestInteractionChildDeadlineBeforeAppendLeavesSiblingRunning(t *testing.T) {
	for _, kind := range []string{localipc.ApprovalKind, localipc.QuestionKind} {
		for _, target := range []string{interactionRequested, interactionAnswered} {
			t.Run(kind+"/"+target, func(t *testing.T) {
				config, dir := t.TempDir(), t.TempDir()
				writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(2, 3, 16, 32))
				synctest.Test(t, func(t *testing.T) {
					log := session.NewMemoryTreeLog()
					appending := make(chan context.Context, 1)
					hook := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, typ string, payload json.RawMessage) (session.TreeEvent, error) {
						if typ == target {
							appending <- ctx
							<-ctx.Done()
						}
						return log.AppendEvent(ctx, id, seq, typ, payload)
					}}
					c, _, d := startInteractionFixture(t, config, hook)
					start, root := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
					deadline := time.Now().Add(time.Second)
					spec := taskSpec("ledger", driver.Agent)
					spec.Budget.Deadline = &deadline
					child := make(chan ParentRef, 1)
					siblingReady, siblingFinish := make(chan struct{}), make(chan struct{})
					releaseSibling := sync.OnceFunc(func() { close(siblingFinish) })
					defer releaseSibling()
					batch := make(chan []driver.TaskResult, 1)
					go func() {
						batch <- dispatchTaskResults(root.opts.Tasks, root.ctx, []driver.TaskWork{
							{Spec: spec, Run: func(ctx context.Context, node AdmittedNode, opts driver.TurnOptions) (string, error) {
								<-siblingReady
								child <- node.ParentRef
								out := makeInteraction(ctx, opts, kind)
								return out.value, out.err
							}},
							{Spec: taskSpec("ledger", driver.Agent), Run: func(ctx context.Context, _ AdmittedNode, _ driver.TurnOptions) (string, error) {
								close(siblingReady)
								select {
								case <-siblingFinish:
									return "healthy sibling", nil
								case <-ctx.Done():
									return "", context.Cause(ctx)
								}
							}},
						})
					}()
					ref := <-child
					answered := make(chan error, 1)
					if target == interactionAnswered {
						synctest.Wait()
						p := wantPending(t, c, ref, kind)
						go func() { answered <- answerFixture(c, p, "allow") }()
					}
					ctx := <-appending
					time.Sleep(time.Until(deadline))
					<-ctx.Done()
					if ctx.Err() != context.Canceled || !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
						t.Errorf("append context error=%v, cause=%v", ctx.Err(), context.Cause(ctx))
					}
					if target == interactionAnswered {
						requireCode(t, <-answered, errInteractionNotPending)
					}
					synctest.Wait()
					releaseSibling()
					out := <-batch
					if out[0].Text != "" || !errors.Is(out[0].Err, context.DeadlineExceeded) || errors.Is(out[0].Err, errStorage) ||
						out[1].Text != "healthy sibling" || out[1].Err != nil {
						t.Errorf("deadline affected results outside its child: %+v", out)
					}
					root.finish <- struct{}{}
					synctest.Wait()
					requireStatus(t, c, localipc.RunParams(start), completed)
					if slices.Contains(eventKinds(readTree(t, log, start.TreeID)), target) {
						t.Fatalf("expired %s was committed", target)
					}
				})
			})
		}
	}
}

func TestInteractionUnknownCommitRequiresConfirmation(t *testing.T) {
	for _, kind := range []string{localipc.ApprovalKind, localipc.QuestionKind} {
		for _, target := range []string{interactionRequested, interactionAnswered} {
			for _, confirm := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/confirm=%t", kind, target, confirm), func(t *testing.T) {
					config, dir := t.TempDir(), t.TempDir()
					writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(1, 3, 16, 32))
					synctest.Test(t, func(t *testing.T) {
						log := session.NewMemoryTreeLog()
						appends, confirms := 0, 0
						hook := logHook{
							TreeLog: log,
							append: func(ctx context.Context, id string, seq int64, typ string, payload json.RawMessage) (session.TreeEvent, error) {
								row, err := log.AppendEvent(ctx, id, seq, typ, payload)
								if typ == target && err == nil {
									appends++
									return row, session.ErrTreeCommitUnknown
								}
								return row, err
							},
							confirm: func(ctx context.Context, id string, row session.TreeEvent) (session.TreeEvent, error) {
								confirms++
								if !confirm {
									return session.TreeEvent{}, session.ErrTreeCommitUnknown
								}
								return log.ConfirmEvent(ctx, id, row)
							},
						}
						c, l, d := startInteractionFixture(t, config, hook)
						start, root := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir})
						out := make(chan interactionOutcome, 1)
						go func() { out <- makeInteraction(root.ctx, root.opts, kind) }()
						synctest.Wait()
						if confirm || target == interactionAnswered {
							p := wantPending(t, c, root.opts.Tasks.Parent, kind)
							err := answerFixture(c, p, "allow")
							if confirm {
								if err != nil {
									t.Fatal(err)
								}
							} else {
								requireCode(t, err, errStorage)
							}
						}
						result := <-out
						if confirm {
							if result.err != nil || result.value != "allow" {
								t.Fatalf("confirmed answer = %+v", result)
							}
							root.finish <- struct{}{}
							synctest.Wait()
							requireStatus(t, c, localipc.RunParams(start), completed)
						} else {
							requireCode(t, result.err, errStorage)
							if result.value != "" {
								t.Fatalf("unconfirmed callback delivered %q", result.value)
							}
							peer := versionedPeer(t, l, 3, "tree")
							head := subscribeWire(t, peer, "legacy", start.TreeID, 0).HeadSeq
							if head != int64(len(readTree(t, log, start.TreeID))-1) {
								t.Fatalf("unconfirmed row was published or rewritten at head %d", head)
							}
						}
						if appends != 1 || confirms != 1 {
							t.Fatalf("append calls=%d, confirm calls=%d", appends, confirms)
						}
					})
				})
			}
		}
	}
}

func TestInteractionConfirmationUsesOriginalCutoffDespiteLateTimerAndClose(t *testing.T) {
	for _, kind := range []string{localipc.ApprovalKind, localipc.QuestionKind} {
		for _, scenario := range []struct {
			name        string
			tool        bool
			cancelFirst bool
		}{
			{"call deadline then cancel", false, true},
			{"tool deadline then cancel", true, true},
			{"tool deadline then close", true, false},
		} {
			t.Run(kind+"/"+scenario.name, func(t *testing.T) {
				config, dir := t.TempDir(), t.TempDir()
				writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(1, 3, 16, 32))
				synctest.Test(t, func(t *testing.T) {
					log := session.NewMemoryTreeLog()
					inConfirm := make(chan context.Context, 1)
					restore := make(chan struct{})
					releaseConfirm := sync.OnceFunc(func() { close(restore) })
					defer releaseConfirm()
					hook := logHook{
						TreeLog: log,
						append: func(ctx context.Context, id string, seq int64, typ string, data json.RawMessage) (session.TreeEvent, error) {
							row, err := log.AppendEvent(ctx, id, seq, typ, data)
							if typ == interactionAnswered && err == nil {
								return row, session.ErrTreeCommitUnknown
							}
							return row, err
						},
						confirm: func(ctx context.Context, id string, row session.TreeEvent) (session.TreeEvent, error) {
							inConfirm <- ctx
							<-restore
							return log.ConfirmEvent(ctx, id, row)
						},
					}
					c, l, d := startInteractionFixture(t, config, hook)
					absolute := time.Now().Add(time.Second)
					cutoff := absolute.Add(closeGrace)
					timeout := 1000
					if scenario.tool {
						timeout = 10000
					}
					start, root := openInteractionRoot(t, c, d, localipc.StartTurnParams{Workspace: dir, TimeoutMS: &timeout})
					interactionCtx := root.ctx
					if scenario.tool {
						// The tool deadline is visible before any cancellation callback.
						interactionCtx = &workContext{Context: root.ctx, deadline: absolute}
					}
					result, answered := make(chan interactionOutcome, 1), make(chan error, 1)
					go func() { result <- makeInteraction(interactionCtx, root.opts, kind) }()
					synctest.Wait()
					p := wantPending(t, c, root.opts.Tasks.Parent, kind)
					go func() { answered <- answerFixture(c, p, "allow") }()
					ctx := <-inConfirm
					tree := c.tree(start.TreeID)
					defer c.releaseTree(tree)
					c.mu.Lock()
					tree.lease.Load().root.deadline.Stop()
					c.mu.Unlock()
					time.Sleep(1500 * time.Millisecond)
					if scenario.cancelFirst {
						params := localipc.RunParams(start)
						if err := c.CancelRun(params); err != nil {
							t.Fatal(err)
						}
						synctest.Wait()
						c.mu.Lock()
						sealed := tree.lease.Load().root.sealed
						c.mu.Unlock()
						if !sealed {
							t.Fatal("root did not enter teardown while confirmation held the writer")
						}
						if err := c.CancelRun(params); err != nil {
							t.Fatal(err)
						}
						if got, _ := ctx.Deadline(); !got.Equal(cutoff) {
							t.Fatalf("repeated cancel set confirmation cutoff to %v, want %v", got, cutoff)
						}
					}
					closed := make(chan error, 1)
					go func() { closed <- c.Close() }()
					<-l.closed
					if got, _ := ctx.Deadline(); !got.Equal(cutoff) {
						t.Fatalf("close set confirmation cutoff to %v, want %v", got, cutoff)
					}
					var cancellation driver.Cancellation
					if cause := context.Cause(root.ctx); !errors.As(cause, &cancellation) ||
						!errors.Is(cause, context.DeadlineExceeded) || !cancellation.At.Equal(absolute) {
						t.Fatalf("root cause = %v at %v, want deadline at %v", cause, cancellation.At, absolute)
					}
					time.Sleep(time.Until(cutoff) - time.Millisecond)
					if len(closed) != 0 || len(result) != 0 || tree.lease.Load() == nil {
						t.Fatal("released a blocked confirmation early")
					}
					time.Sleep(time.Millisecond)
					if err := <-closed; !errors.Is(err, context.DeadlineExceeded) || !time.Now().Equal(cutoff) || tree.lease.Load() == nil {
						t.Fatalf("shutdown did not retain the in-use confirmation through %v: %v", cutoff, err)
					}
					releaseConfirm()
					requireCode(t, <-answered, errStorage)
					if value := <-result; value.value != "" || !errors.Is(value.err, errStorage) {
						t.Fatalf("late confirmation delivered %+v", value)
					}
					if slices.Contains(eventKinds(readTree(t, log, start.TreeID)), runFinished) {
						t.Fatal("storage-unknown confirmation manufactured a terminal event")
					}
				})
			})
		}
	}
}

func dispatchTaskResults(hooks driver.TaskHooks, ctx context.Context, work []driver.TaskWork) []driver.TaskResult {
	results, _ := hooks.Dispatch(ctx, work)
	return results
}
