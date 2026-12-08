package claude

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

const turnInput = "/cmd @path/资料\r\n保留空格 🌟  "

func TestTurnRuleDeliveryAndReceipts(t *testing.T) {
	f := newFixture(t, "turn-simple")
	longRules := "RULE A\n" + strings.Repeat("🌟", driver.MaxRuleRunes-len("RULE A\n"))
	var ref string
	var userIDs []string
	for i, rules := range []string{longRules, "RULE B\n新规则", ""} {
		marker := filepath.Join(f.workspace, "fixture-rules-receipt")
		if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		bundle := ruleBundle(rules)
		h := f.bindTurn(t, t.Context(), ref, bundle)
		if i == 0 {
			ref = h.Ref()
		}
		if h.Ref() != ref {
			t.Fatal("different session after changing rules")
		}
		calls := 0
		text, err := runWithBridge(h, t.Context(), turnInput, driver.TurnOptions{RulesApplied: func(sha string) error {
			calls++
			if sha != bundle.SHA256() || len(f.eventsOf(t, "input:user")) != i {
				t.Error("rule receipt hash or ordering disagrees with the turn")
			}
			writeTestFile(t, marker, []byte(sha), 0o600)
			return nil
		}})
		if text != "收到" || err != nil {
			t.Fatalf("RunTurn = %q, %v", text, err)
		}
		closeTree(t, h)
		initialize := f.eventsOf(t, "initialize")
		if len(initialize) != i+1 {
			t.Fatalf("got %d initialization receipts for %d bindings", len(initialize), i+1)
		}
		init := initialize[i]
		wantSource := "resume"
		if i == 0 {
			wantSource = "startup"
		}
		if init.SessionID != ref || init.Source != wantSource || init.AppendSystemPrompt == nil || *init.AppendSystemPrompt != rules ||
			init.SystemPromptSnapshot == nil || *init.SystemPromptSnapshot {
			t.Fatal("initialize did not explicitly carry the exact rules and disabled snapshot")
		}
		users := f.eventsOf(t, "input:user")
		if len(users) != i+1 {
			t.Fatalf("got %d user frames for %d turns", len(users), i+1)
		}
		user := users[i]
		checkUser(t, user, ref, turnInput, false)
		if slices.Contains(userIDs, user.UUID) {
			t.Fatal("reused a UUID for a user frame")
		}
		userIDs = append(userIDs, user.UUID)
		wantCalls, wantMarker := 0, ""
		if rules != "" {
			wantCalls, wantMarker = 1, bundle.SHA256()
		}
		if calls != wantCalls || user.RuleReceipt != wantMarker {
			t.Fatalf("turn %d receipt calls = %d, marker = %q", i, calls, user.RuleReceipt)
		}
	}
	for _, started := range f.eventsOf(t, "session") {
		if strings.Contains(strings.Join(started.Args, " "), "RULE ") {
			t.Error("rule text appeared on the command line")
		}
	}
	if _, err := os.Stat(filepath.Join(f.workspace, "CLAUDE.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected CLAUDE.md in workspace: %v", err)
	}
}

func TestTurnRuleReceiptFailureSendsNoUser(t *testing.T) {
	commitErr := errors.New(wireSentinel)
	for _, tc := range []struct {
		name    string
		receipt driver.RuleReceipt
		want    error
	}{
		{name: "missing"},
		{name: "commit error", receipt: func(string) error { return commitErr }, want: commitErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "turn-simple")
			h := f.bindTurn(t, t.Context(), "", ruleBundle("rules"))
			_, err := runWithBridge(h, t.Context(), turnInput, driver.TurnOptions{RulesApplied: tc.receipt})
			checkTurnError(t, err, tc.want)
			f.checkTurnReclaimed(t, h, 0, 0)
			if len(f.eventsOf(t, "input:user")) != 0 {
				t.Fatal("sent user input after an unavailable rule receipt")
			}
		})
	}
}

