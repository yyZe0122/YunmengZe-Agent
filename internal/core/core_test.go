package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

const wantIdle = 60 * time.Second

type testListener struct {
	incoming chan net.Conn
	closed   chan struct{}
	calls    atomic.Int32
	accept   func() (net.Conn, error)
}

func newTestListener() *testListener {
	return &testListener{incoming: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *testListener) listen(context.Context, endpoint.Endpoint) (net.Listener, error) {
	return l, nil
}

func (l *testListener) Accept() (net.Conn, error) {
	if l.accept != nil {
		return l.accept()
	}
	select {
	case conn := <-l.incoming:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *testListener) Close() error {
	if l.calls.Add(1) == 1 {
		close(l.closed)
	}
	return nil
}

func (l *testListener) Addr() net.Addr { return nil }

type testEngine struct {
	dir   string
	store *session.Store
	run   func(context.Context, driver.TurnRequest, driver.TurnOptions) (string, error)
	close func(time.Time) error
}

func (e *testEngine) NewSelectedSession(ctx context.Context, selection driver.Selection) (string, error) {
	item, err := e.store.Create(ctx, session.Session{Workspace: e.dir, Mode: session.Mode(selection.Mode), Model: selection.Model, Kind: selection.Role})
	return item.ID, err
}

func (*testEngine) PrepareModel(providerconfig.Resolved) error { return nil }

func (*testEngine) RunHostedTask(context.Context, driver.AdmittedNode, string, bool, driver.TurnOptions) (string, error) {
	return "", errors.New("unexpected hosted Native task in test engine")
}

func (e *testEngine) GetSession(ctx context.Context, id string) (session.Session, error) {
	return e.store.Get(ctx, id)
}

func (e *testEngine) Run(ctx context.Context, id, input string, options agent.RunOptions) (string, error) {
	if e.run == nil {
		return "", nil
	}
	return e.run(ctx, driver.TurnRequest{SessionID: id, Input: input}, driver.TurnOptions{Emit: options.Emit, Tasks: options.Tasks})
}

func (e *testEngine) CloseBy(deadline time.Time) error {
	if e.close != nil {
		return e.close(deadline)
	}
	return e.store.Close()
}

type quietEngine struct{ *agent.Engine }

func (quietEngine) Run(context.Context, string, string, agent.RunOptions) (string, error) {
	return "", nil
}

func memoryFactory(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
	return &testEngine{dir: dir, store: session.NewMemory()}, nil
}

func writeCoreConfig(t *testing.T, config, baseURL string) {
	t.Helper()
	writeCoreConfigTask(t, config, baseURL, false)
}

func writeCoreConfigTask(t *testing.T, config, baseURL string, task bool) {
	t.Helper()
	content := fmt.Sprintf(`{"model":"test/model","provider":{"test":{"protocol":"openai-chat",
		"options":{"baseURL":%q},"models":{"model":{}}}},
		"chat":{"skills":{"enabled":false},"task":{"enabled":%t},"web":{"enabled":false},"compaction":{"enabled":false}},
		"mcp":{"enabled":false}}`, baseURL, task)
	if err := os.WriteFile(filepath.Join(config, providerconfig.Filename), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func startTestCore(t *testing.T, config string, l *testListener, log treeLog, factory engineFactory) *Core {
	t.Helper()
	c, err := start(t.Context(), config, startOptions{listen: l.listen, log: log, factory: factory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func connectWire(t *testing.T, conn net.Conn) *localipc.Client {
	t.Helper()
	client, err := localipc.NewClient(conn, localipc.Hello{Major: localipc.ProtocolMajor, Minor: localipc.ProtocolMinor, Capabilities: []string{"tree"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func connectTest(t *testing.T, l *testListener) *localipc.Client {
	t.Helper()
	server, client := net.Pipe()
	l.incoming <- server
	return connectWire(t, client)
}

func readWire(t *testing.T, client *localipc.Client) localipc.Frame {
	t.Helper()
	frame, err := client.Read()
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func callWire(t *testing.T, client *localipc.Client, id, method string, params any) localipc.Frame {
	t.Helper()
	if err := client.Send(id, method, params); err != nil {
		t.Fatal(err)
	}
	return readWire(t, client)
}

func resultWire[T any](t *testing.T, frame localipc.Frame, id string) T {
	t.Helper()
	result, ok := frame.(localipc.Result)
	if !ok || result.RequestID != id {
		t.Fatalf("reply for %q = %#v", id, frame)
	}
	value, ok := result.Value.(T)
	if !ok {
		t.Fatalf("reply for %q contains %#v", id, result.Value)
	}
	return value
}

func requireCode(t *testing.T, err error, code localipc.CommandError) {
	t.Helper()
	if !errors.Is(err, code) {
		t.Fatalf("command error = %v, want %v", err, code)
	}
}

func requireServing(t *testing.T, c *Core) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		t.Fatal("Core entered shutdown while it still had activity")
	}
}

func requireIdlePending(t *testing.T, c *Core, l *testListener) {
	t.Helper()
	synctest.Wait()
	requireServing(t, c)
	if l.calls.Load() != 0 {
		t.Fatal("listener closed before the idle boundary")
	}
	select {
	case <-c.done:
		t.Fatal("Core closed before the idle boundary")
	default:
	}
}

func requireIdleEnded(t *testing.T, c *Core, l *testListener) {
	t.Helper()
	synctest.Wait()
	at := time.Now()
	select {
	case <-l.closed:
	default:
		t.Fatal("listener still open at idle boundary")
	}
	select {
	case <-c.done:
	default:
		t.Fatal("Core still open at idle boundary")
	}
	if err := c.Wait(); err != nil || l.calls.Load() != 1 || time.Now() != at {
		t.Fatalf("idle shutdown = %v, listener closes = %d, time = %v (want %v)", err, l.calls.Load(), time.Now(), at)
	}
}

func TestCoreEndpointStartupAndReacquire(t *testing.T) {
	config := t.TempDir()
	if c, err := Start(t.Context(), filepath.Join(config, "missing")); err == nil || c != nil {
		t.Fatalf("started without config directory: %v, %v", c, err)
	}
	var calls atomic.Int32
	factory := func(ctx context.Context, config, dir string, options agent.OpenOptions) (workspaceEngine, error) {
		calls.Add(1)
		return memoryFactory(ctx, config, dir, options)
	}
	type started struct {
		core *Core
		err  error
	}
	ready := make(chan struct{})
	results := make(chan started, 4)
	for range cap(results) {
		go func() {
			<-ready
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c, err := start(ctx, config, startOptions{factory: factory})
			results <- started{c, err}
		}()
	}
	close(ready)
	var winner *Core
	for range cap(results) {
		got := <-results
		switch got.err {
		case nil:
			t.Cleanup(func() { _ = got.core.Close() })
			if winner != nil {
				t.Fatal("more than one listener acquired the endpoint")
			}
			winner = got.core
		case endpoint.ErrAlreadyRunning:
		default:
			t.Fatal(got.err)
		}
	}
	if winner == nil || !idPattern.MatchString(winner.InstanceID()) {
		t.Fatalf("winner and generation = %#v", winner)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := endpoint.Dial(ctx, winner.Endpoint())
	if err != nil {
		t.Fatal(err)
	}
	client := connectWire(t, conn)
	if client.Negotiated().InstanceID != winner.InstanceID() {
		t.Fatal("handshake returned a different generation")
	}
	resultWire[localipc.Empty](t, callWire(t, client, "ping", "ping", localipc.Empty{}), "ping")
	run := localipc.RunParams{TreeID: session.NewID(), RunID: session.NewID()}
	if got := callWire(t, client, "status", "status", run); got != (localipc.Error{RequestID: "status", Code: "not_found"}) {
		t.Fatalf("cold status = %#v", got)
	}
	if got := callWire(t, client, "new", "start_turn", localipc.StartTurnParams{Workspace: t.TempDir(), Input: "hello"}); got != (localipc.Error{RequestID: "new", Code: "config_error"}) {
		t.Fatalf("missing provider config = %#v", got)
	}
	if got, err := os.ReadDir(config); err != nil || len(got) != 0 || calls.Load() != 0 {
		t.Fatalf("lazy startup wrote config or opened Engine: files=%v, err=%v, opens=%d", got, err, calls.Load())
	}
	_ = client.Close()
	if err := winner.Close(); err != nil {
		t.Fatal(err)
	}
	if conn, err := endpoint.Dial(ctx, winner.Endpoint()); conn != nil || !errors.Is(err, endpoint.ErrNotRunning) {
		t.Fatalf("withdrawn endpoint = %v, %v", conn, err)
	}
	var next *Core
	conn, err = endpoint.DialOrLaunch(ctx, winner.Endpoint(), func(ctx context.Context) error {
		var err error
		next, err = Start(ctx, config)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	reconnected := connectWire(t, conn)
	if got := reconnected.Negotiated().InstanceID; got != next.InstanceID() || got == winner.InstanceID() {
		t.Fatalf("next handshake generation = %q", got)
	}
	_ = reconnected.Close()
}

func TestIdleAdmissionAndSubscription(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		l := newTestListener()
		c := startTestCore(t, config, l, session.NewMemoryTreeLog(), memoryFactory)
		time.Sleep(wantIdle - time.Millisecond)
		requireIdlePending(t, c, l)
		server, peer := net.Pipe()
		defer peer.Close()
		l.incoming <- server
		synctest.Wait()
		time.Sleep(time.Millisecond)
		requireServing(t, c)
		client := connectWire(t, peer)
		start := resultWire[localipc.StartTurnResult](t,
			callWire(t, client, "new", "start_turn", localipc.StartTurnParams{Workspace: dir, Input: "hello"}), "new")
		synctest.Wait()
		cursor, err := client.Subscribe("sub", start.TreeID, 3)
		if err != nil {
			t.Fatal(err)
		}
		if got := resultWire[localipc.SubscribeResult](t, readWire(t, client), "sub"); got.HeadSeq != 3 || cursor.LastApplied() != 3 {
			t.Fatalf("idle subscription boundary = %+v", got)
		}
		time.Sleep(wantIdle + time.Second)
		requireServing(t, c)
		_ = client.Close()
		synctest.Wait()
		time.Sleep(wantIdle - time.Millisecond)
		requireIdlePending(t, c, l)
		time.Sleep(time.Millisecond)
		requireIdleEnded(t, c, l)
	})
}

func TestIdleWinsOverInFlightAccept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newTestListener()
		conn, peer := net.Pipe()
		defer peer.Close()
		giveBack := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(giveBack) })
		defer unblock()
		l.accept = func() (net.Conn, error) {
			<-giveBack
			return conn, nil
		}
		c := startTestCore(t, t.TempDir(), l, session.NewMemoryTreeLog(), memoryFactory)
		time.Sleep(wantIdle - time.Millisecond)
		requireIdlePending(t, c, l)
		time.Sleep(time.Millisecond)
		synctest.Wait()
		select {
		case <-l.closed:
		default:
			t.Fatal("idle timer did not withdraw the listener at the boundary")
		}
		unblock()
		requireIdleEnded(t, c, l)
		if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("out-of-bound Accept returned a usable connection: %v", err)
		}
	})
}

type gatedHost struct {
	localipc.Host
	entered chan struct{}
	proceed chan struct{}
}

func (h gatedHost) StartTurn(p localipc.StartTurnParams) (localipc.StartTurnResult, error) {
	close(h.entered)
	<-h.proceed
	return h.Host.StartTurn(p)
}

func TestIdleWaitsForRegisteredWriteBeforeHostEntry(t *testing.T) {
	config := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		l := newTestListener()
		c := startTestCore(t, config, l, session.NewMemoryTreeLog(), memoryFactory)
		gate := gatedHost{Host: c, entered: make(chan struct{}), proceed: make(chan struct{})}
		server, err := localipc.NewServer(c.InstanceID(), nil, gate)
		if err != nil {
			t.Fatal(err)
		}
		c.server = server // the fake listener has not handed off a connection yet
		client := connectTest(t, l)
		if err := client.Send("pending", "start_turn", localipc.StartTurnParams{Input: " "}); err != nil {
			t.Fatal(err)
		}
		<-gate.entered
		_ = client.Close()
		synctest.Wait()
		c.mu.Lock()
		conns, active, idle := len(c.conns), c.active, c.idle
		c.mu.Unlock()
		if conns != 0 || active != 1 || idle != nil {
			close(gate.proceed)
			t.Fatalf("lost peer with a registered write: conns=%d active=%d idle=%v", conns, active, idle)
		}
		time.Sleep(wantIdle + time.Second)
		requireServing(t, c)
		close(gate.proceed)
		synctest.Wait()
		time.Sleep(wantIdle - time.Millisecond)
		requireIdlePending(t, c, l)
		time.Sleep(time.Millisecond)
		requireIdleEnded(t, c, l)
	})
}

func TestIdleZeroConnectionsActiveTurnOnly(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		l := newTestListener()
		calls := make(chan driverCall, 1)
		c := startTestCore(t, config, l, session.NewMemoryTreeLog(), func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			return &testEngine{dir: dir, store: session.NewMemory(), run: controlledRunner(calls)}, nil
		})
		client := connectTest(t, l)
		got := resultWire[localipc.StartTurnResult](t, callWire(t, client, "start", "start_turn",
			localipc.StartTurnParams{Workspace: dir, Input: "outlast the connection"}), "start")
		call := <-calls
		defer close(call.finish)
		if call.request.SessionID != got.TreeID {
			t.Fatalf("Driver session = %q, receipt = %+v", call.request.SessionID, got)
		}
		if err := client.Close(); err != nil {
			t.Fatal(err)
		}
		writes := make(chan error, 1)
		go func() { writes <- c.server.WaitWrites(context.Background()) }()
		synctest.Wait()
		select {
		case err := <-writes:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("a write receipt was still pending")
		}
		c.mu.Lock()
		conns, active, idle := len(c.conns), c.active, c.idle
		c.mu.Unlock()
		if conns != 0 || active != 1 || idle != nil {
			t.Fatalf("only the turn should be active: conns=%d active=%d idle=%v", conns, active, idle)
		}

		time.Sleep(wantIdle + time.Second)
		requireIdlePending(t, c, l)
		released := time.Now()
		call.finish <- nil
		synctest.Wait()
		c.mu.Lock()
		active, idle = c.active, c.idle
		c.mu.Unlock()
		if active != 0 || idle == nil {
			t.Fatalf("completed turn did not arm idle shutdown: active=%d idle=%v", active, idle)
		}
		time.Sleep(wantIdle - time.Millisecond)
		requireIdlePending(t, c, l)
		time.Sleep(time.Millisecond)
		requireIdleEnded(t, c, l)
		if elapsed := time.Since(released); elapsed != wantIdle {
			t.Fatalf("idle shutdown after %v, want %v", elapsed, wantIdle)
		}
	})
}

