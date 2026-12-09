package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/acp"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/driver/codex"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func acpJournalStart(t *testing.T, config, workspace, treeID, driverID string) startRecord {
	t.Helper()
	path, _, id, err := resolveWorkspace(workspace)
	if err != nil {
		t.Fatal(err)
	}
	selected := driver.Selection{Driver: driverID, Role: driver.RoleGeneral, RequestedMode: driver.Agent,
		Mode: driver.Agent, Permission: driver.MutatingEffects}
	var profile *acpProfileRecord
	switch driverID {
	case driver.NativeID:
		selected.Provider, selected.Model, selected.BackendRef, selected.Permission = "test", "test/model", treeID, driver.AllEffects
	case codex.ID:
		selected.Provider, selected.Model, selected.BackendRef = "codex", "codex/chat", "01d68446-757b-454f-a46c-f820adc86493"
	case claude.ID:
		selected.Provider, selected.Model, selected.BackendRef = "claude", "claude/chat", "01d68446-757b-454f-a46c-f820adc86493"
	case acp.ID:
		selected.Provider, selected.Model, selected.BackendRef = "kimi", acpTestModel, acpTestRef
		profile = &acpProfileRecord{Name: "kimi-code", Version: "2.9.1"}
	}
	bundle, err := providerconfig.ResolveRules(config, path, selected)
	if err != nil {
		t.Fatal(err)
	}
	rules := rulesRecord(bundle.Summary())
	if rules.Bytes == 0 {
		rules.Delivery.State = driver.RulesEmpty
	}
	return startRecord{RunID: session.NewID(), InstanceID: session.NewID(), Workspace: path, WorkspaceID: id,
		Selection: selectionRecord(selected), ACPProfile: profile, Rules: &rules,
		Limits: &treeLimits{MaxDepth: 3, MaxTreeNodes: 16}, Budget: &budgetRecord{Duration: time.Minute},
		SchedulerVersion: schedulerVersion, WorktreeVersion: worktreeVersion, InteractionVersion: interactionVersion}
}

func TestACPRecordedReferencePreservesEscapedUnicode(t *testing.T) {
	config, workspace, treeID := t.TempDir(), t.TempDir(), session.NewID()
	begin := claudeRow(t, runStarted, acpJournalStart(t, config, workspace, treeID, acp.ID))
	begin.Payload = bytes.Replace(begin.Payload, []byte(acpTestRef), []byte(` \ufffd\ud83e\uddcc / `), 1)
	decoded, err := decodeTreeRecord(begin)
	if err != nil {
		t.Fatal(err)
	}
	if ref := decoded.(startRecord).Selection.BackendRef; ref != " \uFFFD🧌 / " {
		t.Fatalf("decoded reference = %q", ref)
	}
}

