package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func subscribeWire(t *testing.T, client *localipc.Client, id, treeID string, seq int64) localipc.SubscribeResult {
	t.Helper()
	if _, err := client.Subscribe(id, treeID, seq); err != nil {
		t.Fatal(err)
	}
	return resultWire[localipc.SubscribeResult](t, readWire(t, client), id)
}

func TestTreeRequiresOneWorkspaceIdentity(t *testing.T) {
	dir, _, id, err := resolveWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, otherID, err := directoryInfo(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := emptyTree(session.NewID())
	first := startRecord{RunID: session.NewID(), InstanceID: session.NewID(), Workspace: dir}
	for _, invalid := range []string{"", "\xff"} {
		first.WorkspaceID = invalid
		if _, err := state.project(1, first, nil); err == nil {
			t.Fatalf("first start accepted invalid workspace identity %q", invalid)
		}
	}
	first.WorkspaceID = id
	view, err := state.project(1, first, nil)
	if err != nil {
		t.Fatal(err)
	}
	state.apply(view, first)
	finish := finishRecord{RunID: first.RunID, State: completed}
	view, err = state.project(2, finish, nil)
	if err != nil {
		t.Fatal(err)
	}
	state.apply(view, finish)
	next := startRecord{RunID: session.NewID(), InstanceID: session.NewID(), Workspace: dir, WorkspaceID: otherID}
	if _, err := state.project(3, next, nil); err == nil {
		t.Fatal("continuation accepted a different workspace identity at the same path")
	}
}

func TestCorePublishesOnlyConfirmedAppend(t *testing.T) {
	for _, fault := range []string{"cas", "old_head", "past_head", "matching", "other_row", "sync_failed", "terminal_failed"} {
		t.Run(fault, func(t *testing.T) {
			config, dir := t.TempDir(), t.TempDir()
			writeCoreConfig(t, config, "http://127.0.0.1")
			synctest.Test(t, func(t *testing.T) {
				log := session.NewMemoryTreeLog()
				var target string
				var confirmCalls int
				terminalError := errors.New("cannot write terminal event")
				hook := logHook{TreeLog: log}
				hook.append = func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
					if id != target || (typ != runStarted && fault != "terminal_failed") {
						return log.AppendEvent(ctx, id, seq, typ, raw)
					}
					if fault == "terminal_failed" {
						if typ == runFinished {
							return session.TreeEvent{}, terminalError
						}
						return log.AppendEvent(ctx, id, seq, typ, raw)
					}
					candidate := session.TreeEvent{Seq: seq + 1, At: "2026-01-01T00:00:00Z", Type: typ, Payload: raw}
					switch fault {
					case "cas":
						return log.AppendEvent(ctx, id, seq-1, typ, raw)
					case "past_head":
						candidate.Seq++
					case "other_row":
						var record startRecord
						if err := json.Unmarshal(raw, &record); err != nil {
							return session.TreeEvent{}, err
						}
						record.RunID = session.NewID()
						other, err := json.Marshal(record)
						if err != nil {
							return session.TreeEvent{}, err
						}
						row, err := log.AppendEvent(ctx, id, seq, typ, other)
						if err != nil {
							return session.TreeEvent{}, err
						}
						candidate.At = row.At
					case "matching", "sync_failed":
						var err error
						candidate, err = log.AppendEvent(ctx, id, seq, typ, raw)
						if err != nil {
							return session.TreeEvent{}, err
						}
					}
					return candidate, session.ErrTreeCommitUnknown
				}
				hook.confirm = func(ctx context.Context, id string, candidate session.TreeEvent) (session.TreeEvent, error) {
					confirmCalls++
					event, err := log.ConfirmEvent(ctx, id, candidate)
					if err == nil && fault == "sync_failed" {
						return session.TreeEvent{}, fmt.Errorf("%w: directory sync still failing", session.ErrTreeCommitUnknown)
					}
					return event, err
				}
				calls := make(chan driverCall, 4)
				l := newTestListener()
				c := startTestCore(t, config, l, hook, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
					return &testEngine{dir: dir, store: session.NewMemory(), run: controlledRunner(calls)}, nil
				})
				peer := connectTest(t, l)
				defer peer.Close()
				begin := localipc.StartTurnParams{Workspace: dir, Input: "original"}
				first, err := c.StartTurn(begin)
				if err != nil {
					t.Fatal(err)
				}
				call := <-calls
				call.finish <- nil
				synctest.Wait()
				target = first.TreeID
				begin.SessionID = &target
				begin.Input = "continuation"
				result, err := c.StartTurn(begin)
				switch fault {
				case "matching", "terminal_failed":
					if err != nil {
						t.Fatal(err)
					}
					run := <-calls
					run.finish <- nil
					synctest.Wait()
					params := localipc.RunParams{TreeID: result.TreeID, RunID: result.RunID}
					if fault == "terminal_failed" {
						_, err := c.Status(params)
						requireCode(t, err, errStorage)
					} else {
						requireStatus(t, c, params, completed)
					}
				default:
					requireCode(t, err, errStorage)
					if result != (localipc.StartTurnResult{}) || len(calls) != 0 {
						t.Fatalf("fault dispatched a Driver: receipt=%+v, calls=%d", result, len(calls))
					}
					_, err := c.StartTurn(begin)
					requireCode(t, err, errStorage)
				}
				requireStatus(t, c, localipc.RunParams{TreeID: first.TreeID, RunID: first.RunID}, completed)
				wantHead := int64(2)
				if fault == "matching" {
					wantHead = 4
				} else if fault == "terminal_failed" {
					wantHead = 3
				}
				boundary := subscribeWire(t, peer, "sub", target, 0)
				if boundary.Mode != "replay" || boundary.HeadSeq != wantHead {
					t.Fatalf("IPC boundary = %+v, want %d", boundary, wantHead)
				}
				rows := readTree(t, log, target)
				wantRows := wantHead
				if fault == "other_row" || fault == "sync_failed" {
					wantRows++
				}
				if int64(len(rows)) != wantRows {
					t.Fatalf("disk rows = %d, want %d", len(rows), wantRows)
				}
				for _, row := range rows[:wantHead] {
					event, ok := readWire(t, peer).(localipc.Event)
					if !ok || event.Event.TreeID != target || event.Event.Seq != row.Seq || event.Event.At != row.At ||
						event.Event.Type != row.Type || !bytes.Equal(event.Event.Payload, row.Payload) {
						t.Fatalf("IPC event %+v differs from committed row %+v", event, row)
					}
				}
				wantConfirm := 1
				if fault == "cas" || fault == "terminal_failed" {
					wantConfirm = 0
				}
				if confirmCalls != wantConfirm {
					t.Fatalf("confirm calls = %d, want %d", confirmCalls, wantConfirm)
				}
				other, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "unrelated tree"})
				if err != nil {
					t.Fatal(err)
				}
				otherCall := <-calls
				otherCall.finish <- nil
				synctest.Wait()
				requireStatus(t, c, localipc.RunParams{TreeID: other.TreeID, RunID: other.RunID}, completed)
			})
		})
	}
}

