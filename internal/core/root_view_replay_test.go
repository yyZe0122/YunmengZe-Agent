package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func rootViewRecordedStart(t *testing.T, dir, treeID string) startRecord {
	t.Helper()
	start := latestRootStart(t, dir)
	start.Selection = selectionRecord{
		Driver: driver.NativeID, Provider: "test", Model: "test/model", Role: driver.RoleGeneral,
		RequestedMode: driver.Plan, Mode: driver.Plan, BackendRef: treeID,
	}
	return start
}

func appendRootViewRun(t *testing.T, log *session.TreeLog, treeID string, after int64, start startRecord, reply string) {
	t.Helper()
	appendSelectionTestRow(t, log, treeID, after, runStarted, start)
	appendSelectionTestRow(t, log, treeID, after+1, driverOutput, outputRecord{RunID: start.RunID, Event: driver.Event{Type: "delta", Text: reply}})
	appendSelectionTestRow(t, log, treeID, after+2, runFinished, finishRecord{RunID: start.RunID, State: completed})
}

func startRootViewReader(t *testing.T, config string, log *session.TreeLog, confirm func(context.Context, string, session.TreeEvent) (session.TreeEvent, error)) (*Core, *localipc.Client) {
	t.Helper()
	listener := newTestListener()
	backend := &latestRootDriver{}
	var engines, appends atomic.Int32
	c, err := start(t.Context(), config, startOptions{
		listen: listener.listen, drivers: []driverRegistration{{"blocked", backend}},
		log: logHook{TreeLog: log, confirm: confirm, append: func(context.Context, string, int64, string, json.RawMessage) (session.TreeEvent, error) {
			appends.Add(1)
			return session.TreeEvent{}, errors.New("root_view attempted an append")
		}},
		factory: func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
			engines.Add(1)
			return nil, errors.New("root_view attempted to open an Engine")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = c.Close()
		if engines.Load() != 0 || appends.Load() != 0 || backend.attempts.Load() != 0 {
			t.Errorf("root_view used Engine=%d, AppendEvent=%d, Driver Open/Resume=%d", engines.Load(), appends.Load(), backend.attempts.Load())
		}
	})
	return c, versionedPeer(t, listener, 7, "tree", localipc.RootView, localipc.TurnRules)
}