func TestACPColdRejectsCorruptJournal(t *testing.T) {
	config, workspace, treeID := t.TempDir(), t.TempDir(), session.NewID()
	begin := acpJournalStart(t, config, workspace, treeID, acp.ID)
	executing := taskStateRecord{RunID: begin.RunID, TaskID: treeID, Seq: 1, State: running}
	request := interactionRequestRecord{interactionRecord: interactionRecord{RunID: begin.RunID, TaskID: treeID, Kind: localipc.ApprovalKind,
		ID: "3", Lineage: []localipc.LineageEntry{{TaskID: treeID, AdmissionSeq: 1}}}, Effects: new(driver.Shell)}
	decision := interactionAnswerRecord{interactionRecord: request.interactionRecord, Decision: new(driver.Allow)}
	finished := finishRecord{RunID: begin.RunID, State: completed, ReclaimScope: proctree.Tree}
	next := begin
	next.RunID = session.NewID()
	rows := []session.TreeEvent{
		claudeRow(t, runStarted, begin), claudeRow(t, taskState, executing),
		claudeRow(t, interactionRequested, request), claudeRow(t, interactionAnswered, decision),
		claudeRow(t, taskState, executing), claudeRow(t, runFinished, finished), claudeRow(t, runStarted, next),
	}
	base := cloneClaudeTree(t, treeID, rows)
	c := startTestCore(t, config, newTestListener(), base, noACPBackend(t))
	requireStatus(t, c, localipc.RunParams{TreeID: treeID, RunID: begin.RunID}, completed)
	startEdit := func(edit func(*startRecord)) session.TreeEvent {
		b := begin
		edit(&b)
		return claudeRow(t, runStarted, b)
	}
	nextEdit := func(edit func(*startRecord)) session.TreeEvent {
		b := next
		edit(&b)
		return claudeRow(t, runStarted, b)
	}
	finishEdit := func(edit func(*finishRecord)) session.TreeEvent {
		b := finished
		edit(&b)
		return claudeRow(t, runFinished, b)
	}
	output := func(typ string, usage *providerapi.Usage) session.TreeEvent {
		return claudeRow(t, driverOutput, outputRecord{RunID: begin.RunID, Event: driver.Event{Type: typ, Usage: usage}})
	}
	badLineage := request
	badLineage.Lineage = []localipc.LineageEntry{{TaskID: treeID, AdmissionSeq: 2}}
	usage := &providerapi.Usage{InputTokens: 1, TotalTokens: 1}
	for _, tc := range []struct {
		name string
		at   int
		row  session.TreeEvent
	}{
		{"empty reference", 0, startEdit(func(r *startRecord) { r.Selection.BackendRef = "" })},
		{"control in reference", 0, startEdit(func(r *startRecord) { r.Selection.BackendRef = "a\u0085b" })},
		{"oversized reference", 0, startEdit(func(r *startRecord) { r.Selection.BackendRef = strings.Repeat("x", 4097) })},
		{"unpaired Unicode escape", 0, session.TreeEvent{Type: runStarted, Payload: bytes.Replace(
			rows[0].Payload, []byte(acpTestRef), []byte(`agent/\ud800`), 1)}},
		{"trimmed resume reference", 6, nextEdit(func(r *startRecord) { r.Selection.BackendRef = strings.TrimSpace(acpTestRef) })},
		{"resume changed model", 6, nextEdit(func(r *startRecord) { r.Selection.Model = "kimi/other" })},
		{"resume changed instance", 6, nextEdit(func(r *startRecord) { r.Selection.Provider, r.Selection.Model = "alternate", "alternate/chat" })},
		{"mode", 0, startEdit(func(r *startRecord) {
			r.Selection.Mode, r.Selection.RequestedMode = driver.Plan, driver.Plan
			r.Selection.Permission = 0
		})},
		{"permission missing MCP", 0, startEdit(func(r *startRecord) { r.Selection.Permission &^= driver.MCP })},
		{"permission includes Task", 0, startEdit(func(r *startRecord) { r.Selection.Permission |= driver.Task })},
		{"step limit", 0, startEdit(func(r *startRecord) { r.Budget = &budgetRecord{Duration: time.Minute, Steps: 1, LimitedSteps: true} })},
		{"missing interaction version", 0, startEdit(func(r *startRecord) { r.InteractionVersion = 0 })},
		{"wrong interaction version", 0, startEdit(func(r *startRecord) { r.InteractionVersion = interactionVersion + 1 })},
		{"missing profile", 0, startEdit(func(r *startRecord) { r.ACPProfile = nil })},
		{"unknown profile", 0, startEdit(func(r *startRecord) { r.ACPProfile = &acpProfileRecord{Name: "unknown", Version: "2.9.1"} })},
		{"changed version", 0, startEdit(func(r *startRecord) { r.ACPProfile = &acpProfileRecord{Name: "kimi-code", Version: "2.9.2"} })},
		{"resume changed profile", 6, nextEdit(func(r *startRecord) { r.ACPProfile = &acpProfileRecord{} })},
		{"forged interaction lineage", 2, claudeRow(t, interactionRequested, badLineage)},
		{"repeated decision", 4, rows[3]},
		{"billing output", 2, output("usage", usage)},
		{"empty billing output", 2, output("usage", nil)},
		{"usage on output", 2, output("text", usage)},
		{"usage on finish", 5, finishEdit(func(r *finishRecord) { r.Usage = usage })},
		{"usage on interrupted finish", 5, finishEdit(func(r *finishRecord) { r.State, r.BackendInterrupted, r.Usage = cancelled, true, usage })},
		{"unknown reclaim scope", 5, finishEdit(func(r *finishRecord) { r.ReclaimScope = "unknown" })},
		{"missing reclaim scope", 5, finishEdit(func(r *finishRecord) { r.ReclaimScope = "" })},
		{"unconfirmed without cause", 5, finishEdit(func(r *finishRecord) { r.State, r.ReclaimScope = failed, proctree.Unconfirmed })},
		{"root only marked completed", 5, finishEdit(func(r *finishRecord) { r.ReclaimScope, r.ReclaimError = proctree.RootOnly, "fixture failure" })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := cloneClaudeTree(t, treeID, append(slices.Clone(rows[:tc.at]), tc.row))
			cold := startTestCore(t, config, newTestListener(), log, noACPBackend(t))
			_, err := cold.Status(localipc.RunParams{TreeID: treeID, RunID: begin.RunID})
			requireCode(t, err, errStorage)
			requireNoACPCoreDir(t, config, "auth")
		})
	}
}

