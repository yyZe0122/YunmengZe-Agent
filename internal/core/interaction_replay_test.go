package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestInteractionMixedHistoryRejectsDamagedLedger(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	path, _, workspaceID, err := resolveWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	treeID := session.NewID()
	log := session.NewMemoryTreeLog()
	var seq int64
	appendRow := func(kind string, value any) int64 {
		t.Helper()
		appendSelectionTestRow(t, log, treeID, seq, kind, value)
		seq++
		return seq
	}
	selection := selectionRecord(driver.Selection{
		Driver: driver.NativeID, Provider: "test", Model: "test/model", Role: driver.RoleGeneral,
		RequestedMode: driver.Agent, Mode: driver.Agent, Permission: driver.AllEffects, BackendRef: treeID,
	})
	rules := rulesRecord(emptyTaskRules())
	budget := budgetRecord{Duration: time.Minute}
	base := startRecord{InstanceID: session.NewID(), Workspace: path, WorkspaceID: workspaceID}
	for version := 0; version <= 5; version++ {
		base.RunID = session.NewID()
		switch version {
		case 1:
			base.Selection = selection
		case 2:
			base.Rules = &rules
		case 3:
			base.Limits, base.Budget = &treeLimits{MaxDepth: 3, MaxTreeNodes: 8}, &budget
		case 4:
			base.SchedulerVersion = schedulerVersion
		case 5:
			base.WorktreeVersion = worktreeVersion
		}
		at := appendRow(runStarted, base)
		if base.SchedulerVersion != 0 {
			appendRow(taskState, taskStateRecord{RunID: base.RunID, TaskID: treeID, Seq: at, State: running})
		}
		appendRow(runFinished, finishRecord{RunID: base.RunID, State: completed})
	}
	base.RunID, base.InteractionVersion = session.NewID(), interactionVersion
	a := appendRow(runStarted, base)
	appendRow(taskState, taskStateRecord{RunID: base.RunID, TaskID: treeID, Seq: a, State: running})
	startChild := func(parent string, parentSeq int64, depth int) (string, int64) {
		id := session.NewID()
		childSelection := selection
		childSelection.BackendRef = id
		admitted := appendRow(taskAdmitted, taskAdmissionRecord{
			RunID: base.RunID, TaskID: id, ParentID: parent, ParentSeq: parentSeq,
			Depth: depth, Op: "create", Source: hostTask, Selection: childSelection,
			SampledAt: utcTime(time.Now()), Remaining: budget, Budget: budget, WorktreeMode: inheritWorktree,
		})
		appendRow(taskState, taskStateRecord{RunID: base.RunID, TaskID: parent, Seq: parentSeq, State: waiting, Children: []int64{admitted}})
		appendRow(driverOutput, outputRecord{
			RunID: base.RunID, Event: driver.Event{Type: "task_start", TaskID: id, Text: childSelection.Role},
			Selection: childSelection, Rules: &rules, AdmissionSeq: &admitted,
		})
		return id, admitted
	}
	bID, b := startChild(treeID, a, 1)
	cID, cSeq := startChild(bID, b, 2)
	request := interactionRequestRecord{
		interactionRecord: interactionRecord{
			RunID: base.RunID, TaskID: cID, Kind: localipc.QuestionKind, ID: strconv.FormatInt(seq+1, 10),
			Lineage: []localipc.LineageEntry{{TaskID: treeID, AdmissionSeq: a}, {TaskID: bID, AdmissionSeq: b}, {TaskID: cID, AdmissionSeq: cSeq}},
		},
		OptionCount: new(0), Multiple: new(false),
	}
	appendRow(interactionRequested, request)
	p := localipc.InteractionParams{TreeID: treeID, TaskID: cID, Kind: request.Kind, ID: request.ID}
	cold := func(log *session.TreeLog) *Core {
		t.Helper()
		return startTestCore(t, config, newTestListener(), log, func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
			t.Error("cold interaction query opened Engine")
			return nil, errors.New("unexpected Engine open")
		})
	}
	core := cold(log)
	if view := taskTreeView(t, core, treeID); view.Seq != seq || len(view.Pending) != 1 || view.Pending[0] != request.pending() {
		t.Fatalf("mixed history pending = %+v", view)
	}
	_, err = core.GetInteraction(p)
	requireCode(t, err, errRunUnresolved)
	requireCode(t, answerFixture(core, p, "human answer"), errRunUnresolved)
	rows := readTree(t, log, treeID)
	answer := interactionAnswerRecord{interactionRecord: request.interactionRecord}
	for _, name := range []string{"lineage order", "parent admission", "request kind", "answer kind", "version", "missing version",
		"duplicate answer", "resume before answer", "resume after cancel", "terminal with pending", "private event"} {
		t.Run(name, func(t *testing.T) {
			bad := session.NewMemoryTreeLog()
			for _, row := range rows {
				payload := json.RawMessage(row.Payload)
				var encodeErr error
				if row.Seq == a && (name == "version" || name == "missing version") {
					mutated := base
					mutated.InteractionVersion = 2
					if name == "missing version" {
						mutated.InteractionVersion = 0
					}
					payload, encodeErr = json.Marshal(mutated)
				}
				if row.Type == interactionRequested {
					mutated := request
					mutated.Lineage = append([]localipc.LineageEntry(nil), request.Lineage...)
					switch name {
					case "lineage order":
						mutated.Lineage[0], mutated.Lineage[1] = mutated.Lineage[1], mutated.Lineage[0]
					case "parent admission":
						mutated.Lineage[1].AdmissionSeq--
					case "request kind":
						mutated.Kind = localipc.ApprovalKind
					}
					payload, encodeErr = json.Marshal(mutated)
				}
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				if _, err := bad.AppendEvent(t.Context(), treeID, row.Seq-1, row.Type, payload); err != nil {
					t.Fatal(err)
				}
			}
			switch name {
			case "answer kind":
				wrong := answer
				wrong.Kind, wrong.Decision = localipc.ApprovalKind, new(driver.Allow)
				appendSelectionTestRow(t, bad, treeID, seq, interactionAnswered, wrong)
			case "duplicate answer":
				appendSelectionTestRow(t, bad, treeID, seq, interactionAnswered, answer)
				appendSelectionTestRow(t, bad, treeID, seq+1, interactionAnswered, answer)
			case "resume before answer":
				appendSelectionTestRow(t, bad, treeID, seq, taskState, taskStateRecord{RunID: base.RunID, TaskID: cID, Seq: cSeq, State: running})
			case "resume after cancel":
				appendSelectionTestRow(t, bad, treeID, seq, interactionAnswered, answer)
				appendSelectionTestRow(t, bad, treeID, seq+1, taskCancel, taskCancelRecord{RunID: base.RunID, TaskID: bID, Seq: b, Reason: cancelSubtree})
				appendSelectionTestRow(t, bad, treeID, seq+2, taskState, taskStateRecord{RunID: base.RunID, TaskID: cID, Seq: cSeq, State: running})
			case "terminal with pending":
				appendSelectionTestRow(t, bad, treeID, seq, driverOutput, outputRecord{
					RunID: base.RunID, Event: driver.Event{Type: "task_end", TaskID: cID, State: driver.TaskFailed}, AdmissionSeq: &cSeq,
				})
			case "private event":
				appendSelectionTestRow(t, bad, treeID, seq, interactionAnswered, answer)
				appendSelectionTestRow(t, bad, treeID, seq+1, taskState, taskStateRecord{RunID: base.RunID, TaskID: cID, Seq: cSeq, State: running})
				appendSelectionTestRow(t, bad, treeID, seq+2, driverOutput, outputRecord{
					RunID: base.RunID, Event: driver.Event{Type: "tool_end", Tool: "ask_user", Text: "private", TaskID: cID}, AdmissionSeq: &cSeq,
				})
			}
			_, err := cold(bad).GetInteraction(p)
			requireCode(t, err, errStorage)
		})
	}
}

