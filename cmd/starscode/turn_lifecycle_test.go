package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

type notifiedTurnOutput struct {
	bytes.Buffer
	first chan struct{}
}

func (o *notifiedTurnOutput) Write(p []byte) (int, error) {
	first := o.Len() == 0
	n, err := o.Buffer.Write(p)
	if first && n > 0 {
		close(o.first)
	}
	return n, err
}

func (o *notifiedTurnOutput) WriteString(s string) (int, error) { return o.Write([]byte(s)) }

func waitTurnOutput(t *testing.T, ctx context.Context, out *notifiedTurnOutput) {
	t.Helper()
	select {
	case <-out.first:
	case <-ctx.Done():
		t.Fatal("timed out waiting for the first turn output")
	}
}

func startGatedProviderTurn(w http.ResponseWriter) {
	flushProviderDelta(w, "first ")
}

func flushProviderDelta(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", text)
	w.(http.Flusher).Flush()
}

func TestPersistentTurnDetachesOnSignalEOFOrWriteFailure(t *testing.T) {
	for _, trigger := range []string{"signal", "EOF", "write failure"} {
		t.Run(trigger, func(t *testing.T) {
			release := make(chan struct{})
			providerStopped := make(chan struct{})
			home, _ := configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
				defer close(providerStopped)
				startGatedProviderTurn(w)
				select {
				case <-release:
					writeRunTestStream(w, `{"content":"last"}`, "stop")
				case <-r.Context().Done():
				}
			})
			server := startPersistentRunTestCore(t, home)
			ctx := fixtureTurnContext(t)
			clientCtx, signal := context.WithCancel(ctx)
			defer signal()
			var conn net.Conn
			open := func(ctx context.Context, dir string, ephemeral bool) (*coreConnection, error) {
				connection, err := openCoreConnection(ctx, dir, ephemeral)
				if err == nil {
					conn = connection.conn
				}
				return connection, err
			}
			var diagnostics bytes.Buffer
			first := &notifiedTurnOutput{first: make(chan struct{})}
			var out io.Writer = first
			broken := errors.New("stdout pipe broke")
			if trigger == "write failure" {
				out = &failingRunWriter{err: broken}
			}
			done := make(chan error, 1)
			go func() { done <- runTurnCommand(clientCtx, "run", []string{"objective"}, out, &diagnostics, open) }()
			if trigger != "write failure" {
				waitTurnOutput(t, ctx, first)
				if trigger == "signal" {
					signal()
				} else {
					_ = conn.Close()
				}
			}
			select {
			case err := <-done:
				if err == nil || trigger == "write failure" && err != broken || trigger == "signal" && !errors.Is(err, context.Canceled) {
					t.Fatalf("detached run error = %v", err)
				}
			case <-ctx.Done():
				t.Fatal("client remained connected")
			}
			id := runReceipt(t, diagnostics.String())
			for _, command := range []string{"attach", "cancel"} {
				if !strings.Contains(diagnostics.String(), "starscode "+command+" "+id.TreeID+" "+id.RunID) {
					t.Fatalf("missing recovery command in %q", diagnostics.String())
				}
			}
			select {
			case <-providerStopped:
				t.Fatal("disconnect stopped the persistent turn")
			default:
			}
			if state, err := server.Status(id); err != nil || state.State != "running" {
				t.Fatalf("turn after disconnect = %+v, %v", state, err)
			}
			attached := &notifiedTurnOutput{first: make(chan struct{})}
			go func() { done <- run(ctx, []string{"attach", id.TreeID, id.RunID}, attached, io.Discard) }()
			waitTurnOutput(t, ctx, attached)
			close(release)
			if err := <-done; err != nil || attached.String() != "first last\n" {
				t.Fatalf("attach = %v, stdout = %q", err, attached.String())
			}
		})
	}
}