func TestTurnHandoffRuleReceiptCancellationIsUnconfirmed(t *testing.T) {
	f := newFixture(t, "turn-simple")
	h := f.bindTurn(t, t.Context(), "", ruleBundle("handoff rules"))
	handoff := newHandoff(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := runWithBridge(h, ctx, turnInput, driver.TurnOptions{
		RulesApplied: func(string) error {
			cancel()
			return ctx.Err()
		},
		Handoff: &handoff, HandoffApplied: func(string) error {
			t.Error("handoff receipt ran after the rule receipt failed")
			return nil
		},
	})
	checkTurnError(t, err, driver.HandoffUnconfirmed)
	checkTurnError(t, err, context.Canceled)
	f.checkTurnReclaimed(t, h, 0, 0)
	if len(f.eventsOf(t, "input:user")) != 0 {
		t.Fatal("sent user input after the rule receipt failed")
	}
}

func TestTurnOpenProjectsReplyBeforeLateReplay(t *testing.T) {
	f := newFixture(t, "turn-late-replay")
	h := f.open(t)
	var deltas []string
	text, err := runWithBridge(h, t.Context(), turnInput, driver.TurnOptions{Emit: func(event driver.Event) {
		if event.Type == "delta" {
			deltas = append(deltas, event.Text)
		}
	}})
	if text != "收到" || err != nil {
		t.Fatalf("ordinary Open with late replay = %q, %v, want 收到, nil", text, err)
	}
	if strings.Join(deltas, "") != "收到" {
		t.Fatalf("emitted deltas = %q, want 收到", strings.Join(deltas, ""))
	}
	closeTree(t, h)

	// Handoff still refuses assistant output arriving before the matching replay.
	hf := newFixture(t, "turn-late-replay")
	hh := hf.open(t)
	handoff := newHandoff(t)
	_, err = runWithBridge(hh, t.Context(), turnInput, driver.TurnOptions{
		Handoff: &handoff, HandoffApplied: func(string) error {
			t.Error("handoff receipt ran after assistant output preceded replay")
			return nil
		},
	})
	checkTurnError(t, err, driver.HandoffUnconfirmed)
	hf.checkTurnReclaimed(t, hh, 0, 0)
}

func TestTurnProjectionFiltersAndDeduplicates(t *testing.T) {
	f := newFixture(t, "turn-projection")
	h := f.open(t)
	var events []driver.Event
	text, err := runWithBridge(h, t.Context(), turnInput, driver.TurnOptions{Emit: func(event driver.Event) {
		events = append(events, event)
	}})
	if text != "流式补全，流式补全。" || err != nil {
		t.Fatalf("RunTurn = %q, %v", text, err)
	}
	closeTree(t, h)
	want := []driver.Event{
		{Type: "delta", Text: "流"}, {Type: "delta", Text: "式"}, {Type: "delta", Text: "补全"},
		{Type: "tool_start", Tool: "Read"}, {Type: "tool_end", Tool: "Read"},
		{Type: "delta", Text: "，流式"}, {Type: "delta", Text: "补全"}, {Type: "delta", Text: "。"},
		{Type: "usage", Usage: &providerapi.Usage{InputTokens: 11, OutputTokens: 7, CacheReadTokens: 5, CacheWriteTokens: 3, TotalTokens: 26}},
	}
	if actual, _ := json.Marshal(events); strings.Contains(string(actual), wireSentinel) {
		t.Fatal("fixture secret appeared in projected events")
	}
	if !reflect.DeepEqual(events, want) {
		t.Errorf("events = %#v, want %#v", events, want)
	}
	users := f.eventsOf(t, "input:user")
	if len(users) != 1 {
		t.Fatalf("sent %d user frames", len(users))
	}
	checkUser(t, users[0], h.Ref(), turnInput, false)
}

func TestTurnProjectionDeduplicatesTextByBlockIndex(t *testing.T) {
	f := newFixture(t, "turn-multi-block-projection")
	h := f.open(t)
	var events []driver.Event
	var visible strings.Builder
	text, err := runWithBridge(h, t.Context(), turnInput, driver.TurnOptions{Emit: func(event driver.Event) {
		events = append(events, event)
		if event.Type == "delta" {
			visible.WriteString(event.Text)
		}
	}})
	if err != nil || text != "AXBY!ZCDE" || text != visible.String() {
		t.Fatalf("RunTurn = %q, %v, emitted text = %q", text, err, visible.String())
	}
	closeTree(t, h)
	want := []driver.Event{
		{Type: "delta", Text: "A"}, {Type: "delta", Text: "X"},
		{Type: "delta", Text: "B"}, {Type: "delta", Text: "Y"},
		{Type: "tool_start", Tool: "Read"},
		{Type: "delta", Text: "!"}, {Type: "delta", Text: "Z"}, {Type: "tool_end", Tool: "Read"},
		// The peer streamed D before the complete assistant frame supplied E.
		{Type: "delta", Text: "C"}, {Type: "delta", Text: "D"}, {Type: "delta", Text: "E"},
		{Type: "usage", Usage: &providerapi.Usage{InputTokens: 11, OutputTokens: 7, CacheReadTokens: 5, CacheWriteTokens: 3, TotalTokens: 26}},
	}
	if !reflect.DeepEqual(events, want) {
		t.Errorf("events = %#v, want %#v", events, want)
	}
}

func TestTurnResumeDiscardsIdleResultsAndEmitsCurrentUsage(t *testing.T) {
	f := newFixture(t, "turn-simple")
	opened := f.open(t)
	closeTree(t, opened)
	f.setMode(t, "turn-early-result")
	h := f.bindTurn(t, t.Context(), opened.Ref(), ruleBundle("resume rules"))
	writeTestFile(t, filepath.Join(f.workspace, "fixture-before_turn"), nil, 0o600)
	f.waitEvent(t, "early_result_before_turn")
	var usage []providerapi.Usage
	text, err := runWithBridge(h, t.Context(), turnInput, driver.TurnOptions{
		RulesApplied: func(string) error {
			writeTestFile(t, filepath.Join(f.workspace, "fixture-before_user"), nil, 0o600)
			f.waitEvent(t, "early_result_before_user")
			return nil
		},
		Emit: func(event driver.Event) {
			if event.Type == "usage" {
				usage = append(usage, *event.Usage)
			}
		},
	})
	if text != "收到" || err != nil {
		t.Fatalf("RunTurn after stale results = %q, %v", text, err)
	}
	want := providerapi.Usage{InputTokens: 11, OutputTokens: 7, CacheReadTokens: 5, CacheWriteTokens: 3, TotalTokens: 26}
	if !slices.Equal(usage, []providerapi.Usage{want}) {
		t.Errorf("turn usage = %+v, want %+v", usage, want)
	}
	closeTree(t, h)
}

func TestTurnResumeDiscardsResultDuringUserWrite(t *testing.T) {
	f := newFixture(t, "turn-simple")
	opened := f.open(t)
	closeTree(t, opened)
	f.setMode(t, "turn-result-during-write")
	h := f.bindTurn(t, t.Context(), opened.Ref(), driver.RuleBundle{})
	input := strings.Repeat("x", 768<<10)
	var usage []providerapi.Usage
	text, err := runWithBridge(h, t.Context(), input, driver.TurnOptions{Emit: func(event driver.Event) {
		if event.Type == "usage" {
			usage = append(usage, *event.Usage)
		}
	}})
	if text != "收到" || err != nil {
		t.Fatalf("RunTurn after stale result = %q, %v", text, err)
	}
	want := providerapi.Usage{InputTokens: 11, OutputTokens: 7, CacheReadTokens: 5, CacheWriteTokens: 3, TotalTokens: 26}
	if !slices.Equal(usage, []providerapi.Usage{want}) {
		t.Errorf("turn usage = %+v, want %+v", usage, want)
	}
	closeTree(t, h)
	var order []string
	for _, event := range f.events(t) {
		switch event.Kind {
		case "stale_result_during_write":
			order = append(order, event.Kind)
		case "input:user":
			order = append(order, event.Kind)
			checkUser(t, event, h.Ref(), input, false)
		}
	}
	if !slices.Equal(order, []string{"stale_result_during_write", "input:user"}) {
		t.Fatalf("fixture did not send the stale result before reading the complete user frame: %v", order)
	}
}

func TestTurnRejectsUnsuccessfulResults(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want error
	}{
		{mode: "turn-result-is-error"}, {mode: "turn-result-subtype"},
		{mode: "turn-result-interrupted", want: context.Canceled}, {mode: "turn-result-failed"},
		{mode: "turn-result-missing-is-error"}, {mode: "turn-result-null-is-error"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newFixture(t, tc.mode)
			h := f.open(t)
			text, err := runWithBridge(h, t.Context(), turnInput, driver.TurnOptions{})
			checkTurnError(t, err, tc.want)
			if text != "收到" {
				t.Errorf("partial text = %q, want only visible assistant text", text)
			}
			f.checkTurnReclaimed(t, h, 0, 0)
		})
	}
}

