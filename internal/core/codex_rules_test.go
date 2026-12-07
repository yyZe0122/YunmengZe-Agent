package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/core/testdata/codexfixture"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestCodexRulesDeliveryAcrossTurns(t *testing.T) {
	f := newCodexInstall(t).scenario(t, "", "")
	hook := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, seq int64, typ string, p json.RawMessage) (session.TreeEvent, error) {
		event, err := f.log.AppendEvent(ctx, id, seq, typ, p)
		if err == nil && typ == rulesApplied {
			err = codexfixture.AppendRecord(filepath.Join(f.work, codexfixture.TraceFile), codexfixture.Record{Method: "receipt-committed"})
		}
		return event, err
	}}
	core, _ := f.core(t, hook, allowFixturePolicy)
	params := f.params()
	var runs []localipc.StartTurnResult
	var wantTexts, wantHashes []string
	for _, text := range []string{"规则甲", "规则乙", ""} {
		path := filepath.Join(f.config, providerconfig.AgentsFilename)
		if text == "" {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		sel := driver.Selection{Driver: "codex", Provider: "work", Model: "work/vendor/model", Role: driver.RoleGeneral}
		bundle, err := providerconfig.ResolveRules(f.config, f.work, sel)
		if err != nil {
			t.Fatal(err)
		}
		wantTexts = append(wantTexts, bundle.Text)
		if text != "" {
			wantHashes = append(wantHashes, bundle.SHA256())
		} else {
			wantHashes = append(wantHashes, "")
		}
		run := f.start(t, core, params)
		runs = append(runs, run)
		f.finish(t, run, completed)
		params.SessionID = &run.TreeID
	}
	var observedTexts, observedHashes, sequence []string
	for _, row := range f.trace(t) {
		switch row.Method {
		case "inject":
			observedTexts = append(observedTexts, row.Text)
			observedHashes = append(observedHashes, row.Hash)
			if row.Thread != codexfixture.Thread {
				t.Fatalf("rules went to thread %s", row.Thread)
			}
		case "inject-ack", "receipt-committed", "turn/start":
			sequence = append(sequence, row.Method)
		}
	}
	want := []string{"inject-ack", "receipt-committed", "turn/start", "inject-ack", "receipt-committed", "turn/start", "inject-ack", "turn/start"}
	if !slices.Equal(observedTexts, wantTexts) || !slices.Equal(observedHashes, wantHashes) || !slices.Equal(sequence, want) {
		t.Fatalf("developer input or receipt order was incorrect: %v, hashes %v", sequence, observedHashes)
	}
	before := len(f.methods(t))
	if err := core.Close(); err != nil {
		t.Fatal(err)
	}
	cold, _ := f.core(t, f.log, allowFixturePolicy)
	for i, run := range runs {
		wantState := driver.RulesApplied
		if i == 2 {
			wantState = driver.RulesEmpty
		}
		got := queryRules(t, cold, run, 0)
		var rules rulesRecord
		if len(got) != 1 || got[0].State != wantState || json.Unmarshal(got[0].Rules, &rules) != nil || rules.Delivery.Method != driver.DriverInput {
			t.Fatalf("round %d cold rule delivery = %+v", i, got)
		}
	}
	if len(f.methods(t)) != before {
		t.Fatal("rule replay launched a backend")
	}
	for _, row := range readCodexTree(t, f.log, runs[0].TreeID) {
		if strings.Contains(string(row.Payload), "规则") || strings.Contains(string(row.Payload), "supersede all previous StarsCode rules") {
			t.Fatal("rule body or declaration was stored in the Core event log")
		}
	}
}

