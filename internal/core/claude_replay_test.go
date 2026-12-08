package core

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestClaudeBackendInterruptionReclaimsAndClearsPending(t *testing.T) {
	for _, tc := range []struct {
		name               string
		pending, omitUsage bool
	}{
		{name: "running"},
		{name: "waiting for approval", pending: true},
		{name: "without usage", omitUsage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaudeCase(t, nil)
			writeCoreRule(t, f.config, "AGENTS.md", "Rules must be applied before the interruption.")
			f.mode(t, claudeInstance, "turn-result-interrupted")
			wantUsage := providerapi.TokenCount(26)
			if tc.pending {
				f.script(t, append(claudeApprovalScript(), claudeAction{Wait: "interrupt"}, claudeResult("interrupted"))...)
				wantUsage = 18
			} else if tc.omitUsage {
				result := claudeResult("interrupted")
				delete(result.Frame, "usage")
				f.script(t, claudeAction{Init: "default"}, result)
				wantUsage = 0
			}
			c := f.open(t, f.log)
			peer := claudePeer(t, c)
			run := handoffStart(t, peer, "start", f.params("interrupted turn", nil))
			if tc.pending {
				awaitTaskInteraction(t, c, run, localipc.ApprovalKind)
				f.write(t, "fixture-interrupt", "interrupt the pending call")
			}
			finish := finishClaudeCase(t, c, peer, run, cancelled)
			requireClaudeReclaimed(t, finish)
			requireClaudeBackendUsage(t, c, run.TreeID, wantUsage)
			if !finish.BackendInterrupted || (finish.Usage == nil) != tc.omitUsage || len(f.decisions(t)) != 0 || len(taskTreeView(t, c, run.TreeID).Pending) != 0 {
				t.Fatalf("backend interruption did not seal and reclaim the Claude root: %+v", finish)
			}
			rows := readTree(t, f.log, run.TreeID)
			markers := 0
			for _, row := range rows {
				if row.Type == taskCancel {
					var cancel taskCancelRecord
					if err := json.Unmarshal(row.Payload, &cancel); err != nil || cancel.TaskID != run.TreeID || cancel.Reason != cancelBackendInterrupted {
						t.Fatalf("incorrect cancellation marker: %s", row.Payload)
					}
					markers++
				}
			}
			if (markers == 1) != tc.pending {
				t.Fatalf("found %d cancellation markers", markers)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			before := len(f.events(t, ""))
			c = f.open(t, f.log)
			if got := finishClaudeCase(t, c, claudePeer(t, c), run, cancelled); !reflect.DeepEqual(got, finish) || len(f.events(t, "")) != before {
				t.Fatalf("cold interruption differs from committed finish: %+v", got)
			}
			requireClaudeBackendUsage(t, c, run.TreeID, wantUsage)
		})
	}
}

func TestClaudeBackendInterruptionSealsBeforeUsageCommit(t *testing.T) {
	f := newClaudeCase(t, nil)
	f.script(t, claudeAction{Init: "default"}, claudeAction{Wait: "interrupt"}, claudeResult("interrupted"))
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var gate sync.Once
	log := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, head int64, kind string, data json.RawMessage) (session.TreeEvent, error) {
		var out outputRecord
		if kind == runFinished || kind == driverOutput && json.Unmarshal(data, &out) == nil && out.Event.Type == "usage" {
			gate.Do(func() {
				close(entered)
				<-release
			})
		}
		return f.log.AppendEvent(ctx, id, head, kind, data)
	}}
	c := f.open(t, log)
	peer := claudePeer(t, c)
	run := handoffStart(t, peer, "start", f.params("interrupt an active turn", nil))
	call := codexRootCall(t, c, run)
	trigger := time.Now()
	f.write(t, "fixture-interrupt", "report interruption")
	select {
	case <-entered:
	case <-time.After(8 * time.Second):
		t.Fatal("the interrupting result did not reach a journal append")
	}
	resultWire[localipc.Empty](t, callWire(t, peer, "cancel", "cancel_run", localipc.RunParams(run)), "cancel")
	var signal driver.Cancellation
	cause := context.Cause(call.ctx)
	cutoff, _ := call.cleanup.Deadline()
	if !errors.As(cause, &signal) || !errors.Is(cause, claude.ErrInterrupted) || signal.At.Before(trigger) ||
		!cutoff.Equal(signal.At.Add(closeGrace)) {
		t.Fatalf("concurrent cancel changed the interruption cause or cleanup deadline: %v, cutoff %v", cause, cutoff)
	}
	unblock()
	finish := finishClaudeCase(t, c, peer, run, cancelled)
	requireClaudeReclaimed(t, finish)
	if !finish.BackendInterrupted || finish.Usage == nil || finish.Usage.TotalTokens != 18 {
		t.Fatalf("interruption lost its terminal usage: %+v", finish)
	}
	for _, row := range readTree(t, f.log, run.TreeID) {
		if row.Type == driverOutput && claudeRecord[outputRecord](t, row).Event.Type == "usage" {
			t.Fatal("interruption recorded a separate usage event")
		}
	}
	requireClaudeBackendUsage(t, c, run.TreeID, 18)
}