func TestTurnClosesAfterResultAndEOF(t *testing.T) {
	f := newFixture(t, "turn-result-exit")
	h := f.open(t)
	text, err := runWithBridge(h, t.Context(), turnInput, driver.TurnOptions{})
	if text != "收到" || err != nil {
		t.Fatalf("RunTurn = %q, %v", text, err)
	}
	select {
	case <-h.stdoutDone:
	case <-time.After(teardownWait):
		t.Fatal("fixture did not close stdout after its terminal result")
	}
	closeTree(t, h)
}

func TestTurnHandoffReceipts(t *testing.T) {
	for _, mode := range []string{"turn-handoff-confirm", "turn-handoff-block-echo"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, mode)
			bundle, handoff := ruleBundle("rules"), newHandoff(t)
			h := f.bindTurn(t, t.Context(), "", bundle)
			if caps := f.backend().Describe(); !caps.SupportsHandoff || !caps.NativeResume || !caps.NeedsApprovalBridge || caps.StrictPlan || !caps.HostTasks {
				t.Fatalf("unexpected capabilities: %+v", caps)
			}
			var receipts []string
			handoffReceipt := make(chan struct{}, 1)
			result := runTurnAsync(h, t.Context(), turnInput, driver.TurnOptions{
				RulesApplied: func(sha string) error {
					receipts = append(receipts, "rules:"+sha)
					return nil
				},
				Handoff: &handoff, HandoffApplied: func(sha string) error {
					receipts = append(receipts, "handoff:"+sha)
					select {
					case handoffReceipt <- struct{}{}:
					default:
					}
					return nil
				},
			})
			if mode == "turn-handoff-confirm" {
				f.waitEvent(t, "handoff_waiting")
				select {
				case <-handoffReceipt:
					t.Fatal("receipt ran before the matching replay was released")
				default:
				}
				writeTestFile(t, filepath.Join(f.workspace, "fixture-replay"), nil, 0o600)
			}
			got := waitTurn(t, result, startupWait+teardownWait)
			if got.text != "收到" || got.err != nil {
				t.Fatalf("RunTurn = %q, %v", got.text, got.err)
			}
			closeTree(t, h)
			if want := []string{"rules:" + bundle.SHA256(), "handoff:" + handoff.SHA256()}; !slices.Equal(receipts, want) {
				t.Errorf("receipts = %v, want %v", receipts, want)
			}
			users := f.eventsOf(t, "input:user")
			if len(users) != 1 {
				t.Fatalf("sent %d user frames", len(users))
			}
			checkUser(t, users[0], h.Ref(), handoff.UserMessage(turnInput), true)
		})
	}
}

