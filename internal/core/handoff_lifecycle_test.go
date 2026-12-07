package core

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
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

func TestHandoffCodexDeliveryAndCommitFailures(t *testing.T) {
	for _, tc := range []struct {
		name, behavior, faultAt, fault, state string
		injections, inputs                    int
		applied                               bool
	}{
		{name: "known start refusal", faultAt: runStarted, fault: "refuse"},
		{name: "unknown start confirmed", faultAt: runStarted, fault: "confirm", state: completed, injections: 1, inputs: 1, applied: true},
		{name: "unknown start seals tree", faultAt: runStarted, fault: "missing"},
		{name: "rules ACK refused", behavior: "inject-error", state: failed, injections: 1},
		{name: "rules receipt refused", faultAt: rulesApplied, fault: "refuse", state: failed, injections: 1},
		{name: "delivery ACK lost", behavior: "handoff-lost-ack", state: failed, injections: 1, inputs: 1},
		{name: "early message names another turn", behavior: "handoff-early-mismatch", state: failed, injections: 1, inputs: 1},
		{name: "handoff receipt refused", faultAt: handoffApplied, fault: "refuse", state: failed, injections: 1, inputs: 1},
		{name: "handoff receipt permission error", faultAt: handoffApplied, fault: "perm", state: failed, injections: 1, inputs: 1},
		{name: "unknown receipt confirmed", faultAt: handoffApplied, fault: "confirm", state: completed, injections: 1, inputs: 1, applied: true},
		{name: "unknown receipt seals tree", faultAt: handoffApplied, fault: "missing", state: "storage_error", injections: 1, inputs: 1},
		{name: "empty rules acknowledged", state: completed, injections: 1, inputs: 1, applied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHandoffCase(t, nil)
			f.setBehavior(t, tc.behavior)
			emptyRules := tc.name == "empty rules acknowledged"
			if !emptyRules {
				writeCoreRule(t, f.config, "AGENTS.md", "Rules are part of the publication boundary.")
			}
			var armed atomic.Bool
			var confirmations atomic.Int32
			hook := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, seq int64, typ string, p json.RawMessage) (session.TreeEvent, error) {
				if armed.Load() && typ == tc.faultAt {
					switch tc.fault {
					case "refuse":
						return session.TreeEvent{}, session.ErrInvalidTreeInput
					case "perm":
						armed.Store(false)
						return session.TreeEvent{}, fs.ErrPermission
					case "missing":
						return session.TreeEvent{Seq: seq + 1, Type: typ, Payload: p}, session.ErrTreeCommitUnknown
					case "confirm":
						row, err := f.log.AppendEvent(ctx, id, seq, typ, p)
						if err == nil {
							err = session.ErrTreeCommitUnknown
						}
						return row, err
					}
				}
				return f.log.AppendEvent(ctx, id, seq, typ, p)
			}, confirm: func(ctx context.Context, id string, row session.TreeEvent) (session.TreeEvent, error) {
				if armed.Load() && row.Type == tc.faultAt {
					confirmations.Add(1)
				}
				return f.log.ConfirmEvent(ctx, id, row)
			}}
			c, l, peer := f.open(t, hook)
			source := handoffStart(t, peer, "source", f.nativeParams("source user input", nil))
			handoffFinish(t, c, l, source, completed)
			body := handoffSentinel
			to := f.switchParams(source.TreeID, "codex", "work/vendor/attempt", &body)
			proposal := handoffPrepare(t, peer, to)
			armed.Store(true)
			reply := callWire(t, peer, "new-turn", "start_turn", confirmedHandoff(to, proposal, "new request"))
			var run localipc.StartTurnResult
			switch tc.state {
			case "":
				handoffWireError(t, reply, "new-turn", "storage_error")
			case "storage_error":
				run = resultWire[localipc.StartTurnResult](t, reply, "new-turn")
				waitTaskLease(t, c, run)
				handoffWireError(t, callWire(t, peer, "status", "status", localipc.RunParams(run)), "status", "storage_error")
			default:
				run = resultWire[localipc.StartTurnResult](t, reply, "new-turn")
				handoffFinish(t, c, l, run, tc.state)
				assertHandoffBinding(t, handoffQueryRun(t, peer, run), proposal.Source.Selection, tc.applied)
			}
			armed.Store(false)
			seen := f.methods(t)
			if countMethod(seen, "thread/start") != 1 || countMethod(seen, "thread/inject_items") != tc.injections ||
				countMethod(seen, "turn/start") != tc.inputs || !slices.Contains(seen, "eof") {
				t.Fatalf("backend was not reclaimed or delivery repeated: %v", seen)
			}
			if want := tc.fault == "confirm" || tc.fault == "missing"; (confirmations.Load() == 1) != want {
				t.Fatalf("candidate confirmed %d times", confirmations.Load())
			}
			if tc.fault == "missing" {
				handoffWireError(t, callWire(t, peer, "sealed", localipc.PrepareHandoff, to), "sealed", "storage_error")
			}
			rows := readTree(t, f.log, source.TreeID)
			if tc.state == "" && int64(len(rows)) != proposal.BaseSeq {
				t.Fatal("unconfirmed start advanced the source tree")
			}
			ruleSeq, receiptSeq := int64(0), int64(0)
			for _, row := range rows {
				if row.Seq <= proposal.BaseSeq {
					continue
				}
				switch row.Type {
				case rulesApplied:
					ruleSeq = row.Seq
				case handoffApplied:
					if receiptSeq != 0 {
						t.Fatal("duplicate handoff receipt")
					}
					receiptSeq = row.Seq
				case runFinished:
					var end finishRecord
					if err := json.Unmarshal(row.Payload, &end); err != nil {
						t.Fatal(err)
					}
					if tc.behavior == "handoff-lost-ack" && end.Error != string(driver.HandoffUnconfirmed) {
						t.Fatalf("missing ACK detail = %q", end.Error)
					}
				}
			}
			if (receiptSeq != 0) != tc.applied || tc.applied && (emptyRules && ruleSeq != 0 || !emptyRules && (ruleSeq == 0 || ruleSeq >= receiptSeq)) {
				t.Fatal("rules and handoff receipts were not committed in order")
			}
			if emptyRules {
				for _, row := range f.trace(t) {
					if row.Method == "inject" && (row.Hash != "" || row.Text != "") {
						t.Fatal("empty rules were not sent as a clear marker")
					}
				}
			}
			assertHandoffJSONL(t, f, source.TreeID)
			if !tc.applied && tc.fault != "missing" {
				resume := handoffStart(t, peer, "source-resume", f.nativeParams("continue source", &source.TreeID))
				handoffFinish(t, c, l, resume, completed)
				if seen := f.requestsSeen(); len(seen) != 2 || !slices.Equal(userMessages(seen[1]), []string{"source user input", "continue source"}) {
					t.Fatal("failure stopped normal continuation on the original source")
				}
			}
		})
	}
}