func TestRootViewWorkspaceIdentityAndMissingRoots(t *testing.T) {
	config, parent, other := t.TempDir(), t.TempDir(), t.TempDir()
	dir, alias := filepath.Join(parent, "work"), filepath.Join(parent, "alias")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDirectory(t, dir, alias)
	file := filepath.Join(parent, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	log := session.NewMemoryTreeLog()
	id, nonRoot, transition := session.NewID(), session.NewID(), session.NewID()
	start := rootViewRecordedStart(t, dir, id)
	appendRootViewRun(t, log, id, 0, start, "private root reply")
	appendSelectionTestRow(t, log, nonRoot, 0, "branch", json.RawMessage(`{}`))
	appendRootViewRun(t, log, transition, 0, latestRootStart(t, dir), "no recorded binding")

	_, peer := startRootViewReader(t, config, log, nil)
	requireRootViewWireError(t, peer, localipc.RootViewParams{Workspace: other, TreeID: id}, "not_found")
	sub := localipc.SubscribeParams{TreeID: id, AfterSeq: 0}
	handoffWireError(t, callWire(t, peer, "foreign-sub", "subscribe", sub), "foreign-sub", "tree_not_found")
	for _, missing := range []string{session.NewID(), nonRoot} {
		requireRootViewWireError(t, peer, localipc.RootViewParams{Workspace: dir, TreeID: missing}, "not_found")
	}
	requireRootViewWireError(t, peer, localipc.RootViewParams{Workspace: dir, TreeID: transition}, "unsupported_session")
	for _, path := range []string{"", "relative", file, filepath.Join(parent, "missing")} {
		requireRootViewWireError(t, peer, localipc.RootViewParams{Workspace: path, TreeID: id}, "invalid_workspace")
	}
	got := rootViewWire(t, peer, localipc.RootViewParams{Workspace: alias, TreeID: id})
	if got.RunID != start.RunID || got.HeadSeq != 3 || got.RootReply.Text != "private root reply" {
		t.Fatalf("directory alias view = %+v", got)
	}
	moved := filepath.Join(parent, "moved")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	requireRootViewWireError(t, peer, localipc.RootViewParams{Workspace: moved, TreeID: id}, "not_found")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	requireRootViewWireError(t, peer, localipc.RootViewParams{Workspace: dir, TreeID: id}, "not_found")
}

func TestRootViewConfirmsAndSeedsFileAndIndependentMemoryTrees(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	disk, err := session.OpenTreeLog(config)
	if err != nil {
		t.Fatal(err)
	}
	id := session.NewID()
	p := localipc.RootViewParams{Workspace: dir, TreeID: id}
	first := rootViewRecordedStart(t, dir, id)
	appendRootViewRun(t, disk, id, 0, first, "confirmed root")
	dirPath := filepath.Join(config, "platform", "v2", "trees", id)
	eventPath, commitPath := filepath.Join(dirPath, "events.jsonl"), filepath.Join(dirPath, "commit.json")
	marker, err := os.ReadFile(commitPath)
	if err != nil {
		t.Fatal(err)
	}
	second := rootViewRecordedStart(t, dir, id)
	appendRootViewRun(t, disk, id, 3, second, "uncommitted tail")
	if err := os.WriteFile(commitPath, marker, 0o600); err != nil {
		t.Fatal(err)
	}
	eventsBefore, err := os.ReadFile(eventPath)
	if err != nil {
		t.Fatal(err)
	}

	var confirms atomic.Int32
	reader, peer := startRootViewReader(t, config, disk, func(ctx context.Context, id string, row session.TreeEvent) (session.TreeEvent, error) {
		confirms.Add(1)
		return disk.ConfirmEvent(ctx, id, row)
	})
	got := rootViewWire(t, peer, p)
	if got.RunID != first.RunID || got.StartSeq != 1 || got.HeadSeq != 3 || got.State != completed ||
		got.RootReply.Text != "confirmed root" || confirms.Load() != 1 {
		t.Fatalf("first disk view = %+v, confirmations=%d", got, confirms.Load())
	}
	watcher := connectTest(t, reader.listener.(*testListener))
	if sub := subscribeWire(t, watcher, "disk", id, got.HeadSeq); sub != (localipc.SubscribeResult{HeadSeq: 3, Mode: "replay"}) {
		t.Fatalf("subscribe immediately after disk query = %+v", sub)
	}
	eventsAfter, err := os.ReadFile(eventPath)
	if err != nil {
		t.Fatal(err)
	}
	markerAfter, err := os.ReadFile(commitPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(eventsAfter, eventsBefore) || !bytes.Equal(markerAfter, marker) {
		t.Fatal("root_view changed the event file or commit marker")
	}

	appendRootViewRun(t, disk, id, 3, second, "newly committed")
	requery := rootViewWire(t, peer, p)
	if requery.RunID != second.RunID || requery.StartSeq != 4 || requery.HeadSeq != 6 ||
		requery.RootReply.Text != "newly committed" || confirms.Load() != 2 {
		t.Fatalf("idle file tree refreshed to %+v, confirmations=%d", requery, confirms.Load())
	}
	evt := readWire(t, watcher).(localipc.Event)
	if evt.SubscriptionID != "disk" || evt.Event.Seq != got.HeadSeq+1 || evt.Event.Type != runStarted {
		t.Fatalf("first published event after cold subscription = %+v", evt)
	}

	ephemeral, conn, err := StartEphemeral(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ephemeral.Close() })
	memory := ephemeral.log.(*session.TreeLog)
	client, err := localipc.NewClient(conn, localipc.Hello{Major: 1, Minor: 7, Capabilities: []string{"tree", localipc.RootView}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	requireRootViewWireError(t, client, p, "not_found")
	memStart := rootViewRecordedStart(t, dir, id)
	appendRootViewRun(t, memory, id, 0, memStart, "memory only")
	rows := readTree(t, memory, id)
	view := rootViewWire(t, client, p)
	if view.RunID != memStart.RunID || view.HeadSeq != 3 || view.RootReply.Text != "memory only" {
		t.Fatalf("ephemeral view reused the disk tree: %+v", view)
	}
	if sub := subscribeWire(t, client, "memory", id, view.HeadSeq); sub.Mode != "replay" || sub.HeadSeq != view.HeadSeq {
		t.Fatalf("subscribe immediately after memory query = %+v", sub)
	}
	if !reflect.DeepEqual(readTree(t, memory, id), rows) || ephemeral.snapshot != nil || len(ephemeral.workspaces) != 0 {
		t.Fatal("ephemeral query loaded configuration, opened an Engine or changed the log")
	}
}

func TestRootViewRejectsDamagedOrUnconfirmedLogsBeforePublication(t *testing.T) {
	for _, fault := range []string{"bad middle row", "bad marker", "directory confirmation failure"} {
		t.Run(fault, func(t *testing.T) {
			config, dir, foreign := t.TempDir(), t.TempDir(), t.TempDir()
			log, err := session.OpenTreeLog(config)
			if err != nil {
				t.Fatal(err)
			}
			id := session.NewID()
			p := localipc.RootViewParams{Workspace: dir, TreeID: id}
			first := rootViewRecordedStart(t, dir, id)
			first.Selection.Driver, first.Selection.BackendRef = "blocked", "opaque backend"
			appendRootViewRun(t, log, id, 0, first, "first reply")

			var attempts atomic.Int32
			confirm := func(ctx context.Context, id string, row session.TreeEvent) (session.TreeEvent, error) {
				if row.Seq > 3 {
					attempts.Add(1)
					if fault == "directory confirmation failure" {
						return session.TreeEvent{}, errors.New("fixture directory sync failed")
					}
				}
				return log.ConfirmEvent(ctx, id, row)
			}
			warm, warmPeer := startRootViewReader(t, config, log, confirm)
			if got := rootViewWire(t, warmPeer, p); got.HeadSeq != 3 {
				t.Fatalf("warm seed = %+v", got)
			}
			second := first
			second.RunID = session.NewID()
			appendRootViewRun(t, log, id, 3, second, "second-reply")
			treeDir := filepath.Join(config, "platform", "v2", "trees", id)
			switch fault {
			case "bad middle row":
				path := filepath.Join(treeDir, "events.jsonl")
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				damaged := bytes.Replace(raw, []byte("second-reply"), []byte("broken-reply"), 1)
				if bytes.Equal(damaged, raw) {
					t.Fatal("fixture did not corrupt the committed middle row")
				}
				if err := os.WriteFile(path, damaged, 0o600); err != nil {
					t.Fatal(err)
				}
			case "bad marker":
				if err := os.WriteFile(filepath.Join(treeDir, "commit.json"), []byte(`{"head":null}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			_, coldPeer := startRootViewReader(t, config, log, confirm)
			if fault == "directory confirmation failure" {
				requireRootViewWireError(t, coldPeer, localipc.RootViewParams{Workspace: foreign, TreeID: id}, "not_found")
			}
			requireRootViewWireError(t, coldPeer, p, "storage_error")
			requireRootViewWireError(t, warmPeer, p, "storage_error")
			handoffWireError(t, callWire(t, coldPeer, "cold", "subscribe", localipc.SubscribeParams{TreeID: id}), "cold", "tree_not_found")
			if got := subscribeWire(t, warmPeer, "warm", id, 3); got != (localipc.SubscribeResult{HeadSeq: 3, Mode: "replay"}) {
				t.Fatalf("a failed query advanced the prior subscription: %+v", got)
			}
			wantAttempts := int32(0)
			if fault == "directory confirmation failure" {
				wantAttempts = 2
			}
			if got := attempts.Load(); got != wantAttempts {
				t.Fatalf("new head confirmations = %d, want %d", got, wantAttempts)
			}

			tree := warm.tree(id)
			tree.mu.Lock()
			warm.stopTree(tree, errors.New("sealed by failed publication"))
			tree.mu.Unlock()
			warm.releaseTree(tree)
			requireRootViewWireError(t, warmPeer, p, "storage_error")
			requireRootViewWireError(t, warmPeer, localipc.RootViewParams{Workspace: foreign, TreeID: id}, "not_found")
			if got := attempts.Load(); got != wantAttempts {
				t.Fatalf("a sealed or foreign tree was re-confirmed: %d attempts", got)
			}
		})
	}
}

type waitingRootViewLog struct {
	treeLog
	entered chan struct{}
}

func (l waitingRootViewLog) OpenReplay(ctx context.Context, _ string, _ int64) (*session.TreeReplay, error) {
	close(l.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestRootViewTracksActivityDuringReplay(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		log := waitingRootViewLog{treeLog: session.NewMemoryTreeLog(), entered: make(chan struct{})}
		c := startTestCore(t, config, newTestListener(), log, nil)
		done := make(chan error, 1)
		go func() {
			_, err := c.RootView(localipc.RootViewParams{Workspace: dir, TreeID: session.NewID()})
			done <- err
		}()
		<-log.entered
		if !c.mu.TryLock() {
			t.Fatal("root_view holds Core.mu during replay")
		}
		active := c.active
		c.mu.Unlock()
		if active != 1 {
			t.Fatalf("root_view left %d Core activities while reading, want 1", active)
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		requireCode(t, <-done, errClosing)
	})
}