func TestPersistentAttachHandshakeFailureLeavesTurnRunning(t *testing.T) {
	release := make(chan struct{})
	home, workspace := configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		startGatedProviderTurn(w)
		select {
		case <-release:
			writeRunTestStream(w, `{"content":"last"}`, "stop")
		case <-r.Context().Done():
		}
	})
	server := startPersistentRunTestCore(t, home)
	started, err := server.StartTurn(localipc.StartTurnParams{Workspace: workspace, Input: "objective"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := fixtureTurnContext(t)
	target := localipc.RunParams{TreeID: started.TreeID, RunID: started.RunID}
	handshakeErr := errors.New("attach handshake failed")
	open := func(ctx context.Context, dir string, ephemeral bool) (*coreConnection, error) {
		connection, err := openCoreConnection(ctx, dir, ephemeral)
		if err == nil {
			connection.conn = failCoreHello{connection.conn, handshakeErr}
		}
		return connection, err
	}
	if err := runTurnCommand(ctx, "attach", []string{target.TreeID, target.RunID}, io.Discard, io.Discard, open); err != handshakeErr {
		t.Fatalf("failed attach = %v, want %v", err, handshakeErr)
	}
	if state, err := server.Status(target); err != nil || state.State != "running" {
		t.Fatalf("turn after failed handshake = %+v, %v", state, err)
	}
	attached := &notifiedTurnOutput{first: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- run(ctx, []string{"attach", target.TreeID, target.RunID}, attached, io.Discard) }()
	waitTurnOutput(t, ctx, attached)
	close(release)
	if err := waitForTurnExit(t, done); err != nil || attached.String() != "first last\n" {
		t.Fatalf("reattached turn = %v, stdout = %q", err, attached.String())
	}
}

func TestTurnCommandProcess(t *testing.T) {
	if len(os.Args) < 4 || os.Args[2] != "--" {
		return
	}
	args := os.Args[3:]
	if args[0] == "wait-for-stdin" {
		fmt.Fprintln(os.Stdout, "ready")
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		args = args[1:]
	}
	os.Args = append(os.Args[:1], args...)
	main()
	os.Exit(0)
}

func TestPersistentTurnAttachesFromAnotherProcessAfterOriginExits(t *testing.T) {
	triggers := []string{"process exit", "broken stdout"}
	if runtime.GOOS != "windows" {
		triggers = append(triggers, "SIGINT", "SIGTERM")
	}
	for _, trigger := range triggers {
		t.Run(trigger, func(t *testing.T) {
			release := make(chan struct{})
			home, _ := configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
				startGatedProviderTurn(w)
				select {
				case <-release:
					writeRunTestStream(w, `{"content":"last"}`, "stop")
				case <-r.Context().Done():
				}
			})
			server := startPersistentRunTestCore(t, home)
			ctx := fixtureTurnContext(t)
			origin := turnTestProcess(ctx, "run", "objective")
			diagnostics, err := origin.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := origin.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if trigger == "broken stdout" {
				_ = stdout.Close()
			}
			if err := origin.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = origin.Wait() })
			stderr := bufio.NewReader(diagnostics)
			receipt, err := stderr.ReadString('\n')
			if err != nil {
				t.Fatalf("origin receipt = %q, %v", receipt, err)
			}
			id := runReceipt(t, receipt)
			switch trigger {
			case "process exit":
				if err := origin.Process.Kill(); err != nil {
					t.Fatal(err)
				}
			case "SIGINT", "SIGTERM":
				signal := os.Interrupt
				if trigger == "SIGTERM" {
					signal = syscall.SIGTERM
				}
				if err := origin.Process.Signal(signal); err != nil {
					t.Fatal(err)
				}
				fallthrough
			case "broken stdout":
				tail, err := io.ReadAll(stderr)
				if err != nil || !strings.Contains(string(tail), "starscode attach "+id.TreeID+" "+id.RunID) {
					t.Fatalf("%s diagnostics = %q, %v", trigger, tail, err)
				}
			}
			if err := origin.Wait(); err == nil {
				t.Fatal("ended origin unexpectedly exited successfully")
			}
			if state, err := server.Status(id); err != nil || state.State != "running" {
				t.Fatalf("unattached turn = %+v, %v", state, err)
			}
			attach := turnTestProcess(ctx, "attach", "--json", id.TreeID, id.RunID)
			var attachDiagnostics bytes.Buffer
			attach.Stderr = &attachDiagnostics
			pipe, err := attach.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := attach.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = attach.Wait() })
			output := bufio.NewReader(pipe)
			header, err := output.ReadString('\n')
			if err != nil {
				t.Fatalf("attaching output = %q, %v", header, err)
			}
			first, err := output.ReadString('\n')
			if err != nil || !strings.Contains(first, `"text":"first "`) {
				t.Fatalf("replayed output = %q, %v", first, err)
			}
			close(release)
			tail, err := io.ReadAll(output)
			waitErr := attach.Wait()
			if err != nil || waitErr != nil || !bytes.Contains(tail, []byte(`"text":"last"`)) ||
				bytes.Count(tail, []byte(`"type":"done"`)) != 1 {
				t.Fatalf("attach tail = %q, stderr = %q, read = %v, exit = %v", tail, attachDiagnostics.String(), err, waitErr)
			}
		})
	}
}