func TestCodexBackendInterruptRequiresAppliedRulesOnCommitAndReplay(t *testing.T) {
	f := newCodexInstall(t).scenario(t, "gate-rules", "")
	if err := os.WriteFile(filepath.Join(f.config, providerconfig.AgentsFilename), []byte("rules needing acknowledgement"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _ := f.core(t, f.log, allowFixturePolicy)
	run := f.start(t, c, f.params())
	f.awaitMethod(t, "inject")
	bad := finishRecord{
		RunID: run.RunID, State: cancelled, BackendInterrupted: true,
		ReclaimScope: proctree.Tree, Error: "Codex interrupted the turn",
	}
	tree := c.tree(run.TreeID)
	defer c.releaseTree(tree)
	prefix := readCodexTree(t, f.log, run.TreeID)
	tree.mu.Lock()
	err := c.commit(t.Context(), tree, runFinished, bad)
	tree.mu.Unlock()
	requireCode(t, err, errStorage)
	if after := readCodexTree(t, f.log, run.TreeID); !reflect.DeepEqual(after, prefix) {
		t.Fatal("the rejected backend interrupt wrote to the log")
	}

	params := localipc.RunParams{TreeID: run.TreeID, RunID: run.RunID}
	if err := c.CancelRun(params); err != nil {
		t.Fatal(err)
	}
	if finish := f.finish(t, run, cancelled); finish.BackendInterrupted || slices.Contains(f.methods(t), "turn/start") {
		t.Fatalf("host cancellation during injection = %+v, trace %v", finish, f.methods(t))
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	healthy, _ := f.core(t, f.log, allowFixturePolicy)
	requireStatus(t, healthy, params, cancelled)

	log, err := session.OpenTreeLog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range prefix {
		if _, err := log.AppendEvent(t.Context(), run.TreeID, row.Seq-1, row.Type, row.Payload); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.AppendEvent(t.Context(), run.TreeID, int64(len(prefix)), runFinished, raw); err != nil {
		t.Fatal(err)
	}
	cold, _ := f.core(t, log, allowFixturePolicy)
	_, err = cold.Status(params)
	requireCode(t, err, errStorage)
}

func TestCodexRulesFailuresDoNotStartInference(t *testing.T) {
	install := newCodexInstall(t)
	for _, mode := range []string{"inject-error", "inject-lost", "inject-malformed", "receipt-write-error", "receipt-unknown", "start-write-error"} {
		t.Run(mode, func(t *testing.T) {
			f := install.scenario(t, mode, "")
			if err := os.WriteFile(filepath.Join(f.config, providerconfig.AgentsFilename), []byte("rules requiring acknowledgment"), 0o600); err != nil {
				t.Fatal(err)
			}
			hook := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, seq int64, typ string, p json.RawMessage) (session.TreeEvent, error) {
				switch {
				case mode == "receipt-write-error" && typ == rulesApplied, mode == "start-write-error" && typ == runStarted:
					return session.TreeEvent{}, errors.New("fixture store refused publication")
				case mode == "receipt-unknown" && typ == rulesApplied:
					return session.TreeEvent{Seq: seq + 1, Type: typ, Payload: p}, session.ErrTreeCommitUnknown
				default:
					return f.log.AppendEvent(ctx, id, seq, typ, p)
				}
			}}
			c, _ := f.core(t, hook, allowFixturePolicy)
			if mode == "start-write-error" {
				_, err := c.StartTurn(f.params())
				requireCode(t, err, errStorage)
				methods := f.methods(t)
				if !slices.Contains(methods, "thread/start") || !slices.Contains(methods, "eof") ||
					slices.Contains(methods, "thread/inject_items") || slices.Contains(methods, "turn/start") {
					t.Fatalf("a handle acquired before the failed start was not closed: %v", methods)
				}
				return
			}
			run := f.start(t, c, f.params())
			if strings.HasPrefix(mode, "inject-") {
				f.finish(t, run, failed)
			} else {
				f.awaitMethod(t, "eof")
			}
			_ = c.Close()
			before := f.methods(t)
			if slices.Contains(before, "turn/start") || countMethod(before, "thread/inject_items") != 1 {
				t.Fatalf("failed injection or receipt started inference or retried: %v", before)
			}
			cold, _ := f.core(t, f.log, allowFixturePolicy)
			got := queryRules(t, cold, run, 0)
			if len(got) != 1 || got[0].State != driver.RulesPrepared || !reflect.DeepEqual(before, f.methods(t)) {
				t.Fatalf("cold rules after failure = %+v", got)
			}
			for _, row := range readCodexTree(t, f.log, run.TreeID) {
				if row.Type == rulesApplied || row.Type == driverOutput {
					t.Fatalf("failed rule application recorded %s", row.Type)
				}
			}
		})
	}
}

func TestCodexRejectsMisboundAndDuplicateRulesReceipts(t *testing.T) {
	f := newCodexInstall(t).scenario(t, "gate-rules", "")
	if err := os.WriteFile(filepath.Join(f.config, providerconfig.AgentsFilename), []byte("receipt-binding rule"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _ := f.core(t, f.log, allowFixturePolicy)
	run := f.start(t, c, f.params())
	f.awaitMethod(t, "inject")
	var hash string
	for _, row := range f.trace(t) {
		if row.Method == "inject" {
			hash = row.Hash
		}
	}
	tree := c.tree(run.TreeID)
	defer c.releaseTree(tree)
	root := tree.lease.Load().root
	requireCode(t, c.ruleReceipt(root, root.ref.Seq+1)(hash), errStorage)
	requireCode(t, c.ruleReceipt(root, root.ref.Seq)(strings.Repeat("0", 64)), errStorage)
	f.write(t, ".allow-inject", "release")
	f.awaitMethod(t, "turn/start")
	requireCode(t, c.ruleReceipt(root, root.ref.Seq)(hash), errStorage)
	f.write(t, ".allow-completion", "release")
	f.finish(t, run, completed)

	events := readCodexTree(t, f.log, run.TreeID)
	index := slices.IndexFunc(events, func(row session.TreeEvent) bool { return row.Type == rulesApplied })
	var receipt rulesReceiptRecord
	if index < 0 || json.Unmarshal(events[index].Payload, &receipt) != nil {
		t.Fatal("missing genuine receipt")
	}
	for _, test := range []struct {
		name   string
		change func(*rulesReceiptRecord)
	}{
		{"duplicate", nil},
		{"wrong hash", func(r *rulesReceiptRecord) { r.SHA256 = strings.Repeat("0", 64) }},
		{"wrong start", func(r *rulesReceiptRecord) { r.StartSeq++ }},
		{"wrong run", func(r *rulesReceiptRecord) { r.RunID = session.NewID() }},
		{"wrong task", func(r *rulesReceiptRecord) { r.TaskID = session.NewID() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			log, err := session.OpenTreeLog(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			bad := receipt
			count := index
			if test.change == nil {
				count++
			} else {
				test.change(&bad)
			}
			for _, row := range events[:count] {
				if _, err := log.AppendEvent(t.Context(), run.TreeID, row.Seq-1, row.Type, row.Payload); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := json.Marshal(bad)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := log.AppendEvent(t.Context(), run.TreeID, int64(count), rulesApplied, raw); err != nil {
				t.Fatal(err)
			}
			cold, _ := f.core(t, log, allowFixturePolicy)
			_, err = cold.TurnRules(localipc.TurnRulesParams{TreeID: run.TreeID, RunID: run.RunID})
			requireCode(t, err, errStorage)
		})
	}
}
