package core

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

type listRootsReadOnlyLog struct {
	*latestRootLog
	appends atomic.Int32
}

func (l *listRootsReadOnlyLog) AppendEvent(context.Context, string, int64, string, json.RawMessage) (session.TreeEvent, error) {
	l.appends.Add(1)
	return session.TreeEvent{}, errors.New("unexpected append")
}

func TestListRootsUsesWorkspaceIdentityWithoutOpeningRuntime(t *testing.T) {
	config, parent, other := t.TempDir(), t.TempDir(), t.TempDir()
	workspace, alias := filepath.Join(parent, "work"), filepath.Join(parent, "alias")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDirectory(t, workspace, alias)
	file := filepath.Join(parent, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := session.OpenTreeLog(config)
	if err != nil {
		t.Fatal(err)
	}
	log := &listRootsReadOnlyLog{latestRootLog: &latestRootLog{TreeLog: store}}
	backend := &latestRootDriver{}
	var engines atomic.Int32
	listener := newTestListener()
	c, err := start(t.Context(), config, startOptions{
		listen: listener.listen, log: log, drivers: []driverRegistration{{"blocked", backend}},
		factory: func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
			engines.Add(1)
			return nil, errors.New("unexpected Engine factory call")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	peer := versionedPeer(t, listener, 7, "tree", localipc.ListRoots)
	const requestID = "list-workspace"
	query := func(dir string) localipc.ListRootsResult {
		t.Helper()
		if err := peer.ListRoots(requestID, localipc.ListRootsParams{Workspace: dir}); err != nil {
			t.Fatal(err)
		}
		return resultWire[localipc.ListRootsResult](t, readWire(t, peer), requestID)
	}
	if list := query(alias); list.Roots == nil || len(list.Roots) != 0 || list.Partial || list.Truncated {
		t.Fatalf("missing storage result = %+v", list)
	}
	if _, err := os.Stat(filepath.Join(config, "platform")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("query touched absent storage: %v", err)
	}

	root := session.NewID()
	start := latestRootStart(t, workspace)
	appendSelectionTestRow(t, store, root, 0, runStarted, start)
	child := outputRecord{RunID: start.RunID, Event: driver.Event{Type: "task_start", TaskID: session.NewID()}}
	data, err := json.Marshal(child)
	if err != nil {
		t.Fatal(err)
	}
	event, err := store.AppendEvent(t.Context(), root, 1, driverOutput, data)
	if err != nil {
		t.Fatal(err)
	}
	appendSelectionTestRow(t, store, session.NewID(), 0, runStarted, latestRootStart(t, other))
	appendSelectionTestRow(t, store, session.NewID(), 0, taskAdmitted, start)
	for _, path := range []string{workspace, alias} {
		got := query(path)
		if len(got.Roots) != 1 || got.Roots[0] != (localipc.RootSummary{RootID: root, UpdatedAt: event.At}) || got.Partial || got.Truncated {
			t.Fatalf("ListRoots(%q) = %+v", path, got)
		}
	}
	if got := callWire(t, peer, "probe", "subscribe", localipc.SubscribeParams{TreeID: root}); got != (localipc.Error{RequestID: "probe", Code: "tree_not_found"}) {
		t.Fatalf("listing published a subscription view: %#v", got)
	}
	for _, invalid := range []string{"", "relative", file, filepath.Join(parent, "missing")} {
		_, err := c.ListRoots(t.Context(), localipc.ListRootsParams{Workspace: invalid})
		requireCode(t, err, errInvalidWorkspace)
	}

	moved := filepath.Join(parent, "moved")
	if err := os.Rename(workspace, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{workspace, moved} {
		if list := query(path); len(list.Roots) != 0 || list.Partial || list.Truncated {
			t.Fatalf("ListRoots(%q) accepted a stale identity: %+v", path, list)
		}
	}
	c.mu.Lock()
	workspaces, trees := len(c.workspaces), len(c.trees)
	c.mu.Unlock()
	if workspaces != 0 || trees != 0 || c.snapshot != nil || engines.Load() != 0 || backend.attempts.Load() != 0 ||
		log.appends.Load() != 0 || log.replay.Load() != 0 {
		t.Fatalf("query used runtime state: workspaces=%d trees=%d snapshot=%t engines=%d drivers=%d appends=%d replay/confirm=%d",
			workspaces, trees, c.snapshot != nil, engines.Load(), backend.attempts.Load(), log.appends.Load(), log.replay.Load())
	}
}

func TestListRootsRequeriesEphemeralCommitsAfterStorageError(t *testing.T) {
	c, pipe, err := StartEphemeral(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	peer, err := localipc.NewClient(pipe, localipc.Hello{Major: 1, Minor: 7, Capabilities: []string{localipc.ListRoots}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	p := localipc.ListRootsParams{Workspace: t.TempDir()}
	query := func() localipc.Frame {
		t.Helper()
		return callWire(t, peer, "refresh", localipc.ListRoots, p)
	}
	if empty := resultWire[localipc.ListRootsResult](t, query(), "refresh"); len(empty.Roots) != 0 || empty.Partial || empty.Truncated {
		t.Fatalf("empty ephemeral list = %+v", empty)
	}
	log := c.log.(*session.TreeLog)
	bad := latestRootStart(t, p.Workspace)
	bad.WorkspaceID = ""
	appendSelectionTestRow(t, log, session.NewID(), 0, runStarted, bad)
	if got := query(); got != (localipc.Error{RequestID: "refresh", Code: "storage_error"}) {
		t.Fatalf("list with only an unclassifiable tree = %#v", got)
	}
	root := session.NewID()
	appendSelectionTestRow(t, log, root, 0, runStarted, latestRootStart(t, p.Workspace))
	got := resultWire[localipc.ListRootsResult](t, query(), "refresh")
	if len(got.Roots) != 1 || got.Roots[0].RootID != root || !got.Partial || got.Truncated {
		t.Fatalf("same-ID list after a healthy commit = %+v", got)
	}
}

type waitingListRootsLog struct {
	treeLog
	entered chan struct{}
}

func (l waitingListRootsLog) ListTrees(ctx context.Context, _ func(session.TreeEvent) (bool, error)) (session.TreeList, error) {
	close(l.entered)
	<-ctx.Done()
	return session.TreeList{}, context.Cause(ctx)
}

func TestListRootsTracksActivityAndCancellation(t *testing.T) {
	for _, action := range []string{"caller cancellation", "Core close"} {
		t.Run(action, func(t *testing.T) {
			log := waitingListRootsLog{treeLog: session.NewMemoryTreeLog(), entered: make(chan struct{})}
			c := startTestCore(t, t.TempDir(), newTestListener(), log, nil)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			p := localipc.ListRootsParams{Workspace: t.TempDir()}
			done := make(chan error, 1)
			go func() {
				_, err := c.ListRoots(ctx, p)
				done <- err
			}()
			select {
			case <-log.entered:
			case <-time.After(time.Second):
				t.Fatal("query did not enter the store")
			}
			if !c.mu.TryLock() {
				t.Fatal("query held Core.mu during the scan")
			}
			active := c.active
			c.mu.Unlock()
			if active != 1 {
				t.Fatalf("active queries = %d, want 1", active)
			}
			var want error = errors.New("stop query")
			if action == "Core close" {
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				want = errClosing
			} else {
				cancel(want)
			}
			select {
			case err := <-done:
				if !errors.Is(err, want) {
					t.Fatalf("query error = %v, want %v", err, want)
				}
			case <-time.After(time.Second):
				t.Fatal("query did not cancel")
			}
		})
	}
}