type logHook struct {
	*session.TreeLog
	append  func(context.Context, string, int64, string, json.RawMessage) (session.TreeEvent, error)
	confirm func(context.Context, string, session.TreeEvent) (session.TreeEvent, error)
}

func (l logHook) AppendEvent(ctx context.Context, id string, seq int64, typ string, p json.RawMessage) (session.TreeEvent, error) {
	return l.append(ctx, id, seq, typ, p)
}

func (l logHook) ConfirmEvent(ctx context.Context, id string, candidate session.TreeEvent) (session.TreeEvent, error) {
	if l.confirm != nil {
		return l.confirm(ctx, id, candidate)
	}
	return l.TreeLog.ConfirmEvent(ctx, id, candidate)
}

func TestSuccessorSyncsLateStartAndTerminalAfterSeeding(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		log, l := session.NewMemoryTreeLog(), newTestListener()
		starting, finishing := make(chan struct{}), make(chan struct{})
		releaseStart, releaseFinish := make(chan struct{}), make(chan struct{})
		allowStart := sync.OnceFunc(func() { close(releaseStart) })
		allowFinish := sync.OnceFunc(func() { close(releaseFinish) })
		defer allowStart()
		defer allowFinish()
		hook := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, typ string, p json.RawMessage) (session.TreeEvent, error) {
			switch {
			case seq == 3 && typ == runStarted:
				close(starting)
				<-releaseStart
				// Model a publication that passed its cancellation check in
				// storage before the endpoint was withdrawn.
				ctx = context.WithoutCancel(ctx)
			case seq == 5 && typ == runFinished:
				close(finishing)
				<-releaseFinish
			}
			return log.AppendEvent(ctx, id, seq, typ, p)
		}}
		store := session.NewMemory()
		t.Cleanup(func() { _ = store.Close() })
		var oldCalls atomic.Int32
		old := startTestCore(t, config, l, hook, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			return &testEngine{dir: dir, store: store, close: func(time.Time) error { return nil },
				run: func(context.Context, driver.TurnRequest, driver.TurnOptions) (string, error) {
					oldCalls.Add(1)
					return "", nil
				}}, nil
		})
		begin := localipc.StartTurnParams{Workspace: dir, Input: "first"}
		first, err := old.StartTurn(begin)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		r1 := localipc.RunParams{TreeID: first.TreeID, RunID: first.RunID}
		requireStatus(t, old, r1, completed)
		begin.SessionID, begin.Input = &first.TreeID, "late continuation"
		type response struct {
			start localipc.StartTurnResult
			err   error
		}
		late := make(chan response, 1)
		go func() {
			out, err := old.StartTurn(begin)
			late <- response{out, err}
		}()
		<-starting
		oldClosed := make(chan error, 1)
		go func() { oldClosed <- old.Close() }()
		<-l.closed

		nextListener := newTestListener()
		next := startTestCore(t, config, nextListener, log, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			return &testEngine{dir: dir, store: store}, nil
		})
		requireStatus(t, next, r1, completed)
		peer := connectTest(t, nextListener)
		if got := subscribeWire(t, peer, "live", first.TreeID, 3); got.HeadSeq != 3 {
			t.Fatalf("successor's initial head = %+v", got)
		}

		allowStart()
		second := <-late
		if second.err != nil || second.start.TreeID != first.TreeID || second.start.RunID == first.RunID {
			t.Fatalf("old generation's late receipt = %+v", second)
		}
		<-finishing
		r2 := localipc.RunParams{TreeID: first.TreeID, RunID: second.start.RunID}
		_, err = next.Status(r2)
		requireCode(t, err, errRunUnresolved)
		requireCode(t, next.CancelRun(r2), errRunUnresolved)
		requireStatus(t, next, r1, completed)
		_, err = next.StartTurn(begin)
		requireCode(t, err, errRunUnresolved)

		allowFinish()
		if err := <-oldClosed; err != nil || oldCalls.Load() != 1 {
			t.Fatalf("old generation's shutdown = %v, Driver calls = %d", err, oldCalls.Load())
		}
		requireStatus(t, next, r2, cancelled)
		for i, typ := range []string{runStarted, taskCancel, runFinished} {
			got, ok := readWire(t, peer).(localipc.Event)
			if !ok || got.SubscriptionID != "live" || got.Event.TreeID != first.TreeID || got.Event.Seq != int64(i+4) || got.Event.Type != typ {
				t.Fatalf("successor live event %d = %+v", i+4, got)
			}
		}
		if got := subscribeWire(t, peer, "updated", first.TreeID, 6); got.HeadSeq != 6 {
			t.Fatalf("successor's updated head = %+v", got)
		}

		third, err := next.StartTurn(begin)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		requireStatus(t, next, localipc.RunParams{TreeID: third.TreeID, RunID: third.RunID}, completed)
		rows := readTree(t, log, first.TreeID)
		var accepted startRecord
		if len(rows) != 9 || rows[6].Seq != 7 || rows[6].Type != runStarted ||
			json.Unmarshal(rows[6].Payload, &accepted) != nil || accepted.RunID != third.RunID || accepted.InstanceID != next.InstanceID() {
			t.Fatalf("successor continuation = %+v, disk rows = %+v", third, rows)
		}
	})
}

