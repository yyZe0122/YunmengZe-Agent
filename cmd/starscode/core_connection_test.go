package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
)

func rejectPersistentCoreCalls(t *testing.T) coreConnector {
	t.Helper()
	reject := func(operation string) error {
		err := fmt.Errorf("unexpected persistent Core %s", operation)
		t.Error(err)
		return err
	}
	return coreConnector{
		resolve: func(string) (endpoint.Endpoint, error) {
			return endpoint.Endpoint{}, reject("resolve")
		},
		dialOrLaunch: func(context.Context, endpoint.Endpoint, func(context.Context) error) (net.Conn, error) {
			return nil, reject("initial dial")
		},
		dial: func(context.Context, endpoint.Endpoint) (net.Conn, error) {
			return nil, reject("redial")
		},
		launch: func(context.Context, string) error { return reject("launch") },
	}
}

func closeTestCoreConnection(t *testing.T, connection *coreConnection) {
	t.Helper()
	var err error
	connection.close(&err)
	if err != nil {
		t.Error(err)
	}
}

func TestCoreConnectionFirstDialChecksConfigOnlyWhenLaunching(t *testing.T) {
	t.Run("existing Core", func(t *testing.T) {
		home := t.TempDir()
		persistent := startPersistentRunTestCore(t, home)
		ctx := fixtureTurnContext(t)
		var launches atomic.Int32
		connector := defaultCoreConnector()
		connector.launch = func(context.Context, string) error {
			launches.Add(1)
			return errors.New("unexpected launch with an existing Core")
		}
		connection, err := connector.open(ctx, home, false)
		if err != nil {
			t.Fatal(err)
		}
		defer closeTestCoreConnection(t, connection)
		client, err := openTurnIPC(ctx, connection.conn)
		if err != nil {
			t.Fatal(err)
		}
		defer client.close()
		if id := client.wire.Negotiated().InstanceID; id != persistent.InstanceID() || launches.Load() != 0 {
			t.Fatalf("connected Core = %s, want %s, launch count = %d", id, persistent.InstanceID(), launches.Load())
		}
	})

	t.Run("missing configuration in an existing directory", func(t *testing.T) {
		home := t.TempDir()
		ep, err := endpoint.Resolve(home)
		if err != nil {
			t.Fatal(err)
		}
		var launchChecks, executableLookups atomic.Int32
		connector := defaultCoreConnector()
		connector.launch = func(ctx context.Context, dir string) error {
			launchChecks.Add(1)
			if dir != ep.ConfigDir() {
				t.Errorf("launch config directory = %q, want %q", dir, ep.ConfigDir())
			}
			_, err := launchCore(ctx, dir, func() (string, error) {
				executableLookups.Add(1)
				return "", errors.New("unexpected executable lookup without config")
			})
			return err
		}
		connection, err := connector.open(fixtureTurnContext(t), home, false)
		if connection != nil {
			closeTestCoreConnection(t, connection)
		}
		if connection != nil || err == nil || !strings.Contains(err.Error(), coreConfigHint) ||
			launchChecks.Load() != 1 || executableLookups.Load() != 0 {
			t.Fatalf("open Core = %v, %v, launch checks = %d, executable lookups = %d", connection, err, launchChecks.Load(), executableLookups.Load())
		}
		if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
			t.Fatalf("first dial wrote configuration: %v, %v", entries, err)
		}
	})
}

func TestEphemeralCoreConnectionsStayIsolatedWithPersistentCore(t *testing.T) {
	home, workspace := configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		startGatedProviderTurn(w)
		<-r.Context().Done()
	})
	persistent := startPersistentRunTestCore(t, home)
	ctx := fixtureTurnContext(t)
	connector := defaultCoreConnector()
	resolve, dialFirst, redial := connector.resolve, connector.dialOrLaunch, connector.dial
	var resolves, firstDials, redials, launches atomic.Int32
	connector.resolve = func(dir string) (endpoint.Endpoint, error) {
		resolves.Add(1)
		return resolve(dir)
	}
	connector.dialOrLaunch = func(ctx context.Context, ep endpoint.Endpoint, start func(context.Context) error) (net.Conn, error) {
		firstDials.Add(1)
		return dialFirst(ctx, ep, start)
	}
	connector.dial = func(ctx context.Context, ep endpoint.Endpoint) (net.Conn, error) {
		redials.Add(1)
		return redial(ctx, ep)
	}
	connector.launch = func(context.Context, string) error {
		launches.Add(1)
		return errors.New("ephemeral Core attempted to launch a persistent Core")
	}

	open := func() (*coreConnection, *turnIPC, localipc.RunParams) {
		t.Helper()
		connection, err := connector.open(ctx, home, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { closeTestCoreConnection(t, connection) })
		if connection.conn.LocalAddr().Network() != "pipe" {
			t.Fatalf("ephemeral transport = %v, want net.Pipe", connection.conn.LocalAddr())
		}
		client, err := openTurnIPC(ctx, connection.conn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.close)
		target, err := startTurn(client, connection, workspace, agentRunOptions{objective: "isolated"}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return connection, client, target
	}
	first, firstClient, firstTarget := open()
	second, secondClient, secondTarget := open()
	firstID, secondID := firstClient.wire.Negotiated().InstanceID, secondClient.wire.Negotiated().InstanceID
	if firstID == secondID || firstID == persistent.InstanceID() || secondID == persistent.InstanceID() || firstTarget.TreeID == secondTarget.TreeID {
		t.Fatalf("Core generations = %s, %s, %s, tree IDs = %s, %s", firstID, secondID, persistent.InstanceID(), firstTarget.TreeID, secondTarget.TreeID)
	}
	if conn, err := first.redial(ctx); conn != nil || err == nil || !strings.Contains(err.Error(), "cannot be reconnected") {
		t.Fatalf("ephemeral redial = %v, %v", conn, err)
	}
	if conn, err := second.redial(ctx); conn != nil || err == nil || !strings.Contains(err.Error(), "cannot be reconnected") {
		t.Fatalf("second ephemeral redial = %v, %v", conn, err)
	}
	_, err := queryTurnIPC[localipc.StatusResult](firstClient, "status", secondTarget)
	assertTurnCode(t, err, "not_found")
	_, err = queryTurnIPC[localipc.StatusResult](secondClient, "status", firstTarget)
	assertTurnCode(t, err, "not_found")
	if state, err := queryTurnIPC[localipc.StatusResult](firstClient, "status", firstTarget); err != nil || state.State != "running" {
		t.Fatalf("first ephemeral turn = %+v, %v", state, err)
	}
	closeTestCoreConnection(t, first)
	if _, err := queryTurnIPC[localipc.StatusResult](firstClient, "status", firstTarget); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("closed ephemeral connection still usable: %v", err)
	}
	if state, err := queryTurnIPC[localipc.StatusResult](secondClient, "status", secondTarget); err != nil || state.State != "running" {
		t.Fatalf("second ephemeral turn after closing the first = %+v, %v", state, err)
	}
	for _, target := range []localipc.RunParams{firstTarget, secondTarget} {
		if _, err := persistent.Status(target); err == nil || err.Error() != "not_found" {
			t.Fatalf("persistent Core saw ephemeral target %+v: %v", target, err)
		}
	}
	if resolves.Load() != 0 || firstDials.Load() != 0 || redials.Load() != 0 || launches.Load() != 0 {
		t.Fatalf("ephemeral endpoint calls: resolve=%d initial=%d redial=%d launch=%d", resolves.Load(), firstDials.Load(), redials.Load(), launches.Load())
	}
	closeTestCoreConnection(t, second)
	assertEphemeralFiles(t, home, workspace)
}