func TestACPColdRejectsForgedAdmission(t *testing.T) {
	config, workspace, treeID := t.TempDir(), t.TempDir(), session.NewID()
	begin := acpJournalStart(t, config, workspace, treeID, driver.NativeID)
	selected := acpJournalStart(t, config, workspace, treeID, acp.ID).Selection
	selected.BackendRef = ""
	rows := []session.TreeEvent{
		claudeRow(t, runStarted, begin),
		claudeRow(t, taskState, taskStateRecord{RunID: begin.RunID, TaskID: treeID, Seq: 1, State: running}),
		claudeRow(t, taskAdmitted, taskAdmissionRecord{
			RunID: begin.RunID, TaskID: session.NewID(), ParentID: treeID, ParentSeq: 1, Depth: 1, Op: "create", Source: hostTask,
			Selection: selected, SampledAt: utcTime(time.Now().UTC()), Remaining: *begin.Budget, Budget: *begin.Budget, WorktreeMode: inheritWorktree,
		}),
	}
	c := startTestCore(t, config, newTestListener(), cloneClaudeTree(t, treeID, rows), noACPBackend(t))
	_, err := c.Status(localipc.RunParams{TreeID: treeID, RunID: begin.RunID})
	requireCode(t, err, errStorage)
	requireNoACPCoreDir(t, config, "auth")
}

