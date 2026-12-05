package core

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestTaskTreeReplayRejectsDamagedNewRecords(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(4, 10, 5))
	synctest.Test(t, func(t *testing.T) {
		log, store := session.NewMemoryTreeLog(), session.NewMemory()
		c, _, calls := startTaskTreeCore(t, config, log, store)
		started, run, finish := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir})
		defer finish()
		admit := func(parent ParentRef, req NodeSpec) AdmittedNode {
			t.Helper()
			node, err := c.AdmitChild(parent, req)
			if err != nil {
				t.Fatal(err)
			}
			return node
		}
		leftReq, rightReq := taskSpec("host", driver.Agent), taskSpec("host", driver.Agent)
		leftReq.Permission = new(driver.Task | driver.FileWrite)
		leftReq.Budget.Steps = new(2)
		right := admit(run.tasks.Parent, rightReq)
		leftBranch, stop := startHostedCall(t, run.ctx, run.tasks, leftReq)
		defer stop()
		left := leftBranch.node
		childReq := rightReq
		childReq.Budget.Steps = new(1)
		childReq.Budget.Deadline = new(time.Now().Add(time.Hour))
		child := admit(left.ParentRef, childReq)
		stop()
		nativeHost := admit(run.tasks.Parent, taskSpec(driver.NativeID, driver.Agent))
		weakHost := admit(run.tasks.Parent, taskSpec("weak", driver.Agent))
		finish()
		synctest.Wait()
		_, next, finishNext := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir, SessionID: &started.TreeID})
		defer finishNext()
		leftReq.TaskID, rightReq.TaskID = left.TaskID, right.TaskID
		right = admit(next.tasks.Parent, rightReq)
		leftBranch, stopNext := startHostedCall(t, next.ctx, next.tasks, leftReq)
		defer stopNext()
		left = leftBranch.node
		nested := taskSpec("host", driver.Agent)
		nested.TaskID = child.TaskID
		resumed := admit(left.ParentRef, nested)
		stopNext()
		finishNext()
		synctest.Wait()
		want := taskTreeView(t, c, started.TreeID)
		rows := readTree(t, log, started.TreeID)
		var nextStart int64
		for _, row := range rows {
			if row.Type == runStarted {
				nextStart = row.Seq
			}
		}
		cold, _, _ := startTaskTreeCore(t, config, log, store)
		if got := taskTreeView(t, cold, started.TreeID); !reflect.DeepEqual(got, want) || len(cold.workspaces) != 0 || cold.snapshot != nil {
			t.Fatalf("cold tree differs from its hot projection: %+v / %+v", got, want)
		}
		for _, tc := range []struct {
			name string
			seq  int64
			edit func(map[string]any)
		}{
			{"wrong parent sequence", child.Seq, func(m map[string]any) { m["parent_seq"] = 1 }},
			{"cycle", child.Seq, func(m map[string]any) { m["parent_task_id"], m["parent_seq"] = child.TaskID, child.Seq }},
			{"wrong depth", child.Seq, func(m map[string]any) { m["depth"] = 1 }},
			{"node count", 1, func(m map[string]any) { m["tree_limits"].(map[string]any)["max_tree_nodes"] = 3 }},
			{"wrong previous parent", resumed.Seq, func(m map[string]any) {
				m["parent_task_id"], m["parent_seq"] = right.TaskID, right.Seq
			}},
			{"duplicate create", resumed.Seq, func(m map[string]any) { m["op"] = "create" }},
			{"larger mask", child.Seq, func(m map[string]any) { m["selection"].(map[string]any)["effective_permission"] = driver.AllEffects }},
			{"sample beyond parent", child.Seq, func(m map[string]any) { m["remaining"].(map[string]any)["steps"] = 3 }},
			{"grant beyond sample", child.Seq, func(m map[string]any) { m["budget"].(map[string]any)["steps"] = 3 }},
			{"grant beyond first", resumed.Seq, func(m map[string]any) {
				m["budget"].(map[string]any)["steps"] = 2
			}},
			{"repeated first deadline", resumed.Seq, func(m map[string]any) {
				m["first_deadline"] = m["budget"].(map[string]any)["deadline"]
			}},
			{"missing first deadline", child.Seq, func(m map[string]any) { delete(m, "first_deadline") }},
			{"missing narrowed first deadline", child.Seq, func(m map[string]any) {
				delete(m, "first_deadline")
				m["remaining"].(map[string]any)["deadline"] = time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339Nano)
			}},
			{"old native source in scheduled run", nativeHost.Seq, func(m map[string]any) { m["source"] = nativeTask }},
			{"weak host with task permission", weakHost.Seq, addTaskPermission},
			{"unknown host with task permission", weakHost.Seq, func(m map[string]any) {
				m["selection"].(map[string]any)["driver"] = "unknown"
				addTaskPermission(m)
			}},
			{"sample at deadline", child.Seq, func(m map[string]any) {
				m["budget"].(map[string]any)["deadline"] = m["sampled_at"]
			}},
			{"sample non-UTC", child.Seq, func(m map[string]any) { m["sampled_at"] = "2025-03-01T00:00:00+00:00" }},
			{"missing parent", child.Seq, func(m map[string]any) { delete(m, "parent_task_id") }},
			{"missing budget dimension", child.Seq, func(m map[string]any) { delete(m["budget"].(map[string]any), "duration_ns") }},
			{"missing root budget", 1, func(m map[string]any) { delete(m, "budget") }},
			{"missing tree limit", 1, func(m map[string]any) { delete(m["tree_limits"].(map[string]any), "max_depth") }},
			{"null optional steps", child.Seq, func(m map[string]any) { m["remaining"].(map[string]any)["steps"] = nil }},
			{"format downgrade", nextStart, func(m map[string]any) { delete(m, "tree_limits"); delete(m, "budget") }},
			{"scheduler downgrade", nextStart, func(m map[string]any) { delete(m, "scheduler_version") }},
		} {
			func() {
				t.Log(tc.name)
				damaged := session.NewMemoryTreeLog()
				for _, row := range rows {
					raw := row.Payload
					if row.Seq == tc.seq {
						var field map[string]any
						if err := json.Unmarshal(raw, &field); err != nil {
							t.Fatal(err)
						}
						tc.edit(field)
						var err error
						raw, err = json.Marshal(field)
						if err != nil || bytes.Equal(raw, row.Payload) {
							t.Fatalf("invalid damage fixture: %s, %v", raw, err)
						}
					}
					if _, err := damaged.AppendEvent(t.Context(), started.TreeID, row.Seq-1, row.Type, raw); err != nil {
						t.Fatal(err)
					}
				}
				reader, l, _ := startTaskTreeCore(t, config, damaged, store)
				_, err := reader.Status(localipc.RunParams{TreeID: started.TreeID, RunID: started.RunID})
				requireCode(t, err, errStorage)
				_, err = reader.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "continue", SessionID: &started.TreeID})
				requireCode(t, err, errStorage)
				peer := connectTest(t, l)
				defer peer.Close()
				if _, err := peer.Subscribe("corrupt", started.TreeID, 0); err != nil {
					t.Fatal(err)
				}
				if got := readWire(t, peer); got != (localipc.Error{RequestID: "corrupt", Code: "tree_not_found"}) {
					t.Fatalf("published damaged tree: %+v", got)
				}
			}()
		}
	})
}

