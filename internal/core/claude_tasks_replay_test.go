package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

const claudeTaskSentinel = "fixture-isolation-sentinel-claude-task"

func claudeUsageResult(reason string, output int) claudeAction {
	result := claudeResult(reason)
	result.Frame["usage"].(claudeFrame)["output_tokens"] = output
	return result
}

// The parent has already loaded its script when it reaches the launch gate.
func (f *claudeCase) scriptNextProcess(t *testing.T, gate string, actions ...claudeAction) {
	t.Helper()
	awaitClaudeCondition(t, gate, func() bool { return len(f.events(t, gate)) == 1 })
	f.script(t, actions...)
	f.write(t, "fixture-"+gate, "release")
}

func TestClaudeTaskUsageIsBindingLocalAndReplays(t *testing.T) {
	f := newClaudeCase(t, nil)
	writeCoreRule(t, f.config, "AGENTS.md", "Confirm the rule summary for each Claude invocation.")
	root := append([]claudeAction{{Init: "default"}, {Signal: "start-a"}, {Wait: "start-a"}},
		claudeTask("a", "first", 11, claudeFrame{"prompt": "sibling A"})...)
	root = append(root, claudeAction{Reply: "a"}, claudeAction{Signal: "start-b"}, claudeAction{Wait: "start-b"})
	root = append(root, claudeTask("b", "second", 12, claudeFrame{"prompt": "sibling B"})...)
	root = append(root, claudeAction{Reply: "b"}, claudeUsageResult("completed", 23))
	hold := append([]claudeAction{{Init: "default"}}, claudeRequest("shell", "Bash", claudeFrame{"command": claudeTaskSentinel})...)
	hold = append(hold, claudeAction{Wait: "interrupt-sibling"}, claudeUsageResult("interrupted", 17))
	f.script(t, root...)
	hot := f.open(t, f.log)
	peer := claudePeer(t, hot)
	first := handoffStart(t, peer, "start", f.params("root one", nil))
	f.scriptNextProcess(t, "start-a", claudeAction{Init: "default"}, claudeUsageResult("completed", 13), claudeUsageResult("completed", 1000))
	f.scriptNextProcess(t, "start-b", hold...)
	p := awaitTaskInteraction(t, hot, first, localipc.ApprovalKind)
	f.write(t, "fixture-interrupt-sibling", "interrupt")
	requireClaudeReclaimed(t, finishClaudeCase(t, hot, peer, first, completed))
	admissions, output := codexTaskRecords(t, f.codexTaskFixture, first)
	starts, ends := taskOutput(output, "task_start"), taskOutput(output, "task_end")
	if len(admissions) != 2 || len(starts) != 2 || len(ends) != 2 || starts[1].Event.TaskID != p.TaskID ||
		starts[0].Selection.BackendRef == starts[1].Selection.BackendRef || ends[0].Event.Usage != nil || ends[0].BackendInterrupted ||
		ends[1].Event.Usage == nil || ends[1].Event.Usage.TotalTokens != 31 || !ends[1].BackendInterrupted ||
		ends[1].Event.State != driver.TaskCancelled || ends[1].ReclaimScope != proctree.Tree || ends[1].ReclaimError != "" ||
		len(taskOutput(output, "usage")) != 2 || len(taskTreeView(t, hot, first.TreeID).Pending) != 0 {
		t.Fatalf("wrong completed and interrupted sibling accounting: %+v / %+v", starts, output)
	}
	aID, bID := starts[0].Event.TaskID, starts[1].Event.TaskID
	replies := f.decisions(t)
	if len(replies) != 2 || claudeTaskReply(t, replies[0], "a", "11", false)["task_id"] != aID ||
		claudeTaskReply(t, replies[1], "b", "12", true)["task_id"] != bID {
		t.Fatalf("interruption settled the wrong invocation: %+v", replies)
	}
	rows := readTree(t, f.log, first.TreeID)
	rootBinding := claudeRecord[startRecord](t, rows[0]).Selection.BackendRef
	aBinding, bBinding := starts[0].Selection.BackendRef, starts[1].Selection.BackendRef
	assertTotals := func(c *Core, root, a, b providerapi.TokenCount) {
		t.Helper()
		tree := c.tree(first.TreeID)
		defer c.releaseTree(tree)
		tree.mu.Lock()
		defer tree.mu.Unlock()
		rootKey := identityOf(driver.Selection{Driver: claude.ID, Provider: claudeInstance, BackendRef: rootBinding})
		if state := tree.state; state.rootBackends[rootKey].usage.TotalTokens != root ||
			state.nodes[aID].selection.BackendRef != aBinding || state.nodes[aID].usage.TotalTokens != a ||
			state.nodes[bID].selection.BackendRef != bBinding || state.nodes[bID].usage.TotalTokens != b {
			t.Fatalf("incorrect totals or binding: root=%+v, A=%+v, B=%+v", state.rootBackends[rootKey], state.nodes[aID], state.nodes[bID])
		}
	}
	assertTotals(hot, 37, 27, 31)
	if err := hot.Close(); err != nil {
		t.Fatal(err)
	}
	resume := append([]claudeAction{{Init: "default"}, {Signal: "resume-a"}, {Wait: "resume-a"}},
		claudeTask("again", "resume-a", 13, claudeFrame{"prompt": "more A", "task_id": aID})...)
	resume = append(resume, claudeAction{Reply: "again"}, claudeUsageResult("interrupted", 29))
	f.script(t, resume...)
	cold := f.open(t, f.log)
	peer = claudePeer(t, cold)
	before := len(f.events(t, ""))
	requireStatus(t, cold, localipc.RunParams(first), completed)
	assertTotals(cold, 37, 27, 31)
	if len(f.events(t, "")) != before || f.engines.Load() != 0 {
		t.Fatal("read-only replay launched a backend")
	}
	second := handoffStart(t, peer, "continue", f.params("root two", &first.TreeID))
	f.scriptNextProcess(t, "resume-a", claudeAction{Init: "default"}, claudeUsageResult("completed", 19))
	finish := finishClaudeCase(t, cold, peer, second, cancelled)
	requireClaudeReclaimed(t, finish)
	claudeLaunchProfile(t, f, 3, "resume", rootBinding, true)
	claudeLaunchProfile(t, f, 4, "resume", aBinding, true)
	if !finish.BackendInterrupted || finish.Usage == nil || finish.Usage.TotalTokens != 43 {
		t.Fatalf("root interruption did not publish its increment in run.finished: %+v", finish)
	}
	_, output = codexTaskRecords(t, f.codexTaskFixture, second)
	if usage := taskOutput(output, "usage"); len(usage) != 1 || usage[0].Event.TaskID != aID || usage[0].Event.Usage.TotalTokens != 33 {
		t.Fatalf("root interruption was published separately or resume accumulated old usage: %+v", usage)
	}
	assertTotals(cold, 80, 60, 31)
	wantView := taskTreeView(t, cold, first.TreeID)
	if err := cold.Close(); err != nil {
		t.Fatal(err)
	}
	rows = readTree(t, f.log, first.TreeID)
	assertClaudeTaskJournalRedacted(t, rows)
	before = len(f.events(t, ""))
	replayed := f.open(t, f.log)
	requireStatus(t, replayed, localipc.RunParams(second), cancelled)
	if got := taskTreeView(t, replayed, first.TreeID); !reflect.DeepEqual(got, wantView) || len(f.events(t, "")) != before {
		t.Fatalf("cold result diverged or launched a backend: %+v", got)
	}
	assertTotals(replayed, 80, 60, 31)
	if err := replayed.Close(); err != nil {
		t.Fatal(err)
	}
	checkClaudeTaskCorruption(t, f, first, second, rows, aID, bID, rootBinding)
}