func TestACPRuleReceiptsAndUsageAgreeHotAndCold(t *testing.T) {
	for _, named := range []bool{true, false} {
		name := "generic"
		if named {
			name = "kimi-code"
		}
		t.Run(name, func(t *testing.T) {
			config, workspace, treeID := t.TempDir(), t.TempDir(), session.NewID()
			writeCoreRule(t, config, "AGENTS.md", "A fixture system rule.")
			begin := acpJournalStart(t, config, workspace, treeID, acp.ID)
			if !named {
				begin.ACPProfile = &acpProfileRecord{}
			}
			executing := taskStateRecord{RunID: begin.RunID, TaskID: treeID, Seq: 1, State: running}
			receipt := rulesReceiptRecord{RunID: begin.RunID, TaskID: treeID, StartSeq: 1, SHA256: begin.Rules.SHA256}
			run := localipc.RunParams{TreeID: treeID, RunID: begin.RunID}
			log, err := session.OpenTreeLog(config)
			if err != nil {
				t.Fatal(err)
			}
			hot := startTestCore(t, config, newTestListener(), handoffSeedLog{log}, noACPBackend(t))
			tree := hot.tree(treeID)
			defer hot.releaseTree(tree)
			tree.mu.Lock()
			func() {
				defer tree.mu.Unlock()
				tree.state = emptyTree(treeID)
				for _, item := range []struct {
					typ string
					row any
				}{{runStarted, begin}, {taskState, executing}} {
					if err := hot.commit(t.Context(), tree, item.typ, item.row); err != nil {
						t.Fatal(err)
					}
				}
				err := hot.commit(t.Context(), tree, rulesApplied, receipt)
				if named {
					requireCode(t, err, errStorage)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range []driver.Event{{Type: "usage"}, {Type: "text", Usage: &providerapi.Usage{}}} {
					requireCode(t, hot.commit(t.Context(), tree, driverOutput, outputRecord{RunID: run.RunID, Event: e}), errStorage)
				}
				badFinish := finishRecord{RunID: run.RunID, State: completed, ReclaimScope: proctree.Tree, Usage: &providerapi.Usage{}}
				requireCode(t, hot.commit(t.Context(), tree, runFinished, badFinish), errStorage)
				badFinish.Usage, badFinish.ReclaimScope = nil, proctree.RootOnly
				requireCode(t, hot.commit(t.Context(), tree, runFinished, badFinish), errStorage)
			}()
			if named {
				rows := append(readTree(t, log, treeID), claudeRow(t, rulesApplied, receipt))
				log = cloneClaudeTree(t, treeID, rows)
			}
			cold := startTestCore(t, config, newTestListener(), log, noACPBackend(t))
			got, err := cold.TurnRules(localipc.TurnRulesParams{TreeID: run.TreeID, RunID: run.RunID})
			if named {
				requireCode(t, err, errStorage)
			} else if err != nil || len(got) != 1 || got[0].State != driver.RulesApplied {
				t.Fatalf("cold rule summary = %+v, %v", got, err)
			}
		})
	}
}

func TestACPTerminalUnknownCommitConfirmsOnlyCandidate(t *testing.T) {
	for _, outcome := range []string{"exact", "different row", "failed confirmation"} {
		t.Run(outcome, func(t *testing.T) {
			config, workspace, treeID := t.TempDir(), t.TempDir(), session.NewID()
			log := session.NewMemoryTreeLog()
			var candidate session.TreeEvent
			var attempts, confirmations int
			hook := logHook{TreeLog: log}
			hook.append = func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
				row, err := log.AppendEvent(ctx, id, seq, typ, raw)
				if typ != runFinished || err != nil {
					return row, err
				}
				attempts++
				if outcome == "different row" {
					row.At = "2000-01-01T00:00:00Z"
				}
				candidate = row
				return row, session.ErrTreeCommitUnknown
			}
			hook.confirm = func(ctx context.Context, id string, row session.TreeEvent) (session.TreeEvent, error) {
				confirmations++
				if id != treeID || row.Seq != candidate.Seq || row.At != candidate.At ||
					row.Type != candidate.Type || !bytes.Equal(row.Payload, candidate.Payload) {
					t.Errorf("confirmed %+v on %s, want exact candidate %+v", row, id, candidate)
				}
				if outcome == "failed confirmation" {
					return session.TreeEvent{}, errors.New("fixture directory sync failed")
				}
				return log.ConfirmEvent(ctx, id, row)
			}
			c := startTestCore(t, config, newTestListener(), hook, noACPBackend(t))
			begin := acpJournalStart(t, config, workspace, treeID, acp.ID)
			tree := c.tree(treeID)
			defer c.releaseTree(tree)
			tree.mu.Lock()
			func() {
				defer tree.mu.Unlock()
				tree.state = emptyTree(treeID)
				for _, item := range []struct {
					typ string
					row any
				}{{runStarted, begin}, {taskState, taskStateRecord{RunID: begin.RunID, TaskID: treeID, Seq: 1, State: running}}} {
					if err := c.commit(t.Context(), tree, item.typ, item.row); err != nil {
						t.Fatal(err)
					}
				}
				err := c.commit(t.Context(), tree, runFinished, finishRecord{RunID: begin.RunID, State: completed, ReclaimScope: proctree.Tree})
				if outcome == "exact" {
					if err != nil || tree.state.view.Seq != 3 {
						t.Fatalf("exact terminal candidate was not published: %v", err)
					}
				} else {
					requireCode(t, err, errStorage)
					requireCode(t, tree.problem, errStorage)
					if tree.state.view.Seq != 2 {
						t.Fatal("unconfirmed candidate was published")
					}
				}
			}()
			if attempts != 1 || confirmations != 1 {
				t.Fatalf("terminal appends=%d confirmations=%d", attempts, confirmations)
			}
			if outcome != "exact" {
				_, err := c.Status(localipc.RunParams{TreeID: treeID, RunID: begin.RunID})
				requireCode(t, err, errStorage)
			}
		})
	}
}

