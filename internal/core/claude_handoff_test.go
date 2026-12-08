package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/driver/codex"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func claudeRuleQuery(t *testing.T, peer *localipc.Client, run localipc.StartTurnResult) localipc.TurnRulesResult {
	t.Helper()
	p := localipc.TurnRulesParams{TreeID: run.TreeID, RunID: run.RunID}
	return resultWire[localipc.TurnRulesResult](t, callWire(t, peer, "rules", localipc.TurnRules, p), "rules")
}

func TestClaudeHandoffRoundTripRulesUsageAndColdQueries(t *testing.T) {
	f := newClaudeCase(t, nil)
	marker := filepath.Join(f.work, "fixture-rules-receipt")
	log := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, seq int64, kind string, data json.RawMessage) (session.TreeEvent, error) {
		row, err := f.log.AppendEvent(ctx, id, seq, kind, data)
		if err == nil && kind == rulesApplied {
			var receipt rulesReceiptRecord
			if err := json.Unmarshal(data, &receipt); err != nil {
				t.Error(err)
			} else if err := os.WriteFile(marker, []byte(receipt.SHA256), 0o600); err != nil {
				t.Error(err)
			}
		}
		return row, err
	}}
	c := f.open(t, log)
	peer := claudePeer(t, c)
	first := handoffStart(t, peer, "native", f.nativeParams("initial Native", nil))
	finishClaudeCase(t, c, peer, first, completed)
	runs := []localipc.StartTurnResult{first}
	seen := map[string]bool{first.TreeID: true}
	models := map[string]localipc.HandoffSelection{}
	body := "Shared context: " + handoffSentinel + "\n Edited verbatim."
	switchTo := func(id, driverID, model, input string) localipc.StartTurnResult {
		t.Helper()
		to := f.switchParams(first.TreeID, driverID, model, &body)
		beforeClaude, beforeCodex, beforeNative := len(f.events(t, "")), len(f.trace(t)), len(f.requestsSeen())
		head := taskTreeView(t, c, first.TreeID).Seq
		proposal := handoffPrepare(t, peer, to)
		params := confirmedHandoff(to, proposal, input)
		if id == "to-claude" {
			assertClaudeUnsupported(t, c, 4, []string{localipc.TurnSelection, localipc.TurnHandoff}, localipc.PrepareHandoff, to)
			assertClaudeUnsupported(t, c, 5, []string{localipc.TurnSelection}, "start_turn", params)
		}
		if proposal.BaseSeq != head || proposal.Target.BackendRef != "" || taskTreeView(t, c, first.TreeID).Seq != head ||
			len(f.events(t, "")) != beforeClaude || len(f.trace(t)) != beforeCodex || len(f.requestsSeen()) != beforeNative {
			t.Fatal("handoff preparation or an unnegotiated command changed the tree or launched a backend")
		}
		run := handoffStart(t, peer, id, params)
		finish := finishClaudeCase(t, c, peer, run, completed)
		record := handoffQueryRun(t, peer, run)
		assertHandoffBinding(t, record, proposal.Source.Selection, true)
		if run.TreeID != first.TreeID || record.Target.Driver != driverID || record.Target.Model != model ||
			record.Target.BackendRef == "" || seen[record.Target.BackendRef] {
			t.Fatalf("handoff did not open a new binding on the original tree: %+v", record)
		}
		if driverID == claude.ID {
			requireClaudeReclaimed(t, finish)
			if !claude.ValidSessionID(record.Target.BackendRef) || record.Target.Permission != uint8(driver.MutatingEffects) {
				t.Fatalf("invalid Claude binding: %+v", record.Target)
			}
			trace := f.events(t, "")[beforeClaude:]
			var wanted = map[string]int{"probe": 1, "session": 1, "initialize": 1, "input:user": 1}
			for _, item := range trace {
				if _, ok := wanted[item.Kind]; ok {
					wanted[item.Kind]--
				}
				if item.Kind == "input:user" && (item.SessionID != record.Target.BackendRef || !item.ClientComposed ||
					item.Content != handoffMessage(body, input)) {
					t.Fatalf("Claude received the wrong synthetic message: %+v", item)
				}
			}
			for kind, left := range wanted {
				if left != 0 {
					t.Fatalf("Claude handoff did not perform exactly one %s: %+v", kind, trace)
				}
			}
		}
		seen[record.Target.BackendRef], models[id] = true, record.Target
		runs = append(runs, run)
		return run
	}
	writeCoreRule(t, f.config, "AGENTS.md", "Developer rule A")
	a := switchTo("to-claude", claude.ID, claudeModel, "enter Claude")
	before := len(f.events(t, "session"))
	for _, model := range []string{claudeInstance + "/beta", claudeAlt + "/alpha"} {
		p := f.params("binding is fixed", &first.TreeID)
		p.Model = &model
		provider, _, _ := driver.SplitModelRef(model)
		id := "wrong-model-" + provider
		handoffWireError(t, callWire(t, peer, id, "start_turn", p), id, "binding_mismatch")
	}
	pinned := f.params("binding is fixed", &first.TreeID)
	pinned.Provider = new(claudeAlt)
	handoffWireError(t, callWire(t, peer, "wrong-provider", "start_turn", pinned), "wrong-provider", "binding_mismatch")
	if len(f.events(t, "session")) != before {
		t.Fatal("ordinary model change reached Claude")
	}
	writeCoreRule(t, f.config, "AGENTS.md", "Developer rule B")
	b := handoffStart(t, peer, "rule-b", f.params("same Claude with another rule", &first.TreeID))
	requireClaudeReclaimed(t, finishClaudeCase(t, c, peer, b, completed))
	if err := os.Remove(filepath.Join(f.config, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	empty := handoffStart(t, peer, "rule-empty", f.params("same Claude with empty rules", &first.TreeID))
	requireClaudeReclaimed(t, finishClaudeCase(t, c, peer, empty, completed))
	runs = append(runs, b, empty)
	hashes := make([]string, 3)
	for i, run := range []localipc.StartTurnResult{a, b, empty} {
		query := claudeRuleQuery(t, peer, run)
		wantState := []string{driver.RulesApplied, driver.RulesApplied, driver.RulesEmpty}[i]
		var summary rulesRecord
		if len(query) != 1 || query[0].TaskID != first.TreeID || query[0].State != wantState ||
			json.Unmarshal(query[0].Rules, &summary) != nil || summary.Delivery.Method != driver.DriverInput {
			t.Fatalf("Claude rule projection %s = %+v", wantState, query)
		}
		hashes[i] = summary.SHA256
	}
	bindings, inputs := f.events(t, "initialize"), f.events(t, "input:user")
	if len(bindings) != 3 || len(inputs) != 3 || hashes[0] == hashes[1] || hashes[2] != emptyRuleHash {
		t.Fatalf("wrong rule snapshots or inputs: %v, %v, %v", hashes, bindings, inputs)
	}
	for i, suffix := range []string{"Developer rule A", "Developer rule B", ""} {
		row := bindings[i]
		source := []string{"startup", "resume", "resume"}[i]
		markerHash := []string{hashes[0], hashes[1], ""}[i]
		if row.Source != source || row.SessionID != models["to-claude"].BackendRef ||
			row.AppendSystemPrompt == nil || !strings.HasSuffix(*row.AppendSystemPrompt, suffix) ||
			(suffix == "" && *row.AppendSystemPrompt != "") || inputs[i].RuleReceipt != markerHash {
			t.Fatalf("incorrect rule replacement or receipt ordering at turn %d: %+v, %+v", i, row, inputs[i])
		}
	}

	switchTo("to-codex", codex.ID, "work/vendor/codex", "enter Codex")
	switchTo("back-claude", claude.ID, claudeModel, "return to Claude")
	switchTo("new-model", claude.ID, claudeInstance+"/beta", "switch model")
	f.mode(t, claudeAlt, "turn-simple")
	switchTo("new-instance", claude.ID, claudeAlt+"/beta", "switch instance")
	last := switchTo("back-native", driver.NativeID, "test/vendor/native", "return to Native")
	for i, model := range []string{"alpha", "alpha", "alpha", "alpha", "beta", "beta"} {
		session := f.events(t, "session")[i]
		arg := slices.Index(session.Args, "--model")
		instance := claudeInstance
		if i == 5 {
			instance = claudeAlt
		}
		if arg < 0 || arg+1 >= len(session.Args) || session.Args[arg+1] != model || session.AuthRoot != f.authRoot(instance) {
			t.Fatalf("wrong Claude process model or instance: %+v", session)
		}
	}
	if calls := f.methods(t); countMethod(calls, "thread/start") != 1 || countMethod(calls, "thread/resume") != 0 {
		t.Fatalf("wrong Codex binding calls: %v", calls)
	}
	if requests := f.requestsSeen(); len(requests) != 2 || !slices.Equal(userMessages(requests[1]),
		[]string{handoffMessage(body, "return to Native")}) {
		t.Fatal("switch back to Native reused the original private session")
	}
	assertHandoffJSONL(t, f.handoffCase, first.TreeID)

	type projection struct {
		rules   localipc.TurnRulesResult
		handoff *localipc.TurnHandoffRecord
	}
	queryAll := func(client *localipc.Client) []projection {
		var got []projection
		for _, run := range runs {
			got = append(got, projection{claudeRuleQuery(t, client, run), handoffQueryRun(t, client, run)})
		}
		return got
	}
	assertUsage := func(c *Core) {
		t.Helper()
		tree := c.tree(first.TreeID)
		defer c.releaseTree(tree)
		tree.mu.Lock()
		defer tree.mu.Unlock()
		for _, id := range []string{"to-claude", "back-claude", "new-model", "new-instance"} {
			target := models[id]
			n := providerapi.TokenCount(1)
			if id == "to-claude" {
				n = 3
			}
			want := providerapi.Usage{InputTokens: 11 * n, OutputTokens: 7 * n, TotalTokens: 26 * n, CacheWriteTokens: 3 * n, CacheReadTokens: 5 * n}
			got := tree.state.rootBackends[backendIdentity{driver: target.Driver, provider: target.Provider, ref: target.BackendRef}].usage
			if got != want {
				t.Fatalf("cumulative usage for %s = %+v, want %+v", id, got, want)
			}
		}
	}
	assertUsage(c)
	hot, projected := taskTreeView(t, c, first.TreeID), queryAll(peer)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	beforeClaude, beforeCodex, beforeNative := len(f.events(t, "")), len(f.trace(t)), f.engines.Load()
	c = f.open(t, f.log)
	peer = claudePeer(t, c)
	if got := queryAll(peer); !reflect.DeepEqual(got, projected) {
		t.Fatalf("cold rule and handoff queries differ: %+v", got)
	}
	if boundary := subscribeWire(t, peer, "cold-view", last.TreeID, 0); boundary.Mode != "snapshot" {
		t.Fatalf("cold subscription = %+v", boundary)
	}
	if got, ok := readWire(t, peer).(localipc.Snapshot); !ok || got.View.TreeID != hot.TreeID || got.View.Seq != hot.Seq ||
		!slices.Equal(got.View.TreeState, hot.TreeState) || !slices.Equal(got.View.PartialText, hot.PartialText) ||
		!slices.Equal(got.View.Pending, hot.Pending) {
		t.Fatalf("cold tree view differs from hot view: %+v / %+v", got.View, hot)
	}
	assertUsage(c)
	if len(f.events(t, "")) != beforeClaude || len(f.trace(t)) != beforeCodex || f.engines.Load() != beforeNative {
		t.Fatal("cold tree, rule or handoff query started a backend")
	}
}

func TestClaudeHandoffDeliveryCancellationAndUnknownCommit(t *testing.T) {
	for _, tc := range []struct {
		name, mode, faultAt, fault, state string
		cancel, applied                   bool
	}{
		{name: "echo lost", mode: "turn-handoff-eof", state: failed},
		{name: "output before echo", mode: "turn-handoff-assistant", state: failed},
		{name: "cancel before echo", mode: "turn-handoff-no-replay", state: cancelled, cancel: true},
		{name: "cancel after receipt", mode: "turn-handoff-hold", state: cancelled, cancel: true, applied: true},
		{name: "start refused", faultAt: runStarted, fault: "refused"},
		{name: "unknown start confirmed", faultAt: runStarted, fault: "confirmed", state: completed, applied: true},
		{name: "unknown start seals tree", faultAt: runStarted, fault: "missing"},
		{name: "unknown receipt confirmed", faultAt: handoffApplied, fault: "confirmed", state: completed, applied: true},
		{name: "unknown receipt seals tree", faultAt: handoffApplied, fault: "missing", state: "storage_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaudeCase(t, nil)
			if tc.mode != "" {
				f.mode(t, claudeInstance, tc.mode)
			}
			var armed atomic.Bool
			var confirmationCount atomic.Int32
			var candidate session.TreeEvent
			log := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, head int64, kind string, payload json.RawMessage) (session.TreeEvent, error) {
				if armed.Load() && kind == tc.faultAt {
					switch tc.fault {
					case "refused":
						return session.TreeEvent{}, session.ErrInvalidTreeInput
					case "missing":
						candidate = session.TreeEvent{Seq: head + 1, Type: kind, Payload: payload}
						return candidate, session.ErrTreeCommitUnknown
					case "confirmed":
						row, err := f.log.AppendEvent(ctx, id, head, kind, payload)
						if err == nil {
							candidate = row
							err = session.ErrTreeCommitUnknown
						}
						return row, err
					}
				}
				return f.log.AppendEvent(ctx, id, head, kind, payload)
			}, confirm: func(ctx context.Context, id string, row session.TreeEvent) (session.TreeEvent, error) {
				if armed.Load() && row.Type == tc.faultAt {
					confirmationCount.Add(1)
					if !reflect.DeepEqual(row, candidate) {
						t.Errorf("confirmed a different candidate: %+v", row)
					}
				}
				return f.log.ConfirmEvent(ctx, id, row)
			}}
			c := f.open(t, log)
			peer := claudePeer(t, c)
			source := handoffStart(t, peer, "native", f.nativeParams("original Native", nil))
			finishClaudeCase(t, c, peer, source, completed)
			writeCoreRule(t, f.config, "AGENTS.md", "Delivery receipt requires these rules.")
			to := f.switchParams(source.TreeID, claude.ID, claudeModel, new(handoffSentinel))
			proposal := handoffPrepare(t, peer, to)
			armed.Store(true)
			frame := callWire(t, peer, "attempt", "start_turn", confirmedHandoff(to, proposal, "handoff attempt"))
			if tc.state == "" {
				handoffWireError(t, frame, "attempt", "storage_error")
			} else {
				run := resultWire[localipc.StartTurnResult](t, frame, "attempt")
				if tc.cancel {
					awaitClaudeCondition(t, "Claude user message", func() bool { return len(f.events(t, "input:user")) == 1 })
					awaitClaudeCondition(t, "expected handoff boundary", func() bool {
						got := handoffQueryRun(t, peer, run)
						return got != nil && (got.State == localipc.HandoffApplied) == tc.applied
					})
					resultWire[localipc.Empty](t, callWire(t, peer, "cancel", "cancel_run", localipc.RunParams(run)), "cancel")
				}
				if tc.state == "storage_error" {
					waitTaskLease(t, c, run)
					handoffWireError(t, callWire(t, peer, "status", "status", localipc.RunParams(run)), "status", "storage_error")
				} else {
					finish := finishClaudeCase(t, c, peer, run, tc.state)
					requireClaudeReclaimed(t, finish)
					if tc.state == failed && finish.Error != string(driver.HandoffUnconfirmed) {
						t.Fatalf("incorrect delivered or unconfirmed finish: %+v", finish)
					}
					assertHandoffBinding(t, handoffQueryRun(t, peer, run), proposal.Source.Selection, tc.applied)
				}
			}
			armed.Store(false)
			if tc.fault == "missing" {
				handoffWireError(t, callWire(t, peer, "sealed", localipc.PrepareHandoff, to), "sealed", "storage_error")
			}
			wantConfirms := int32(0)
			if tc.fault == "missing" || tc.fault == "confirmed" {
				wantConfirms = 1
			}
			if got := confirmationCount.Load(); got != wantConfirms {
				t.Fatalf("confirmed %d candidates, want %d", got, wantConfirms)
			}
			if len(f.events(t, "initialize")) != 1 || len(f.events(t, "input:user")) != map[bool]int{true: 0, false: 1}[tc.state == ""] {
				t.Fatal("Claude handoff retried the open or delivered a rejected start")
			}
			rows := readTree(t, f.log, source.TreeID)[proposal.BaseSeq:]
			kinds := eventKinds(rows)
			if receipt := slices.Index(kinds, handoffApplied); tc.applied != (receipt >= 0) ||
				tc.applied && (slices.Index(kinds, rulesApplied) < 0 || slices.Index(kinds, rulesApplied) >= receipt) ||
				!tc.applied && (slices.Contains(kinds, driverOutput) || slices.Contains(kinds, interactionRequested)) {
				t.Fatalf("wrong receipt or output ordering: %v", kinds)
			}
			if len(f.decisions(t)) != 0 {
				t.Fatal("unrequested decision reached the fixture")
			}
			if tc.cancel {
				f.mode(t, claudeInstance, "turn-simple")
				resume := handoffStart(t, peer, "continue", f.nativeParams("continue the effective binding", &source.TreeID))
				finishClaudeCase(t, c, peer, resume, completed)
				if tc.applied {
					bind := f.events(t, "initialize")
					if len(bind) != 2 || bind[1].Source != "resume" || bind[1].SessionID != bind[0].SessionID {
						t.Fatalf("applied cancellation resumed the wrong UUID: %+v", bind)
					}
				} else if req := f.requestsSeen(); len(req) != 2 || !slices.Equal(userMessages(req[1]),
					[]string{"original Native", "continue the effective binding"}) {
					t.Fatal("unconfirmed cancellation replaced the source binding")
				}
			}
			assertHandoffJSONL(t, f.handoffCase, source.TreeID)
		})
	}
}