func requireClaudeBackendUsage(t *testing.T, c *Core, treeID string, want providerapi.TokenCount) {
	t.Helper()
	tree := c.tree(treeID)
	defer c.releaseTree(tree)
	tree.mu.Lock()
	defer tree.mu.Unlock()
	if got := tree.state.backendUsage(treeID); got.TotalTokens != want {
		t.Fatalf("committed Claude binding usage = %+v, want %d total tokens", got, want)
	}
}

func cloneClaudeTree(t *testing.T, treeID string, rows []session.TreeEvent) *session.TreeLog {
	t.Helper()
	log, err := session.OpenTreeLog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i, row := range rows {
		if _, err := (handoffSeedLog{log}).AppendEvent(t.Context(), treeID, int64(i), row.Type, row.Payload); err != nil {
			t.Fatalf("write test journal row %d (%s): %v", i+1, row.Type, err)
		}
	}
	return log
}

func TestClaudeColdUnfinishedInteractionCannotBeConsumed(t *testing.T) {
	f := newClaudeCase(t, nil)
	f.script(t, append(claudeApprovalScript(), claudeAction{Reply: "shell"}, claudeResult("completed"))...)
	hot := f.open(t, f.log)
	run := handoffStart(t, claudePeer(t, hot), "start", f.params("old generation pending", nil))
	p := awaitTaskInteraction(t, hot, run, localipc.ApprovalKind)
	view := taskTreeView(t, hot, run.TreeID)
	log := cloneClaudeTree(t, run.TreeID, readTree(t, f.log, run.TreeID))
	if err := hot.Close(); err != nil {
		t.Fatal(err)
	}
	before := len(f.events(t, ""))
	cold := f.open(t, log)
	peer, conn := dialClaudePeer(t, cold, 4, "tree", localipc.HumanInteractions)
	if got := taskTreeView(t, cold, run.TreeID); !reflect.DeepEqual(got, view) {
		t.Fatalf("cold unresolved projection = %+v, want %+v", got, view)
	}
	method, params := answerParams(p, "allow")
	if err := localipc.WriteFrame(conn, localipc.Request{InstanceID: hot.InstanceID(), RequestID: "stale", Method: method, Params: params}); err != nil {
		t.Fatal(err)
	}
	handoffWireError(t, readWire(t, peer), "stale", "instance_changed")
	handoffWireError(t, callWire(t, peer, "old-answer", method, params), "old-answer", string(errRunUnresolved))
	handoffWireError(t, callWire(t, peer, "old-detail", localipc.GetInteraction, p), "old-detail", string(errRunUnresolved))
	if len(f.events(t, "")) != before || len(f.decisions(t)) != 0 ||
		countMethod(eventKinds(readTree(t, log, run.TreeID)), interactionAnswered) != 0 {
		t.Fatal("cold query or answer acted on an unfinished interaction from the old generation")
	}
}

