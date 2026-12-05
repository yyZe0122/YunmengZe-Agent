package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func recordedRuleSelection(ref string, permission driver.Permission) selectionRecord {
	return selectionRecord(driver.Selection{
		Driver: driver.NativeID, Provider: "test", Model: "test/model", Role: driver.RoleGeneral,
		RequestedMode: driver.Agent, Mode: driver.Agent, Permission: permission, BackendRef: ref,
	})
}

func ruleFixtureBundle(t *testing.T, config, workspace string) driver.RuleBundle {
	t.Helper()
	const block = "<!-- starscode:block sample -->\n%s\n<!-- starscode:end -->"
	writeCoreRule(t, config, "AGENTS.md", "global facts\n"+strings.Replace(block, "%s", "overridden", 1))
	writeCoreRule(t, workspace, ".starscode/AGENTS.md", strings.Replace(block, "%s", "project facts", 1))
	bundle, err := providerconfig.ResolveRules(config, workspace, driver.Selection{Driver: driver.NativeID})
	if err != nil {
		t.Fatal(err)
	}
	return bundle
}

func TestTurnRulesColdReplayMixedHistoryAndRepeatedTasks(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	path, _, identity, err := resolveWorkspace(workspace)
	if err != nil {
		t.Fatal(err)
	}
	bundle := ruleFixtureBundle(t, config, workspace)
	summary := rulesRecord(bundle.Summary())
	log, err := session.OpenTreeLog(config)
	if err != nil {
		t.Fatal(err)
	}
	tree, leaf, instance := session.NewID(), session.NewID(), session.NewID()
	legacy, selected, current := session.NewID(), session.NewID(), session.NewID()
	root := startRecord{RunID: legacy, InstanceID: instance, Workspace: path, WorkspaceID: identity}
	child := outputRecord{RunID: legacy, Event: driver.Event{Type: "task_start", TaskID: leaf, Text: driver.RoleGeneral}}
	appendSelectionTestRow(t, log, tree, 0, runStarted, root)
	appendSelectionTestRow(t, log, tree, 1, driverOutput, child)
	appendSelectionTestRow(t, log, tree, 2, runFinished, finishRecord{RunID: legacy, State: completed})
	root.RunID, root.Selection = selected, recordedRuleSelection(tree, driver.AllEffects)
	child.RunID, child.Selection = selected, recordedRuleSelection(leaf, driver.MutatingEffects)
	appendSelectionTestRow(t, log, tree, 3, runStarted, root)
	appendSelectionTestRow(t, log, tree, 4, driverOutput, child)
	appendSelectionTestRow(t, log, tree, 5, runFinished, finishRecord{RunID: selected, State: completed})
	root.RunID, root.Rules = current, &summary
	child.RunID, child.Rules = current, &summary
	appendSelectionTestRow(t, log, tree, 6, runStarted, root)
	appendSelectionTestRow(t, log, tree, 7, rulesApplied, rulesReceiptRecord{RunID: current, TaskID: tree, StartSeq: 7, SHA256: summary.SHA256})
	appendSelectionTestRow(t, log, tree, 8, driverOutput, child)
	appendSelectionTestRow(t, log, tree, 9, rulesApplied, rulesReceiptRecord{RunID: current, TaskID: leaf, StartSeq: 9, SHA256: summary.SHA256})
	appendSelectionTestRow(t, log, tree, 10, driverOutput, outputRecord{RunID: current, Event: driver.Event{Type: "task_end", TaskID: leaf, Text: failed}})
	appendSelectionTestRow(t, log, tree, 11, driverOutput, child)
	for _, file := range []string{filepath.Join(config, "AGENTS.md"), filepath.Join(workspace, ".starscode", "AGENTS.md")} {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	stored, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range readTree(t, log, tree) {
		if _, err := time.Parse(time.RFC3339Nano, row.At); err != nil || !strings.HasSuffix(row.At, "Z") ||
			bytes.Contains(row.Payload, []byte("project facts")) || bytes.Contains(row.Payload, []byte("global facts")) {
			t.Fatalf("unexpected tree record %+v", row)
		}
	}
	l := newTestListener()
	c := startTestCore(t, config, l, log, func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
		t.Error("cold rules query opened the Engine")
		return nil, errors.New("unexpected Engine")
	})
	peer := versionedPeer(t, l, 2, localipc.TurnRules)
	for _, run := range []struct {
		id     string
		starts []int64
		states []string
	}{
		{legacy, []int64{1, 2}, []string{localipc.RulesUnrecorded, localipc.RulesUnrecorded}},
		{selected, []int64{4, 5}, []string{localipc.RulesUnrecorded, localipc.RulesUnrecorded}},
		{current, []int64{7, 9, 12}, []string{driver.RulesApplied, driver.RulesApplied, driver.RulesPrepared}},
	} {
		params := localipc.TurnRulesParams{TreeID: tree, RunID: run.id}
		for i, seq := range run.starts {
			next := resultWire[localipc.TurnRulesResult](t, callWire(t, peer, "page", localipc.TurnRules, params), "page")
			taskID := leaf
			if i == 0 {
				taskID = tree
			}
			var wantRules []byte
			if run.id == current {
				wantRules = stored
			}
			if len(next) != 1 || next[0].TaskID != taskID || next[0].StartSeq != seq || next[0].State != run.states[i] || !bytes.Equal(next[0].Rules, wantRules) {
				t.Fatalf("run %s, after %d: %+v", run.id, params.AfterSeq, next)
			}
			params.AfterSeq = next[0].StartSeq
		}
		if end := resultWire[localipc.TurnRulesResult](t, callWire(t, peer, "end", localipc.TurnRules, params), "end"); end == nil || len(end) != 0 {
			t.Fatalf("run %s: expected end array, got %+v", run.id, end)
		}
	}
	for _, minor := range []uint32{0, 1} {
		old := versionedPeer(t, l, minor, "tree", localipc.TurnRules)
		boundary := subscribeWire(t, old, "progress", tree, 0)
		view, ok := readWire(t, old).(localipc.Snapshot)
		if !ok || boundary.Mode != "snapshot" || boundary.HeadSeq != 12 || view.View.Seq != 12 || len(view.View.TreeState) != 2 {
			t.Fatalf("1.%d historical subscription = %+v, %+v", minor, boundary, view)
		}
		if err := old.Send("denied", localipc.TurnRules, localipc.TurnRulesParams{TreeID: tree, RunID: current}); err != (localipc.Error{RequestID: "denied", Code: "unsupported_command"}) {
			t.Fatalf("1.%d rules query = %v", minor, err)
		}
	}
	if c.snapshot != nil || len(c.workspaces) != 0 {
		t.Fatal("historical rule query loaded inference dependencies")
	}
}