func TestClaudeStartCommitTimeoutSharesCleanupDeadline(t *testing.T) {
	for _, confirm := range []bool{false, true} {
		name, wantCode := "append", errTeardownDeadline
		if confirm {
			name, wantCode = "confirm", errStorage
		}
		t.Run(name, func(t *testing.T) {
			config, workspace := t.TempDir(), t.TempDir()
			writeCoreConfig(t, config, "http://127.0.0.1")
			var treeID string
			var appendDeadline, confirmDeadline time.Time
			log := logHook{TreeLog: session.NewMemoryTreeLog(), append: func(ctx context.Context, id string, head int64, kind string, data json.RawMessage) (session.TreeEvent, error) {
				treeID = id
				appendDeadline, _ = ctx.Deadline()
				if confirm {
					return session.TreeEvent{Seq: head + 1, Type: kind, Payload: data}, session.ErrTreeCommitUnknown
				}
				<-ctx.Done()
				return session.TreeEvent{}, ctx.Err()
			}, confirm: func(ctx context.Context, _ string, _ session.TreeEvent) (session.TreeEvent, error) {
				confirmDeadline, _ = ctx.Deadline()
				<-ctx.Done()
				return session.TreeEvent{}, ctx.Err()
			}}
			backend := &processTestDriver{
				countingDriver: &countingDriver{caps: driver.Capabilities{Modes: []driver.Mode{driver.Agent}, Effects: driver.AllEffects}},
				closed:         make(chan processTestClose, 1),
			}
			fixture := "close-deadline-fixture"
			c, err := start(t.Context(), config, startOptions{listen: newTestListener().listen, log: log,
				drivers: []driverRegistration{{id: fixture, backend: backend}},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			_, err = c.StartTurn(localipc.StartTurnParams{Workspace: workspace, Input: "start", Driver: &fixture, TimeoutMS: new(15)})
			requireCode(t, err, wantCode)
			if appendDeadline.IsZero() || confirm && !confirmDeadline.Equal(appendDeadline) {
				t.Fatalf("start append deadline %v differs from the confirmation deadline %v", appendDeadline, confirmDeadline)
			}
			select {
			case closed := <-backend.closed:
				if !closed.cutoff.Equal(appendDeadline) {
					t.Fatalf("handle close deadline %v, want start commit deadline %v", closed.cutoff, appendDeadline)
				}
			default:
				t.Fatal("failed start returned before closing its handle")
			}
			tree := c.tree(treeID)
			defer c.releaseTree(tree)
			if tree.lease.Load() != nil {
				t.Fatal("failed start retained its tree lease")
			}
		})
	}
}