type gatedSessionEngine struct {
	*testEngine
	entered chan struct{}
	release chan struct{}
}

func (e gatedSessionEngine) GetSession(ctx context.Context, id string) (session.Session, error) {
	close(e.entered)
	<-e.release
	return e.testEngine.GetSession(ctx, id)
}

func TestContinuationRechecksTreeAfterEngineLookup(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	path, _, workspaceID, err := resolveWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("old_run_closed_%t", closed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log := session.NewMemoryTreeLog()
				store := session.NewMemory()
				t.Cleanup(func() { _ = store.Close() })
				root, err := store.Create(t.Context(), session.Session{Workspace: path, Mode: session.Agent, Model: "test/model"})
				if err != nil {
					t.Fatal(err)
				}
				appendRow := func(seq int64, typ string, record any) {
					t.Helper()
					payload, err := json.Marshal(record)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := log.AppendEvent(t.Context(), root.ID, seq, typ, payload); err != nil {
						t.Fatal(err)
					}
				}
				old, first, second := session.NewID(), session.NewID(), session.NewID()
				appendRow(0, runStarted, startRecord{RunID: first, InstanceID: old, Workspace: path, WorkspaceID: workspaceID})
				appendRow(1, runFinished, finishRecord{RunID: first, State: completed})
				entered, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				c := startTestCore(t, config, newTestListener(), log, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
					return gatedSessionEngine{&testEngine{dir: dir, store: store}, entered, release}, nil
				})
				result := make(chan error, 1)
				go func() {
					_, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, SessionID: &root.ID, Input: "continue"})
					result <- err
				}()
				<-entered
				appendRow(2, runStarted, startRecord{RunID: second, InstanceID: old, Workspace: path, WorkspaceID: workspaceID})
				if closed {
					appendRow(3, runFinished, finishRecord{RunID: second, State: cancelled})
				}
				unblock()
				err = <-result
				if !closed {
					requireCode(t, err, errRunUnresolved)
					if rows := readTree(t, log, root.ID); len(rows) != 3 {
						t.Fatalf("continuation appended past the unresolved head: %+v", rows)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				rows := readTree(t, log, root.ID)
				var started startRecord
				if len(rows) != 7 || rows[4].Seq != 5 || rows[4].Type != runStarted ||
					json.Unmarshal(rows[4].Payload, &started) != nil || started.InstanceID != c.InstanceID() || rows[6].Type != runFinished {
					t.Fatalf("continuation was not appended at the refreshed head: %+v", rows)
				}
			})
		})
	}
}