func TestTurnRulesReplayRejectsDamagedSummaries(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	path, _, identity, err := resolveWorkspace(workspace)
	if err != nil {
		t.Fatal(err)
	}
	bundle := ruleFixtureBundle(t, config, workspace)
	for _, fault := range []string{
		"null rules", "missing field", "nested null", "nested missing", "repeated field", "unknown field", "wrong type",
		"path", "order", "duplicate source", "overflow summary", "bad override reference", "bad override chain",
		"rune allocation", "priority", "truncate flag", "byte size", "hash", "initial state", "initial method",
	} {
		t.Run(fault, func(t *testing.T) {
			log := session.NewMemoryTreeLog()
			tree, run := session.NewID(), session.NewID()
			summary := rulesRecord(bundle.Summary())
			switch fault {
			case "path":
				summary.Sources[0].File = "../AGENTS.md"
			case "order":
				summary.Sources[0], summary.Sources[1] = summary.Sources[1], summary.Sources[0]
			case "duplicate source":
				summary.Sources = append(summary.Sources, summary.Sources[1])
			case "overflow summary":
				summary.Overrides[0].Name = strings.Repeat("a", driver.MaxRuleSummaryBytes)
			case "bad override reference":
				summary.Overrides[0].From = driver.GlobalRoleRules
			case "bad override chain":
				summary.Overrides = append(summary.Overrides, summary.Overrides[0])
			case "rune allocation":
				summary.Sources[0].KeptRunes++
			case "priority":
				summary.Sources[0].MergedRunes, summary.Sources[0].KeptRunes = 8_000, 8_001
				summary.Sources[1].MergedRunes, summary.Sources[1].KeptRunes = 8_001, 7_999
				summary.Truncated, summary.Bytes = true, 40_000
			case "truncate flag":
				summary.Truncated = true
			case "byte size":
				summary.Bytes = 1
			case "hash":
				summary.SHA256 = strings.Repeat("A", 64)
			case "initial state":
				summary.Delivery.State = driver.RulesApplied
			case "initial method":
				summary.Delivery.Method = driver.DriverInput
			}
			raw, err := json.Marshal(summary)
			if err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "null rules":
				raw = []byte(`null`)
			case "missing field":
				raw = bytes.Replace(raw, []byte(`"truncated":false,`), nil, 1)
			case "nested null":
				raw = bytes.Replace(raw, []byte(`"cleared":false`), []byte(`"cleared":null`), 1)
			case "nested missing":
				raw = bytes.Replace(raw, []byte(`,"cleared":false`), nil, 1)
			case "repeated field":
				raw = bytes.Replace(raw, []byte(`"truncated":false`), []byte(`"truncated":true,"truncated":false`), 1)
			case "unknown field":
				raw = bytes.Replace(raw, []byte(`"truncated":false`), []byte(`"truncated":false,"text":"leaked"`), 1)
			case "wrong type":
				raw = bytes.Replace(raw, []byte(`"truncated":false`), []byte(`"truncated":"false"`), 1)
			}
			appendSelectionTestRow(t, log, tree, 0, runStarted, map[string]any{
				"run_id": run, "instance_id": session.NewID(), "workspace": path, "workspace_id": identity,
				"selection": recordedRuleSelection(tree, driver.AllEffects), "rules": json.RawMessage(raw),
			})
			assertDamagedRuleTree(t, config, log, tree, run)
		})
	}
}