func TestTurnRejectsInvalidHandoffBeforeWriting(t *testing.T) {
	for _, mode := range []string{"resume", "empty summary", "missing receipt"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, "turn-simple")
			var ref string
			if mode == "resume" {
				opened := f.open(t)
				ref = opened.Ref()
				closeTree(t, opened)
			}
			h := f.bindTurn(t, t.Context(), ref, ruleBundle("rules"))
			handoff := newHandoff(t)
			opts := driver.TurnOptions{
				RulesApplied: func(string) error { t.Error("rule receipt ran for invalid handoff"); return nil },
				Handoff:      &handoff, HandoffApplied: func(string) error { t.Error("receipt ran for invalid handoff"); return nil },
			}
			if mode == "empty summary" {
				opts.Handoff = &driver.Handoff{}
			}
			if mode == "missing receipt" {
				opts.HandoffApplied = nil
			}
			_, err := runWithBridge(h, t.Context(), turnInput, opts)
			checkTurnError(t, err, driver.InvalidHandoff)
			f.checkTurnReclaimed(t, h, 0, 0)
			if len(f.eventsOf(t, "input:user")) != 0 {
				t.Fatal("invalid handoff reached stdin")
			}
		})
	}
}

func TestTurnHandoffRequiresMatchingReplay(t *testing.T) {
	for _, suffix := range []string{"assistant", "result", "eof", "malformed", "uuid", "session", "parent", "content", "replay-flag", "no-replay"} {
		t.Run(suffix, func(t *testing.T) {
			f := newFixture(t, "turn-handoff-"+suffix)
			h, handoff := f.open(t), newHandoff(t)
			text, err := runWithBridge(h, t.Context(), turnInput, driver.TurnOptions{
				Handoff: &handoff, HandoffApplied: func(string) error { t.Error("receipt ran before a matching replay"); return nil },
				Emit: func(driver.Event) { t.Error("projected an unconfirmed handoff turn") },
			})
			checkTurnError(t, err, driver.HandoffUnconfirmed)
			if suffix == "no-replay" && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("missing replay did not reach its deadline: %v", err)
			}
			if text != "" || len(f.eventsOf(t, "input:user")) != 1 {
				t.Fatal("unconfirmed handoff emitted text or sent an unexpected number of user frames")
			}
			f.checkTurnReclaimed(t, h, 0, 0)
		})
	}
}