func addTaskPermission(record map[string]any) {
	selection := record["selection"].(map[string]any)
	selection["effective_permission"] = driver.Permission(selection["effective_permission"].(float64)) | driver.Task
}

func TestTaskTreeLegacyPrefixKeepsHistoryAndRejectsFirstBindingAboveLimits(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(2, 3, 32))
	synctest.Test(t, func(t *testing.T) {
		log, store := session.NewMemoryTreeLog(), session.NewMemory()
		path, _, workspaceID, err := resolveWorkspace(dir)
		if err != nil {
			t.Fatal(err)
		}
		item, err := store.Create(t.Context(), session.Session{Workspace: path, Mode: session.Agent, Model: "test/model"})
		if err != nil {
			t.Fatal(err)
		}
		leaf, instance := session.NewID(), session.NewID()
		const legacyOnly = "child"
		runs := []string{session.NewID(), session.NewID(), session.NewID(), session.NewID()}
		seq := int64(0)
		appendRow := func(typ string, row any) {
			appendSelectionTestRow(t, log, item.ID, seq, typ, row)
			seq++
		}
		root := startRecord{InstanceID: instance, Workspace: path, WorkspaceID: workspaceID}
		child := outputRecord{Event: driver.Event{Type: "task_start", TaskID: leaf, Text: driver.RoleGeneral}}
		firstSelection := recordedRuleSelection(leaf, driver.FileWrite)
		summary := rulesRecord(emptyTaskRules())
		for i, run := range runs {
			root.RunID, child.RunID = run, run
			if i == 2 {
				root.Selection, child.Selection = recordedRuleSelection(item.ID, driver.AllEffects), firstSelection
			}
			if i == 3 {
				root.Rules, child.Rules = &summary, &summary
			}
			appendRow(runStarted, root)
			appendRow(driverOutput, child)
			if i < 2 {
				second := child
				second.Event.TaskID = legacyOnly
				appendRow(driverOutput, second)
				second.Event.Type, second.Event.Text = "delta", "legacy text"
				appendRow(driverOutput, second)
				second.Event.Type, second.Event.Text = "task_end", completed
				appendRow(driverOutput, second)
			}
			appendRow(runFinished, finishRecord{RunID: run, State: completed})
			if i == 1 {
				cold, listener, _ := startTaskTreeCore(t, config, log, store)
				for _, id := range runs[:2] {
					requireStatus(t, cold, localipc.RunParams{TreeID: item.ID, RunID: id}, completed)
				}
				peer := connectTest(t, listener)
				boundary := subscribeWire(t, peer, "legacy", item.ID, 0)
				snapshot, ok := readWire(t, peer).(localipc.Snapshot)
				wantChild := localipc.TreeNode{TaskID: legacyOnly, ParentTaskID: item.ID, State: completed}
				wantText := []localipc.PartialText{{TaskID: legacyOnly, Text: "legacy text"}}
				if !ok || boundary.Mode != "snapshot" || snapshot.View.Seq != seq || len(snapshot.View.TreeState) != 3 ||
					snapshot.View.TreeState[2] != wantChild || !reflect.DeepEqual(snapshot.View.PartialText, wantText) {
					t.Fatalf("legacy snapshot = %+v, boundary = %+v", snapshot, boundary)
				}
				peer.Close()
				if err := cold.Close(); err != nil {
					t.Fatal(err)
				}
			}
		}
		before := readTree(t, log, item.ID)
		for _, tc := range []struct {
			depth, nodes int
			want         driver.SelectionError
		}{{0, 4, driver.TreeDepthLimit}, {2, 2, driver.TreeNodeLimit}} {
			writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(tc.depth, tc.nodes, 32))
			c, _, calls := startTaskTreeCore(t, config, log, store)
			for _, id := range runs {
				requireStatus(t, c, localipc.RunParams{TreeID: item.ID, RunID: id}, completed)
			}
			view := taskTreeView(t, c, item.ID)
			if len(view.TreeState) != 2 || view.TreeState[1].ParentTaskID != item.ID || c.snapshot != nil || len(c.workspaces) != 0 {
				t.Fatal("legacy query changed projection or initialized inference")
			}
			_, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "continue", SessionID: &item.ID})
			taskFailure(t, err, tc.want)
			if len(c.workspaces) != 0 || len(calls) != 0 || !reflect.DeepEqual(readTree(t, log, item.ID), before) {
				t.Fatalf("failed initial binding modified the %d-row old prefix", len(before))
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
		}
		writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(2, 3, 32))
		c, _, calls := startTaskTreeCore(t, config, log, store)
		_, next, finish := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir, SessionID: &item.ID, Mode: new("plan")})
		defer finish()
		req := taskSpec(driver.NativeID, driver.Plan)
		req.TaskID = leaf
		first, err := next.tasks.Admit(next.ctx, req)
		if err != nil || first.Selection.Permission != 0 || !first.Budget.LimitedSteps || first.Budget.Steps != 32 {
			t.Fatalf("first recorded budget for legacy leaf = %+v, %v", first, err)
		}
		if saved, ok := next.tasks.Lookup(leaf); !ok || saved.Permission != driver.FileWrite {
			t.Fatalf("old first selection was changed: %+v, exists=%t", saved, ok)
		}
		_, err = next.tasks.Admit(next.ctx, taskSpec(driver.NativeID, driver.Plan))
		taskFailure(t, err, driver.TreeNodeLimit)
		if got := readTree(t, log, item.ID); !reflect.DeepEqual(got[:len(before)], before) {
			t.Fatal("successful initial binding rewrote historical records")
		}
	})
}
