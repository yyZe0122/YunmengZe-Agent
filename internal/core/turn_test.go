package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

type driverCall struct {
	ctx     context.Context
	request driver.TurnRequest
	emit    func(driver.Event)
	tasks   driver.TaskHooks
	finish  chan error
}

func controlledRunner(calls chan<- driverCall) func(context.Context, driver.TurnRequest, driver.TurnOptions) (string, error) {
	return func(ctx context.Context, request driver.TurnRequest, options driver.TurnOptions) (string, error) {
		finish := make(chan error, 1)
		calls <- driverCall{ctx: ctx, request: request, emit: options.Emit, tasks: options.Tasks, finish: finish}
		return "", <-finish
	}
}

func readTree(t *testing.T, log *session.TreeLog, tree string) []session.TreeEvent {
	t.Helper()
	replay, err := log.OpenReplay(t.Context(), tree, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Close()
	var out []session.TreeEvent
	for {
		rows, err := replay.Next(t.Context(), 64)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			return out
		}
		out = append(out, rows...)
	}
}

func requireStatus(t *testing.T, c *Core, p localipc.RunParams, want string) {
	t.Helper()
	if got, err := c.Status(p); err != nil || got.State != want {
		t.Fatalf("status %v = %+v, %v; want %q", p, got, err, want)
	}
}

func TestTurnReceiptLeaseCancelAndLateCallbacks(t *testing.T) {
	config, dir, other := t.TempDir(), t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		l, log := newTestListener(), session.NewMemoryTreeLog()
		calls := make(chan driverCall, 4)
		committing, releaseCommit := make(chan struct{}), make(chan struct{})
		hook := logHook{TreeLog: log, append: func(ctx context.Context, treeID string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
			if seq == 4 && typ == runStarted {
				close(committing)
				<-releaseCommit
			}
			return log.AppendEvent(ctx, treeID, seq, typ, raw)
		}}
		c := startTestCore(t, config, l, hook, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			return &testEngine{dir: dir, store: session.NewMemory(), run: controlledRunner(calls)}, nil
		})
		a := connectTest(t, l)
		newParams := localipc.StartTurnParams{Workspace: dir, Input: "first"}
		if err := a.Send("same", "start_turn", newParams); err != nil {
			t.Fatal(err)
		}
		first := <-calls
		_ = a.Close()
		b := versionedPeer(t, l, 4, "tree", localipc.HumanInteractions)
		start := resultWire[localipc.StartTurnResult](t, callWire(t, b, "same", "start_turn", newParams), "same")
		if first.request.SessionID != start.TreeID || !idPattern.MatchString(start.RunID) || start.RunID == start.TreeID || len(calls) != 0 {
			t.Fatalf("first receipt %+v, Driver called with %+v, extra calls %d", start, first.request, len(calls))
		}
		params := localipc.RunParams{TreeID: start.TreeID, RunID: start.RunID}
		requireStatus(t, c, params, running)
		resume := localipc.StartTurnParams{Workspace: dir, SessionID: &start.TreeID, Input: "next"}
		if got := callWire(t, b, "race", "start_turn", resume); got != (localipc.Error{RequestID: "race", Code: "run_busy"}) {
			t.Fatalf("competing start = %#v", got)
		}
		wrongWorkspace := resume
		wrongWorkspace.Workspace = other
		if got := callWire(t, b, "wrong-work", "start_turn", wrongWorkspace); got != (localipc.Error{RequestID: "wrong-work", Code: "workspace_mismatch"}) {
			t.Fatalf("wrong workspace = %#v", got)
		}
		wrong := localipc.RunParams{TreeID: start.TreeID, RunID: session.NewID()}
		_, err := c.Status(wrong)
		requireCode(t, err, errNotFound)
		requireCode(t, c.CancelRun(wrong), errNotFound)
		for _, cmd := range []struct {
			name   string
			params any
		}{
			{"answer_approval", localipc.ApprovalParams{TreeID: start.TreeID}},
			{"answer_question", localipc.QuestionParams{TreeID: start.TreeID}},
		} {
			if got := callWire(t, b, cmd.name, cmd.name, cmd.params); got != (localipc.Error{RequestID: cmd.name, Code: string(errInteractionNotPending)}) {
				t.Fatalf("%s = %#v", cmd.name, got)
			}
		}
		if rows := readTree(t, log, start.TreeID); !slices.Equal(eventKinds(rows), []string{runStarted, taskState}) {
			t.Fatalf("rival or retry wrote extra events: %+v", rows)
		}
		if first.ctx.Err() != nil {
			t.Fatalf("disconnect canceled the turn: %v", first.ctx.Err())
		}
		for _, id := range []string{"cancel-1", "cancel-2"} {
			resultWire[localipc.Empty](t, callWire(t, b, id, "cancel_run", params), id)
		}
		<-first.ctx.Done()
		requireStatus(t, c, params, running)
		first.finish <- errors.New("Driver failed after cancellation")
		synctest.Wait()
		requireStatus(t, c, params, cancelled)
		if err := c.CancelRun(params); err != nil {
			t.Fatal(err)
		}

		if err := b.Send("new-id", "start_turn", resume); err != nil {
			t.Fatal(err)
		}
		<-committing
		if got := callWire(t, b, "rival", "start_turn", resume); got != (localipc.Error{RequestID: "rival", Code: "run_busy"}) {
			t.Fatalf("contender during durable commit = %#v", got)
		}
		if len(calls) != 0 {
			t.Fatal("continuation dispatched before its start committed")
		}
		close(releaseCommit)
		next := resultWire[localipc.StartTurnResult](t, readWire(t, b), "new-id")
		nextCall := <-calls
		if next.TreeID != start.TreeID || next.RunID == start.RunID || len(calls) != 0 {
			t.Fatalf("next run = %+v", next)
		}
		nextParams := localipc.RunParams{TreeID: next.TreeID, RunID: next.RunID}
		first.emit(driver.Event{Type: "delta", Text: "late from the old run"})
		nextCall.emit(driver.Event{Type: "assistant_end"})
		requireStatus(t, c, nextParams, running)
		nextCall.finish <- nil
		synctest.Wait()
		if err := c.CancelRun(nextParams); err != nil {
			t.Fatal(err)
		}
		requireStatus(t, c, nextParams, completed)
		requireStatus(t, c, params, cancelled)
		rows := readTree(t, log, start.TreeID)
		want := []string{runStarted, taskState, taskCancel, runFinished, runStarted, taskState, driverOutput, runFinished}
		if len(rows) != len(want) {
			t.Fatalf("unexpected rows: %+v", rows)
		}
		for idx, kind := range want {
			if rows[idx].Type != kind {
				t.Fatalf("row %d = %+v, want %s", idx+1, rows[idx], kind)
			}
		}
	})
}