func assertClaudeTaskJournalRedacted(t *testing.T, rows []session.TreeEvent) {
	t.Helper()
	for _, row := range rows {
		if bytes.Contains(row.Payload, []byte(claudeTaskSentinel)) ||
			bytes.Contains(row.Payload, []byte("claudecode/toolUseId")) ||
			bytes.Contains(row.Payload, []byte("mcp_response")) {
			t.Fatalf("private Claude frame content escaped in %s at %d", row.Type, row.Seq)
		}
	}
}

func checkClaudeTaskCorruption(t *testing.T, f *claudeCase, first, second localipc.StartTurnResult,
	rows []session.TreeEvent, aID, bID, rootRef string) {
	t.Helper()
	outputIndex := func(taskID, kind string) int {
		t.Helper()
		i := slices.IndexFunc(rows, func(row session.TreeEvent) bool {
			if row.Type != driverOutput {
				return false
			}
			out := claudeRecord[outputRecord](t, row)
			return out.Event.TaskID == taskID && out.Event.Type == kind
		})
		if i < 0 {
			t.Fatalf("missing output %s from %s", kind, taskID)
		}
		return i
	}
	recordIndex := func(kind string, match func(session.TreeEvent) bool) int {
		t.Helper()
		i := slices.IndexFunc(rows, func(row session.TreeEvent) bool { return row.Type == kind && match(row) })
		if i < 0 {
			t.Fatalf("missing required %s record", kind)
		}
		return i
	}
	aStart, aUsage, aEnd, bStart, bEnd := outputIndex(aID, "task_start"), outputIndex(aID, "usage"),
		outputIndex(aID, "task_end"), outputIndex(bID, "task_start"), outputIndex(bID, "task_end")
	bRules := recordIndex(rulesApplied, func(row session.TreeEvent) bool { return claudeRecord[rulesReceiptRecord](t, row).TaskID == bID })
	bRequest := recordIndex(interactionRequested, func(row session.TreeEvent) bool { return claudeRecord[interactionRequestRecord](t, row).TaskID == bID })
	bCancel := recordIndex(taskCancel, func(row session.TreeEvent) bool { return claudeRecord[taskCancelRecord](t, row).TaskID == bID })
	resume := recordIndex(taskAdmitted, func(row session.TreeEvent) bool {
		admission := claudeRecord[taskAdmissionRecord](t, row)
		return admission.TaskID == aID && admission.Op == "resume"
	})
	outputEdit := func(index int, edit func(*outputRecord)) session.TreeEvent {
		record := claudeRecord[outputRecord](t, rows[index])
		edit(&record)
		return claudeRow(t, driverOutput, record)
	}
	rowEdits := []struct {
		name string
		at   int
		row  session.TreeEvent
	}{
		{"invalid UUID", aStart, outputEdit(aStart, func(o *outputRecord) { o.Selection.BackendRef = "not-a-uuid" })},
		{"reused root UUID", aStart, outputEdit(aStart, func(o *outputRecord) { o.Selection.BackendRef = rootRef })},
		{"reused sibling UUID", bStart, outputEdit(bStart, func(o *outputRecord) {
			o.Selection.BackendRef = claudeRecord[outputRecord](t, rows[aStart]).Selection.BackendRef
		})},
		{"changed registration at start", aStart, outputEdit(aStart, func(o *outputRecord) { o.Selection.Permission &^= driver.Task })},
		{"changed start admission", bStart, outputEdit(bStart, func(o *outputRecord) { o.AdmissionSeq = new(*o.AdmissionSeq - 1) })},
		{"missing child rule summary", bStart, outputEdit(bStart, func(o *outputRecord) { o.Rules = nil })},
		{"rules receipt of wrong start", bRules, func() session.TreeEvent {
			record := claudeRecord[rulesReceiptRecord](t, rows[bRules])
			record.StartSeq--
			return claudeRow(t, rulesApplied, record)
		}()},
		{"wrong lineage", bRequest, func() session.TreeEvent {
			record := claudeRecord[interactionRequestRecord](t, rows[bRequest])
			record.Lineage[1].AdmissionSeq = rows[bStart].Seq
			return claudeRow(t, interactionRequested, record)
		}()},
		{"repeated usage in one admission", aUsage + 1, rows[aUsage]},
		{"invalid streamed usage", aUsage, outputEdit(aUsage, func(o *outputRecord) { o.Event.Usage.TotalTokens++ })},
		{"non-interrupting terminal usage", aEnd, outputEdit(aEnd, func(o *outputRecord) { o.Event.Usage = &providerapi.Usage{} })},
		{"negative terminal usage", bEnd, outputEdit(bEnd, func(o *outputRecord) { o.Event.Usage.OutputTokens = -1 })},
		{"invalid terminal total", bEnd, outputEdit(bEnd, func(o *outputRecord) { o.Event.Usage.TotalTokens-- })},
		{"unconfirmed reclamation without reason", bEnd, outputEdit(bEnd, func(o *outputRecord) { o.ReclaimScope = proctree.Unconfirmed })},
		{"root only reclaimed but completed", aEnd, outputEdit(aEnd, func(o *outputRecord) {
			o.ReclaimScope, o.ReclaimError = proctree.RootOnly, "fixture cleanup incomplete"
		})},
		{"interruption without official cause", aEnd, outputEdit(aEnd, func(o *outputRecord) { o.BackendInterrupted = true })},
		{"dropped registered task on resume", resume, func() session.TreeEvent {
			row := claudeRecord[taskAdmissionRecord](t, rows[resume])
			row.Selection.Permission &^= driver.Task
			return claudeRow(t, taskAdmitted, row)
		}()},
	}
	before := len(f.events(t, ""))
	for _, tc := range rowEdits {
		t.Run(tc.name, func(t *testing.T) {
			log := cloneClaudeTree(t, first.TreeID, append(slices.Clone(rows[:tc.at]), tc.row))
			c := f.open(t, log)
			_, err := c.Status(localipc.RunParams(second))
			requireCode(t, err, errStorage)
		})
	}
	t.Run("streamed and terminal usage in the same admission", func(t *testing.T) {
		end := claudeRecord[outputRecord](t, rows[bEnd])
		extra := outputRecord{RunID: end.RunID, AdmissionSeq: end.AdmissionSeq,
			Event: driver.Event{Type: "usage", TaskID: bID, Usage: end.Event.Usage}}
		prefix := append(slices.Clone(rows[:bRequest]), claudeRow(t, driverOutput, extra), rows[bCancel], rows[bEnd])
		c := f.open(t, cloneClaudeTree(t, first.TreeID, prefix))
		_, err := c.Status(localipc.RunParams(first))
		requireCode(t, err, errStorage)
	})
	t.Run("interrupted child omits usage after already recording usage", func(t *testing.T) {
		end := claudeRecord[outputRecord](t, rows[aEnd])
		marker := taskCancelRecord{RunID: end.RunID, TaskID: aID, Seq: *end.AdmissionSeq, Reason: cancelBackendInterrupted}
		end.Event.State, end.Event.Text, end.Event.Usage = driver.TaskCancelled, "fixture interruption", nil
		end.BackendInterrupted = true
		prefix := append(slices.Clone(rows[:aEnd]), claudeRow(t, taskCancel, marker), claudeRow(t, driverOutput, end))
		c := f.open(t, cloneClaudeTree(t, first.TreeID, prefix))
		_, err := c.Status(localipc.RunParams(first))
		requireCode(t, err, errStorage)
	})
	t.Run("interrupted child may omit usage", func(t *testing.T) {
		end := claudeRecord[outputRecord](t, rows[bEnd])
		end.Event.Usage = nil
		withoutUsage := slices.Clone(rows)
		withoutUsage[bEnd] = claudeRow(t, driverOutput, end)
		c := f.open(t, cloneClaudeTree(t, first.TreeID, withoutUsage))
		requireStatus(t, c, localipc.RunParams(second), cancelled)
	})
	t.Run("unfinished previous generation", func(t *testing.T) {
		c := f.open(t, cloneClaudeTree(t, first.TreeID, rows[:bRequest+1]))
		_, err := c.StartTurn(f.params("must not launch", &first.TreeID))
		requireCode(t, err, errRunUnresolved)
	})
	if len(f.events(t, "")) != before || f.engines.Load() != 0 {
		t.Fatal("corrupt or unresolved queries launched a backend")
	}
}