func TestHandoffCancellationBeforeDeliveryKeepsSource(t *testing.T) {
	for _, queued := range []bool{true, false} {
		t.Run(map[bool]string{true: "queued", false: "before turn ACK"}[queued], func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			f := newHandoffCase(t, func(w http.ResponseWriter, input string, _ providerapi.Message) {
				if input == "slot blocker" {
					close(entered)
					<-release
				}
				writeSelectionReply(w, "visible response")
			})
			defer unblock()
			if !queued {
				f.setBehavior(t, "early-turn-id")
			}
			c, l, peer := f.open(t, f.log)
			source := handoffStart(t, peer, "source", f.nativeParams("source user input", nil))
			handoffFinish(t, c, l, source, completed)
			to := f.switchParams(source.TreeID, "codex", "work/vendor/attempt", new(handoffSentinel))
			proposal := handoffPrepare(t, peer, to)
			var blocker localipc.StartTurnResult
			if queued {
				blocker = handoffStart(t, peer, "blocker", f.nativeParams("slot blocker", nil))
				select {
				case <-entered:
				case <-time.After(8 * time.Second):
					t.Fatal("Native never took its slot")
				}
			}
			run := handoffStart(t, peer, "new-turn", confirmedHandoff(to, proposal, "still awaiting delivery"))
			if !queued {
				f.awaitMethod(t, "early-turn-id")
			}
			if got := handoffQueryRun(t, peer, run); got.State != localipc.HandoffPending || got.Effective.Selection != proposal.Source.Selection {
				t.Fatalf("pending attempt replaced source: %+v", got)
			}
			resultWire[localipc.Empty](t, callWire(t, peer, "cancel", "cancel_run", localipc.RunParams(run)), "cancel")
			handoffFinish(t, c, l, run, cancelled)
			if queued {
				unblock()
				handoffFinish(t, c, l, blocker, completed)
			}
			methods := f.methods(t)
			if queued && (slices.Contains(methods, "turn/start") || slices.Contains(methods, "thread/inject_items")) ||
				!queued && (countMethod(methods, "turn/start") != 1 || !slices.Contains(methods, "turn/interrupt")) {
				t.Fatalf("turn dispatched while queued or retried after cancellation: %v", methods)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			c, l, peer = f.open(t, f.log)
			before, engines := len(f.trace(t)), f.engines.Load()
			assertHandoffBinding(t, handoffQueryRun(t, peer, run), proposal.Source.Selection, false)
			if len(f.trace(t)) != before || f.engines.Load() != engines {
				t.Fatal("cold unconfirmed query opened a backend")
			}
			continuation := handoffStart(t, peer, "resume-source", f.nativeParams("continue source", &source.TreeID))
			handoffFinish(t, c, l, continuation, completed)
			requests := f.requestsSeen()
			if got := userMessages(requests[len(requests)-1]); !slices.Equal(got, []string{"source user input", "continue source"}) {
				t.Fatal("canceled attempt polluted the prior private history")
			}
		})
	}
}

