package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/core/testdata/codexfixture"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestCodexHostInterleavedThreadUsageUsesItsOwnHistory(t *testing.T) {
	f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{
		"one":     {Tokens: 11, UsageGate: ".usage-one", NextTokens: 15, Text: "first thread"},
		"two":     {Tokens: 100, UsageGate: ".usage-two", NextTokens: 104, Text: "second thread"},
		"hot-one": {Tokens: 17}, "hot-two": {Tokens: 114},
		"cold-one": {Tokens: 20}, "cold-two": {Tokens: 124},
	})
	var bindings atomic.Pointer[map[string]string]
	provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, input string, last providerapi.Message) {
		if last.Role != providerapi.RoleUser {
			writeSelectionReply(w, "root result")
			return
		}
		if input == "new" {
			writeSelectionReply(w, "", worktreeTask("one", `{"prompt":"one","model":"work/vendor/one","independent":true}`),
				worktreeTask("two", `{"prompt":"two","model":"work/vendor/two","independent":true}`))
			return
		}
		ids := *bindings.Load()
		writeSelectionReply(w, "", worktreeTask("one", fmt.Sprintf(`{"prompt":%q,"task_id":%q,"independent":true}`, input+"-one", ids["work/vendor/one"])),
			worktreeTask("two", fmt.Sprintf(`{"prompt":%q,"task_id":%q,"independent":true}`, input+"-two", ids["work/vendor/two"])))
	})
	f.configFor(t, provider.URL, schedulerChat(2, 1, 8, 0), "test/vendor/native", true)
	c, listener := f.open(t, f.log, worktreeTestHooks{})
	first := worktreeStart(t, c, f.work, "new", nil)
	waitCodexFixture(t, func() bool {
		_, rows := codexTaskRecords(t, f, first)
		return countChildUsage(rows) == 2
	})
	f.write(t, ".usage-one", "release first thread")
	waitCodexFixture(t, func() bool {
		_, rows := codexTaskRecords(t, f, first)
		return countChildUsage(rows) == 3 && len(taskOutput(rows, "task_end")) == 1
	})
	f.write(t, ".usage-two", "release second thread")
	awaitTurn(t, listener, first, completed)
	waitTaskLease(t, c, first)
	_, outputs := codexTaskRecords(t, f, first)
	ids, threads := map[string]string{}, map[string]string{}
	for _, out := range taskOutput(outputs, "task_start") {
		ids[out.Selection.Model], threads[out.Selection.Model] = out.Event.TaskID, out.Selection.BackendRef
	}
	one, two := ids["work/vendor/one"], ids["work/vendor/two"]
	if one == "" || two == "" || threads["work/vendor/one"] == threads["work/vendor/two"] {
		t.Fatalf("expected two bindings within one Codex instance: %+v / %+v", ids, threads)
	}
	assertMixedUsage(t, outputs, map[string]int{one: 15, two: 104})
	bindings.Store(&ids)
	for _, input := range []string{"hot", "cold"} {
		if input == "cold" {
			view := taskTreeView(t, c, first.TreeID)
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			c, listener = f.open(t, f.log, worktreeTestHooks{})
			traceHead := len(f.trace(t))
			if got := taskTreeView(t, c, first.TreeID); !reflect.DeepEqual(got, view) || len(c.workspaces) != 0 || len(f.trace(t)) != traceHead {
				t.Fatalf("replaying usage opened a backend or changed its view: %+v", got)
			}
		}
		run := worktreeStart(t, c, f.work, input, &first.TreeID)
		awaitTurn(t, listener, run, completed)
		waitTaskLease(t, c, run)
		admissions, outputs := codexTaskRecords(t, f, run)
		if len(admissions) != 2 {
			t.Fatalf("wrong number of resumed threads: %+v", admissions)
		}
		for _, admit := range admissions {
			if admit.Op != "resume" || admit.TaskID != ids[admit.Selection.Model] ||
				admit.Selection.BackendRef != threads[admit.Selection.Model] || admit.Selection.Permission != driver.MutatingEffects {
				t.Fatalf("leaf binding changed on resume: %+v", admit)
			}
		}
		delta := 2
		if input == "cold" {
			delta = 3
		}
		assertMixedUsage(t, outputs, map[string]int{one: delta, two: 10})
	}
	for _, record := range f.trace(t) {
		if (record.Method == "thread/start" || record.Method == "thread/resume") && record.DynamicTools != "" {
			t.Fatalf("leaf thread acquired dynamic tools: %+v", record)
		}
	}
	if countMethod(f.methods(t), "thread/start") != 2 || countMethod(f.methods(t), "thread/resume") != 4 {
		t.Fatalf("a resumed task used a replacement thread: %v", f.methods(t))
	}
}