func TestClaudeTaskEndConfirmationSharesCancellationCutoff(t *testing.T) {
	for _, confirmationSucceeds := range []bool{true, false} {
		t.Run(map[bool]string{true: "confirmed once", false: "cannot confirm"}[confirmationSucceeds], func(t *testing.T) {
			f := newClaudeCase(t, nil)
			actions := append([]claudeAction{{Init: "default"}, {Descendant: true}, {Signal: "start-middle"}, {Wait: "start-middle"}},
				claudeTask("dispatch", "middle", 1, claudeFrame{"prompt": "middle input"})...)
			child := append([]claudeAction{{Init: "default"}, {Descendant: true}}, claudeRequest("pending", "Bash",
				claudeFrame{"command": claudeTaskSentinel})...)
			f.script(t, append(actions, claudeAction{Reply: "dispatch"})...)
			confirming := make(chan time.Time, 1)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var sequence atomic.Int64
			var attempts atomic.Int32
			log := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, head int64, kind string, data json.RawMessage) (session.TreeEvent, error) {
				row, err := f.log.AppendEvent(ctx, id, head, kind, data)
				var out outputRecord
				if err == nil && kind == driverOutput && json.Unmarshal(data, &out) == nil && out.Event.Type == "task_end" {
					sequence.Store(row.Seq)
					err = session.ErrTreeCommitUnknown
				}
				return row, err
			}, confirm: func(ctx context.Context, id string, candidate session.TreeEvent) (session.TreeEvent, error) {
				if candidate.Seq == sequence.Load() {
					attempts.Add(1)
					cutoff, _ := ctx.Deadline()
					confirming <- cutoff
					select {
					case <-release:
					case <-ctx.Done():
						return session.TreeEvent{}, ctx.Err()
					}
					if !confirmationSucceeds {
						return session.TreeEvent{}, errors.New("fixture could not confirm terminal row")
					}
				}
				return f.log.ConfirmEvent(ctx, id, candidate)
			}}
			c := f.open(t, log)
			peer := claudePeer(t, c)
			run := handoffStart(t, peer, "start", f.params("run", nil))
			f.scriptNextProcess(t, "start-middle", append(child, claudeAction{Reply: "pending"})...)
			p := awaitTaskInteraction(t, c, run, localipc.ApprovalKind)
			rootCall := codexRootCall(t, c, run)
			c.mu.Lock()
			childCall := rootCall.run.calls[p.TaskID]
			c.mu.Unlock()
			if err := c.CancelRun(localipc.RunParams(run)); err != nil {
				t.Fatal(err)
			}
			var confirmDeadline time.Time
			select {
			case confirmDeadline = <-confirming:
			case <-time.After(closeGrace):
				t.Fatal("Claude child did not reach confirmation under its cancellation cutoff")
			}
			closed := make(chan error, 1)
			go func() { closed <- c.Close() }()
			awaitClaudeCondition(t, "Core.Close to share the existing cutoff", func() bool {
				c.mu.Lock()
				defer c.mu.Unlock()
				return c.closing
			})
			rootDeadline, _ := rootCall.cleanup.Deadline()
			childDeadline, _ := childCall.cleanup.Deadline()
			closeDeadline, _ := c.cutoff.Deadline()
			var first driver.Cancellation
			if !errors.As(context.Cause(rootCall.ctx), &first) || !errors.Is(first, context.Canceled) ||
				!rootDeadline.Equal(first.At.Add(closeGrace)) || !childDeadline.Equal(rootDeadline) ||
				!confirmDeadline.Equal(rootDeadline) || !closeDeadline.Equal(rootDeadline) {
				t.Fatalf("first cancellation and cleanup cutoffs diverged: %v / %v / %v / %v / %v",
					first, rootDeadline, childDeadline, confirmDeadline, closeDeadline)
			}
			unblock()
			closeErr := <-closed
			if confirmationSucceeds && closeErr != nil || !confirmationSucceeds && !errors.Is(closeErr, errStorage) ||
				closeErr != nil && strings.Contains(closeErr.Error(), claudeTaskSentinel) {
				t.Fatalf("unexpected or unredacted Close result: %v", closeErr)
			}
			if attempts.Load() != 1 || len(f.decisions(t)) != 0 || len(f.events(t, "descendant")) != 2 {
				t.Fatalf("a canceled process replied or terminal confirmation was retried: %d, %+v", attempts.Load(), f.events(t, ""))
			}
			rows := readTree(t, f.log, run.TreeID)
			assertClaudeTaskJournalRedacted(t, rows)
			_, output := codexTaskRecords(t, f.codexTaskFixture, run)
			ends := taskOutput(output, "task_end")
			if len(ends) != 1 || ends[0].ReclaimScope != proctree.Tree || ends[0].ReclaimError != "" ||
				ends[0].Event.State != driver.TaskCancelled || ends[0].BackendInterrupted || ends[0].Event.Usage != nil {
				t.Fatalf("child terminal row did not report actual tree reclamation: %+v", ends)
			}
			before := len(f.events(t, ""))
			cold := f.open(t, f.log)
			if confirmationSucceeds {
				requireClaudeReclaimed(t, finishClaudeCase(t, cold, claudePeer(t, cold), run, cancelled))
			} else {
				_, err := cold.Status(localipc.RunParams(run))
				requireCode(t, err, errRunUnresolved)
			}
			if len(f.events(t, "")) != before {
				t.Fatal("cold terminal read launched a Claude process")
			}
		})
	}
}

