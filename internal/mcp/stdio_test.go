package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/platform/proctree"
)

func TestStdioHandshakeCancellation(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		name, want := "cancel", context.Canceled
		if deadline {
			name, want = "deadline", context.DeadlineExceeded
		}
		t.Run(name, func(t *testing.T) {
			var ctx context.Context
			var cancel context.CancelFunc
			if deadline {
				ctx, cancel = context.WithTimeout(t.Context(), time.Second)
			} else {
				ctx, cancel = context.WithCancel(t.Context())
			}
			defer cancel()
			ready := filepath.Join(t.TempDir(), "listener")
			done := make(chan error, 1)
			start := time.Now()
			go func() {
				client, err := Start(ctx, stdioHelperConfig("stall-init", ready))
				if client != nil {
					_ = client.Close()
				}
				done <- err
			}()
			addr := awaitStdioChild(t, ready)
			if !deadline {
				start = time.Now()
				cancel()
			}
			select {
			case err := <-done:
				if !errors.Is(err, want) {
					t.Fatalf("Start error=%v, want %v", err, want)
				}
			case <-time.After(3500 * time.Millisecond):
				t.Fatal("canceled handshake did not return")
			}
			if time.Since(start) > 3500*time.Millisecond {
				t.Fatalf("canceled handshake took %s", time.Since(start))
			}
			assertStdioChildStopped(t, addr)
		})
	}
}

func TestStdioHandshakeRPCErrorClosesDescendant(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "listener")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := Start(ctx, stdioHelperConfig("reject-init", ready))
	if client != nil {
		_ = client.Close()
		t.Fatal("Start returned a client after the initialize error")
	}
	if err == nil || !strings.Contains(err.Error(), "initialize rejected") {
		t.Fatalf("Start error = %v", err)
	}
	assertStdioChildStopped(t, awaitStdioChild(t, ready))
}

func TestStdioConcurrentCancellationAndClose(t *testing.T) {
	const connections = 4
	type pendingCall struct {
		client *Client
		cancel context.CancelFunc
		result <-chan error
		addr   string
	}
	calls := make([]pendingCall, 0, connections)
	for range connections {
		ready := filepath.Join(t.TempDir(), "listener")
		client := startStdioHelper(t, "stall-call", ready)
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		result := make(chan error, 1)
		go func() {
			_, err := client.CallTool(ctx, "stall", nil)
			result <- err
		}()
		calls = append(calls, pendingCall{client, cancel, result, awaitStdioChild(t, ready)})
	}

	start := time.Now()
	deadline := start.Add(2 * time.Second)
	closeCtx, cancelClose := context.WithDeadline(t.Context(), deadline)
	defer cancelClose()
	closeCtx = proctree.WithTeardownDeadline(closeCtx, deadline)
	closed := make(chan error, 3*connections)
	for _, call := range calls {
		call.cancel()
		go func() { closed <- call.client.CloseContext(closeCtx) }()
		go func() { closed <- call.client.Close() }()
		go func() { closed <- call.client.Close() }()
	}
	watchdog := time.NewTimer(2500 * time.Millisecond)
	defer watchdog.Stop()
	for range cap(closed) {
		select {
		case err := <-closed:
			if err != nil {
				t.Errorf("concurrent close: %v", err)
			}
		case <-watchdog.C:
			t.Fatal("concurrent closes exceeded the shared budget")
		}
	}
	for _, call := range calls {
		select {
		case err := <-call.result:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("blocked CallTool error=%v", err)
			}
		case <-watchdog.C:
			t.Fatal("canceled call stayed blocked")
		}
		select {
		case <-call.client.process.Done():
		default:
			t.Error("Close returned before Wait finished")
		}
		assertStdioChildStopped(t, call.addr)
	}
	elapsed := time.Since(start)
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("closing %d connections took %s", connections, elapsed)
	}
	t.Logf("closed %d active connections in %s", connections, elapsed.Round(time.Millisecond))
}