func TestNaturalTerminalCommitWinsConcurrentCancel(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	for _, test := range []struct {
		state string
		err   error
	}{
		{completed, nil},
		{failed, errors.New("Driver failed")},
	} {
		t.Run(test.state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log := session.NewMemoryTreeLog()
				committing, release := make(chan struct{}), make(chan struct{})
				hook := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
					if typ == runFinished {
						close(committing)
						<-release
					}
					return log.AppendEvent(ctx, id, seq, typ, raw)
				}}
				calls := make(chan driverCall, 1)
				c := startTestCore(t, config, newTestListener(), hook, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
					return &testEngine{dir: dir, store: session.NewMemory(), run: controlledRunner(calls)}, nil
				})
				got, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "natural reply"})
				if err != nil {
					t.Fatal(err)
				}
				call := <-calls
				call.finish <- test.err
				<-committing
				params := localipc.RunParams{TreeID: got.TreeID, RunID: got.RunID}
				canceled := make(chan error, 1)
				go func() { canceled <- c.CancelRun(params) }()
				for {
					c.mu.Lock()
					cancelEntered := c.active == 2
					c.mu.Unlock()
					if cancelEntered || len(canceled) != 0 {
						break
					}
					// A tree mutex waiter is not durably blocked for synctest.Wait.
					runtime.Gosched()
				}
				if len(canceled) != 0 {
					t.Error("CancelRun returned before the in-flight terminal commit")
				}
				close(release)
				if err := <-canceled; err != nil {
					t.Fatal(err)
				}
				rows := readTree(t, log, got.TreeID)
				var terminal finishRecord
				if !slices.Equal(eventKinds(rows), []string{runStarted, taskState, runFinished}) ||
					json.Unmarshal(rows[2].Payload, &terminal) != nil || terminal != (finishRecord{RunID: got.RunID, State: test.state}) {
					t.Fatalf("terminal commit = %+v, rows = %+v", terminal, rows)
				}
				requireStatus(t, c, params, test.state)
			})
		})
	}
}