func TestHandoffNativeWindowFailureDoesNotCallProvider(t *testing.T) {
	f := newHandoffCase(t, nil)
	f.configure(t, strings.Replace(schedulerChat(1, 2, 12, 0), `"compaction":{"enabled":false}`, `"compaction":{"enabled":true}`, 1))
	writeCoreRule(t, f.config, "AGENTS.md", "Rules are enabled even if the prompt cannot fit.")
	c, l, peer := f.open(t, f.log)
	sourceParams := f.nativeParams("Codex source", nil)
	sourceParams.Driver, sourceParams.Model = new("codex"), new("work/vendor/old")
	source := handoffStart(t, peer, "source", sourceParams)
	handoffFinish(t, c, l, source, completed)
	to := f.switchParams(source.TreeID, "native", "test/vendor/narrow", new(maxHandoffBody()))
	proposal := handoffPrepare(t, peer, to)
	run := handoffStart(t, peer, "too-small", confirmedHandoff(to, proposal, "/edit user request"))
	handoffFinish(t, c, l, run, failed)
	assertHandoffBinding(t, handoffQueryRun(t, peer, run), proposal.Source.Selection, false)
	if len(f.requestsSeen()) != 0 {
		t.Fatal("Native requested pre-compaction or inference for an oversized first context")
	}
	for _, row := range readTree(t, f.log, source.TreeID) {
		if row.Seq <= proposal.BaseSeq {
			continue
		}
		if row.Type == rulesApplied || row.Type == handoffApplied {
			t.Fatal("Native reported a receipt without a feasible provider request")
		}
		if row.Type == runFinished && !bytes.Contains(row.Payload, []byte(driver.HandoffContextOverflow)) {
			t.Fatalf("missing narrow window detail in %s", row.Payload)
		}
	}
	assertHandoffJSONL(t, f, source.TreeID)
}

func assertHandoffBinding(t *testing.T, got *localipc.TurnHandoffRecord, source localipc.HandoffSelection, applied bool) {
	t.Helper()
	if got == nil || got.Source.Selection != source {
		t.Fatalf("wrong source binding: %+v", got)
	}
	if applied {
		if got.State != localipc.HandoffApplied || got.Effective.Selection != got.Target {
			t.Fatalf("target did not become effective: %+v", got)
		}
	} else if got.State != localipc.HandoffUnconfirmed || got.Effective.Selection != source {
		t.Fatalf("undelivered target became effective: %+v", got)
	}
}