func TestCloseContextDeadlineKeepsOneCleanupRunning(t *testing.T) {
	var closing closeState
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	cleanupErr := errors.New("cleanup result")
	started := make(chan struct{})
	cleanup := func(context.Context) error {
		close(started)
		<-release
		return cleanupErr
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if err := closing.run(ctx, "test", cleanup); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "teardown incomplete") {
		t.Fatalf("early close = %v", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("cleanup did not start")
	}
	select {
	case <-closing.done:
		t.Fatal("cleanup was reported finished while still blocked")
	default:
	}
	ctx = proctree.WithTeardownDeadline(t.Context(), time.Now().Add(25*time.Millisecond))
	if err := closing.run(ctx, "test", cleanup); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("close with a shorter shared deadline = %v", err)
	}
	finish()
	for range 2 {
		if err := closing.run(t.Context(), "test", cleanup); !errors.Is(err, cleanupErr) {
			t.Fatalf("close result = %v", err)
		}
	}
}

func TestCloseContextTightensRunningCleanup(t *testing.T) {
	for _, mode := range []string{"carried", "context", "expired"} {
		t.Run(mode, func(t *testing.T) {
			var closing closeState
			started := make(chan struct{})
			first := make(chan error, 1)
			cleanup := func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				return context.Cause(ctx)
			}
			go func() { first <- closing.run(context.Background(), "test", cleanup) }()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("cleanup did not start")
			}
			start := time.Now()
			deadline := start.Add(100 * time.Millisecond)
			var ctx context.Context
			switch mode {
			case "carried":
				ctx = proctree.WithTeardownDeadline(t.Context(), deadline)
			case "context":
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(t.Context(), deadline)
				defer cancel()
			case "expired":
				ctx = proctree.WithTeardownDeadline(t.Context(), start.Add(-time.Second))
			}
			if err := closing.run(ctx, "test", cleanup); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("short close = %v", err)
			}
			select {
			case err := <-first:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("running cleanup result = %v", err)
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatal("the already running cleanup stayed blocked")
			}
			t.Logf("running cleanup stopped in %s", time.Since(start).Round(time.Millisecond))
		})
	}
}

func TestStdioCloseWithCanceledFirstCaller(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "listener")
	client := startStdioHelper(t, "stall-call", ready)
	call := make(chan error, 1)
	go func() {
		_, err := client.CallTool(t.Context(), "stall", nil)
		call <- err
	}()
	addr := awaitStdioChild(t, ready)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := client.CloseContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("first close = %v", err)
	}
	if !client.closing.started.Load() {
		t.Fatal("a canceled caller did not start cleanup")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("later close = %v", err)
	}
	select {
	case err := <-call:
		if err == nil {
			t.Fatal("the blocked call unexpectedly succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("the blocked call did not stop")
	}
	assertStdioChildStopped(t, addr)
}

func TestStdioCloseContextReturnsCachedResult(t *testing.T) {
	client := startStdioHelper(t, "stateful", "")
	want := client.Close()
	select {
	case <-client.closing.done:
	default:
		t.Fatalf("close did not complete: %v", want)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := client.CloseContext(ctx); got != want {
		t.Fatalf("close after cancellation = %v, want cached result %v", got, want)
	}
}

func TestStdioCancellationKeepsPrimaryContextError(t *testing.T) {
	err := withStdioTeardown(context.Canceled, context.DeadlineExceeded)
	if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		!strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("cancellation with cleanup timeout = %v", err)
	}
}

func TestStdioCancelsBlockedWrite(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "stopped-reading")
	client := startStdioHelper(t, "stall-write", ready)
	awaitStdioReady(t, ready)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	arguments := json.RawMessage(`{"text":"` + strings.Repeat("x", 1<<20) + `"}`)
	go func() {
		_, err := client.CallTool(ctx, "stall", arguments)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("write returned before cancellation: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("blocked write error = %v", err)
		}
	case <-time.After(2200 * time.Millisecond):
		t.Fatal("cancellation did not interrupt the blocked write")
	}
}

func TestStdioHandshakeContextDoesNotOwnProcess(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client, err := Start(ctx, stdioHelperConfig("stateful", ""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	first := callStdioState(t, ctx, client, "count")
	cancel()
	next := callStdioState(t, t.Context(), client, "count")
	if first.Call != 1 || next.Call != 2 || first.PID != next.PID {
		t.Fatalf("state before cancel=%+v, after cancel=%+v", first, next)
	}
}

func TestStdioPreservesToolIsError(t *testing.T) {
	client := startStdioHelper(t, "stateful", "")
	if got := callStdioState(t, t.Context(), client, "fail"); !got.IsError || got.Call != 1 {
		t.Fatalf("tool error response=%+v", got)
	}
}

type stdioStateResponse struct {
	Call    int  `json:"call"`
	PID     int  `json:"pid"`
	IsError bool `json:"isError"`
}

func callStdioState(t *testing.T, ctx context.Context, client *Client, name string) stdioStateResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	payload, err := client.CallTool(ctx, name, nil)
	if err != nil {
		t.Fatal(err)
	}
	var response stdioStateResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		t.Fatal(err)
	}
	return response
}