func countChildUsage(rows []outputRecord) int {
	count := 0
	for _, row := range rows {
		if row.Event.Type == "usage" && row.Event.TaskID != "" && row.Event.Usage != nil {
			count++
		}
	}
	return count
}

func assertMixedUsage(t *testing.T, output []outputRecord, want map[string]int) {
	t.Helper()
	got := make(map[string]int)
	for _, row := range taskOutput(output, "usage") {
		if _, relevant := want[row.Event.TaskID]; relevant {
			got[row.Event.TaskID] += int(row.Event.Usage.InputTokens)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("usage across threads = %+v, want %+v", got, want)
	}
}

func assertMixedReplayRejectsCorruption(t *testing.T, f codexTaskFixture, start localipc.StartTurnResult, middle string) {
	t.Helper()
	rows := readCodexTree(t, f.log, start.TreeID)
	for _, fixture := range []struct {
		name   string
		mutate func(any) any
	}{
		{"start binding", func(value any) any {
			if row, ok := value.(outputRecord); ok && row.Event.Type == "task_start" && row.Event.TaskID == middle {
				row.Selection.BackendRef = ""
				return row
			}
			return nil
		}},
		{"resume binding", func(value any) any {
			if row, ok := value.(taskAdmissionRecord); ok && row.TaskID == middle && row.Op == "resume" {
				row.Selection.BackendRef = codexfixture.AltThread
				return row
			}
			return nil
		}},
		{"rules start sequence", func(value any) any {
			if row, ok := value.(rulesReceiptRecord); ok && row.TaskID == middle {
				row.StartSeq--
				return row
			}
			return nil
		}},
		{"lineage", func(value any) any {
			if row, ok := value.(interactionRequestRecord); ok && len(row.Lineage) == 3 {
				row.Lineage[1].AdmissionSeq++
				return row
			}
			return nil
		}},
		{"finite budget", func(value any) any {
			if row, ok := value.(taskAdmissionRecord); ok && row.TaskID == middle {
				row.Budget.Steps, row.Budget.LimitedSteps = 1, true
				return row
			}
			return nil
		}},
		{"terminal", func(value any) any {
			if row, ok := value.(outputRecord); ok && row.Event.Type == "task_end" && row.Event.TaskID == middle {
				row.Event.State = driver.TaskCancelled
				return row
			}
			return nil
		}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			bad := session.NewMemoryTreeLog()
			mutated := false
			for _, row := range rows {
				if !mutated {
					record, err := decodeVersionedTreeRecord(row, interactionVersion)
					if err != nil {
						t.Fatal(err)
					}
					if corrupt := fixture.mutate(record); corrupt != nil {
						row.Payload, err = json.Marshal(corrupt)
						if err != nil {
							t.Fatal(err)
						}
						mutated = true
					}
				}
				if _, err := bad.AppendEvent(t.Context(), start.TreeID, row.Seq-1, row.Type, row.Payload); err != nil {
					t.Fatal(err)
				}
			}
			if !mutated {
				t.Fatal("no applicable record for the corrupted replay")
			}
			before := len(f.trace(t))
			c, _ := f.open(t, bad, worktreeTestHooks{})
			_, err := c.Status(localipc.RunParams(start))
			requireCode(t, err, errStorage)
			if len(f.trace(t)) != before || len(c.workspaces) != 0 {
				t.Fatal("cold corruption check started a backend")
			}
		})
	}
	assertRejectedCodexPrefixes(t, f, start, middle, rows)
}