func TestTurnHandoffReceiptFailureReclaims(t *testing.T) {
	f := newFixture(t, "turn-handoff-hold")
	h, handoff := f.open(t), newHandoff(t)
	commitErr := errors.New(wireSentinel)
	calls := 0
	_, err := runWithBridge(h, t.Context(), turnInput, driver.TurnOptions{
		Handoff: &handoff, HandoffApplied: func(string) error { calls++; return commitErr },
	})
	checkTurnError(t, err, commitErr)
	if calls != 1 || len(f.eventsOf(t, "input:user")) != 1 {
		t.Fatal("failed receipt was retried or the user frame was resent")
	}
	f.checkTurnReclaimed(t, h, 0, 0)
}

func TestTurnHandoffCancellationBeforeAndAfterReplay(t *testing.T) {
	for _, afterReplay := range []bool{false, true} {
		t.Run(fmt.Sprintf("after replay %t", afterReplay), func(t *testing.T) {
			mode := "turn-handoff-no-replay"
			if afterReplay {
				mode = "turn-handoff-hold"
			}
			f := newFixture(t, mode)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(context.Canceled)
			h := f.bindTurn(t, ctx, "", driver.RuleBundle{})
			handoff := newHandoff(t)
			calls := 0
			result := runTurnAsync(h, ctx, turnInput, driver.TurnOptions{
				Handoff: &handoff, HandoffApplied: func(string) error {
					calls++
					if afterReplay {
						cancel(driver.Cancellation{At: time.Now(), Cause: context.Canceled})
					}
					return nil
				},
			})
			if !afterReplay {
				f.waitEvent(t, "input:user")
				cancel(driver.Cancellation{At: time.Now(), Cause: context.Canceled})
			}
			got := waitTurn(t, result, teardownWait)
			checkTurnError(t, got.err, context.Canceled)
			wantCalls := 0
			if afterReplay {
				wantCalls = 1
			}
			if calls != wantCalls || errors.Is(got.err, driver.HandoffUnconfirmed) == afterReplay || len(f.eventsOf(t, "input:user")) != 1 {
				t.Errorf("canceled handoff receipts = %d, RunTurn error = %v", calls, got.err)
			}
			f.checkTurnReclaimed(t, h, 1, 0)
		})
	}
}