func TestReplayRequiresConfirmedDirectorySync(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	disk, err := session.OpenTreeLog(config)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var failSync atomic.Bool
		syncErr := errors.New("tree directory sync failed")
		hook := logHook{TreeLog: disk}
		hook.append = func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
			event, err := disk.AppendEvent(ctx, id, seq, typ, raw)
			if err == nil && typ == runFinished && failSync.Load() {
				return event, fmt.Errorf("%w: %w", session.ErrTreeCommitUnknown, syncErr)
			}
			return event, err
		}
		hook.confirm = func(ctx context.Context, id string, row session.TreeEvent) (session.TreeEvent, error) {
			if row.Type == runFinished && failSync.Load() {
				return session.TreeEvent{}, fmt.Errorf("%w: %w", session.ErrTreeCommitUnknown, syncErr)
			}
			return disk.ConfirmEvent(ctx, id, row)
		}
		calls := make(chan driverCall, 2)
		old := startTestCore(t, config, newTestListener(), hook, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			return &testEngine{dir: dir, store: session.NewMemory(), run: controlledRunner(calls)}, nil
		})
		begin := localipc.StartTurnParams{Workspace: dir, Input: "first"}
		first, err := old.StartTurn(begin)
		if err != nil {
			t.Fatal(err)
		}
		(<-calls).finish <- nil
		synctest.Wait()

		unexpectedFactory := func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
			t.Error("unconfirmed tree reached the Engine factory")
			return nil, errors.New("unexpected factory call")
		}
		warmListener := newTestListener()
		warm := startTestCore(t, config, warmListener, hook, unexpectedFactory)
		requireStatus(t, warm, localipc.RunParams{TreeID: first.TreeID, RunID: first.RunID}, completed)
		live := connectTest(t, warmListener)
		if got := subscribeWire(t, live, "initial", first.TreeID, 2); got.HeadSeq != 2 {
			t.Fatalf("seeded head = %+v", got)
		}

		begin.SessionID, begin.Input = &first.TreeID, "second"
		second, err := old.StartTurn(begin)
		if err != nil {
			t.Fatal(err)
		}
		failSync.Store(true)
		(<-calls).finish <- nil
		synctest.Wait()
		run := localipc.RunParams{TreeID: second.TreeID, RunID: second.RunID}
		_, err = old.Status(run)
		requireCode(t, err, errStorage)
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		rows := readTree(t, disk, second.TreeID)
		if len(rows) != 4 || rows[3].Type != runFinished {
			t.Fatalf("fault did not leave a visible terminal row: %+v", rows)
		}

		coldListener := newTestListener()
		cold := startTestCore(t, config, coldListener, hook, unexpectedFactory)
		for _, core := range []*Core{cold, warm} {
			_, err := core.Status(run)
			requireCode(t, err, errStorage)
			if !errors.Is(err, syncErr) {
				t.Fatalf("replay failure lost the directory sync error: %v", err)
			}
			_, err = core.StartTurn(begin)
			requireCode(t, err, errStorage)
		}
		coldPeer := connectTest(t, coldListener)
		if _, err := coldPeer.Subscribe("unconfirmed", run.TreeID, 0); err != nil {
			t.Fatal(err)
		}
		if got := readWire(t, coldPeer); got != (localipc.Error{RequestID: "unconfirmed", Code: "tree_not_found"}) {
			t.Fatalf("cold head published before confirmation: %+v", got)
		}
		probe := connectTest(t, warmListener)
		if got := subscribeWire(t, probe, "blocked", run.TreeID, 2); got.HeadSeq != 2 {
			t.Fatalf("incremental replay published before confirmation: %+v", got)
		}
		_ = probe.Close()

		failSync.Store(false)
		requireStatus(t, cold, run, completed)
		requireStatus(t, warm, run, completed)
		if got := subscribeWire(t, coldPeer, "confirmed", run.TreeID, 4); got.HeadSeq != 4 {
			t.Fatalf("cold head after confirmation = %+v", got)
		}
		for _, row := range rows[2:] {
			got, ok := readWire(t, live).(localipc.Event)
			if !ok || got.Event.Seq != row.Seq || got.Event.Type != row.Type || got.Event.At != row.At ||
				!bytes.Equal(got.Event.Payload, row.Payload) {
				t.Fatalf("confirmed incremental event = %+v, disk row = %+v", got, row)
			}
		}
	})
}