func assertRejectedCodexPrefixes(t *testing.T, f codexTaskFixture, start localipc.StartTurnResult, parent string, rows []session.TreeEvent) {
	t.Helper()
	for _, test := range []struct{ name, detail string }{
		{"admission before rules receipt", "Codex task admission requires confirmed per-turn rules"},
		{"waiting with two children", "a Codex call must yield to exactly one child"},
		{"successful child with failure text", "invalid committed Codex child finish details"},
		{"failed child with completed text", "invalid committed Codex child finish details"},
	} {
		t.Run(test.name, func(t *testing.T) {
			bad := session.NewMemoryTreeLog()
			before := len(f.trace(t))
			checkCold := func(code localipc.CommandError, detail string) {
				t.Helper()
				c, _ := f.open(t, bad, worktreeTestHooks{})
				_, err := c.Status(localipc.RunParams(start))
				requireCode(t, err, code)
				if detail != "" && !strings.Contains(err.Error(), detail) {
					t.Fatalf("replay rejected a different invariant: %v", err)
				}
				if len(f.trace(t)) != before || len(c.workspaces) != 0 {
					t.Fatal("cold prefix check started a backend")
				}
			}
			var seq, extraChild int64
			for _, row := range rows {
				record, err := decodeVersionedTreeRecord(row, interactionVersion)
				if err != nil {
					t.Fatal(err)
				}
				var extra *taskAdmissionRecord
				violation := false
				switch rec := record.(type) {
				case rulesReceiptRecord:
					if test.name == "admission before rules receipt" && rec.TaskID == parent {
						continue
					}
				case taskAdmissionRecord:
					if rec.ParentID != parent {
						break
					}
					switch test.name {
					case "admission before rules receipt":
						violation = true
					case "waiting with two children":
						rec.TaskID = session.NewID()
						rec.Selection.BackendRef = rec.TaskID
						extra = &rec
					}
				case taskStateRecord:
					if test.name == "waiting with two children" && rec.TaskID == parent && rec.State == waiting {
						if extraChild == 0 || len(rec.Children) != 1 {
							t.Fatalf("expected two distinct, valid admissions before mutating waiting: %+v", rec)
						}
						rec.Children = append(rec.Children, extraChild)
						record, violation = rec, true
					}
				case outputRecord:
					if rec.Event.TaskID == parent && rec.Event.Type == "task_end" && rec.Event.State == driver.TaskCompleted {
						switch test.name {
						case "successful child with failure text":
							rec.Event.Text = "Codex turn failed"
							record, violation = rec, true
						case "failed child with completed text":
							rec.Event.State = driver.TaskFailed
							record, violation = rec, true
						}
					}
				}
				if violation {
					checkCold(errRunUnresolved, "")
					appendSelectionTestRow(t, bad, start.TreeID, seq, row.Type, record)
					checkCold(errStorage, test.detail)
					return
				}
				if _, err := bad.AppendEvent(t.Context(), start.TreeID, seq, row.Type, row.Payload); err != nil {
					t.Fatal(err)
				}
				seq++
				if extra != nil {
					appendSelectionTestRow(t, bad, start.TreeID, seq, taskAdmitted, *extra)
					seq++
					extraChild = seq
				}
			}
			t.Fatal("no susceptible row in the successful Codex task tree")
		})
	}
}