func startStdioHelper(t *testing.T, mode, ready string) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := Start(ctx, stdioHelperConfig(mode, ready))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func stdioHelperConfig(mode, ready string) ServerConfig {
	return ServerConfig{Name: mode, Command: os.Args[0], Args: []string{"-test.run=^TestStdioProcessHelper$", "--", mode, ready}}
}

func TestStdioProcessHelper(t *testing.T) {
	separator := slices.Index(os.Args, "--")
	if separator == -1 {
		return
	}
	mode, ready := os.Args[separator+1], os.Args[separator+2]
	if mode == "hold" {
		holdStdioPipe(t, ready)
		os.Exit(0)
	}
	serveStdioTestRequests(t, mode, ready)
}

func serveStdioTestRequests(t *testing.T, mode, ready string) {
	input := bufio.NewScanner(os.Stdin)
	output := json.NewEncoder(os.Stdout)
	calls := 0
	for input.Scan() {
		var request struct {
			ID     json.RawMessage
			Method string
			Params struct{ Name string }
		}
		if err := json.Unmarshal(input.Bytes(), &request); err != nil {
			t.Fatal(err)
		}
		var response any
		switch request.Method {
		case "initialize":
			if mode == "stall-init" {
				stallStdioServer(t, ready)
			}
			if mode == "reject-init" {
				startStdioTestChild(t, ready)
				awaitStdioReady(t, ready)
				if err := output.Encode(map[string]any{
					"jsonrpc": "2.0", "id": request.ID,
					"error": map[string]any{"code": -32603, "message": "initialize rejected"},
				}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Second)
				os.Exit(0)
			}
			response = map[string]any{"protocolVersion": "2024-11-05"}
		case "notifications/initialized":
			if mode == "stall-write" {
				if err := os.WriteFile(ready, []byte("ready"), 0o600); err != nil {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Second)
				os.Exit(0)
			}
			continue
		case "tools/call":
			if mode == "stall-call" {
				stallStdioServer(t, ready)
			}
			calls++
			response = stdioStateResponse{Call: calls, PID: os.Getpid(), IsError: request.Params.Name == "fail"}
		default:
			continue
		}
		if err := output.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": response}); err != nil {
			t.Fatal(err)
		}
	}
	os.Exit(0)
}

func stallStdioServer(t *testing.T, ready string) {
	startStdioTestChild(t, ready)
	time.Sleep(10 * time.Second)
	os.Exit(0)
}

func startStdioTestChild(t *testing.T, ready string) {
	config := stdioHelperConfig("hold", ready)
	child := exec.Command(config.Command, config.Args...)
	child.Stdout = os.Stdout
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	_ = child.Process.Release()
}

func holdStdioPipe(t *testing.T, ready string) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.WriteFile(ready, []byte(listener.Addr().String()), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = listener.SetDeadline(time.Now().Add(10 * time.Second))
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		var command [1]byte
		_, _ = conn.Read(command[:])
		_ = conn.Close()
		if command[0] == 'q' {
			return
		}
	}
}

func awaitStdioChild(t *testing.T, ready string) string {
	t.Helper()
	addr := awaitStdioReady(t, ready)
	t.Cleanup(func() {
		if conn, err := net.DialTimeout("tcp4", addr, 100*time.Millisecond); err == nil {
			_, _ = conn.Write([]byte("q"))
			_ = conn.Close()
		}
	})
	return addr
}

func awaitStdioReady(t *testing.T, ready string) string {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		raw, _ := os.ReadFile(ready)
		if len(raw) != 0 {
			return string(raw)
		}
		if time.Now().After(deadline) {
			t.Fatal("stdio helper did not signal readiness")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func assertStdioChildStopped(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		conn, err := net.DialTimeout("tcp4", addr, 100*time.Millisecond)
		if err != nil {
			return
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("stdio descendant still holds its listener")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