func TestSnapshotReservesSpaceForTerminal(t *testing.T) {
	treeID := session.NewID()
	view := localipc.TreeView{
		TreeID: treeID, Seq: 9,
		TreeState:   []localipc.TreeNode{{TaskID: treeID, State: running}},
		PartialText: []localipc.PartialText{{TaskID: treeID}},
	}
	encoded, err := localipc.EncodeFrame(localipc.Snapshot{SubscriptionID: longestSubscription, View: view})
	if err != nil {
		t.Fatal(err)
	}
	bodyLength := localipc.MaxPayloadBytes - (len(encoded) - 4)
	view.PartialText[0].Text = strings.Repeat("a", bodyLength)
	if _, err := localipc.EncodeFrame(localipc.Snapshot{SubscriptionID: longestSubscription, View: view}); err != nil {
		t.Fatal(err)
	}
	if err := checkFrames(view, driverOutput, json.RawMessage("null")); !errors.Is(err, localipc.ErrFrameSize) {
		t.Fatalf("accepted a projection with no room for its terminal state: %v", err)
	}
	view.PartialText[0].Text = view.PartialText[0].Text[:bodyLength-3]
	if err := checkFrames(view, driverOutput, json.RawMessage("null")); err != nil {
		t.Fatalf("rejected the projection at the exact safe boundary: %v", err)
	}
}

