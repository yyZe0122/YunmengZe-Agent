package core

import (
	"context"
	"encoding/json"
	"errors"
	"net"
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

type latestRootLog struct {
	*session.TreeLog
	replay atomic.Int32
}

func (l *latestRootLog) OpenReplay(context.Context, string, int64) (*session.TreeReplay, error) {
	l.replay.Add(1)
	return nil, errors.New("unexpected replay")
}

func (l *latestRootLog) ConfirmEvent(context.Context, string, session.TreeEvent) (session.TreeEvent, error) {
	l.replay.Add(1)
	return session.TreeEvent{}, errors.New("unexpected confirmation")
}

type latestRootDriver struct{ attempts atomic.Int32 }

func (*latestRootDriver) Describe() driver.Capabilities {
	return driver.Capabilities{Modes: []driver.Mode{driver.Agent}, NativeResume: true}
}

func (d *latestRootDriver) Open(context.Context, driver.TurnSpec) (driver.Handle, error) {
	d.attempts.Add(1)
	return nil, errors.New("unexpected Driver Open")
}

func (d *latestRootDriver) Resume(context.Context, string, driver.TurnSpec) (driver.Handle, error) {
	d.attempts.Add(1)
	return nil, errors.New("unexpected Driver Resume")
}

func latestRootStart(t *testing.T, dir string) startRecord {
	t.Helper()
	path, _, id, err := resolveWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	return startRecord{RunID: session.NewID(), InstanceID: session.NewID(), Workspace: path, WorkspaceID: id}
}

func TestLatestRootIDUsesWorkspaceIdentityWithoutLoadingTree(t *testing.T) {
	config, parent, other := t.TempDir(), t.TempDir(), t.TempDir()
	dir, alias := filepath.Join(parent, "workspace"), filepath.Join(parent, "alias")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDirectory(t, dir, alias)
	file := filepath.Join(parent, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	writer, err := session.OpenTreeLog(config)
	if err != nil {
		t.Fatal(err)
	}
	root, child, target := session.NewID(), session.NewID(), session.NewID()
	startRow := latestRootStart(t, dir)
	startRow.Selection = selectionRecord{
		Driver: "blocked", Provider: "fixture", Model: "fixture/model", Role: driver.RoleGeneral,
		Mode: driver.Agent, RequestedMode: driver.Agent, BackendRef: session.NewID(),
	}
	appendSelectionTestRow(t, writer, root, 0, runStarted, startRow)
	appendSelectionTestRow(t, writer, root, 1, driverOutput, outputRecord{
		RunID: startRow.RunID, Event: driver.Event{Type: "task_start", TaskID: child},
	})
	appendSelectionTestRow(t, writer, root, 2, handoffApplied, map[string]string{"backend_ref": target})
	appendSelectionTestRow(t, writer, session.NewID(), 0, runStarted, latestRootStart(t, other))
	appendSelectionTestRow(t, writer, session.NewID(), 0, "v1.branch", json.RawMessage(`[]`))
	appendSelectionTestRow(t, writer, session.NewID(), 0, taskAdmitted, startRow)

	cold, err := session.OpenTreeLog(config)
	if err != nil {
		t.Fatal(err)
	}
	log := &latestRootLog{TreeLog: cold}
	backend := &latestRootDriver{}
	var engines atomic.Int32
	c, err := start(t.Context(), config, startOptions{
		listen: newTestListener().listen, log: log, drivers: []driverRegistration{{"blocked", backend}},
		factory: func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
			engines.Add(1)
			return nil, errors.New("unexpected Engine factory call")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	query := func(path, want string) {
		t.Helper()
		if got, err := c.LatestRootID(t.Context(), localipc.LatestRootParams{Workspace: path}); got != (localipc.LatestRootResult{RootID: want}) || err != nil {
			t.Fatalf("LatestRootID(%q) = %+v, %v, want %q", path, got, err, want)
		}
	}
	query(dir, root)
	query(alias, root)
	query(parent, "")
	for _, invalid := range []string{"", "relative", file, filepath.Join(parent, "missing")} {
		_, err := c.LatestRootID(t.Context(), localipc.LatestRootParams{Workspace: invalid})
		requireCode(t, err, errInvalidWorkspace)
	}

	moved := filepath.Join(parent, "moved")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	query(dir, "")
	query(moved, "")
	c.mu.Lock()
	workspaces, trees := len(c.workspaces), len(c.trees)
	c.mu.Unlock()
	if engines.Load() != 0 || backend.attempts.Load() != 0 || log.replay.Load() != 0 || c.snapshot != nil || workspaces != 0 || trees != 0 {
		t.Fatalf("query loaded runtime state: engines=%d drivers=%d replay=%d snapshot=%t workspaces=%d trees=%d",
			engines.Load(), backend.attempts.Load(), log.replay.Load(), c.snapshot != nil, workspaces, trees)
	}
}

func TestLatestRootIDRequeriesCommitsAndIsolatesMemoryStores(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	log, otherLog := session.NewMemoryTreeLog(), session.NewMemoryTreeLog()
	l := newTestListener()
	startTestCore(t, config, l, log, nil)
	isolated := startTestCore(t, config, newTestListener(), otherLog, nil)
	server, peer := net.Pipe()
	l.incoming <- server
	client, err := localipc.NewClient(peer, localipc.Hello{
		Major: localipc.ProtocolMajor, Minor: localipc.ProtocolMinor, Capabilities: []string{localipc.LatestRoot},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	params := localipc.LatestRootParams{Workspace: workspace}
	const id = "refresh"
	query := func() localipc.Frame {
		t.Helper()
		if err := client.LatestRoot(id, params); err != nil {
			t.Fatal(err)
		}
		return readWire(t, client)
	}
	if got := resultWire[localipc.LatestRootResult](t, query(), id); got != (localipc.LatestRootResult{}) {
		t.Fatalf("empty store = %+v", got)
	}
	bad := latestRootStart(t, workspace)
	bad.WorkspaceID = ""
	appendSelectionTestRow(t, log, session.NewID(), 0, runStarted, bad)
	if got := query(); got != (localipc.Error{RequestID: id, Code: "storage_error"}) {
		t.Fatalf("unknown workspace identity = %#v", got)
	}
	good := session.NewID()
	appendSelectionTestRow(t, log, good, 0, runStarted, latestRootStart(t, workspace))
	if got := resultWire[localipc.LatestRootResult](t, query(), id); got != (localipc.LatestRootResult{RootID: good, Partial: true}) {
		t.Fatalf("same request after a healthy commit = %+v", got)
	}
	if result, err := isolated.LatestRootID(t.Context(), params); result != (localipc.LatestRootResult{}) || err != nil {
		t.Fatalf("query leaked to a different memory store: %+v, %v", result, err)
	}
}

type waitingLatestRootLog struct {
	treeLog
	entered chan struct{}
}

func (l waitingLatestRootLog) LatestTreeID(ctx context.Context, _ func(session.TreeEvent) (bool, error)) (string, bool, error) {
	close(l.entered)
	<-ctx.Done()
	return "", false, context.Cause(ctx)
}

func TestLatestRootIDTracksActivityAndCancellation(t *testing.T) {
	for _, action := range []string{"caller cancellation", "Core close"} {
		t.Run(action, func(t *testing.T) {
			log := waitingLatestRootLog{treeLog: session.NewMemoryTreeLog(), entered: make(chan struct{})}
			c := startTestCore(t, t.TempDir(), newTestListener(), log, nil)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			p := localipc.LatestRootParams{Workspace: t.TempDir()}
			done := make(chan error, 1)
			go func() {
				_, err := c.LatestRootID(ctx, p)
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
			var want error = errors.New("caller canceled latest root query")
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