func TestUnresolvedRunPreservesCompletedSiblingRun(t *testing.T) {
	config, path := t.TempDir(), t.TempDir()
	dir, _, workspaceID, err := resolveWorkspace(path)
	if err != nil {
		t.Fatal(err)
	}
	log, err := session.OpenTreeLog(config)
	if err != nil {
		t.Fatal(err)
	}
	treeID, earlier, active, instance := session.NewID(), session.NewID(), session.NewID(), session.NewID()
	appendRecord := func(seq int64, typ string, record any) {
		t.Helper()
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := log.AppendEvent(t.Context(), treeID, seq, typ, raw); err != nil {
			t.Fatal(err)
		}
	}
	appendRecord(0, runStarted, startRecord{RunID: earlier, InstanceID: instance, Workspace: dir, WorkspaceID: workspaceID})
	appendRecord(1, runFinished, finishRecord{RunID: earlier, State: completed})
	appendRecord(2, runStarted, startRecord{RunID: active, InstanceID: instance, Workspace: dir, WorkspaceID: workspaceID})

	l := newTestListener()
	c := startTestCore(t, config, l, log, func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
		t.Error("unresolved run reached the Engine factory")
		return nil, errors.New("unexpected factory call")
	})
	oldRun := localipc.RunParams{TreeID: treeID, RunID: earlier}
	openRun := localipc.RunParams{TreeID: treeID, RunID: active}
	requireStatus(t, c, oldRun, completed)
	peer := connectTest(t, l)
	if got := subscribeWire(t, peer, "cold", treeID, 0); got != (localipc.SubscribeResult{Mode: "snapshot", HeadSeq: 3}) {
		t.Fatalf("unresolved cold tree subscription = %+v", got)
	}
	snapshot, ok := readWire(t, peer).(localipc.Snapshot)
	if !ok || snapshot.SubscriptionID != "cold" || snapshot.View.TreeID != treeID || snapshot.View.Seq != 3 ||
		len(snapshot.View.TreeState) != 1 || snapshot.View.TreeState[0] != (localipc.TreeNode{TaskID: treeID, State: running}) {
		t.Fatalf("unresolved cold tree snapshot = %+v", snapshot)
	}
	if err := c.CancelRun(oldRun); err != nil {
		t.Fatal(err)
	}
	_, err = c.Status(openRun)
	requireCode(t, err, errRunUnresolved)
	requireCode(t, c.CancelRun(openRun), errRunUnresolved)
	_, err = c.StartTurn(localipc.StartTurnParams{Workspace: dir, SessionID: &treeID, Input: "continue"})
	requireCode(t, err, errRunUnresolved)

	appendRecord(3, runFinished, finishRecord{RunID: active, State: cancelled})
	requireStatus(t, c, openRun, cancelled)
	event, ok := readWire(t, peer).(localipc.Event)
	var terminal finishRecord
	if !ok || event.SubscriptionID != "cold" || event.Event.TreeID != treeID || event.Event.Seq != 4 || event.Event.Type != runFinished ||
		json.Unmarshal(event.Event.Payload, &terminal) != nil || terminal != (finishRecord{RunID: active, State: cancelled}) {
		t.Fatalf("cold subscriber terminal = %+v", event)
	}
	requireStatus(t, c, oldRun, completed)
	if got := subscribeWire(t, peer, "closed", treeID, 4); got.HeadSeq != 4 {
		t.Fatalf("resolved tree subscription = %+v", got)
	}
}

func TestTurnRejectsLegacySessionsWithoutWriting(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	legacy := filepath.Join(config, "sessions")
	store, err := session.Open(legacy)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	create := func(parent string) string {
		t.Helper()
		item, err := store.Create(t.Context(), session.Session{Workspace: dir, ParentID: parent, Mode: session.Agent, Model: "test/model"})
		if err != nil {
			t.Fatal(err)
		}
		return item.ID
	}
	root := create("")
	child := create(root)
	branched := create("")
	log, err := session.OpenTreeLog(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.AppendEvent(t.Context(), branched, 0, "v1.branch", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	readLegacy := func() map[string]string {
		t.Helper()
		files := make(map[string]string)
		if err := filepath.WalkDir(legacy, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			files[path] = string(data)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return files
	}
	before := readLegacy()
	var engineOpens atomic.Int32
	c := startTestCore(t, config, newTestListener(), log, func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
		engineOpens.Add(1)
		return nil, errors.New("unexpected factory call")
	})
	for id, code := range map[string]localipc.CommandError{
		root: errNotFound, child: errNotFound, branched: errUnsupportedTree, "legacy-with-custom-id": errUnsupportedTree,
	} {
		_, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "legacy", SessionID: &id})
		requireCode(t, err, code)
	}
	if got, err := c.ListRoots(t.Context(), localipc.ListRootsParams{Workspace: dir}); err != nil || len(got.Roots) != 0 || got.Partial || got.Truncated {
		t.Fatalf("ListRoots with legacy sessions = %+v, %v", got, err)
	}
	if got, err := c.LatestRootID(t.Context(), localipc.LatestRootParams{Workspace: dir}); err != nil || got != (localipc.LatestRootResult{}) {
		t.Fatalf("LatestRootID with legacy sessions = %+v, %v", got, err)
	}
	if count := engineOpens.Load(); count != 0 {
		t.Fatalf("legacy sessions opened the Engine %d times", count)
	}
	if got := readLegacy(); !reflect.DeepEqual(got, before) {
		t.Fatal("legacy files or bytes changed")
	}
}