func TestShutdownSharesAbsoluteDeadlineAcrossEnginesAndGenerations(t *testing.T) {
	config, dirA, dirB := t.TempDir(), t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		l := newTestListener()
		log := session.NewMemoryTreeLog()
		writerDone := make(chan struct{})
		var writerReturnedAt time.Time
		finishDeadline := make(chan time.Time, 1)
		hook := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, kind string, p json.RawMessage) (session.TreeEvent, error) {
			if kind == runFinished {
				d, _ := ctx.Deadline()
				finishDeadline <- d
			}
			return log.AppendEvent(ctx, id, seq, kind, p)
		}}
		type closeEntry struct {
			deadline  time.Time
			enteredAt time.Time
		}
		enteredA, enteredB := make(chan struct{}), make(chan struct{})
		closeA, closeB := make(chan closeEntry, 1), make(chan closeEntry, 1)
		releaseA, releaseB := make(chan struct{}), make(chan struct{})
		unblockA := sync.OnceFunc(func() { close(releaseA) })
		unblockB := sync.OnceFunc(func() { close(releaseB) })
		defer unblockA()
		defer unblockB()
		var held *testEngine
		factory := func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			e := &testEngine{dir: dir, store: session.NewMemory()}
			if filepath.Base(dir) == filepath.Base(dirA) {
				close(enteredA)
				<-releaseA
				e.close = func(d time.Time) error {
					closeA <- closeEntry{deadline: d, enteredAt: time.Now()}
					return e.store.Close()
				}
				return e, nil
			}
			held = e
			e.run = func(ctx context.Context, _ driver.TurnRequest, _ driver.TurnOptions) (string, error) {
				close(enteredB)
				<-ctx.Done()
				<-releaseB
				writerReturnedAt = time.Now()
				close(writerDone)
				return "", ctx.Err()
			}
			e.close = func(d time.Time) error {
				closeB <- closeEntry{deadline: d, enteredAt: time.Now()}
				timer := time.NewTimer(time.Until(d))
				defer timer.Stop()
				select {
				case <-writerDone:
				case <-timer.C:
				}
				select {
				case <-writerDone:
					if !writerReturnedAt.After(d) {
						return e.store.Close()
					}
				default:
				}
				return context.DeadlineExceeded
			}
			return e, nil
		}
		c := startTestCore(t, config, l, hook, factory)
		aResult := make(chan error, 1)
		go func() {
			_, err := c.StartTurn(localipc.StartTurnParams{Workspace: dirA, Input: "a"})
			aResult <- err
		}()
		<-enteredA
		b, err := c.StartTurn(localipc.StartTurnParams{Workspace: dirB, Input: "b"})
		if err != nil {
			t.Fatal(err)
		}
		<-enteredB
		t.Cleanup(func() { _ = held.store.Close() })
		time.Sleep(wantIdle + time.Second)
		requireServing(t, c)

		trigger := time.Now()
		d := trigger.Add(3 * time.Second)
		results := make(chan error, 2)
		go func() { results <- c.Close() }()
		<-l.closed
		go func() { results <- c.Close() }()
		if got := <-closeB; got.deadline != d || got.enteredAt != trigger {
			t.Fatalf("Engine B CloseBy = %+v, want %v at %v", got, d, trigger)
		}
		next := startTestCore(t, config, newTestListener(), log, func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
			t.Error("the next generation tried to open an Engine for an unresolved tree")
			return nil, errors.New("unexpected open")
		})
		bRun := localipc.RunParams{TreeID: b.TreeID, RunID: b.RunID}
		_, err = next.Status(bRun)
		requireCode(t, err, errRunUnresolved)
		_, err = next.StartTurn(localipc.StartTurnParams{Workspace: dirB, SessionID: &b.TreeID, Input: "retry"})
		requireCode(t, err, errRunUnresolved)

		time.Sleep(time.Until(d) - time.Millisecond)
		unblockA()
		if got := <-closeA; got.deadline != d || got.enteredAt != d.Add(-time.Millisecond) {
			t.Fatalf("late Engine A CloseBy = %+v, want %v at %v", got, d, d.Add(-time.Millisecond))
		}
		requireCode(t, <-aResult, errClosing)

		firstErr, secondErr := <-results, <-results
		if !errors.Is(firstErr, context.DeadlineExceeded) || firstErr != secondErr || c.Wait() != firstErr || c.Close() != firstErr || time.Now() != d {
			t.Fatalf("shared Close results at %v, deadline %v: %v, %v", time.Now(), d, firstErr, secondErr)
		}
		if _, err := held.GetSession(t.Context(), b.TreeID); err != nil {
			t.Fatalf("active writer lost its Store: %v", err)
		}
		time.Sleep(time.Millisecond)
		unblockB()
		<-writerDone
		synctest.Wait()
		if len(finishDeadline) != 0 {
			t.Fatal("attempted a new terminal append after the shutdown cutoff")
		}
		_, err = next.Status(bRun)
		requireCode(t, err, errRunUnresolved)
	})
}