func TestClaudeMiddleWithdrawalKeepsFirstCleanupCutoff(t *testing.T) {
	const rootInput, leafInput = "Native root", "Native grandchild"
	f := newClaudeCase(t, func(w http.ResponseWriter, input string, last providerapi.Message) {
		if input == leafInput {
			writeSelectionReply(w, "", worktreeTool("ask_user", "leaf-question", `{"question":"Wait for withdrawal"}`))
			return
		}
		if last.Role == providerapi.RoleUser {
			writeSelectionReply(w, "", worktreeTask("middle", fmt.Sprintf(`{"prompt":"Claude middle","model":%q}`, claudeModel)))
			return
		}
		writeSelectionReply(w, "Native root finished")
	})
	actions := append([]claudeAction{{Init: "default"}}, claudeTask("dispatch", "pending", 1,
		claudeFrame{"prompt": leafInput, "model": "test/vendor/native"})...)
	f.script(t, append(actions, claudeAction{Wait: "withdraw-middle"}, claudeWithdraw("dispatch"))...)
	var terminalAppends, confirmations atomic.Int32
	log := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, head int64, kind string, data json.RawMessage) (session.TreeEvent, error) {
		row, err := f.log.AppendEvent(ctx, id, head, kind, data)
		var out outputRecord
		if kind == driverOutput && json.Unmarshal(data, &out) == nil && out.Event.Type == "task_end" {
			terminalAppends.Add(1)
			if err == nil {
				err = session.ErrTreeCommitUnknown
			}
		}
		return row, err
	}, confirm: func(ctx context.Context, id string, candidate session.TreeEvent) (session.TreeEvent, error) {
		if candidate.Type == driverOutput {
			confirmations.Add(1)
		}
		return f.log.ConfirmEvent(ctx, id, candidate)
	}}
	c := f.open(t, log)
	bind := c.bindInteractions
	c.bindInteractions = func(call *scheduledCall, opts *driver.TurnOptions) {
		bind(call, opts)
		if call.parent != nil && call.parent.parent != nil {
			// Simulate a grandchild that takes the full grace period to unwind.
			ask := opts.Ask
			opts.Ask = func(ctx context.Context, req driver.Question) (string, error) {
				answer, err := ask(ctx, req)
				<-call.cleanup.Done()
				return answer, err
			}
		}
	}
	peer := claudePeer(t, c)
	run := handoffStart(t, peer, "start", f.nativeParams(rootInput, nil))
	p := awaitTaskInteraction(t, c, run, localipc.QuestionKind)
	root := codexRootCall(t, c, run)
	c.mu.Lock()
	leaf := root.run.calls[p.TaskID]
	middle := leaf.parent
	c.mu.Unlock()
	if middle.parent != root {
		t.Fatal("fixture did not start a three-level tree")
	}
	f.write(t, "fixture-withdraw-middle", "release")
	awaitProviderGate(t, middle.ctx.Done())
	c.mu.Lock()
	middleReason, leafReason := middle.reason, leaf.reason
	c.mu.Unlock()
	var first driver.Cancellation
	middleDeadline, _ := middle.cleanup.Deadline()
	leafDeadline, _ := leaf.cleanup.Deadline()
	if middleReason != cancelFailure || leafReason != cancelSubtree ||
		!errors.As(context.Cause(middle.ctx), &first) || !middleDeadline.Equal(first.At.Add(closeGrace)) || !leafDeadline.Equal(middleDeadline) {
		t.Fatalf("withdrawal did not set one branch cutoff: %s / %s, %v / %v, cause %v",
			middleReason, leafReason, middleDeadline, leafDeadline, context.Cause(middle.ctx))
	}
	if _, rootHasDeadline := root.cleanup.Deadline(); rootHasDeadline || root.ctx.Err() != nil {
		t.Fatalf("branch withdrawal cancelled healthy root before cutoff: hasDeadline=%t err=%v", rootHasDeadline, root.ctx.Err())
	}
	awaitProviderGate(t, middle.done)
	awaitProviderGate(t, root.done)
	waitTaskLease(t, c, run)
	if time.Now().Before(middleDeadline) || terminalAppends.Load() != 0 || confirmations.Load() != 0 {
		t.Fatalf("branch cleanup escaped its cutoff %v: appends=%d, confirmations=%d",
			middleDeadline, terminalAppends.Load(), confirmations.Load())
	}
	if _, err := c.Status(localipc.RunParams(run)); err == nil {
		t.Fatal("root status stayed active after uncommitted branch cleanup")
	} else {
		requireCode(t, err, errStorage)
	}
	if _, err := c.StartTurn(f.nativeParams("after stop", &run.TreeID)); err == nil {
		t.Fatal("stopped tree accepted a new turn")
	} else {
		requireCode(t, err, errStorage)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	before := len(f.events(t, ""))
	cold := f.open(t, f.log)
	if _, err := cold.Status(localipc.RunParams(run)); err == nil {
		t.Fatal("cold replay resolved a tree with an uncommitted branch terminal")
	} else {
		requireCode(t, err, errRunUnresolved)
	}
	if len(f.events(t, "")) != before {
		t.Fatal("cold unresolved read launched a Claude process")
	}
}
