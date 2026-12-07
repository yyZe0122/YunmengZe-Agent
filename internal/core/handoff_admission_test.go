package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestHandoffConfirmationAuthorizesOneTurnAtOneHead(t *testing.T) {
	f := newHandoffCase(t, nil)
	c, l, peer := f.open(t, f.log)
	first := handoffStart(t, peer, "first", f.nativeParams("source", nil))
	handoffFinish(t, c, l, first, completed)
	other := handoffStart(t, peer, "other", f.nativeParams("different tree", nil))
	handoffFinish(t, c, l, other, completed)
	body := "Confirmed " + handoffSentinel + " 内容"
	to := f.switchParams(first.TreeID, "codex", "work/vendor/target", &body)
	p := handoffPrepare(t, peer, to)
	params := confirmedHandoff(to, p, "next")
	for _, legacy := range []*localipc.Client{
		versionedPeer(t, l, 4, localipc.TurnHandoff, localipc.TurnSelection),
		versionedPeer(t, l, 5, localipc.TurnSelection),
	} {
		for method, arg := range map[string]any{"start_turn": params, localipc.PrepareHandoff: to, localipc.GetTurnHandoff: localipc.RunParams(first)} {
			want := localipc.Error{RequestID: "limited", Code: "unsupported_command"}
			if err := legacy.Send("limited", method, arg); err != want {
				t.Fatalf("limited client %s: %v", method, err)
			}
		}
	}
	detailPeer := versionedPeer(t, l, 5, localipc.TurnHandoff, localipc.TurnSelection, localipc.TurnRules)
	reject := func(id, code string, edit func(*localipc.StartTurnParams)) {
		t.Helper()
		wrong := params
		wrong.Handoff = new(*params.Handoff)
		edit(&wrong)
		reply := handoffWireError(t, callWire(t, detailPeer, id, "start_turn", wrong), id, code)
		if strings.Contains(reply.Detail, handoffSentinel) {
			t.Fatal("error response included the summary")
		}
	}
	reject("not-confirmed", "invalid_handoff", func(p *localipc.StartTurnParams) { p.Handoff.Confirmed = false })
	reject("no-hash", "invalid_handoff", func(p *localipc.StartTurnParams) { p.Handoff.ConfirmationSHA256 = "" })
	reject("missing-handoff", "binding_mismatch", func(p *localipc.StartTurnParams) { p.Handoff = nil })
	reject("alter-body", "invalid_handoff", func(p *localipc.StartTurnParams) { p.Handoff.Body = "c" + body[1:] })
	reject("alter-target", "invalid_handoff", func(p *localipc.StartTurnParams) { p.Model = new("alt/vendor/target") })
	reject("alter-role", "binding_mismatch", func(p *localipc.StartTurnParams) { p.Role = new("explore") })
	reject("alter-mode", "strict_plan_unsupported", func(p *localipc.StartTurnParams) { p.Mode = new("plan") })
	reject("other-tree", "invalid_handoff", func(p *localipc.StartTurnParams) { p.SessionID = &other.TreeID })
	reject("other-workspace", "workspace_mismatch", func(p *localipc.StartTurnParams) { p.Workspace = t.TempDir() })
	for _, invalid := range []string{" \t\u3000", maxHandoffBody() + "<"} {
		bad := to
		bad.Body = &invalid
		handoffWireError(t, callWire(t, peer, "invalid-body", localipc.PrepareHandoff, bad), "invalid-body", "invalid_handoff")
	}
	reject("8k-plus-one", "invalid_handoff", func(p *localipc.StartTurnParams) { p.Handoff.Body = maxHandoffBody() + "<" })
	writeCoreRule(t, f.work, ".starscode/AGENTS.md", "<!-- starscode:end -->")
	rulesReply := handoffWireError(t, callWire(t, detailPeer, "rules-error", "start_turn", params), "rules-error", "rules_error")
	if err := os.RemoveAll(filepath.Join(f.work, ".starscode")); err != nil {
		t.Fatal(err)
	}
	if rulesReply.Detail == "" || strings.Contains(rulesReply.Detail, handoffSentinel) {
		t.Fatalf("expected non-empty detailed error without summary: %q", rulesReply.Detail)
	}
	resume := f.nativeParams("ordinary Native model change", &first.TreeID)
	resume.Driver, resume.Model = new(driver.NativeID), new("test/vendor/new")
	next := handoffStart(t, peer, "ordinary", resume)
	handoffFinish(t, c, l, next, completed)
	if req := f.requestsSeen()[2]; req.Model != "vendor/new" || !strings.Contains(userMessages(req)[0], "source") {
		t.Fatal("ordinary Native model change abandoned the source private session")
	}
	reject("stale-head", "invalid_handoff", func(*localipc.StartTurnParams) {})
	if len(f.trace(t)) != 0 {
		t.Fatalf("unauthorized confirmations reached Codex: %v", f.methods(t))
	}

	// A view minted at the current head also expires when the serving Core changes.
	p = handoffPrepare(t, peer, to)
	params = confirmedHandoff(to, p, "next")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c, l, peer = f.open(t, f.log)
	detailPeer = versionedPeer(t, l, 5, localipc.TurnHandoff, localipc.TurnSelection, localipc.TurnRules)
	reject("old-generation", "invalid_handoff", func(*localipc.StartTurnParams) {})
	if len(f.trace(t)) != 0 {
		t.Fatal("another Core generation reused the old confirmation")
	}

	f.setBehavior(t, "hold")
	params = confirmedHandoff(to, handoffPrepare(t, peer, to), "next")
	peers := []*localipc.Client{peer, handoffPeer(t, l)}
	for i, contender := range peers {
		if err := contender.Send("race-"+string(rune('a'+i)), "start_turn", params); err != nil {
			t.Fatal(err)
		}
	}
	var winner, count int
	var run localipc.StartTurnResult
	for i, contender := range peers {
		id := "race-" + string(rune('a'+i))
		switch reply := readWire(t, contender).(type) {
		case localipc.Result:
			run = resultWire[localipc.StartTurnResult](t, reply, id)
			winner, count = i, count+1
		default:
			handoffWireError(t, reply, id, "run_busy")
		}
	}
	if count != 1 || run.TreeID != first.TreeID || countMethod(f.methods(t), "thread/start") != 1 {
		t.Fatalf("competing starts produced %d winners, %v", count, f.methods(t))
	}
	reconnect := handoffPeer(t, l)
	id := "race-" + string(rune('a'+winner))
	if receipt := handoffStart(t, reconnect, id, params); receipt != run {
		t.Fatal("retry did not recover the accepted receipt")
	}
	altered := params
	altered.Handoff = new(*params.Handoff)
	altered.Handoff.Body += "!"
	handoffWireError(t, callWire(t, reconnect, id, "start_turn", altered), id, "request_id_conflict")
	handoffWireError(t, callWire(t, reconnect, "prepare-busy", localipc.PrepareHandoff, to), "prepare-busy", "run_busy")
	waitCodexFixture(t, func() bool {
		return handoffQueryRun(t, reconnect, run).State == localipc.HandoffApplied
	})
	if err := peers[winner].Close(); err != nil {
		t.Fatal(err)
	}
	if state := resultWire[localipc.StatusResult](t, callWire(t, reconnect, "status", "status", localipc.RunParams(run)), "status"); state.State != running {
		t.Fatalf("disconnect canceled the accepted turn: %+v", state)
	}

	// Reopen a durable prefix as a different Core generation with no owner.
	old, err := session.OpenTreeLog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range readTree(t, f.log, run.TreeID) {
		if _, err := old.AppendEvent(t.Context(), run.TreeID, row.Seq-1, row.Type, row.Payload); err != nil {
			t.Fatal(err)
		}
		if row.Type == handoffApplied {
			break
		}
	}
	_, _, oldPeer := f.open(t, old)
	handoffWireError(t, callWire(t, oldPeer, "unresolved-prepare", localipc.PrepareHandoff, to), "unresolved-prepare", "run_unresolved")
	handoffWireError(t, callWire(t, oldPeer, "unresolved-start", "start_turn", params), "unresolved-start", "run_unresolved")
	resultWire[localipc.Empty](t, callWire(t, reconnect, "cancel", "cancel_run", localipc.RunParams(run)), "cancel")
	handoffFinish(t, c, l, run, cancelled)
	if record := handoffQueryRun(t, reconnect, run); record.State != localipc.HandoffApplied || record.Target != record.Effective.Selection {
		t.Fatalf("cancel after receipt reverted the binding: %+v", record)
	}
	if countMethod(f.methods(t), "thread/start") != 1 || countMethod(f.methods(t), "turn/start") != 1 {
		t.Fatal("retry, unauthorized changes or cold replay repeated backend work")
	}
}