func TestShutdownSealsDispatchWhileStartCommits(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	for _, mode := range []string{"uncommitted", "committed", "commit_unknown"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log, l := session.NewMemoryTreeLog(), newTestListener()
				committing, release := make(chan string, 1), make(chan struct{})
				finishDeadline, confirmDeadline := make(chan time.Time, 1), make(chan time.Time, 1)
				hook := logHook{TreeLog: log}
				hook.append = func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
					if typ == taskCancel {
						return log.AppendEvent(ctx, id, seq, typ, raw)
					}
					if typ == runFinished {
						d, _ := ctx.Deadline()
						finishDeadline <- d
						return log.AppendEvent(ctx, id, seq, typ, raw)
					}
					if mode == "uncommitted" {
						committing <- id
						<-ctx.Done()
						return log.AppendEvent(ctx, id, seq, typ, raw)
					}
					event, err := log.AppendEvent(ctx, id, seq, typ, raw)
					committing <- id
					<-release
					if err == nil && mode == "commit_unknown" {
						err = session.ErrTreeCommitUnknown
					}
					return event, err
				}
				hook.confirm = func(ctx context.Context, id string, candidate session.TreeEvent) (session.TreeEvent, error) {
					d, _ := ctx.Deadline()
					confirmDeadline <- d
					return log.ConfirmEvent(ctx, id, candidate)
				}
				var calls atomic.Int32
				c := startTestCore(t, config, l, hook, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
					e := &testEngine{dir: dir, store: session.NewMemory()}
					e.run = func(context.Context, driver.TurnRequest, driver.TurnOptions) (string, error) {
						calls.Add(1)
						return "", nil
					}
					return e, nil
				})
				type result struct {
					start localipc.StartTurnResult
					err   error
				}
				started := make(chan result, 1)
				go func() {
					got, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "enter"})
					started <- result{got, err}
				}()
				treeID := <-committing
				d := time.Now().Add(3 * time.Second)
				done := make(chan error, 1)
				go func() { done <- c.Close() }()
				<-l.closed
				close(release)
				_, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "late"})
				requireCode(t, err, errClosing)
				got := <-started
				if err := <-done; err != nil || calls.Load() != 0 {
					t.Fatalf("shutdown during start = %v, Driver calls = %d", err, calls.Load())
				}
				if mode == "uncommitted" {
					requireCode(t, got.err, errClosing)
					replay, err := log.OpenReplay(t.Context(), treeID, 0)
					if replay != nil {
						_ = replay.Close()
					}
					if got.start != (localipc.StartTurnResult{}) || !errors.Is(err, fs.ErrNotExist) || len(c.trees) != 0 {
						t.Fatalf("cancelled append left a receipt, tree or fault: %+v, replay error=%v, trees=%d", got, err, len(c.trees))
					}
					return
				}
				if got.err != nil || got.start.TreeID != treeID || len(finishDeadline) != 1 || <-finishDeadline != d {
					t.Fatalf("accepted start did not finish under the shutdown deadline: %+v", got)
				}
				if mode == "commit_unknown" && (len(confirmDeadline) != 1 || <-confirmDeadline != d) {
					t.Fatal("unknown start was not confirmed under the shutdown deadline")
				}
				rows := readTree(t, log, treeID)
				var terminal finishRecord
				if !slices.Equal(eventKinds(rows), []string{runStarted, taskCancel, runFinished}) ||
					json.Unmarshal(rows[2].Payload, &terminal) != nil || terminal != (finishRecord{RunID: got.start.RunID, State: cancelled}) {
					t.Fatalf("accepted start did not finish as cancelled: %+v", rows)
				}
			})
		})
	}
}