func TestTreeViewReplayAndSlowSubscriber(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfigTask(t, config, "http://127.0.0.1", true)
	synctest.Test(t, func(t *testing.T) {
		log := session.NewMemoryTreeLog()
		l := newTestListener()
		calls := make(chan driverCall, 2)
		c := startTestCore(t, config, l, log, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			return &testEngine{dir: dir, store: session.NewMemory(), run: controlledRunner(calls)}, nil
		})
		start, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "root"})
		if err != nil {
			t.Fatal(err)
		}
		run := <-calls
		p := localipc.RunParams{TreeID: start.TreeID, RunID: start.RunID}
		slow, healthy := versionedPeer(t, l, 0, "tree"), versionedPeer(t, l, 1, "tree")
		for _, peer := range []*localipc.Client{slow, healthy} {
			if got := subscribeWire(t, peer, "stream", start.TreeID, 1); got != (localipc.SubscribeResult{Mode: "replay", HeadSeq: 1}) {
				t.Fatalf("initial subscription = %+v", got)
			}
		}
		output := []driver.Event{
			{Type: "delta", Text: "root-"},
			{Type: "task_start", Text: driver.RoleGeneral},
			{Type: "delta", Text: "child text"},
			{Type: "delta", Text: strings.Repeat("界", 4000)},
			{Type: "task_end", Text: "completed"},
			{Type: "assistant_end"},
		}
		for range 65 {
			output = append(output, driver.Event{Type: "info", Text: "next"})
		}
		var childID string
		nextSeq := int64(2)
		for idx, original := range output {
			if original.Type == "task_start" {
				selection := driver.Selection{
					Driver: driver.NativeID, Provider: "test", Model: "test/model", Role: driver.RoleGeneral,
					RequestedMode: driver.Agent, Mode: driver.Agent,
				}
				node, err := run.tasks.Admit(run.ctx, NodeSpec{Selection: selection})
				if err != nil {
					t.Fatal(err)
				}
				childID, original.TaskID = node.TaskID, node.TaskID
				if frame, ok := readWire(t, healthy).(localipc.Event); !ok || frame.Event.Type != taskAdmitted || frame.Event.Seq != nextSeq {
					t.Fatalf("task admission = %+v", frame)
				}
				nextSeq++
				bundle, err := providerconfig.ResolveRules(config, dir, selection)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := run.tasks.Start(node, bundle.Summary()); err != nil {
					t.Fatal(err)
				}
			} else {
				if original.Type == "task_end" || original.Text == "child text" {
					original.TaskID = childID
				}
				run.emit(original)
			}
			f, ok := readWire(t, healthy).(localipc.Event)
			var row outputRecord
			if !ok || f.Event.Seq != nextSeq || f.Event.Type != driverOutput ||
				json.Unmarshal(f.Event.Payload, &row) != nil || row.RunID != start.RunID || row.Event != original {
				t.Fatalf("driver event %d = %+v", idx, f)
			}
			nextSeq++
		}
		synctest.Wait()
		c.mu.Lock()
		clients := len(c.conns)
		c.mu.Unlock()
		if clients != 1 || run.ctx.Err() != nil {
			t.Fatalf("slow client was not isolated: clients=%d, run error=%v", clients, run.ctx.Err())
		}
		requireStatus(t, c, p, running)
		snapshotPeer := connectTest(t, l)
		boundary := subscribeWire(t, snapshotPeer, "snapshot", start.TreeID, 0)
		snapshot, ok := readWire(t, snapshotPeer).(localipc.Snapshot)
		expectedHead := nextSeq - 1
		if !ok || boundary.Mode != "snapshot" || boundary.HeadSeq != expectedHead || snapshot.View.Seq != expectedHead ||
			len(snapshot.View.TreeState) != 2 || snapshot.View.TreeState[0] != (localipc.TreeNode{TaskID: start.TreeID, State: running}) ||
			snapshot.View.TreeState[1] != (localipc.TreeNode{TaskID: childID, ParentTaskID: start.TreeID, State: completed}) ||
			len(snapshot.View.PartialText) != 2 || len(snapshot.View.Pending) != 0 {
			t.Fatalf("late snapshot = %+v, initial boundary %+v", snapshot, boundary)
		}
		if got := snapshot.View.PartialText[0]; got != (localipc.PartialText{
			TaskID: start.TreeID, Text: "root-" + strings.Repeat("界", (partialTextLimit-len("root-"))/3), Truncated: true,
		}) {
			t.Fatalf("bounded root text: task=%q length=%d truncated=%v", got.TaskID, len(got.Text), got.Truncated)
		}
		rootRules, childRules := queryRules(t, c, start, 0), queryRules(t, c, start, 1)
		if len(rootRules) != 1 || rootRules[0].StartSeq != 1 || rootRules[0].State != driver.RulesEmpty ||
			len(childRules) != 1 || childRules[0].StartSeq != 4 || childRules[0].TaskID != childID || childRules[0].State != driver.RulesEmpty {
			t.Fatalf("rules after subscription eviction: root=%+v leaf=%+v", rootRules, childRules)
		}
		if got := snapshot.View.PartialText[1]; got != (localipc.PartialText{TaskID: childID, Text: "child text"}) {
			t.Fatalf("child text = %+v", got)
		}
		run.finish <- errors.New("failure after assistant_end")
		for _, peer := range []*localipc.Client{healthy, snapshotPeer} {
			event, ok := readWire(t, peer).(localipc.Event)
			var terminal finishRecord
			if !ok || event.Event.Seq != expectedHead+1 || event.Event.Type != runFinished ||
				json.Unmarshal(event.Event.Payload, &terminal) != nil || terminal.State != failed || terminal.RunID != start.RunID {
				t.Fatalf("terminal event = %+v", event)
			}
		}
		requireStatus(t, c, p, failed)
		if err := c.CancelRun(p); err != nil {
			t.Fatal(err)
		}
		requireStatus(t, c, p, failed)
		rows := readTree(t, log, start.TreeID)
		if len(rows) != int(expectedHead)+1 || rows[len(rows)-1].Type != runFinished {
			t.Fatalf("tree committed %d events, want %d", len(rows), expectedHead+1)
		}
	})
}