func TestTurnSingleRunAndCancellationInterrupt(t *testing.T) {
	f := newFixture(t, "turn-hold")
	binding, cancel := context.WithCancelCause(t.Context())
	defer cancel(context.Canceled)
	h := f.bindTurn(t, binding, "", driver.RuleBundle{})
	result := runTurnAsync(h, t.Context(), turnInput, driver.TurnOptions{})
	f.waitEvent(t, "input:user")
	f.waitEvent(t, "descendant")
	if _, err := runWithBridge(h, t.Context(), "second user message", driver.TurnOptions{}); err == nil || !strings.Contains(err.Error(), "already ran a turn") {
		t.Fatalf("second RunTurn: %v", err)
	}
	trigger := time.Now()
	cancel(driver.Cancellation{At: trigger, Cause: context.Canceled})
	got := waitTurn(t, result, teardownWait)
	checkTurnCancellation(t, got.err, trigger)
	f.checkTurnReclaimed(t, h, 1, 1)
	if len(f.eventsOf(t, "input:user")) != 1 {
		t.Fatal("second RunTurn wrote to stdin")
	}
}

func TestTurnCancelWithBlockedStdinReclaims(t *testing.T) {
	f := newFixture(t, "turn-blocked-stdin")
	h := f.open(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(context.Canceled)
	result := runTurnAsync(h, ctx, strings.Repeat("x", 768<<10), driver.TurnOptions{})
	f.waitEvent(t, "turn_write_blocked")
	f.waitEvent(t, "descendant")
	trigger := time.Now()
	cancel(driver.Cancellation{At: trigger, Cause: context.Canceled})
	got := waitTurn(t, result, teardownWait)
	checkTurnCancellation(t, got.err, trigger)
	f.checkTurnReclaimed(t, h, 0, 1)
}

func TestTurnCancelReclaimsWhileEmitIsBlocked(t *testing.T) {
	f := newFixture(t, "turn-hold")
	h := f.open(t)
	f.waitEvent(t, "descendant")
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(context.Canceled)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	result := runTurnAsync(h, ctx, turnInput, driver.TurnOptions{Emit: func(event driver.Event) {
		close(entered)
		<-release
	}})
	select {
	case <-entered:
	case <-time.After(startupWait):
		t.Fatal("turn did not enter Emit")
	}
	trigger := time.Now()
	cancel(driver.Cancellation{At: trigger, Cause: context.Canceled})
	cutoff := time.NewTimer(time.Until(trigger.Add(teardownWait)))
	defer cutoff.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for h.ReclaimScope() != proctree.Tree {
		select {
		case <-poll.C:
		case <-cutoff.C:
			t.Fatal("process tree was not reclaimed while Emit was blocked")
		}
	}
	if context.Cause(h.work) != nil || time.Since(trigger) > teardownWait {
		t.Fatal("cleanup did not finish within the independent turn cancellation cutoff")
	}
	f.checkTurnReclaimed(t, h, 1, 1)
	select {
	case <-result:
		t.Fatal("RunTurn returned before Emit was released")
	default:
	}
	unblock()
	got := waitTurn(t, result, teardownWait)
	checkTurnCancellation(t, got.err, trigger)
}

func TestTurnDeadlineInterrupts(t *testing.T) {
	f := newFixture(t, "turn-hold")
	h := f.open(t)
	f.waitEvent(t, "descendant")
	deadline := time.Now().Add(time.Second)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	_, err := runWithBridge(h, ctx, turnInput, driver.TurnOptions{})
	checkTurnError(t, err, context.DeadlineExceeded)
	if time.Since(deadline) > teardownWait || len(f.eventsOf(t, "input:user")) != 1 {
		t.Fatal("deadline did not bound cleanup of an active turn")
	}
	f.checkTurnReclaimed(t, h, 1, 1)
}

func TestTurnRejectsControlRequestWithoutApproval(t *testing.T) {
	for _, mode := range []string{"turn-control-tool", "turn-control-unknown"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, mode)
			h := f.open(t)
			_, err := runWithBridge(h, t.Context(), turnInput, driver.TurnOptions{
				Approve: func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
					t.Error("approval callback reached")
					return driver.Allow, nil
				},
				Ask: func(context.Context, driver.Question) (string, error) {
					t.Error("question callback reached")
					return "", nil
				},
			})
			checkTurnError(t, err, errControlRequest)
			if len(f.eventsOf(t, "input:control_response")) != 1 {
				t.Fatal("sent a response beyond the binding acknowledgment")
			}
			f.checkTurnReclaimed(t, h, 0, 0)
		})
	}
}