func TestServingCommitsHaveNoShutdownDeadline(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		log := session.NewMemoryTreeLog()
		hook := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
			if d, ok := ctx.Deadline(); ok {
				t.Errorf("%s received a service-time deadline: %v", typ, d)
			}
			time.Sleep(4 * time.Second)
			return log.AppendEvent(ctx, id, seq, typ, raw)
		}}
		calls := make(chan driverCall, 1)
		c := startTestCore(t, config, newTestListener(), hook, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			return &testEngine{dir: dir, store: session.NewMemory(), run: controlledRunner(calls)}, nil
		})
		at := time.Now()
		got, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "long commits"})
		if err != nil {
			t.Fatal(err)
		}
		call := <-calls
		call.emit(driver.Event{Type: "delta", Text: "message"})
		call.finish <- nil
		time.Sleep(4 * time.Second)
		synctest.Wait()
		requireStatus(t, c, localipc.RunParams{TreeID: got.TreeID, RunID: got.RunID}, completed)
		rows := readTree(t, log, got.TreeID)
		if time.Since(at) != 16*time.Second || !slices.Equal(eventKinds(rows), []string{runStarted, taskState, driverOutput, runFinished}) {
			t.Fatalf("service commits ran for %v with rows %+v", time.Since(at), rows)
		}
	})
}

func TestCancelInterruptsDriverAppend(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		log := session.NewMemoryTreeLog()
		entered, escape := make(chan struct{}), make(chan struct{})
		defer close(escape)
		hook := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
			if typ == driverOutput {
				close(entered)
				select {
				case <-ctx.Done():
					return session.TreeEvent{}, ctx.Err()
				case <-escape:
				}
			}
			return log.AppendEvent(ctx, id, seq, typ, raw)
		}}
		c := startTestCore(t, config, newTestListener(), hook, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			e := &testEngine{dir: dir, store: session.NewMemory()}
			e.run = func(ctx context.Context, _ driver.TurnRequest, opts driver.TurnOptions) (string, error) {
				opts.Emit(driver.Event{Type: "delta", Text: "in progress"})
				return "", ctx.Err()
			}
			return e, nil
		})
		got, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "cancel append"})
		if err != nil {
			t.Fatal(err)
		}
		<-entered
		run := localipc.RunParams{TreeID: got.TreeID, RunID: got.RunID}
		result := make(chan error, 1)
		go func() { result <- c.CancelRun(run) }()
		synctest.Wait()
		select {
		case err := <-result:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("CancelRun did not interrupt the blocked driver append")
		}
		requireStatus(t, c, run, cancelled)
		rows := readTree(t, log, got.TreeID)
		var terminal finishRecord
		if !slices.Equal(eventKinds(rows), []string{runStarted, taskState, taskCancel, runFinished}) ||
			json.Unmarshal(rows[3].Payload, &terminal) != nil || terminal != (finishRecord{RunID: got.RunID, State: cancelled}) {
			t.Fatalf("cancelled driver append left rows %+v", rows)
		}
	})
}

