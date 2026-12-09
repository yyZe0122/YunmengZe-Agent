package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
)

const (
	fixtureTree     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fixtureRun      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	fixtureOtherRun = "cccccccccccccccccccccccccccccccc"
	fixtureChild    = "dddddddddddddddddddddddddddddddd"
	fixtureInstance = "11111111111111111111111111111111"
	fixtureNextCore = "22222222222222222222222222222222"
)

type fixtureTurnHost struct {
	localipc.Host
	start       func(localipc.StartTurnParams) (localipc.StartTurnResult, error)
	cancel      func(localipc.RunParams) error
	latest      func(localipc.LatestRootParams) (localipc.LatestRootResult, error)
	status      func(localipc.RunParams) (localipc.StatusResult, error)
	rules       func(localipc.TurnRulesParams) (localipc.TurnRulesResult, error)
	interaction func(localipc.InteractionParams) (localipc.InteractionResult, error)
}

func (h fixtureTurnHost) StartTurn(p localipc.StartTurnParams) (localipc.StartTurnResult, error) {
	return h.start(p)
}

func (h fixtureTurnHost) CancelRun(p localipc.RunParams) error { return h.cancel(p) }

func (h fixtureTurnHost) LatestRootID(_ context.Context, p localipc.LatestRootParams) (localipc.LatestRootResult, error) {
	return h.latest(p)
}

func (h fixtureTurnHost) Status(p localipc.RunParams) (localipc.StatusResult, error) {
	return h.status(p)
}

func (h fixtureTurnHost) TurnRules(p localipc.TurnRulesParams) (localipc.TurnRulesResult, error) {
	return h.rules(p)
}

func (h fixtureTurnHost) GetInteraction(p localipc.InteractionParams) (localipc.InteractionResult, error) {
	return h.interaction(p)
}

