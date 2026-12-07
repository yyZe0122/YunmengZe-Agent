package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestHandoffColdReplayAndCorruptCommitBoundaries(t *testing.T) {
	f := newHandoffCase(t, nil)
	writeCoreRule(t, f.config, "AGENTS.md", "Receipt dependency used to exercise replay.")
	f.setBehavior(t, "handoff-lost-ack")
	c, l, peer := f.open(t, f.log)
	source := handoffStart(t, peer, "source", f.nativeParams("original native input", nil))
	handoffFinish(t, c, l, source, completed)
	to := f.switchParams(source.TreeID, "codex", "work/vendor/failed-attempt", new(handoffSentinel))
	first := handoffPrepare(t, peer, to)
	failedRun := handoffStart(t, peer, "first-attempt", confirmedHandoff(to, first, "unacknowledged delivery"))
	handoffFinish(t, c, l, failedRun, failed)
	failedView := handoffQueryRun(t, peer, failedRun)
	assertHandoffBinding(t, failedView, first.Source.Selection, false)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c, l, peer = f.open(t, f.log)
	launched, engines := len(f.trace(t)), f.engines.Load()
	assertHandoffBinding(t, handoffQueryRun(t, peer, failedRun), first.Source.Selection, false)
	if len(f.trace(t)) != launched || f.engines.Load() != engines {
		t.Fatal("cold failed-attempt query opened a backend")
	}
	continueOld := handoffStart(t, peer, "original-resume", f.nativeParams("resume original", &source.TreeID))
	handoffFinish(t, c, l, continueOld, completed)
	if req := userMessages(f.requestsSeen()[1]); !slices.Equal(req, []string{"original native input", "resume original"}) {
		t.Fatal("cold recovery of the failed attempt targeted the wrong root")
	}
	to.Model = "work/vendor/valid-attempt"
	second := handoffPrepare(t, peer, to)
	prefix := make(map[string][]byte)
	for _, name := range []string{"events.jsonl", "commit.json", "io.lock"} {
		data, err := os.ReadFile(filepath.Join(f.config, "platform", "v2", "trees", source.TreeID, name))
		if err != nil {
			t.Fatal(err)
		}
		prefix[name] = data
	}

	f.setup.ReuseThread = failedView.Target.BackendRef
	f.setBehavior(t, "")
	priorInputs := countMethod(f.methods(t), "turn/start")
	reply := callWire(t, peer, "reuse-failed-ref", "start_turn", confirmedHandoff(to, second, "never submitted"))
	handoffWireError(t, reply, "reuse-failed-ref", "binding_mismatch")
	if countMethod(f.methods(t), "thread/start") != 2 || countMethod(f.methods(t), "turn/start") != priorInputs ||
		int64(len(readTree(t, f.log, source.TreeID))) != second.BaseSeq {
		t.Fatal("an Open returning a historical reference ran a turn or advanced the log")
	}
	f.setup.ReuseThread = ""
	f.setBehavior(t, "hold")
	cancelledRun := handoffStart(t, peer, "second-attempt", confirmedHandoff(to, second, "accepted delivery"))
	waitCodexFixture(t, func() bool {
		return handoffQueryRun(t, peer, cancelledRun).State == localipc.HandoffApplied
	})
	resultWire[localipc.Empty](t, callWire(t, peer, "cancel", "cancel_run", localipc.RunParams(cancelledRun)), "cancel")
	handoffFinish(t, c, l, cancelledRun, cancelled)
	cancelledView := handoffQueryRun(t, peer, cancelledRun)
	savedRows := readTree(t, f.log, source.TreeID)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c, l, peer = f.open(t, f.log)
	launched, engines = len(f.trace(t)), f.engines.Load()
	assertHandoffBinding(t, handoffQueryRun(t, peer, cancelledRun), second.Source.Selection, true)
	if len(f.trace(t)) != launched || f.engines.Load() != engines {
		t.Fatal("cold applied-cancelled query opened a backend")
	}
	f.setBehavior(t, "")
	newResume := handoffStart(t, peer, "new-resume", f.nativeParams("resume accepted target", &source.TreeID))
	handoffFinish(t, c, l, newResume, completed)
	if got := f.officialHistory(t, cancelledView.Target); !slices.Equal(got,
		[]string{handoffMessage(handoffSentinel, "accepted delivery"), "resume accepted target"}) {
		t.Fatal("cold continuation of an applied then cancelled handoff used the wrong UUID")
	}

	for _, name := range []string{
		"source anchor", "base sequence", "target model", "target reference", "historical reference",
		"body bytes", "body digest", "confirmation digest", "plaintext field", "receipt start sequence", "receipt order",
		"receipt digest", "duplicate receipt", "different run receipt", "complete without receipt",
		"backend interrupt without receipt", "unconfirmed error after receipt", "unconfirmed change of binding",
	} {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp(filepath.Dir(f.config), "replay-")
			if err != nil {
				t.Fatal(err)
			}
			bad, err := session.OpenTreeLog(dir)
			if err != nil {
				t.Fatal(err)
			}
			treeDir := filepath.Join(dir, "platform", "v2", "trees", source.TreeID)
			if err := os.MkdirAll(treeDir, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, data := range prefix {
				if err := os.WriteFile(filepath.Join(treeDir, name), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			seq := second.BaseSeq
			hasMutation := false
			for _, row := range savedRows {
				if row.Seq <= second.BaseSeq {
					continue
				}
				kind, data := row.Type, row.Payload
				var replacement any
				switch kind {
				case runStarted:
					var start startRecord
					if err := json.Unmarshal(data, &start); err != nil {
						t.Fatal(err)
					}
					replacement = &start
					switch name {
					case "source anchor":
						start.Handoff.Source.Seq--
					case "base sequence":
						start.Handoff.BaseSeq--
					case "target model":
						start.Selection.Model = "work/vendor/forged"
					case "target reference":
						start.Selection.BackendRef = "01234567-0000-4000-8000-000000000000"
					case "historical reference":
						start.Selection.BackendRef = failedView.Target.BackendRef
					case "body bytes":
						start.Handoff.Bytes++
					case "body digest":
						start.Handoff.SHA256 = emptyRuleHash
					case "confirmation digest":
						start.Handoff.ConfirmationSHA256 = emptyRuleHash
					case "plaintext field":
						var fields map[string]json.RawMessage
						if err := json.Unmarshal(data, &fields); err != nil {
							t.Fatal(err)
						}
						var handoff map[string]any
						if err := json.Unmarshal(fields["handoff"], &handoff); err != nil {
							t.Fatal(err)
						}
						handoff["body"] = handoffSentinel
						fields["handoff"], _ = json.Marshal(handoff)
						replacement = fields
					case "unconfirmed change of binding":
						start.Handoff = nil
					default:
						replacement = nil
					}
				case rulesApplied:
					if name == "receipt order" {
						for _, later := range savedRows {
							if later.Seq > row.Seq && later.Type == handoffApplied {
								kind, data = later.Type, later.Payload
								hasMutation = true
								break
							}
						}
					}
				case handoffApplied:
					var receipt handoffReceiptRecord
					if err := json.Unmarshal(data, &receipt); err != nil {
						t.Fatal(err)
					}
					switch name {
					case "receipt start sequence":
						receipt.StartSeq++
						replacement = receipt
					case "receipt digest":
						receipt.SHA256 = emptyRuleHash
						replacement = receipt
					case "different run receipt":
						receipt.RunID = failedRun.RunID
						replacement = receipt
					case "complete without receipt":
						kind = runFinished
						replacement = finishRecord{RunID: cancelledRun.RunID, ReclaimScope: proctree.Tree, State: completed}
					case "backend interrupt without receipt":
						kind = runFinished
						replacement = finishRecord{RunID: cancelledRun.RunID, ReclaimScope: proctree.Tree, State: cancelled, BackendInterrupted: true}
					case "unconfirmed error after receipt":
						appendSelectionTestRow(t, bad, source.TreeID, seq, kind, receipt)
						seq++
						kind = runFinished
						replacement = finishRecord{RunID: cancelledRun.RunID, ReclaimScope: proctree.Tree, State: failed, Error: string(driver.HandoffUnconfirmed)}
					case "duplicate receipt":
						appendSelectionTestRow(t, bad, source.TreeID, seq, kind, receipt)
						seq++
						hasMutation = true
					}
				}
				if replacement != nil {
					data, err = json.Marshal(replacement)
					if err != nil {
						t.Fatal(err)
					}
					hasMutation = true
				}
				// The real file log encodes valid CRC and commit-head metadata
				// for each injected row, independently of Core's reducer.
				if _, err := bad.AppendEvent(t.Context(), source.TreeID, seq, kind, data); err != nil {
					t.Fatal(err)
				}
				seq++
				if hasMutation && (name != "target reference" || row.Type == handoffApplied) {
					break
				}
			}
			if !hasMutation {
				t.Fatal("test fixture never reached the selected corruption")
			}
			launched, engines := len(f.trace(t)), f.engines.Load()
			_, _, badPeer := f.open(t, bad)
			// Corrupted disk metadata must fail by replay, even when the
			// requested run is older than the damaged record.
			reply := callWire(t, badPeer, "bad", localipc.GetTurnHandoff, localipc.RunParams(failedRun))
			handoffWireError(t, reply, "bad", "storage_error")
			if len(f.trace(t)) != launched || f.engines.Load() != engines {
				t.Fatal("corrupted replay opened a backend")
			}
		})
	}
}