func TestTurnRejectsControlRequestDuringRulesReceipt(t *testing.T) {
	f := newFixture(t, "turn-control-before-user")
	h := f.bindTurn(t, t.Context(), "", ruleBundle("handoff rules"))
	handoff := newHandoff(t)
	_, err := runWithBridge(h, t.Context(), turnInput, driver.TurnOptions{
		RulesApplied: func(string) error {
			writeTestFile(t, filepath.Join(f.workspace, "fixture-control-request"), nil, 0o600)
			select {
			case <-h.streamFailed:
				return nil
			case <-time.After(teardownWait):
				return errors.New("control request did not fail the stream during the rule receipt")
			}
		},
		Handoff: &handoff, HandoffApplied: func(string) error {
			t.Error("handoff receipt ran after the control request")
			return nil
		},
	})
	checkTurnError(t, err, errControlRequest)
	checkTurnError(t, err, driver.HandoffUnconfirmed)
	if len(f.eventsOf(t, "input:user")) != 0 || len(f.eventsOf(t, "input:control_response")) != 1 {
		t.Fatal("sent user input or a control response after the rule-time request")
	}
	f.checkTurnReclaimed(t, h, 0, 0)
}

func TestTurnRejectsControlRequestDuringUserWrite(t *testing.T) {
	f := newFixture(t, "turn-control-during-write")
	h := f.open(t)
	result := runTurnAsync(h, t.Context(), strings.Repeat("x", 768<<10), driver.TurnOptions{})
	f.waitEvent(t, "turn_write_blocked")
	got := waitTurn(t, result, teardownWait)
	checkTurnError(t, got.err, errControlRequest)
	if len(f.eventsOf(t, "input:user")) != 0 || len(f.eventsOf(t, "input:control_response")) != 1 {
		t.Fatal("completed the blocked user frame or sent a control response")
	}
	f.checkTurnReclaimed(t, h, 0, 0)
}

func ruleBundle(text string) driver.RuleBundle {
	return driver.NewRuleBundle(text, driver.RuleSummary{Bytes: len(text), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(text)))})
}

func newHandoff(t *testing.T) driver.Handoff {
	t.Helper()
	handoff, err := driver.NewHandoff("前一轮确认的进度 🌟\n  文本边界  ")
	if err != nil {
		t.Fatal(err)
	}
	return handoff
}