func newFixtureTurnServer(t *testing.T, instance string, host fixtureTurnHost, caps ...string) *localipc.Server {
	t.Helper()
	if len(caps) == 0 {
		caps = []string{"tree", localipc.TurnSelection, localipc.TurnRules, localipc.HumanInteractions, localipc.LatestRoot}
	}
	server, err := localipc.NewServer(instance, caps, host)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func connectFixtureTurnServer(t *testing.T, server *localipc.Server, dropReply bool) net.Conn {
	t.Helper()
	host, client := net.Pipe()
	var wire net.Conn = host
	if dropReply {
		wire = &lostTurnReply{Conn: host}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(wire)
	}()
	t.Cleanup(func() {
		_ = client.Close()
		<-done
	})
	return client
}

type lostTurnReply struct {
	net.Conn
	writes int
}

func (c *lostTurnReply) Write(p []byte) (int, error) {
	c.writes++
	if c.writes == 2 { // The handshake succeeds, but the first command receipt is lost.
		_ = c.Conn.Close()
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(p)
}

type recordTurnRequests struct {
	net.Conn
	requests *[]localipc.Request
}

func (c recordTurnRequests) Write(p []byte) (int, error) {
	if f, err := localipc.ReadFrame(bytes.NewReader(p)); err == nil {
		if request, ok := f.(localipc.Request); ok {
			*c.requests = append(*c.requests, request)
		}
	}
	return c.Conn.Write(p)
}

func fixtureTurnOpen(t *testing.T, server *localipc.Server) coreOpen {
	t.Helper()
	return fixturePipeCoreOpen(t, func() net.Conn { return connectFixtureTurnServer(t, server, false) })
}

func fixturePipeCoreOpen(t *testing.T, pipe func() net.Conn) coreOpen {
	t.Helper()
	ep, err := endpoint.Resolve(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	connector := rejectPersistentCoreCalls(t)
	connector.resolve = func(string) (endpoint.Endpoint, error) { return ep, nil }
	connector.dialOrLaunch = func(context.Context, endpoint.Endpoint, func(context.Context) error) (net.Conn, error) {
		return pipe(), nil
	}
	return connector.open
}

func runReceipt(t *testing.T, diagnostics string) localipc.RunParams {
	t.Helper()
	line, _, _ := strings.Cut(diagnostics, "\n")
	fields := strings.Fields(line)
	if len(fields) != 2 {
		t.Fatalf("missing turn receipt: %q", diagnostics)
	}
	tree := strings.TrimPrefix(fields[0], "tree_id=")
	run := strings.TrimPrefix(fields[1], "run_id=")
	if tree == fields[0] || run == fields[1] || !validTurnID(tree) || !validTurnID(run) {
		t.Fatalf("invalid turn receipt: %q", line)
	}
	return localipc.RunParams{TreeID: tree, RunID: run}
}

func TestTurnTargetValidationPrecedesCoreConnection(t *testing.T) {
	for _, args := range [][]string{
		{"attach", fixtureTree}, {"attach", "--json", fixtureTree, "legacy"}, {"attach", fixtureTree, fixtureRun, "extra"},
		{"cancel", "--json", fixtureTree, fixtureRun}, {"cancel", fixtureTree, strings.ToUpper(fixtureRun)},
	} {
		if err := runTurnCommand(t.Context(), args[0], args[1:], io.Discard, io.Discard, rejectPersistentCoreCalls(t).open); err == nil {
			t.Errorf("invalid target accepted: %v", args)
		}
	}
}

func TestCLIHandshakeFreezesIPC16(t *testing.T) {
	wantCaps := []string{"human_interactions", "latest_root", "tree", "turn_rules", "turn_selection"}
	type handshakeCase struct {
		name      string
		coreMinor uint32
		missing   string
	}
	cases := []handshakeCase{
		{name: "Core 1.6", coreMinor: 6},
		{name: "Core 1.7", coreMinor: 7},
		{name: "minor too low", coreMinor: 5},
	}
	for _, capability := range wantCaps {
		cases = append(cases, handshakeCase{name: "missing " + capability, coreMinor: 6, missing: capability})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := fixtureTurnContext(t)
			conn, peer := net.Pipe()
			t.Cleanup(func() {
				_ = conn.Close()
				_ = peer.Close()
			})
			deadline, _ := ctx.Deadline()
			if err := peer.SetDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			open := func(context.Context, string, bool) (*coreConnection, error) {
				return &coreConnection{conn: newCoreTransport(conn)}, nil
			}
			var out bytes.Buffer
			done := make(chan error, 1)
			go func() {
				done <- runTurnCommand(ctx, "cancel", []string{fixtureTree, fixtureRun}, &out, io.Discard, open)
			}()
			frame, err := localipc.ReadFrame(peer)
			wantHello := localipc.Hello{Major: 1, Minor: 6, Capabilities: wantCaps}
			if err != nil || !reflect.DeepEqual(frame, wantHello) {
				t.Fatalf("CLI hello = %+v, %v, want %+v", frame, err, wantHello)
			}
			hello := frame.(localipc.Hello)
			supported := slices.DeleteFunc(slices.Clone(wantCaps), func(cap string) bool { return cap == tc.missing })
			if tc.coreMinor == 7 {
				supported = append(supported, "root_view")
			}
			ack := localipc.HelloAck{Major: 1, Minor: min(hello.Minor, tc.coreMinor), InstanceID: fixtureInstance,
				Capabilities: slices.DeleteFunc(supported, func(cap string) bool { return !slices.Contains(hello.Capabilities, cap) })}
			if err := localipc.WriteFrame(peer, ack); err != nil {
				t.Fatal(err)
			}
			frame, err = localipc.ReadFrame(peer)
			if tc.coreMinor < 6 || tc.missing != "" {
				if !errors.Is(err, io.EOF) || frame != nil {
					t.Fatalf("after rejected handshake got frame %+v, %v", frame, err)
				}
				assertTurnCode(t, waitForTurnExit(t, done), "unsupported_command")
				if out.Len() != 0 {
					t.Fatalf("rejected command printed %q", out.String())
				}
				return
			}
			request, ok := frame.(localipc.Request)
			if err != nil || !ok || request.Method != "cancel_run" ||
				request.Params != (localipc.RunParams{TreeID: fixtureTree, RunID: fixtureRun}) {
				t.Fatalf("first business frame = %+v, %v", frame, err)
			}
			if err := localipc.WriteFrame(peer, localipc.Result{RequestID: request.RequestID, Value: localipc.Empty{}}); err != nil {
				t.Fatal(err)
			}
			want := "cancel request accepted for tree_id=" + fixtureTree + " run_id=" + fixtureRun + "\n"
			if err := waitForTurnExit(t, done); err != nil || out.String() != want {
				t.Fatalf("cancel = %v, stdout = %q", err, out.String())
			}
		})
	}
}

func TestCLIContinueUsesLatestRootWithoutSelectionOverrides(t *testing.T) {
	for _, test := range []struct {
		name  string
		root  localipc.LatestRootResult
		err   localipc.CommandError
		noCap bool
	}{
		{name: "empty match starts fresh"},
		{name: "partial selects the healthy root", root: localipc.LatestRootResult{RootID: fixtureTree, Partial: true}},
		{name: "storage error stays visible", err: "storage_error"},
		{name: "unsupported stays visible", err: "unsupported_command", noCap: true},
		{name: "busy tree stays visible", root: localipc.LatestRootResult{RootID: fixtureTree}, err: "run_busy"},
		{name: "unresolved saved turn stays visible", root: localipc.LatestRootResult{RootID: fixtureTree}, err: "run_unresolved"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cwd, err := os.Getwd()
			if err != nil || !filepath.IsAbs(cwd) {
				t.Fatalf("workspace = %q, %v", cwd, err)
			}
			var starts atomic.Int32
			host := fixtureTurnHost{
				latest: func(p localipc.LatestRootParams) (localipc.LatestRootResult, error) {
					if p.Workspace != cwd {
						t.Errorf("latest_root workspace = %q, want %q", p.Workspace, cwd)
					}
					if test.err == "storage_error" {
						return test.root, test.err
					}
					return test.root, nil
				},
				start: func(p localipc.StartTurnParams) (localipc.StartTurnResult, error) {
					starts.Add(1)
					var wantRoot *string
					if test.root.RootID != "" {
						wantRoot = &test.root.RootID
					}
					want := localipc.StartTurnParams{Workspace: cwd, Input: "objective", SessionID: wantRoot}
					if !reflect.DeepEqual(p, want) {
						t.Errorf("start_turn params = %+v, want %+v", p, want)
					}
					if test.err != "" {
						return localipc.StartTurnResult{}, test.err
					}
					return localipc.StartTurnResult{TreeID: fixtureTree, RunID: fixtureRun}, nil
				},
				rules: fixtureRules(t, 1),
			}
			var caps []string
			if test.noCap {
				caps = []string{"tree", localipc.TurnSelection, localipc.TurnRules, localipc.HumanInteractions}
			}
			server := newFixtureTurnServer(t, fixtureInstance, host, caps...)
			if test.err == "" {
				seedFinishedTurn(t, server)
			}
			var out, diagnostics bytes.Buffer
			err = runTurnCommand(t.Context(), "run", []string{"--continue", "objective"}, &out, &diagnostics, fixtureTurnOpen(t, server))
			if test.err != "" {
				assertTurnCode(t, err, string(test.err))
				if (test.noCap || test.err == "storage_error") && starts.Load() != 0 {
					t.Fatal("start_turn ran after latest_root failed")
				}
			} else if err != nil || starts.Load() != 1 || out.String() != "root text\n" {
				t.Fatalf("run --continue = %v, starts %d, stdout %q", err, starts.Load(), out.String())
			}
			if warned := strings.Contains(diagnostics.String(), "damaged trees could not be ruled out"); warned != test.root.Partial {
				t.Fatalf("diagnostics = %q, partial = %t", diagnostics.String(), test.root.Partial)
			}
		})
	}
}