func TestRejectedDriverEventStillLeavesRoomForTerminalCommit(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	for label, tooLarge := range map[string]string{
		"wire":              strings.Repeat("a", localipc.MaxPayloadBytes),
		"escaped_disk_line": strings.Repeat("\x01", 50000),
	} {
		t.Run(label, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log := session.NewMemoryTreeLog()
				calls := make(chan driverCall, 1)
				c := startTestCore(t, config, newTestListener(), log, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
					return &testEngine{dir: dir, store: session.NewMemory(), run: controlledRunner(calls)}, nil
				})
				begin := localipc.StartTurnParams{Workspace: dir, Input: "run"}
				start, err := c.StartTurn(begin)
				if err != nil {
					t.Fatal(err)
				}
				run := <-calls
				run.emit(driver.Event{Type: "delta", Text: tooLarge})
				if run.ctx.Err() == nil {
					t.Fatal("overlong event did not cancel its Driver")
				}
				run.emit(driver.Event{Type: "delta", Text: "after the first fault"})
				run.finish <- nil
				synctest.Wait()
				requireStatus(t, c, localipc.RunParams{TreeID: start.TreeID, RunID: start.RunID}, failed)
				if rows := readTree(t, log, start.TreeID); len(rows) != 2 || rows[0].Type != runStarted || rows[1].Type != runFinished {
					t.Fatalf("event rejection advanced the committed boundary: %d rows", len(rows))
				}
			})
		})
	}
}