func TestShutdownTightensTerminalCommitInProgress(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		log, l := session.NewMemoryTreeLog(), newTestListener()
		committing := make(chan context.Context, 1)
		type result struct {
			err error
			at  time.Time
		}
		finished := make(chan result, 1)
		hook := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
			if typ == runFinished {
				committing <- ctx
				<-ctx.Done()
				finished <- result{ctx.Err(), time.Now()}
				return session.TreeEvent{}, ctx.Err()
			}
			return log.AppendEvent(ctx, id, seq, typ, raw)
		}}
		c := startTestCore(t, config, l, hook, memoryFactory)
		got, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "blocked terminal append"})
		if err != nil {
			t.Fatal(err)
		}
		ctx := <-committing
		if at, ok := ctx.Deadline(); ok || ctx.Err() != nil {
			t.Errorf("terminal append was restricted during service: %v, %v", at, ctx.Err())
		}
		time.Sleep(4 * time.Second)
		d := time.Now().Add(3 * time.Second)
		closed := make(chan error, 1)
		go func() { closed <- c.Close() }()
		<-l.closed
		if at, ok := ctx.Deadline(); !ok || at != d || ctx.Err() != nil {
			t.Fatalf("in-flight terminal deadline = %v, %v, %v; want %v", at, ok, ctx.Err(), d)
		}
		time.Sleep(time.Until(d) - time.Millisecond)
		synctest.Wait()
		if len(finished) != 0 || len(closed) != 0 {
			t.Fatal("terminal append or shutdown expired before the cutoff")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if len(finished) != 1 || len(closed) != 1 {
			t.Fatal("terminal append or Core outlived the cutoff")
		}
		if got := <-finished; !errors.Is(got.err, context.DeadlineExceeded) || got.at != d {
			t.Fatalf("terminal commit returned %v at %v, want timeout at %v", got.err, got.at, d)
		}
		if err := <-closed; !errors.Is(err, context.DeadlineExceeded) || time.Now() != d {
			t.Fatalf("Close returned %v at %v, want timeout at %v", err, time.Now(), d)
		}
		if rows := readTree(t, log, got.TreeID); !slices.Equal(eventKinds(rows), []string{runStarted, taskState}) {
			t.Fatalf("timed-out terminal append changed the head: %+v", rows)
		}
	})
}

func TestShutdownReportsTerminalStorageFailure(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		log, l := session.NewMemoryTreeLog(), newTestListener()
		broken := errors.New("terminal storage write failed")
		hook := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
			if typ == runFinished {
				return session.TreeEvent{}, broken
			}
			return log.AppendEvent(ctx, id, seq, typ, raw)
		}}
		calls := make(chan driverCall, 1)
		c := startTestCore(t, config, l, hook, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			return &testEngine{dir: dir, store: session.NewMemory(), run: controlledRunner(calls)}, nil
		})
		if _, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "terminal error"}); err != nil {
			t.Fatal(err)
		}
		call := <-calls
		closed, waited := make(chan error, 1), make(chan error, 1)
		go func() { waited <- c.Wait() }()
		go func() { closed <- c.Close() }()
		<-l.closed
		time.Sleep(time.Millisecond)
		call.finish <- nil
		if err, waitErr := <-closed, <-waited; !errors.Is(err, errStorage) || !errors.Is(err, broken) || waitErr != err || c.Close() != err {
			t.Fatalf("shutdown storage error: Close=%v, Wait=%v", err, waitErr)
		}
	})
}

func TestShutdownReportsDriverConfirmationFailure(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	for _, when := range []string{"before_shutdown", "during_shutdown"} {
		t.Run(when, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log, l := session.NewMemoryTreeLog(), newTestListener()
				syncErr := errors.New("driver event directory sync failed")
				appended, releaseAppend := make(chan struct{}), make(chan struct{})
				emitted, releaseDriver := make(chan struct{}), make(chan struct{})
				allowAppend := sync.OnceFunc(func() { close(releaseAppend) })
				allowDriver := sync.OnceFunc(func() { close(releaseDriver) })
				defer allowAppend()
				defer allowDriver()
				hook := logHook{TreeLog: log}
				hook.append = func(ctx context.Context, id string, seq int64, kind string, raw json.RawMessage) (session.TreeEvent, error) {
					row, err := log.AppendEvent(ctx, id, seq, kind, raw)
					if err == nil && kind == driverOutput {
						close(appended)
						<-releaseAppend
						return row, session.ErrTreeCommitUnknown
					}
					return row, err
				}
				hook.confirm = func(ctx context.Context, id string, row session.TreeEvent) (session.TreeEvent, error) {
					if row.Type == driverOutput {
						return session.TreeEvent{}, syncErr
					}
					return log.ConfirmEvent(ctx, id, row)
				}
				c := startTestCore(t, config, l, hook, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
					e := &testEngine{dir: dir, store: session.NewMemory()}
					e.run = func(_ context.Context, _ driver.TurnRequest, options driver.TurnOptions) (string, error) {
						options.Emit(driver.Event{Type: "delta", Text: "commit unknown"})
						close(emitted)
						<-releaseDriver
						return "", nil
					}
					return e, nil
				})
				started, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "fail confirmation"})
				if err != nil {
					t.Fatal(err)
				}
				<-appended
				if when == "before_shutdown" {
					allowAppend()
					<-emitted
				}
				closed, waited := make(chan error, 1), make(chan error, 1)
				go func() { closed <- c.Close() }()
				go func() { waited <- c.Wait() }()
				<-l.closed
				allowAppend()
				<-emitted
				allowDriver()
				if err, waitErr := <-closed, <-waited; !errors.Is(err, errStorage) || !errors.Is(err, syncErr) || waitErr != err || c.Close() != err {
					t.Fatalf("shutdown after confirmation failure: Close=%v, Wait=%v", err, waitErr)
				}
				if rows := readTree(t, log, started.TreeID); !slices.Equal(eventKinds(rows), []string{runStarted, taskState, driverOutput}) {
					t.Fatalf("stopped tree gained a terminal event: %+v", rows)
				}
			})
		})
	}
}