func turnTestProcess(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestTurnCommandProcess$", "--"}, args...)...)
}

const fullTurnPipePayload = 192 << 10

type fullTurnPipe struct {
	writer   *os.File
	started  chan struct{}
	returned chan struct{}
}

func newFullTurnPipe(t *testing.T) *fullTurnPipe {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})
	return &fullTurnPipe{writer, make(chan struct{}), make(chan struct{})}
}

func (p *fullTurnPipe) Write(data []byte) (int, error) {
	if len(data) >= fullTurnPipePayload {
		close(p.started)
		defer close(p.returned)
	}
	return p.writer.Write(data)
}

func (p *fullTurnPipe) waitForBlockedWrite(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-p.started:
	case <-ctx.Done():
		t.Fatal("output did not reach the unread pipe")
	}
	select {
	case <-p.returned:
		t.Fatal("large write did not block on the unread pipe")
	case <-time.After(25 * time.Millisecond):
	}
}

func waitForTurnExit(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("CLI did not exit promptly")
		return nil
	}
}

func assertTurnRecoveryHints(t *testing.T, diagnostics string, target localipc.RunParams) {
	t.Helper()
	for _, hint := range []string{"To follow: starscode attach ", "To request cancellation: starscode cancel "} {
		if !strings.Contains(diagnostics, hint+target.TreeID+" "+target.RunID+"\n") {
			t.Fatalf("missing %q for %+v in stderr %q", hint, target, diagnostics)
		}
	}
}

func TestTurnCancellationWithFullStdoutPipe(t *testing.T) {
	for _, test := range []struct {
		name                string
		jsonMode, ephemeral bool
	}{
		{name: "persistent text"},
		{name: "persistent JSON", jsonMode: true},
		{name: "ephemeral text", ephemeral: true},
		{name: "ephemeral JSON", jsonMode: true, ephemeral: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			text := strings.Repeat("x", fullTurnPipePayload)
			release := make(chan struct{})
			providerStopped := make(chan struct{})
			home, workspace := configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
				defer close(providerStopped)
				flushProviderDelta(w, text)
				select {
				case <-release:
					writeRunTestStream(w, `{"content":"last"}`, "stop")
				case <-r.Context().Done():
				}
			})
			ctx := fixtureTurnContext(t)
			clientCtx, stop := context.WithCancel(ctx)
			defer stop()
			args := []string{"objective"}
			if test.jsonMode {
				args = append([]string{"--json"}, args...)
			}
			if test.ephemeral {
				args = append([]string{"--ephemeral"}, args...)
			}
			var requests []localipc.Request
			var status func(localipc.RunParams) (localipc.StatusResult, error)
			open := openCoreConnection
			if test.ephemeral {
				open = rejectPersistentCoreCalls(t).open
			} else {
				status = startPersistentRunTestCore(t, home).Status
				open = func(ctx context.Context, dir string, ephemeral bool) (*coreConnection, error) {
					connection, err := openCoreConnection(ctx, dir, ephemeral)
					if err != nil {
						return nil, err
					}
					connection.conn = recordTurnRequests{connection.conn, &requests}
					return connection, nil
				}
			}
			pipe := newFullTurnPipe(t)
			var diagnostics bytes.Buffer
			done := make(chan error, 1)
			go func() { done <- runTurnCommand(clientCtx, "run", args, pipe, &diagnostics, open) }()
			pipe.waitForBlockedWrite(t, ctx)
			stop()
			if err := waitForTurnExit(t, done); !errors.Is(err, context.Canceled) {
				t.Fatalf("blocked CLI exit = %v", err)
			}
			select {
			case <-pipe.returned:
				t.Fatal("pipe write returned while its reader was open and idle")
			default:
			}
			if test.ephemeral {
				select {
				case <-providerStopped:
				case <-time.After(2 * time.Second):
					t.Fatal("provider work survived ephemeral Core shutdown")
				}
				assertEphemeralFiles(t, home, workspace)
				return
			}
			target := runReceipt(t, diagnostics.String())
			assertTurnRecoveryHints(t, diagnostics.String(), target)
			for _, request := range requests {
				if request.Method == "cancel_run" {
					t.Fatal("detaching sent cancel_run")
				}
			}
			if state, err := status(target); err != nil || state.State != "running" {
				t.Fatalf("persistent turn after detaching = %+v, %v", state, err)
			}
			attached := &notifiedTurnOutput{first: make(chan struct{})}
			attach := turnTestProcess(ctx, "attach", target.TreeID, target.RunID)
			// Keep the notification on the exec stdout copy path.
			attach.Stdout = struct{ io.Writer }{attached}
			go func() { done <- attach.Run() }()
			waitTurnOutput(t, ctx, attached)
			close(release)
			if err := waitForTurnExit(t, done); err != nil || attached.String() != text+"last\n" {
				t.Fatalf("attachment exit = %v, stdout length = %d", err, attached.Len())
			}
		})
	}
}

