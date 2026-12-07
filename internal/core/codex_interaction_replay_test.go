package core

import (
	"encoding/json"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestCodexSandboxAndPreTurnRequests(t *testing.T) {
	install := newCodexInstall(t)
	for _, behavior := range []string{"wide-network", "wide-roots", "wrong-root", "wide-tmp", "explicit-workspace-root",
		"request-during-initialize", "request-during-bind", "request-during-rules", "early-overflow", "early-overflow-count"} {
		t.Run(behavior, func(t *testing.T) {
			f := install.scenario(t, behavior, "")
			c, _ := f.core(t, f.log, allowFixturePolicy)
			if behavior == "explicit-workspace-root" {
				run := f.start(t, c, f.params())
				f.finish(t, run, completed)
				return
			}
			if behavior == "request-during-rules" || strings.HasPrefix(behavior, "early-overflow") {
				run := f.start(t, c, f.params())
				finish := f.finish(t, run, failed)
				want := "unsupported server request"
				if strings.HasPrefix(behavior, "early-overflow") {
					want = "too many Codex messages before turn/start response"
				} else if slices.Contains(f.methods(t), "turn/start") {
					t.Fatal("rule injection request reached turn/start")
				}
				if !strings.Contains(finish.Error, want) {
					t.Fatalf("wrong pre-turn failure: %+v", finish)
				}
				assertCodexLedger(t, f, run, 0, 0, 1)
				return
			}
			_, err := c.StartTurn(f.params())
			requireCode(t, err, "engine_error")
			if slices.Contains(f.methods(t), "turn/start") {
				t.Fatalf("startup rejection reached turn/start: %v", f.methods(t))
			}
			if strings.HasPrefix(behavior, "request-") {
				if !strings.Contains(err.Error(), "unsupported server request") || len(codexReplies(t, f)) != 1 {
					t.Fatalf("pre-turn request did not get a correlated refusal: %v, %v", err, f.trace(t))
				}
			} else if !strings.Contains(err.Error(), "incompatible thread binding") {
				t.Fatalf("wrong sandbox rejection: %v", err)
			}
		})
	}
}

func TestCodexEarlyRequestWaitsForTurnBinding(t *testing.T) {
	f := newCodexInstall(t).scenario(t, "early-valid", "")
	c, _ := f.core(t, f.log, allowFixturePolicy)
	run := f.start(t, c, f.params())
	f.awaitMethod(t, "server-request")
	if pending := taskTreeView(t, c, run.TreeID).Pending; len(pending) != 0 || len(codexReplies(t, f)) != 0 {
		t.Fatalf("unbound request created a pending item or reply: %+v", pending)
	}
	f.write(t, ".release-start-response", "go")
	p := awaitCodexInteraction(t, c, run, localipc.ApprovalKind, "")
	if err := answerFixture(c, p, "allow"); err != nil {
		t.Fatal(err)
	}
	f.finish(t, run, completed)
	if replies := codexReplies(t, f); len(replies) != 1 || replies[0].Text != `{"decision":"accept"}` ||
		countMethod(f.methods(t), "effect") != 1 {
		t.Fatalf("unexpected reply to the buffered server request: %+v", replies)
	}
	assertCodexLedger(t, f, run, 1, 1, 0)
}

func TestCodexColdInteractionReplayRejectsOldDecisionsAndDamagedLedger(t *testing.T) {
	f := newCodexInstall(t).scenario(t, "approval-hold", "")
	hot, _ := f.core(t, f.log, allowFixturePolicy)
	run := f.start(t, hot, f.params())
	p := awaitCodexInteraction(t, hot, run, localipc.ApprovalKind, "")
	prefix := readCodexTree(t, f.log, run.TreeID)
	copyLog := func(rows []session.TreeEvent) *session.TreeLog {
		t.Helper()
		log := session.NewMemoryTreeLog()
		for _, row := range rows {
			if _, err := log.AppendEvent(t.Context(), run.TreeID, row.Seq-1, row.Type, row.Payload); err != nil {
				t.Fatal(err)
			}
		}
		return log
	}
	log := copyLog(prefix)
	before := len(f.trace(t))
	cold, listener := f.core(t, log, allowFixturePolicy)
	if view := taskTreeView(t, cold, run.TreeID); !slices.Equal(view.Pending, []localipc.Pending{{Kind: p.Kind, ID: p.ID, TaskID: p.TaskID}}) {
		t.Fatalf("old pending item disappeared during replay: %+v", view)
	}
	server, raw := net.Pipe()
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(6 * time.Second))
	listener.incoming <- server
	peer, err := localipc.NewClient(raw, localipc.Hello{Major: 1, Minor: 4, Capabilities: []string{localipc.HumanInteractions}})
	if err != nil {
		t.Fatal(err)
	}
	method, payload := answerParams(p, "allow")
	if err := localipc.WriteFrame(raw, localipc.Request{InstanceID: hot.InstanceID(), RequestID: "old-epoch", Method: method, Params: payload}); err != nil {
		t.Fatal(err)
	}
	if got := readWire(t, peer); got != (localipc.Error{RequestID: "old-epoch", Code: "instance_changed"}) {
		t.Fatalf("old Core generation got %+v", got)
	}
	for _, req := range []struct {
		method string
		params any
	}{{localipc.GetInteraction, p}, {method, payload}} {
		if got := callWire(t, peer, req.method, req.method, req.params); got != (localipc.Error{RequestID: req.method, Code: string(errRunUnresolved)}) {
			t.Fatalf("cold generation exposed or consumed an unfinished interaction: %+v", got)
		}
	}
	if len(f.trace(t)) != before || len(readCodexTree(t, log, run.TreeID)) != len(prefix) {
		t.Fatal("cold replay started Codex or wrote to the ledger")
	}
	f.host = hot
	if err := hot.CancelRun(localipc.RunParams(run)); err != nil {
		t.Fatal(err)
	}
	f.finish(t, run, cancelled)
	rows := readCodexTree(t, f.log, run.TreeID)
	var req interactionRequestRecord
	if err := json.Unmarshal(prefix[len(prefix)-1].Payload, &req); err != nil || req.ID != p.ID {
		t.Fatalf("read pending request from the ledger: %v, %+v", err, req)
	}
	answer := interactionAnswerRecord{interactionRecord: req.interactionRecord, Decision: new(driver.Allow)}
	before = len(f.trace(t))
	for _, mode := range []string{"bad-lineage", "duplicate-consume", "resume-after-cancel"} {
		t.Run(mode, func(t *testing.T) {
			log := copyLog(prefix)
			seq := int64(len(prefix))
			switch mode {
			case "bad-lineage":
				bad := req
				bad.Lineage = []localipc.LineageEntry{{TaskID: run.TreeID, AdmissionSeq: req.Lineage[0].AdmissionSeq + 1}}
				log = copyLog(prefix[:len(prefix)-1])
				appendSelectionTestRow(t, log, run.TreeID, seq-1, interactionRequested, bad)
			case "duplicate-consume":
				appendSelectionTestRow(t, log, run.TreeID, seq, interactionAnswered, answer)
				appendSelectionTestRow(t, log, run.TreeID, seq+1, interactionAnswered, answer)
			case "resume-after-cancel":
				appendSelectionTestRow(t, log, run.TreeID, seq, interactionAnswered, answer)
				cancel := rows[slices.IndexFunc(rows, func(row session.TreeEvent) bool { return row.Type == taskCancel })]
				if _, err := log.AppendEvent(t.Context(), run.TreeID, seq+1, cancel.Type, cancel.Payload); err != nil {
					t.Fatal(err)
				}
				appendSelectionTestRow(t, log, run.TreeID, seq+2, taskState, taskStateRecord{
					RunID: run.RunID, TaskID: run.TreeID, Seq: req.Lineage[0].AdmissionSeq, State: running,
				})
			}
			replay, _ := f.core(t, log, allowFixturePolicy)
			_, err := replay.GetInteraction(p)
			requireCode(t, err, errStorage)
		})
	}
	if len(f.trace(t)) != before {
		t.Fatal("damaged snapshots started a backend")
	}
}