func claudeRecord[T any](t *testing.T, row session.TreeEvent) T {
	t.Helper()
	var record T
	if err := json.Unmarshal(row.Payload, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

func claudeRow(t *testing.T, kind string, record any) session.TreeEvent {
	t.Helper()
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	return session.TreeEvent{Type: kind, Payload: data}
}

func TestClaudeColdRejectsCorruptJournal(t *testing.T) {
	f := newClaudeCase(t, nil)
	f.script(t, append(claudeApprovalScript(), claudeAction{Reply: "shell"}, claudeResult("completed"))...)
	hot := f.open(t, f.log)
	peer := claudePeer(t, hot)
	source := handoffStart(t, peer, "native", f.nativeParams("source", nil))
	finishClaudeCase(t, hot, peer, source, completed)
	writeCoreRule(t, f.config, "AGENTS.md", "Rules required for all Claude output and interactions.")
	to := f.switchParams(source.TreeID, claude.ID, claudeModel, new(handoffSentinel))
	proposal := handoffPrepare(t, peer, to)
	applied := handoffStart(t, peer, "handoff", confirmedHandoff(to, proposal, "target"))
	answer := func(run localipc.StartTurnResult, id string) {
		p := awaitTaskInteraction(t, hot, run, localipc.ApprovalKind)
		method, params := answerParams(p, "allow")
		resultWire[localipc.Empty](t, callWire(t, peer, id, method, params), id)
		requireClaudeReclaimed(t, finishClaudeCase(t, hot, peer, run, completed))
	}
	answer(applied, "handoff-answer")
	resumeIdx := len(readTree(t, f.log, source.TreeID))
	resumed := handoffStart(t, peer, "resume", f.params("resume target", &source.TreeID))
	answer(resumed, "resume-answer")
	rows := readTree(t, f.log, source.TreeID)
	if err := hot.Close(); err != nil {
		t.Fatal(err)
	}
	find := func(after int, kind string) int {
		offset := slices.IndexFunc(rows[after:], func(row session.TreeEvent) bool { return row.Type == kind })
		if offset < 0 {
			t.Fatalf("fixture log lacks %s after index %d", kind, after)
		}
		return after + offset
	}
	handoffStartIdx := int(proposal.BaseSeq)
	rulesIdx, applyIdx := find(handoffStartIdx, rulesApplied), find(handoffStartIdx, handoffApplied)
	outputIdx, requestIdx := find(applyIdx, driverOutput), find(applyIdx, interactionRequested)
	answerIdx, finishIdx := find(requestIdx, interactionAnswered), find(requestIdx, runFinished)
	usageOffset := slices.IndexFunc(rows[answerIdx:finishIdx], func(row session.TreeEvent) bool {
		return row.Type == driverOutput && claudeRecord[outputRecord](t, row).Event.Type == "usage"
	})
	if usageOffset < 0 {
		t.Fatal("fixture log lacks a Claude result usage event")
	}
	usageIdx := answerIdx + usageOffset
	resumeRules := find(resumeIdx, rulesApplied)
	nativeStart := claudeRecord[startRecord](t, rows[0])
	nativeFinish := find(0, runFinished)
	sampledAt, err := time.Parse(time.RFC3339Nano, rows[nativeFinish].At)
	if err != nil {
		t.Fatal(err)
	}
	startEdit := func(edit func(*startRecord)) session.TreeEvent {
		record := claudeRecord[startRecord](t, rows[handoffStartIdx])
		edit(&record)
		if record.Handoff != nil {
			record.Handoff.ConfirmationSHA256 = record.Handoff.digest(record.InstanceID, source.TreeID, record.Workspace, record.WorkspaceID,
				driver.Selection(record.Selection))
		}
		return claudeRow(t, runStarted, record)
	}
	requestAt := func(from, at int, edit func(*interactionRequestRecord)) session.TreeEvent {
		record := claudeRecord[interactionRequestRecord](t, rows[from])
		record.ID = strconv.Itoa(at + 1)
		if edit != nil {
			edit(&record)
		}
		return claudeRow(t, interactionRequested, record)
	}
	finishEdit := func(edit func(*finishRecord)) session.TreeEvent {
		record := claudeRecord[finishRecord](t, rows[finishIdx])
		edit(&record)
		return claudeRow(t, runFinished, record)
	}
	interruptedFinish := func(usage providerapi.Usage) session.TreeEvent {
		return finishEdit(func(r *finishRecord) { r.State, r.BackendInterrupted, r.Usage = cancelled, true, &usage })
	}
	forgedChild := session.NewID()
	for _, tc := range []struct {
		name  string
		at    int
		event session.TreeEvent
	}{
		{"invalid UUID", handoffStartIdx, startEdit(func(r *startRecord) { r.Selection.BackendRef = "invalid-uuid" })},
		{"empty UUID", handoffStartIdx, startEdit(func(r *startRecord) { r.Selection.BackendRef = "" })},
		{"resume changed UUID", resumeIdx, func() session.TreeEvent {
			record := claudeRecord[startRecord](t, rows[resumeIdx])
			record.Selection.BackendRef = "25b8502b-277d-47bb-b26e-20d2f7803bc9"
			return claudeRow(t, runStarted, record)
		}()},
		{"resume dropped the registered task tool", resumeIdx, func() session.TreeEvent {
			record := claudeRecord[startRecord](t, rows[resumeIdx])
			record.Selection.Permission &^= driver.Task
			return claudeRow(t, runStarted, record)
		}()},
		{"missing effect", handoffStartIdx, startEdit(func(r *startRecord) { r.Selection.Permission &^= driver.MCP })},
		{"finite steps", handoffStartIdx, startEdit(func(r *startRecord) { r.Budget.Steps, r.Budget.LimitedSteps = 17, true })},
		{"missing rules", handoffStartIdx, startEdit(func(r *startRecord) { r.Rules = nil })},
		{"scheduler version", 0, startEdit(func(r *startRecord) {
			r.Handoff = nil
			r.SchedulerVersion, r.WorktreeVersion, r.InteractionVersion = 0, 0, 0
		})},
		{"interaction version", 0, startEdit(func(r *startRecord) {
			r.Handoff = nil
			r.InteractionVersion = 0
		})},
		{"handoff ahead of rules", rulesIdx, rows[applyIdx]},
		{"output ahead of handoff", applyIdx, rows[outputIdx]},
		{"interaction ahead of handoff", applyIdx, requestAt(requestIdx, applyIdx, nil)},
		{"output ahead of rules", resumeRules, rows[find(resumeRules, driverOutput)]},
		{"interaction ahead of rules", resumeRules, requestAt(find(resumeRules, interactionRequested), resumeRules, nil)},
		{"backend interrupt ahead of rules", resumeRules, claudeRow(t, runFinished, finishRecord{
			RunID: resumed.RunID, State: cancelled, ReclaimScope: proctree.Tree, BackendInterrupted: true,
		})},
		{"incorrect lineage", requestIdx, requestAt(requestIdx, requestIdx, func(r *interactionRequestRecord) { r.Lineage[0].AdmissionSeq-- })},
		{"repeated consumption", answerIdx + 1, rows[answerIdx]},
		{"Claude child was prebound at creation", nativeFinish, claudeRow(t, taskAdmitted, taskAdmissionRecord{
			RunID: source.RunID, ParentID: source.TreeID, ParentSeq: 1, TaskID: forgedChild, Depth: 1,
			Op: "create", Source: hostTask, SampledAt: utcTime(sampledAt),
			Remaining: *nativeStart.Budget, Budget: *nativeStart.Budget, WorktreeMode: inheritWorktree,
			Selection: selectionRecord(driver.Selection{Driver: claude.ID, Provider: claudeInstance, Model: claudeModel,
				Role: driver.RoleGeneral, RequestedMode: driver.Agent, Mode: driver.Agent, Permission: driver.MutatingEffects, BackendRef: forgedChild}),
		})},
		{"missing reclaim scope", finishIdx, finishEdit(func(r *finishRecord) { r.ReclaimScope = "" })},
		{"unconfirmed without cause", finishIdx, finishEdit(func(r *finishRecord) { r.State, r.ReclaimScope = failed, proctree.Unconfirmed })},
		{"root only marked completed", finishIdx, finishEdit(func(r *finishRecord) { r.ReclaimScope, r.ReclaimError = proctree.RootOnly, "fixture failure" })},
		{"completed with backend interrupt", finishIdx, finishEdit(func(r *finishRecord) { r.BackendInterrupted = true })},
		{"non-interrupted finish with usage", usageIdx, finishEdit(func(r *finishRecord) {
			r.Usage = &providerapi.Usage{InputTokens: 1, TotalTokens: 1}
		})},
		{"interrupted finish with negative usage", usageIdx, interruptedFinish(providerapi.Usage{InputTokens: -1})},
		{"interrupted finish with inconsistent total", usageIdx, interruptedFinish(providerapi.Usage{CacheReadTokens: 2, TotalTokens: 1})},
		{"interrupted finish with already recorded usage", finishIdx, interruptedFinish(providerapi.Usage{InputTokens: 1, TotalTokens: 1})},
		{"interrupted finish omits usage after already recording usage", finishIdx, finishEdit(func(r *finishRecord) {
			r.State, r.BackendInterrupted, r.Usage = cancelled, true, nil
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := cloneClaudeTree(t, source.TreeID, append(slices.Clone(rows[:tc.at]), tc.event))
			beforeClaude, beforeCodex, beforeNative := len(f.events(t, "")), len(f.trace(t)), f.engines.Load()
			cold := f.open(t, log)
			bad := claudePeer(t, cold)
			handoffWireError(t, callWire(t, bad, "bad", localipc.GetTurnHandoff, localipc.RunParams(applied)), "bad", "storage_error")
			if len(f.events(t, "")) != beforeClaude || len(f.trace(t)) != beforeCodex || f.engines.Load() != beforeNative {
				t.Fatal("corrupted journal opened a backend")
			}
		})
	}
}