func TestTurnCancellationWithFullStderrPipe(t *testing.T) {
	host := fixtureTurnHost{
		start: fixtureRunResult,
		rules: fixtureRules(t, 1),
		cancel: func(localipc.RunParams) error {
			t.Error("detaching sent cancel_run")
			return nil
		},
	}
	server := newFixtureTurnServer(t, fixtureInstance, host)
	seedFixtureTree(t, server, 1)
	publishFixtureDriver(t, server, 2, fixtureRun, driver.Event{Type: "info", Text: strings.Repeat("x", fullTurnPipePayload)})
	ctx := fixtureTurnContext(t)
	clientCtx, stop := context.WithCancel(ctx)
	defer stop()
	pipe := newFullTurnPipe(t)
	// Start the child with an empty pipe, then release its CLI after the
	// in-process run has filled the shared stderr pipe.
	badAttach := turnTestProcess(ctx, "wait-for-stdin", "attach", fixtureTree)
	badAttach.Stderr = pipe.writer
	ready := &notifiedTurnOutput{first: make(chan struct{})}
	badAttach.Stdout = struct{ io.Writer }{ready}
	startAttach, err := badAttach.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := badAttach.Start(); err != nil {
		t.Fatal(err)
	}
	childDone := make(chan error, 1)
	go func() { childDone <- badAttach.Wait() }()
	waitTurnOutput(t, ctx, ready)
	done := make(chan error, 1)
	go func() {
		done <- runTurnCommand(clientCtx, "run", []string{"objective"}, io.Discard, pipe, fixtureTurnOpen(t, server))
	}()
	pipe.waitForBlockedWrite(t, ctx)
	stop()
	if err := waitForTurnExit(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("blocked stderr CLI exit = %v", err)
	}

	// The same unread stderr also cannot hold up the main process's error print.
	if err := startAttach.Close(); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := waitForTurnExit(t, childDone); !errors.As(err, &exit) || exit.ExitCode() != 1 || ctx.Err() != nil {
		t.Fatalf("process exit with full stderr = %v, context = %v", err, ctx.Err())
	}
}

func TestAttachFirstStatusRecovery(t *testing.T) {
	for _, trigger := range []string{"EOF", "signal", "not_found", "invalid_request"} {
		t.Run(trigger, func(t *testing.T) {
			ctx := fixtureTurnContext(t)
			clientCtx, stop := context.WithCancel(ctx)
			defer stop()
			target := localipc.RunParams{TreeID: fixtureTree, RunID: fixtureRun}
			inStatus := make(chan struct{})
			allowReply := make(chan struct{})
			defer close(allowReply)
			host := fixtureTurnHost{status: func(p localipc.RunParams) (localipc.StatusResult, error) {
				if p != target {
					t.Errorf("first status target = %+v", p)
				}
				close(inStatus)
				switch trigger {
				case "signal":
					<-allowReply
				case "not_found", "invalid_request":
					return localipc.StatusResult{}, localipc.CommandError(trigger)
				}
				return localipc.StatusResult{State: "running"}, nil
			}}
			server := newFixtureTurnServer(t, fixtureInstance, host)
			open := fixturePipeCoreOpen(t, func() net.Conn {
				return connectFixtureTurnServer(t, server, trigger == "EOF")
			})
			var diagnostics bytes.Buffer
			done := make(chan error, 1)
			go func() {
				done <- runTurnCommand(clientCtx, "attach", []string{target.TreeID, target.RunID}, io.Discard, &diagnostics, open)
			}()
			select {
			case <-inStatus:
			case <-ctx.Done():
				t.Fatal("attach never sent its first status")
			}
			if trigger == "signal" {
				stop()
			}
			err := waitForTurnExit(t, done)
			switch trigger {
			case "EOF":
				if !errors.Is(err, io.EOF) {
					t.Fatalf("attach before its status receipt = %v", err)
				}
			case "signal":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("attach interrupted during status = %v", err)
				}
			default:
				assertTurnCode(t, err, trigger)
				if diagnostics.Len() != 0 {
					t.Fatalf("business rejection printed recovery hints: %q", diagnostics.String())
				}
				return
			}
			assertTurnRecoveryHints(t, diagnostics.String(), target)
		})
	}
}