func TestIdleGenerationResumesNativeContext(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	type message struct {
		Role    string
		Content string
	}
	requests := make(chan []message, 2)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Messages []message }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode provider fixture request: %v", err)
		}
		requests <- request.Messages
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"remembered answer\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer provider.Close()
	writeCoreConfig(t, config, provider.URL)
	c, err := start(t.Context(), config, startOptions{idleFor: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	conn, err := endpoint.Dial(ctx, c.Endpoint())
	if err != nil {
		t.Fatal(err)
	}
	peer := connectWire(t, conn)
	waitTerminal := func(peer *localipc.Client, id, tree string, after int64) {
		t.Helper()
		if _, err := peer.Subscribe(id, tree, after); err != nil {
			t.Fatal(err)
		}
		resultWire[localipc.SubscribeResult](t, readWire(t, peer), id)
		for {
			frame := readWire(t, peer)
			switch f := frame.(type) {
			case localipc.Event:
				if f.Event.Type == runFinished {
					var terminal finishRecord
					if err := json.Unmarshal(f.Event.Payload, &terminal); err != nil || terminal.State != completed {
						t.Fatalf("terminal = %+v, %v", terminal, err)
					}
					return
				}
			case localipc.Error:
				t.Fatal(f)
			}
		}
	}
	original := resultWire[localipc.StartTurnResult](t, callWire(t, peer, "start", "start_turn",
		localipc.StartTurnParams{Workspace: dir, Input: "remember this prompt"}), "start")
	waitTerminal(peer, "original-sub", original.TreeID, 0)
	<-requests
	_ = peer.Close()
	idled := make(chan error, 1)
	go func() { idled <- c.Wait() }()
	select {
	case err := <-idled:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("Core did not withdraw after idling")
	}
	next, err := Start(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	conn, err = endpoint.Dial(ctx, next.Endpoint())
	if err != nil {
		t.Fatal(err)
	}
	renewed := connectWire(t, conn)
	if renewed.Negotiated().InstanceID == c.InstanceID() {
		t.Fatal("idle restart reused the previous generation")
	}
	p := localipc.RunParams{TreeID: original.TreeID, RunID: original.RunID}
	if got := resultWire[localipc.StatusResult](t, callWire(t, renewed, "status", "status", p), "status"); got.State != completed {
		t.Fatalf("cold status = %+v", got)
	}
	if _, err := renewed.Subscribe("cold", original.TreeID, 0); err != nil {
		t.Fatal(err)
	}
	boundary := resultWire[localipc.SubscribeResult](t, readWire(t, renewed), "cold")
	if boundary.Mode != "snapshot" {
		t.Fatalf("cold subscribe = %+v", boundary)
	}
	if got, ok := readWire(t, renewed).(localipc.Snapshot); !ok || len(got.View.TreeState) != 1 || got.View.TreeState[0].State != completed {
		t.Fatalf("cold snapshot = %+v", got)
	}
	resultWire[localipc.Empty](t, callWire(t, renewed, "unsub", "unsubscribe", localipc.UnsubscribeParams{SubscriptionID: "cold"}), "unsub")
	resumed := resultWire[localipc.StartTurnResult](t, callWire(t, renewed, "start", "start_turn",
		localipc.StartTurnParams{Workspace: dir, Input: "second prompt", SessionID: &original.TreeID}), "start")
	if resumed.TreeID != original.TreeID || resumed.RunID == original.RunID {
		t.Fatalf("resumed Native run = %+v, original = %+v", resumed, original)
	}
	select {
	case messages := <-requests:
		var history []message
		for _, m := range messages {
			if m.Role != "system" {
				history = append(history, m)
			}
		}
		want := []message{{"user", "remember this prompt"}, {"assistant", "remembered answer"}, {"user", "second prompt"}}
		if !reflect.DeepEqual(history, want) {
			t.Fatalf("resumed provider context = %+v", history)
		}
	case <-ctx.Done():
		t.Fatal("resumed turn never reached the local provider fixture")
	}
	waitTerminal(renewed, "resumed-sub", resumed.TreeID, boundary.HeadSeq)
	_ = renewed.Close()
}