func TestCodexHostChildStartAndRuleReceiptsGateInference(t *testing.T) {
	for _, mode := range []string{"known refusal", "confirmed start", "unconfirmed start", "official-child", "inject-error", "receipt refusal", "interrupted"} {
		t.Run(mode, func(t *testing.T) {
			turn := codexfixture.HostTurn{Text: "child response"}
			if mode == "interrupted" {
				turn.Behavior = mode
			}
			f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{"child": turn})
			f.setBehavior(t, mode)
			provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, _ string, last providerapi.Message) {
				if last.Role == providerapi.RoleUser {
					writeSelectionReply(w, "", worktreeTask("child", `{"prompt":"child","model":"work/vendor/model"}`))
					return
				}
				writeSelectionReply(w, "parent result")
			})
			f.configFor(t, provider.URL, schedulerChat(1, 2, 8, 0), "test/vendor/native", true)
			writeCoreRule(t, f.config, "AGENTS.md", "Apply the child rule before inference")
			var unknownStart atomic.Int64
			var confirmCount atomic.Int32
			hook := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
				if typ == rulesApplied && mode == "receipt refusal" {
					var receipt rulesReceiptRecord
					if json.Unmarshal(raw, &receipt) == nil && receipt.TaskID != id {
						return session.TreeEvent{}, session.ErrInvalidTreeInput
					}
				}
				if typ == driverOutput {
					var out outputRecord
					if json.Unmarshal(raw, &out) == nil && out.Event.Type == "task_start" {
						switch mode {
						case "known refusal":
							return session.TreeEvent{}, session.ErrInvalidTreeInput
						case "confirmed start", "unconfirmed start":
							row, err := f.log.AppendEvent(ctx, id, seq, typ, raw)
							if err == nil {
								unknownStart.Store(row.Seq)
								err = session.ErrTreeCommitUnknown
							}
							return row, err
						}
					}
				}
				return f.log.AppendEvent(ctx, id, seq, typ, raw)
			}, confirm: func(ctx context.Context, id string, candidate session.TreeEvent) (session.TreeEvent, error) {
				if candidate.Seq == unknownStart.Load() {
					confirmCount.Add(1)
					if mode == "unconfirmed start" {
						return session.TreeEvent{}, errors.New("fixture failed to confirm the official binding")
					}
					if countMethod(f.methods(t), "thread/inject_items") != 0 {
						t.Error("official rules injection preceded confirmation of the child binding")
					}
				}
				return f.log.ConfirmEvent(ctx, id, candidate)
			}}
			c, l := f.open(t, hook, worktreeTestHooks{})
			run := worktreeStart(t, c, f.work, "root", nil)
			if mode == "unconfirmed start" {
				waitTaskLease(t, c, run)
				_, err := c.Status(localipc.RunParams(run))
				requireCode(t, err, errStorage)
				if confirmCount.Load() != 1 || countMethod(f.methods(t), "eof") != 1 || countMethod(f.methods(t), "thread/inject_items") != 0 {
					t.Fatalf("unconfirmed start escaped its cutoff: %v", f.methods(t))
				}
				cold, _ := f.open(t, f.log, worktreeTestHooks{})
				_, err = cold.Status(localipc.RunParams(run))
				requireCode(t, err, errRunUnresolved)
				return
			}
			awaitTurn(t, l, run, completed)
			waitTaskLease(t, c, run)
			admissions, output := codexTaskRecords(t, f, run)
			childStarts, childEnds := taskOutput(output, "task_start"), taskOutput(output, "task_end")
			if len(admissions) != 1 || countMethod(f.methods(t), "eof") != 1 {
				t.Fatalf("child startup did not retire its handle: %+v / %v", admissions, f.methods(t))
			}
			calls := countMethod(f.methods(t), "turn/start")
			switch mode {
			case "known refusal", "official-child":
				if calls != 0 || countMethod(f.methods(t), "thread/inject_items") != 0 || len(childStarts) != 0 || len(childEnds) != 0 ||
					taskTreeView(t, c, run.TreeID).TreeState[1].State != failed {
					t.Fatalf("failed binding started a turn: %+v / %v", output, f.methods(t))
				}
			case "confirmed start":
				if calls != 1 || confirmCount.Load() != 1 || len(childStarts) != 1 || len(childEnds) != 1 ||
					childEnds[0].Event.State != driver.TaskCompleted {
					t.Fatalf("successful confirmation did not allow a turn: %+v / %v", output, f.methods(t))
				}
			case "interrupted":
				if calls != 1 || len(childEnds) != 1 || !childEnds[0].BackendInterrupted ||
					childEnds[0].Event.State != driver.TaskCancelled || childEnds[0].ReclaimScope != proctree.Tree {
					t.Fatalf("backend interruption did not have a typed terminal event: %+v", childEnds)
				}
				cold, _ := f.open(t, f.log, worktreeTestHooks{})
				requireStatus(t, cold, localipc.RunParams(run), completed)
			default:
				if calls != 0 || len(childStarts) != 1 || len(childEnds) != 1 || childEnds[0].Event.State != driver.TaskFailed {
					t.Fatalf("failed child rule delivery reached inference: %+v / %v", output, f.methods(t))
				}
			}
		})
	}
}