func TestPersistentTurnCancelTargetsExactRunAndReportsCommittedTerminal(t *testing.T) {
	var requests atomic.Int32
	home, cwd := configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			writeRunTestStream(w, `{"content":"completed round"}`, "stop")
			return
		}
		startGatedProviderTurn(w)
		<-r.Context().Done()
	})
	server := startPersistentRunTestCore(t, home)
	ctx := fixtureTurnContext(t)
	legacy, err := session.Open(filepath.Join(home, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	old, err := legacy.Create(ctx, session.Session{Workspace: cwd, Model: "test/default", Mode: session.Plan})
	if err != nil {
		t.Fatal(err)
	}
	assertTurnCode(t, run(ctx, []string{"run", "--session", old.ID, "legacy objective"}, io.Discard, io.Discard), "not_found")
	var diagnostics bytes.Buffer
	if err := run(ctx, []string{"run", "first"}, io.Discard, &diagnostics); err != nil {
		t.Fatal(err)
	}
	first := runReceipt(t, diagnostics.String())
	diagnostics.Reset()
	output := &notifiedTurnOutput{first: make(chan struct{})}
	firstClient, detach := context.WithCancel(ctx)
	defer detach()
	done := make(chan error, 1)
	go func() {
		done <- run(firstClient, []string{"run", "--session", first.TreeID, "second"}, output, &diagnostics)
	}()
	waitTurnOutput(t, ctx, output)
	detach()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("detach = %v", err)
	}
	second := runReceipt(t, diagnostics.String())
	if first.TreeID != second.TreeID || first.RunID == second.RunID {
		t.Fatalf("turn receipts = %+v and %+v", first, second)
	}
	assertTurnCode(t, run(ctx, []string{"run", "--session", first.TreeID, "busy"}, io.Discard, io.Discard), "run_busy")
	t.Chdir(t.TempDir())
	assertTurnCode(t, run(ctx, []string{"run", "--session", first.TreeID, "wrong workspace"}, io.Discard, io.Discard), "workspace_mismatch")
	t.Chdir(cwd)
	assertTurnCode(t, run(ctx, []string{"attach", "--json", first.TreeID, fixtureRun}, io.Discard, io.Discard), "not_found")
	assertTurnCode(t, run(ctx, []string{"cancel", fixtureTree, second.RunID}, io.Discard, io.Discard), "not_found")
	var accepted bytes.Buffer
	if err := run(ctx, []string{"cancel", first.TreeID, first.RunID}, &accepted, io.Discard); err != nil || !strings.Contains(accepted.String(), first.RunID) {
		t.Fatalf("cancel ended turn = %v, output = %q", err, accepted.String())
	}
	if status, err := server.Status(second); err != nil || status.State != "running" {
		t.Fatalf("cancelling the prior turn affected the active turn: %+v, %v", status, err)
	}
	if err := run(ctx, []string{"cancel", second.TreeID, second.RunID}, io.Discard, io.Discard); err != nil {
		t.Fatalf("explicit cancel = %v", err)
	}
	var result bytes.Buffer
	err = run(ctx, []string{"attach", "--json", second.TreeID, second.RunID}, &result, io.Discard)
	if err == nil || err.Error() != "turn cancelled" {
		t.Fatalf("attach cancelled turn = %q, %v", result.String(), err)
	}
	events := readRunJSONLines(t, result.String())
	if events[len(events)-1]["type"] != "done" || events[len(events)-1]["error"] != "turn cancelled" {
		t.Fatalf("cancelled terminal = %v", events)
	}
	if status, err := server.Status(second); err != nil || status.State != "cancelled" {
		t.Fatalf("cancelled turn = %+v, %v", status, err)
	}
	result.Reset()
	if err := run(ctx, []string{"attach", "--json", first.TreeID, first.RunID}, &result, io.Discard); err != nil {
		t.Fatal(err)
	}
	events = readRunJSONLines(t, result.String())
	if len(events) != 2 || events[1]["type"] != "done" || events[1]["error"] != nil || requests.Load() != 2 {
		t.Fatalf("ended first turn = %v, provider requests = %d", events, requests.Load())
	}
}