func TestTurnRulesReplayRejectsWrongReceiptsAndFormatDowngrade(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	path, _, identity, err := resolveWorkspace(workspace)
	if err != nil {
		t.Fatal(err)
	}
	summary := rulesRecord(ruleFixtureBundle(t, config, workspace).Summary())
	for _, fault := range []string{
		"root downgrade", "missing leaf rules", "rules on ordinary event", "receipt for old start", "receipt explicit null",
		"wrong run", "cross-leaf", "wrong hash", "repeated receipt", "receipt for earlier invocation", "receipt after task end",
	} {
		t.Run(fault, func(t *testing.T) {
			log := session.NewMemoryTreeLog()
			tree, run, first, second := session.NewID(), session.NewID(), session.NewID(), session.NewID()
			var seq int64
			appendRow := func(kind string, record any) {
				t.Helper()
				appendSelectionTestRow(t, log, tree, seq, kind, record)
				seq++
			}
			root := startRecord{RunID: run, InstanceID: session.NewID(), Workspace: path, WorkspaceID: identity,
				Selection: recordedRuleSelection(tree, driver.AllEffects), Rules: &summary}
			task := func(id string) outputRecord {
				return outputRecord{RunID: run, Event: driver.Event{Type: "task_start", TaskID: id, Text: driver.RoleGeneral},
					Selection: recordedRuleSelection(id, driver.MutatingEffects), Rules: &summary}
			}
			if fault == "receipt for old start" {
				root.Rules = nil
			}
			appendRow(runStarted, root)
			receipt := rulesReceiptRecord{RunID: run, TaskID: tree, StartSeq: seq, SHA256: summary.SHA256}
			switch fault {
			case "root downgrade":
				appendRow(runFinished, finishRecord{RunID: run, State: completed})
				root.RunID, root.Rules = session.NewID(), nil
				appendRow(runStarted, root)
			case "missing leaf rules":
				child := task(first)
				child.Rules = nil
				appendRow(driverOutput, child)
			case "rules on ordinary event":
				appendRow(driverOutput, outputRecord{RunID: run, Event: driver.Event{Type: "delta"}, Rules: &summary})
			case "receipt explicit null":
				appendRow(rulesApplied, map[string]any{"run_id": run, "task_id": tree, "start_seq": nil, "sha256": summary.SHA256})
			case "wrong run":
				receipt.RunID = session.NewID()
				appendRow(rulesApplied, receipt)
			case "cross-leaf", "receipt for earlier invocation", "receipt after task end":
				appendRow(driverOutput, task(first))
				receipt.TaskID, receipt.StartSeq = first, seq
				if fault == "cross-leaf" {
					appendRow(driverOutput, task(second))
					receipt.TaskID = second
				} else {
					appendRow(driverOutput, outputRecord{RunID: run, Event: driver.Event{Type: "task_end", TaskID: first, Text: failed}})
					if fault == "receipt for earlier invocation" {
						appendRow(driverOutput, task(first))
					}
				}
				appendRow(rulesApplied, receipt)
			case "wrong hash":
				receipt.SHA256 = strings.Repeat("b", 64)
				appendRow(rulesApplied, receipt)
			case "repeated receipt":
				appendRow(rulesApplied, receipt)
				appendRow(rulesApplied, receipt)
			case "receipt for old start":
				appendRow(rulesApplied, receipt)
			}
			assertDamagedRuleTree(t, config, log, tree, run)
		})
	}
}

func assertDamagedRuleTree(t *testing.T, config string, log *session.TreeLog, tree, run string) {
	t.Helper()
	l := newTestListener()
	c := startTestCore(t, config, l, log, func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
		t.Error("a corrupt summary reached the Engine")
		return nil, errors.New("unexpected Engine")
	})
	_, err := c.Status(localipc.RunParams{TreeID: tree, RunID: run})
	requireCode(t, err, errStorage)
	peer := versionedPeer(t, l, 2, localipc.TurnRules)
	frame := callWire(t, peer, "query", localipc.TurnRules, localipc.TurnRulesParams{TreeID: tree, RunID: run})
	if frame != (localipc.Error{RequestID: "query", Code: "storage_error"}) {
		t.Fatalf("damaged rule query = %+v", frame)
	}
}