func TestInteractionReplayRejectsNoncanonicalDriverEventWithoutPublishing(t *testing.T) {
	for _, tc := range []struct{ name, fields string }{
		{"duplicate text", `"text":"private-answer","text":""`},
		{"unknown field", `"arguments":"private-question"`},
		{"unknown usage field", `"usage":{"input_tokens":1,"secret":"private-answer"}`},
		{"unknown cost field", `"usage":{"cost":{"currency":"USD","secret":"private"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, dir := t.TempDir(), t.TempDir()
			path, _, workspaceID, err := resolveWorkspace(dir)
			if err != nil {
				t.Fatal(err)
			}
			log := session.NewMemoryTreeLog()
			p := localipc.RunParams{TreeID: session.NewID(), RunID: session.NewID()}
			start := startRecord{
				RunID: p.RunID, InstanceID: session.NewID(), Workspace: path, WorkspaceID: workspaceID,
				Selection: selectionRecord(driver.Selection{
					Driver: driver.NativeID, Provider: "test", Model: "test/model", Role: driver.RoleGeneral,
					RequestedMode: driver.Agent, Mode: driver.Agent, Permission: driver.AllEffects, BackendRef: p.TreeID,
				}),
				Rules: new(rulesRecord(emptyTaskRules())), Limits: &treeLimits{MaxDepth: 3, MaxTreeNodes: 8},
				Budget: &budgetRecord{Duration: time.Minute}, SchedulerVersion: schedulerVersion,
				WorktreeVersion: worktreeVersion, InteractionVersion: interactionVersion,
			}
			appendSelectionTestRow(t, log, p.TreeID, 0, runStarted, start)
			appendSelectionTestRow(t, log, p.TreeID, 1, taskState, taskStateRecord{RunID: p.RunID, TaskID: p.TreeID, Seq: 1, State: running})
			listener := newTestListener()
			hot := startTestCore(t, config, listener, log, memoryFactory)
			before := taskTreeView(t, hot, p.TreeID)
			peer := versionedPeer(t, listener, 4, "tree", localipc.HumanInteractions)
			if got := subscribeWire(t, peer, "live", p.TreeID, before.Seq); got.HeadSeq != before.Seq || got.Mode != "replay" {
				t.Fatalf("initial subscription = %+v", got)
			}
			appendSelectionTestRow(t, log, p.TreeID, before.Seq, driverOutput, outputRecord{
				RunID: p.RunID, Event: driver.Event{Type: "tool_start", Tool: "ask_user"},
			})
			bad := json.RawMessage(fmt.Sprintf(`{"run_id":%q,"event":{"type":"tool_end","tool":"ask_user",%s}}`, p.RunID, tc.fields))
			if _, err := log.AppendEvent(t.Context(), p.TreeID, before.Seq+1, driverOutput, bad); err != nil {
				t.Fatal(err)
			}

			_, err = hot.Status(p)
			requireCode(t, err, errStorage)
			entry := hot.tree(p.TreeID)
			entry.mu.Lock()
			after := entry.state.view
			entry.mu.Unlock()
			hot.releaseTree(entry)
			if !reflect.DeepEqual(after, before) {
				t.Fatalf("incremental replay advanced the head from %+v to %+v", before, after)
			}
			// A live publication would already be in the observer's outbox.
			resultWire[localipc.Empty](t, callWire(t, peer, "barrier", "ping", localipc.Empty{}), "barrier")
			if got := subscribeWire(t, peer, "after", p.TreeID, before.Seq); got.HeadSeq != before.Seq {
				t.Fatalf("incremental replay advanced the subscription head: %+v", got)
			}

			coldListener := newTestListener()
			cold := startTestCore(t, config, coldListener, log, memoryFactory)
			_, err = cold.Status(p)
			requireCode(t, err, errStorage)
			coldPeer := versionedPeer(t, coldListener, 4, "tree", localipc.HumanInteractions)
			frame := callWire(t, coldPeer, "cold", "subscribe", localipc.SubscribeParams{TreeID: p.TreeID})
			if frame != (localipc.Error{RequestID: "cold", Code: "tree_not_found"}) {
				t.Fatalf("cold replay published corrupt history: %#v", frame)
			}
		})
	}
}

func TestInteractionSameTaskReentryAndCoreGeneration(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", schedulerChat(1, 3, 16, 32))
	synctest.Test(t, func(t *testing.T) {
		log := session.NewMemoryTreeLog()
		hot, l, d := startInteractionFixture(t, config, log)
		start, root := openInteractionRoot(t, hot, d, localipc.StartTurnParams{Workspace: dir})
		spec := taskSpec(driver.NativeID, driver.Agent)
		first, stopFirst := startHostedCall(t, root.ctx, root.opts.Tasks, spec)
		got := make(chan interactionOutcome, 2)
		go func() { got <- makeInteraction(first.ctx, first.opts, localipc.QuestionKind) }()
		synctest.Wait()
		old := wantPending(t, hot, first.node.ParentRef, localipc.QuestionKind)
		if err := answerFixture(hot, old, "first"); err != nil {
			t.Fatal(err)
		}
		if out := <-got; out.value != "first" || out.err != nil {
			t.Fatalf("first answer = %+v", out)
		}
		stopFirst()

		spec.TaskID = first.node.TaskID
		second, stopSecond := startHostedCall(t, root.ctx, root.opts.Tasks, spec)
		go func() { got <- makeInteraction(second.ctx, second.opts, localipc.QuestionKind) }()
		synctest.Wait()
		current := wantPending(t, hot, second.node.ParentRef, localipc.QuestionKind)
		if current.TaskID != old.TaskID || second.node.Seq <= first.node.Seq || current.ID == old.ID {
			t.Fatalf("continuation reused the old invocation: old=%v new=%v", old, current)
		}
		peer := versionedPeer(t, l, 4, localipc.HumanInteractions)
		method, params := answerParams(old, "stale")
		if got := callWire(t, peer, "old-id", method, params); got != (localipc.Error{RequestID: "old-id", Code: string(errInteractionNotPending)}) {
			t.Fatalf("old ID got %+v", got)
		}
		if out := makeInteraction(t.Context(), first.opts, localipc.QuestionKind); out.err == nil || out.value != "" {
			t.Fatalf("previous invocation asked a question through new admission: %+v", out)
		}
		if len(got) != 0 {
			t.Fatal("stale requests woke the continued invocation")
		}

		coldListener := newTestListener()
		cold := startTestCore(t, config, coldListener, log, func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
			t.Error("cold query opened Engine")
			return nil, errors.New("unexpected Engine open")
		})
		if view := taskTreeView(t, cold, start.TreeID); !reflect.DeepEqual(view, taskTreeView(t, hot, start.TreeID)) {
			t.Fatalf("cold and hot tree views differ: %+v", view)
		}
		rawServer, rawPeer := net.Pipe()
		coldListener.incoming <- rawServer
		newClient, err := localipc.NewClient(rawPeer, localipc.Hello{Major: 1, Minor: 4, Capabilities: []string{localipc.HumanInteractions}})
		if err != nil {
			t.Fatal(err)
		}
		defer newClient.Close()
		method, params = answerParams(current, "after restart")
		if err := localipc.WriteFrame(rawPeer, localipc.Request{InstanceID: hot.InstanceID(), RequestID: "old-generation", Method: method, Params: params}); err != nil {
			t.Fatal(err)
		}
		if frame := readWire(t, newClient); frame != (localipc.Error{RequestID: "old-generation", Code: "instance_changed"}) {
			t.Fatalf("old generation response = %#v", frame)
		}
		if frame := callWire(t, newClient, "new-generation", method, params); frame != (localipc.Error{RequestID: "new-generation", Code: string(errRunUnresolved)}) {
			t.Fatalf("new generation answered old pending item: %#v", frame)
		}
		if frame := callWire(t, newClient, "get", localipc.GetInteraction, current); frame != (localipc.Error{RequestID: "get", Code: string(errRunUnresolved)}) {
			t.Fatalf("new generation exposed old details: %#v", frame)
		}
		if err := answerFixture(hot, current, "second"); err != nil {
			t.Fatal(err)
		}
		if out := <-got; out.value != "second" || out.err != nil {
			t.Fatalf("second answer = %+v", out)
		}
		stopSecond()
		root.finish <- struct{}{}
		synctest.Wait()
		requireStatus(t, hot, localipc.RunParams(start), completed)
		requireStatus(t, cold, localipc.RunParams(start), completed)
		hot.bindInteractions = nil
		_, err = hot.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "resume", SessionID: &start.TreeID})
		requireCode(t, err, "approval_unavailable")
		if d.resumed.Load() != 0 {
			t.Fatal("missing bridge reached Driver.Resume")
		}
	})
}