func TestACPKimiEmptyContinuationAfterNonEmptyRuleRejectsSuccessAndOutput(t *testing.T) {
	config, workspace, treeID := t.TempDir(), t.TempDir(), session.NewID()
	writeCoreRule(t, config, "AGENTS.md", "A fixture system rule.")
	first := acpJournalStart(t, config, workspace, treeID, acp.ID)
	emptyConfig := t.TempDir()
	second := acpJournalStart(t, emptyConfig, workspace, treeID, acp.ID)
	second.Selection = first.Selection
	second.ACPProfile = first.ACPProfile

	base := []session.TreeEvent{
		claudeRow(t, runStarted, first),
		claudeRow(t, taskState, taskStateRecord{RunID: first.RunID, TaskID: treeID, Seq: 1, State: running}),
		claudeRow(t, runFinished, finishRecord{RunID: first.RunID, State: failed, Error: "rules_error", ReclaimScope: proctree.Tree}),
		claudeRow(t, runStarted, second),
		claudeRow(t, taskState, taskStateRecord{RunID: second.RunID, TaskID: treeID, Seq: 4, State: running}),
	}
	validRows := append(slices.Clone(base), claudeRow(t, runFinished, finishRecord{
		RunID: second.RunID, State: failed, Error: "rules_error", ReclaimScope: proctree.Tree,
	}))
	coldValid := startTestCore(t, config, newTestListener(), cloneClaudeTree(t, treeID, validRows), noACPBackend(t))
	status, err := coldValid.Status(localipc.RunParams{TreeID: treeID, RunID: second.RunID})
	if err != nil || status.State != failed {
		t.Fatalf("cold failed continuation = %+v, %v", status, err)
	}

	for _, tc := range []struct {
		name  string
		extra []session.TreeEvent
	}{
		{
			name: "forged completed finish",
			extra: []session.TreeEvent{
				claudeRow(t, runFinished, finishRecord{RunID: second.RunID, State: completed, ReclaimScope: proctree.Tree}),
			},
		},
		{
			name: "forged output",
			extra: []session.TreeEvent{
				claudeRow(t, driverOutput, outputRecord{RunID: second.RunID, Event: driver.Event{Type: "delta", Text: "forged"}}),
			},
		},
		{
			name: "forged interaction",
			extra: []session.TreeEvent{
				claudeRow(t, interactionRequested, interactionRequestRecord{
					interactionRecord: interactionRecord{
						RunID: second.RunID, TaskID: treeID, Kind: localipc.ApprovalKind,
						ID: "6", Lineage: []localipc.LineageEntry{{TaskID: treeID, AdmissionSeq: 4}},
					},
					Effects: new(driver.Shell),
				}),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := append(slices.Clone(base), tc.extra...)
			cold := startTestCore(t, config, newTestListener(), cloneClaudeTree(t, treeID, rows), noACPBackend(t))
			_, err := cold.Status(localipc.RunParams{TreeID: treeID, RunID: second.RunID})
			requireCode(t, err, errStorage)
		})
	}
}