func (f fixture) bindTurn(t *testing.T, ctx context.Context, ref string, rules driver.RuleBundle) *Handle {
	t.Helper()
	spec := f.spec(ref)
	spec.Rules = rules
	var h driver.Handle
	var err error
	if ref == "" {
		h, err = f.backend().Open(ctx, spec)
	} else {
		h, err = f.backend().Resume(ctx, ref, spec)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	return h.(*Handle)
}

func (f fixture) eventsOf(t *testing.T, kind string) []fixtureEvent {
	t.Helper()
	var events []fixtureEvent
	for _, event := range f.events(t) {
		if event.Kind == kind {
			events = append(events, event)
		}
	}
	return events
}

func (f fixture) checkTurnReclaimed(t *testing.T, h *Handle, interrupts, descendants int) {
	t.Helper()
	if h.ReclaimScope() != proctree.Tree {
		t.Errorf("cleanup scope = %s", h.ReclaimScope())
	}
	for _, event := range f.events(t) {
		switch event.Kind {
		case "input:control_request":
			if event.RequestSubtype == "interrupt" {
				interrupts--
			} else if event.RequestSubtype != "initialize" && event.RequestSubtype != "list_permission_rules" {
				t.Errorf("unexpected stdin control request: %+v", event)
			}
		case "descendant", "probe", "session":
			if event.Kind == "descendant" {
				descendants--
			}
			if gone, err := processExited(event.PID); err != nil || !gone {
				t.Errorf("%s PID %d still active or unconfirmed: %v", event.Kind, event.PID, err)
			}
		}
	}
	if interrupts != 0 || descendants != 0 {
		t.Errorf("expected minus recorded interrupts = %d, descendants = %d", interrupts, descendants)
	}
}

func checkUser(t *testing.T, user fixtureEvent, ref, body string, composed bool) {
	t.Helper()
	if user.SessionID != ref || user.UUID == ref || user.Content != body || user.Role != "user" || user.ClientComposed != composed ||
		string(user.ParentToolUseID) != "null" || !sessionIDPattern.MatchString(user.UUID) || user.UUID[14] != '4' {
		t.Fatal("stdin user frame disagrees with the bound request")
	}
}

func checkTurnError(t *testing.T, err, want error) {
	t.Helper()
	if err == nil || want != nil && !errors.Is(err, want) || strings.Contains(err.Error(), wireSentinel) {
		t.Fatalf("expected safe turn error matching %v, got %v", want, err)
	}
	var cleanup *proctree.CleanupError
	if errors.As(err, &cleanup) {
		t.Fatalf("turn cleanup failed: %v", cleanup)
	}
}

func checkTurnCancellation(t *testing.T, err error, trigger time.Time) {
	t.Helper()
	checkTurnError(t, err, context.Canceled)
	var cancellation driver.Cancellation
	if !errors.As(err, &cancellation) || cancellation.At != trigger || time.Since(trigger) > teardownWait {
		t.Errorf("RunTurn lost its cancellation trigger or cleanup bound: %v after %v", err, time.Since(trigger))
	}
}

type turnOutcome struct {
	text string
	err  error
}

func runWithBridge(h *Handle, ctx context.Context, input string, opts driver.TurnOptions) (string, error) {
	if opts.Approve == nil {
		opts.Approve = func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error) {
			return "", errors.New("unexpected fixture approval")
		}
	}
	if opts.Ask == nil {
		opts.Ask = func(context.Context, driver.Question) (string, error) {
			return "", errors.New("unexpected fixture question")
		}
	}
	return h.RunTurn(ctx, input, opts)
}

func runTurnAsync(h *Handle, ctx context.Context, input string, opts driver.TurnOptions) <-chan turnOutcome {
	result := make(chan turnOutcome, 1)
	go func() {
		text, err := runWithBridge(h, ctx, input, opts)
		result <- turnOutcome{text, err}
	}()
	return result
}

func waitTurn(t *testing.T, result <-chan turnOutcome, timeout time.Duration) turnOutcome {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(timeout):
		t.Fatal("RunTurn missed its expected cutoff")
		return turnOutcome{}
	}
}