func TestCLIWriteReceiptRecoveryStaysInTheSameGeneration(t *testing.T) {
	for _, command := range []string{"run", "cancel"} {
		for _, scenario := range []string{"same generation", "changed generation", "missing Core"} {
			t.Run(command+"/"+scenario, func(t *testing.T) {
				ctx := fixtureTurnContext(t)
				home := t.TempDir()
				t.Setenv("STARSCODE_HOME", home)
				ep, err := endpoint.Resolve(home)
				if err != nil {
					t.Fatal(err)
				}
				var executions atomic.Int32
				host := fixtureTurnHost{
					start: func(localipc.StartTurnParams) (localipc.StartTurnResult, error) {
						executions.Add(1)
						return localipc.StartTurnResult{TreeID: fixtureTree, RunID: fixtureRun}, nil
					},
					cancel: func(localipc.RunParams) error { executions.Add(1); return nil },
					rules:  fixtureRules(t, 1),
				}
				first := newFixtureTurnServer(t, fixtureInstance, host)
				seedFinishedTurn(t, first)
				stopFirst := serveReceiptFixture(t, ctx, ep, first, true)
				var resolves, firstDials, redials int
				var launches atomic.Int32
				var requests []localipc.Request
				connector := defaultCoreConnector()
				resolve, dialFirst, dialAgain := connector.resolve, connector.dialOrLaunch, connector.dial
				connector.resolve = func(dir string) (endpoint.Endpoint, error) {
					resolves++
					return resolve(dir)
				}
				connector.launch = func(context.Context, string) error {
					launches.Add(1)
					return errors.New("receipt recovery attempted to launch Core")
				}
				connector.dialOrLaunch = func(ctx context.Context, ep endpoint.Endpoint, launch func(context.Context) error) (net.Conn, error) {
					firstDials++
					conn, err := dialFirst(ctx, ep, launch)
					if err != nil {
						return nil, err
					}
					return recordTurnRequests{conn, &requests}, nil
				}
				connector.dial = func(ctx context.Context, resolved endpoint.Endpoint) (net.Conn, error) {
					redials++
					if resolved.Key() != ep.Key() {
						t.Fatalf("redial used endpoint %s, want %s", resolved.Key(), ep.Key())
					}
					if scenario != "same generation" {
						stopFirst()
						if scenario == "changed generation" {
							replacement := newFixtureTurnServer(t, fixtureNextCore, host)
							serveReceiptFixture(t, ctx, ep, replacement, false)
						}
					}
					conn, err := dialAgain(ctx, resolved)
					if err != nil {
						return nil, err
					}
					return recordTurnRequests{conn, &requests}, nil
				}
				args := []string{"--mode", "plan", "--model", "test/model", "--driver", "native", "objective"}
				method := "start_turn"
				if command == "cancel" {
					args, method = []string{fixtureTree, fixtureRun}, "cancel_run"
				}
				var output, diagnostics bytes.Buffer
				err = runTurnCommand(ctx, command, args, &output, &diagnostics, connector.open)
				if resolves != 1 || firstDials != 1 || redials != 1 || launches.Load() != 0 || executions.Load() != 1 {
					t.Fatalf("resolve=%d initial=%d redial=%d launch=%d executions=%d, error=%v", resolves, firstDials, redials, launches.Load(), executions.Load(), err)
				}
				if scenario == "same generation" {
					writes := 0
					for _, request := range requests {
						if request.Method == method {
							writes++
						}
					}
					if err != nil || writes != 2 || !reflect.DeepEqual(requests[0], requests[1]) {
						t.Fatalf("same-generation requests = %+v, error = %v", requests, err)
					}
				} else {
					assertTurnCode(t, err, "run_unresolved")
					reason := "instance changed"
					if scenario == "missing Core" {
						reason = endpoint.ErrNotRunning.Error()
					}
					if len(requests) != 1 || !strings.Contains(err.Error(), reason) {
						t.Fatalf("requests = %+v, error = %v, want unknown result with %q", requests, err, reason)
					}
				}
				if requests[0].Method != method || !validTurnID(requests[0].RequestID) {
					t.Fatalf("requests = %+v", requests)
				}
				if command == "run" {
					p := requests[0].Params.(localipc.StartTurnParams)
					if p.Driver == nil || *p.Driver != "native" || p.Mode == nil || *p.Mode != "plan" || p.Model == nil || *p.Model != "test/model" {
						t.Errorf("explicit selection omitted from request: %+v", p)
					}
					if scenario == "same generation" {
						if output.String() != "root text\n" || runReceipt(t, diagnostics.String()) != (localipc.RunParams{TreeID: fixtureTree, RunID: fixtureRun}) {
							t.Fatalf("recovered run stdout = %q, stderr = %q", output.String(), diagnostics.String())
						}
						if err := runTurnCommand(ctx, "cancel", []string{fixtureTree, fixtureRun}, io.Discard, io.Discard, connector.open); err != nil {
							t.Fatal(err)
						}
						cancel := requests[len(requests)-1]
						if cancel.Method != "cancel_run" || cancel.RequestID == requests[0].RequestID || executions.Load() != 2 {
							t.Fatalf("independent cancel request reused the start receipt: %+v", requests)
						}
					}
				}
			})
		}
	}
}

func serveReceiptFixture(t *testing.T, ctx context.Context, ep endpoint.Endpoint, server *localipc.Server, dropFirst bool) func() {
	t.Helper()
	listener, err := endpoint.Listen(ctx, ep)
	if err != nil {
		t.Fatal(err)
	}
	life, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				if life.Err() == nil {
					t.Error(err)
				}
				return
			}
			stop := context.AfterFunc(life, func() { _ = conn.Close() })
			var wire net.Conn = conn
			if dropFirst {
				wire = &lostTurnReply{Conn: conn}
				dropFirst = false
			}
			_ = server.Serve(wire)
			stop()
		}
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
		<-done
	})
	t.Cleanup(stop)
	return stop
}

func assertTurnCode(t *testing.T, err error, want string) {
	t.Helper()
	var problem localipc.Error
	if !errors.As(err, &problem) || problem.Code != want {
		t.Fatalf("IPC error = %v, want %s", err, want)
	}
}