func TestEphemeralTurnClosesOnSignalOrOutputFailure(t *testing.T) {
	for _, trigger := range []string{"signal", "stdout", "stderr"} {
		t.Run(trigger, func(t *testing.T) {
			aborted := make(chan struct{})
			home, workspace := configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
				startGatedProviderTurn(w)
				<-r.Context().Done()
				close(aborted)
			})
			ctx, signal := context.WithCancel(fixtureTurnContext(t))
			defer signal()
			stop := errors.New("first output write error")
			output := &notifiedTurnOutput{first: make(chan struct{})}
			var out io.Writer = output
			var diagnostics io.Writer = io.Discard
			args := []string{"--ephemeral", "objective"}
			switch trigger {
			case "stdout":
				out = &failingRunWriter{allow: 1, err: stop} // The JSON session line succeeds.
				args = append([]string{"--json"}, args...)
			case "stderr":
				diagnostics = &failingRunWriter{err: stop}
			}
			done := make(chan error, 1)
			open := rejectPersistentCoreCalls(t).open
			go func() { done <- runTurnCommand(ctx, "run", args, out, diagnostics, open) }()
			if trigger == "signal" {
				waitTurnOutput(t, ctx, output)
				signal()
			}
			if err := <-done; trigger == "signal" && !errors.Is(err, context.Canceled) || trigger != "signal" && err != stop {
				t.Fatalf("ephemeral exit = %v", err)
			}
			if trigger != "stderr" { // A receipt write can fail before the provider opens.
				select {
				case <-aborted:
				case <-fixtureTurnContext(t).Done():
					t.Fatal("provider work survived ephemeral Core shutdown")
				}
			}
			assertEphemeralFiles(t, home, workspace)
		})
	}
}

func TestEphemeralTurnRejectsOfficialAndIsolatedTaskAndOmitsAskUser(t *testing.T) {
	var calls atomic.Int32
	home, workspace := configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		switch calls.Add(1) {
		case 1:
			var params struct {
				Tools []struct{ Function struct{ Name string } }
			}
			if err := json.Unmarshal(data, &params); err != nil {
				t.Error(err)
			}
			for _, tool := range params.Tools {
				if tool.Function.Name == "ask_user" {
					t.Error("ephemeral Native turn registered ask_user")
				}
			}
			writeRunTestStream(w, `{"tool_calls":[{"index":0,"id":"task1","function":{"name":"task","arguments":"{\"prompt\":\"inspect\",\"worktree\":true}"}}]}`, "tool_calls")
		case 2:
			if !bytes.Contains(data, []byte("worktree_requires_persistent_host")) {
				t.Errorf("isolated worktree did not reach the persistent-host gate: %s", data)
			}
			writeRunTestStream(w, `{"content":"done"}`, "stop")
		default:
			t.Error("unexpected provider request")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	ctx := fixtureTurnContext(t)
	for _, driver := range []string{"codex", "claude", "acp"} {
		err := runTurnCommand(ctx, "run", []string{"--ephemeral", "--driver", driver, "objective"}, io.Discard, io.Discard, rejectPersistentCoreCalls(t).open)
		assertTurnCode(t, err, "config_error")
	}
	if calls.Load() != 0 {
		t.Fatal("official driver request reached an inference transport")
	}
	var out bytes.Buffer
	if err := runTurnCommand(ctx, "run", []string{"--ephemeral", "objective"}, &out, io.Discard, rejectPersistentCoreCalls(t).open); err != nil || out.String() != "done\n" || calls.Load() != 2 {
		t.Fatalf("ephemeral isolated task = %v, stdout = %q, provider requests = %d", err, out.String(), calls.Load())
	}
	assertEphemeralFiles(t, home, workspace)
}

func assertEphemeralFiles(t *testing.T, home, workspace string) {
	t.Helper()
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 1 || entries[0].Name() != "agent.json" {
		t.Fatalf("ephemeral Core modified config directory: %v, %v", entries, err)
	}
	if entries, err := os.ReadDir(workspace); err != nil || len(entries) != 0 {
		t.Fatalf("ephemeral Core modified workspace: %v, %v", entries, err)
	}
}