func TestCollectShutdownUsesCompletionTimes(t *testing.T) {
	deadline := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	before, after := deadline.Add(-time.Millisecond), deadline.Add(time.Millisecond)
	broken := errors.New("Engine close failed")
	cutoff := make(chan struct{})
	close(cutoff)
	for _, test := range []struct {
		name     string
		reported []shutdownResult
		wantErr  error
		timedOut bool
	}{
		{"early_error_and_pending_job", []shutdownResult{{err: broken, doneAt: before}}, broken, true},
		{"both_late", []shutdownResult{{doneAt: after}, {doneAt: after}}, nil, true},
		{"both_early", []shutdownResult{{doneAt: before}, {doneAt: before}}, nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			for iteration := range 64 {
				results := make(chan shutdownResult, len(test.reported))
				for _, result := range test.reported {
					results <- result
				}
				err := collectShutdown(deadline, 2, results, cutoff)
				if errors.Is(err, context.DeadlineExceeded) != test.timedOut ||
					(test.wantErr != nil && !errors.Is(err, test.wantErr)) ||
					(!test.timedOut && test.wantErr == nil && err != nil) {
					t.Fatalf("iteration %d: shutdown = %v, want error %v and timeout=%t", iteration, err, test.wantErr, test.timedOut)
				}
			}
		})
	}
}

func TestShutdownKeepsEngineErrorWhenAnotherEngineTimesOut(t *testing.T) {
	config, dirA, dirB := t.TempDir(), t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		broken := errors.New("Engine A close failed")
		finishedB := make(chan struct{})
		c := startTestCore(t, config, newTestListener(), session.NewMemoryTreeLog(), func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			e := &testEngine{dir: dir, store: session.NewMemory()}
			if filepath.Base(dir) == filepath.Base(dirA) {
				e.close = func(deadline time.Time) error {
					time.Sleep(time.Until(deadline) - time.Millisecond)
					return errors.Join(e.store.Close(), broken)
				}
			} else {
				e.close = func(deadline time.Time) error {
					time.Sleep(time.Until(deadline) + time.Millisecond)
					defer close(finishedB)
					return e.store.Close()
				}
			}
			return e, nil
		})
		for _, dir := range []string{dirA, dirB} {
			if _, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "open Engine"}); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		deadline := time.Now().Add(closeGrace)
		err := c.Close()
		if !errors.Is(err, broken) || !errors.Is(err, context.DeadlineExceeded) || c.Wait() != err || time.Now() != deadline {
			t.Errorf("shutdown at %v (deadline %v): Close=%v, Wait=%v", time.Now(), deadline, err, c.Wait())
		}
		time.Sleep(time.Millisecond)
		<-finishedB
	})
}

func TestShutdownTimesOutBeforeLateSuccessfulTerminalWrite(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		log, l := session.NewMemoryTreeLog(), newTestListener()
		hook := logHook{TreeLog: log, append: func(ctx context.Context, id string, seq int64, kind string, raw json.RawMessage) (session.TreeEvent, error) {
			if kind == runFinished {
				deadline, _ := ctx.Deadline()
				time.Sleep(time.Until(deadline) + time.Millisecond)
				ctx = context.WithoutCancel(ctx)
			}
			return log.AppendEvent(ctx, id, seq, kind, raw)
		}}
		calls := make(chan driverCall, 1)
		c := startTestCore(t, config, l, hook, func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			return &testEngine{dir: dir, store: session.NewMemory(), run: controlledRunner(calls)}, nil
		})
		start, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "slow terminal write"})
		if err != nil {
			t.Fatal(err)
		}
		call := <-calls
		deadline := time.Now().Add(closeGrace)
		closed := make(chan error, 1)
		go func() { closed <- c.Close() }()
		<-l.closed
		call.finish <- nil
		if err := <-closed; !errors.Is(err, context.DeadlineExceeded) || c.Wait() != err || time.Now() != deadline {
			t.Errorf("shutdown at %v (deadline %v): Close=%v, Wait=%v", time.Now(), deadline, err, c.Wait())
		}
		if rows := readTree(t, log, start.TreeID); !slices.Equal(eventKinds(rows), []string{runStarted, taskState, taskCancel}) {
			t.Errorf("terminal write finished at the cutoff: %+v", rows)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		rows := readTree(t, log, start.TreeID)
		var terminal finishRecord
		if !slices.Equal(eventKinds(rows), []string{runStarted, taskState, taskCancel, runFinished}) || json.Unmarshal(rows[3].Payload, &terminal) != nil ||
			terminal != (finishRecord{RunID: start.RunID, State: cancelled}) {
			t.Fatalf("writer did not commit the terminal row after the cutoff: %+v", rows)
		}
	})
}

func TestShutdownReportsLateEngineCloseFailure(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	synctest.Test(t, func(t *testing.T) {
		broken := errors.New("late Engine CloseBy failed")
		entered, release := make(chan struct{}), make(chan struct{})
		l := newTestListener()
		c := startTestCore(t, config, l, session.NewMemoryTreeLog(), func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			close(entered)
			<-release
			e := &testEngine{dir: dir, store: session.NewMemory()}
			e.close = func(time.Time) error { return errors.Join(e.store.Close(), broken) }
			return e, nil
		})
		started := make(chan error, 1)
		go func() {
			_, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "late Engine"})
			started <- err
		}()
		<-entered
		closed, waited := make(chan error, 1), make(chan error, 1)
		go func() { waited <- c.Wait() }()
		go func() { closed <- c.Close() }()
		<-l.closed
		time.Sleep(time.Millisecond)
		close(release)
		requireCode(t, <-started, errClosing)
		if err, waitErr := <-closed, <-waited; !errors.Is(err, broken) || waitErr != err || c.Close() != err {
			t.Fatalf("shutdown late Engine error: Close=%v, Wait=%v", err, waitErr)
		}
	})
}