type failCoreHello struct {
	net.Conn
	err error
}

func (c failCoreHello) Write([]byte) (int, error) { return 0, c.err }

type failCoreTransportClose struct {
	net.Conn
	err   error
	calls *atomic.Int32
}

func (c failCoreTransportClose) Close() error {
	c.calls.Add(1)
	_ = c.Conn.Close()
	return c.err
}

func TestPersistentCoreConnectionReturnsTransportCloseError(t *testing.T) {
	server := newFixtureTurnServer(t, fixtureInstance, fixtureTurnHost{
		status: func(localipc.RunParams) (localipc.StatusResult, error) {
			return localipc.StatusResult{State: "completed"}, nil
		},
	})
	want := errors.New("transport close failed")
	var calls atomic.Int32
	open := fixturePipeCoreOpen(t, func() net.Conn {
		return failCoreTransportClose{connectFixtureTurnServer(t, server, false), want, &calls}
	})
	err := runTurnCommand(fixtureTurnContext(t), "attach", []string{fixtureTree, fixtureRun}, io.Discard, io.Discard, open)
	if err != want || calls.Load() != 1 {
		t.Fatalf("attach error = %v, close calls = %d, want %v with one close", err, calls.Load(), want)
	}
}

func TestEphemeralCoreCleanupPreservesFirstError(t *testing.T) {
	handshakeErr := errors.New("handshake write failed")
	outputErr := errors.New("stdout write failed")
	cleanupErr := errors.New("Core shutdown failed")
	for _, test := range []struct {
		name         string
		want         error
		businessCode string
	}{
		{name: "handshake", want: handshakeErr},
		{name: "context cancellation", want: context.Canceled},
		{name: "business", businessCode: "config_error"},
		{name: "output", want: outputErr},
		{name: "successful command", want: cleanupErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			home, workspace := configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
				writeRunTestStream(w, `{"content":"done"}`, "stop")
			})
			ctx, cancel := context.WithCancel(fixtureTurnContext(t))
			defer cancel()
			args := []string{"--ephemeral", "--json"}
			if test.businessCode != "" {
				args = append(args, "--driver", "codex")
			}
			args = append(args, "objective")
			var out io.Writer = io.Discard
			if test.want == outputErr {
				out = &failingRunWriter{err: outputErr}
			}
			cleanups := 0
			open := func(ctx context.Context, dir string, ephemeral bool) (*coreConnection, error) {
				connection, err := openCoreConnection(ctx, dir, ephemeral)
				if err != nil {
					return nil, err
				}
				if test.want == handshakeErr {
					connection.conn = failCoreHello{connection.conn, handshakeErr}
				}
				shutdown := connection.stopEphemeral
				connection.stopEphemeral = func() error {
					if err := shutdown(); err != nil {
						t.Error(err)
					}
					cleanups++
					return cleanupErr
				}
				if test.want == context.Canceled {
					cancel()
				}
				return connection, nil
			}
			err := runTurnCommand(ctx, "run", args, out, io.Discard, open)
			if test.businessCode != "" {
				assertTurnCode(t, err, test.businessCode)
				if errors.Is(err, cleanupErr) {
					t.Fatalf("cleanup error changed the business error: %v", err)
				}
			} else if err != test.want {
				t.Fatalf("command error = %v, want %v", err, test.want)
			}
			if cleanups != 1 {
				t.Fatalf("completed temporary Core shutdowns = %d, want 1", cleanups)
			}
			assertEphemeralFiles(t, home, workspace)
		})
	}
}
