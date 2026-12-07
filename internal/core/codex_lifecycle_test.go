package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/core/testdata/codexfixture"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestCodexServerRequestsAndTerminalStates(t *testing.T) {
	install := newCodexInstall(t)
	for _, test := range []struct {
		behavior, state, reason, reply string
		interrupted                    bool
	}{
		{"command-approval", failed, "command approval", `{"decision":"decline"}`, false},
		{"early-approval", failed, "command approval", `{"decision":"decline"}`, false},
		{"file-approval", failed, "file approval", `{"decision":"decline"}`, false},
		{"permissions-approval", completed, "", `{"permissions":{},"scope":"turn"}`, false},
		{"unknown-request", failed, "unsupported server request", `{"code":-32601,"message":"Unsupported server request"}`, false},
		{"interrupted", cancelled, "interrupted", "", true},
		{"failed", failed, "turn failed", "", false},
		{"eof", failed, "unexpected EOF", "", false},
		{"retry", completed, "", "", false},
		{"overlong", failed, "exceeds 1 MiB", "", false},
	} {
		t.Run(test.behavior, func(t *testing.T) {
			f := install.scenario(t, test.behavior, "")
			c, _ := f.core(t, f.log, allowFixturePolicy)
			run := f.start(t, c, f.params())
			finish := f.finish(t, run, test.state)
			if finish.BackendInterrupted != test.interrupted || !strings.Contains(finish.Error, test.reason) ||
				strings.Contains(finish.Error, codexfixture.RPCSentinel) {
				t.Fatalf("terminal outcome = %+v", finish)
			}
			count, replies := 0, 0
			for _, row := range readCodexTree(t, f.log, run.TreeID) {
				switch row.Type {
				case runFinished:
					count++
				case interactionRequested, interactionAnswered:
					t.Fatal("Codex server request unexpectedly reached the approval ledger")
				}
			}
			for _, receipt := range f.trace(t) {
				if receipt.Method == "server-reply" {
					replies++
					if receipt.Text != test.reply {
						t.Fatalf("approval reply = %q, want %q", receipt.Text, test.reply)
					}
				}
			}
			if count != 1 || (test.reply != "" && replies != 1) || (test.reply == "" && replies != 0) {
				t.Fatalf("wrong number of terminals or server replies: %d, %d", count, replies)
			}
		})
	}
}

func TestCodexRejectedRequestSurvivesLateCancellation(t *testing.T) {
	install := newCodexInstall(t)
	for _, trigger := range []string{"CancelRun", "Core.Close"} {
		t.Run(trigger, func(t *testing.T) {
			f := install.scenario(t, "approval-hold-exit", "")
			c, _ := f.core(t, f.log, allowFixturePolicy)
			run := f.start(t, c, f.params())
			f.awaitMethod(t, "server-reply")
			tree := c.tree(run.TreeID)
			defer c.releaseTree(tree)
			if tree.lease.Load() == nil {
				t.Fatal("fixture already finished before the competing cancellation")
			}
			closed := make(chan error, 1)
			if trigger == "CancelRun" {
				if err := c.CancelRun(localipc.RunParams{TreeID: run.TreeID, RunID: run.RunID}); err != nil {
					t.Fatal(err)
				}
			} else {
				go func() { closed <- c.Close() }()
				<-c.life.Done()
			}
			f.write(t, ".allow-approval-exit", "go")
			if trigger == "Core.Close" {
				if err := <-closed; err != nil {
					t.Fatal(err)
				}
			}
			finish := f.finish(t, run, failed)
			if !strings.Contains(finish.Error, "command approval") || finish.BackendInterrupted {
				t.Fatalf("late cancellation changed the denial outcome: %+v", finish)
			}
			var replies []string
			for _, row := range f.trace(t) {
				if row.Method == "server-reply" {
					replies = append(replies, row.Text)
				}
			}
			if !slices.Equal(replies, []string{`{"decision":"decline"}`}) {
				t.Fatalf("approval replies = %v", replies)
			}
			terminals := 0
			for _, row := range readCodexTree(t, f.log, run.TreeID) {
				switch row.Type {
				case runFinished:
					terminals++
				case taskCancel:
					var request taskCancelRecord
					if json.Unmarshal(row.Payload, &request) != nil || request.Reason != cancelFailure {
						t.Fatalf("late cancellation changed the committed failure decision: %s", row.Payload)
					}
				case interactionRequested, interactionAnswered:
					t.Fatal("unexpected Codex approval in Core's ledger")
				}
			}
			tree.mu.Lock()
			pending := len(tree.state.view.Pending)
			tree.mu.Unlock()
			if terminals != 1 || pending != 0 {
				t.Fatalf("terminal count %d, pending interactions %d", terminals, pending)
			}
		})
	}
}

func TestCodexCancelDeadlineAndClose(t *testing.T) {
	install := newCodexInstall(t)
	for _, test := range []struct {
		name, behavior, chat, state, reason string
		trigger                             string
		interrupt, descendant               bool
	}{
		{"cancel", "hold", "", cancelled, "context canceled", "cancel", true, false},
		{"deadline", "hold", "", cancelled, "deadline exceeded", "deadline", true, false},
		{"duration", "hold", `,"chat":{"max_duration":"1s"}`, failed, "task_budget_exceeded", "duration", true, false},
		{"close races with cancel", "hold", "", cancelled, "context canceled", "race", true, true},
		{"no turn ID", "no-turn-id", "", cancelled, "context canceled", "cancel", false, false},
		{"turn ID before response", "early-turn-id", "", cancelled, "context canceled", "cancel", true, false},
		{"blocked stdin", "blocked-input", "", cancelled, "context canceled", "cancel", false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := install.scenario(t, test.behavior, test.chat)
			var descendants net.Listener
			if test.descendant {
				var err error
				descendants, err = net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer descendants.Close()
				f.setup.Child = descendants.Addr().String()
				f.setBehavior(t, test.behavior)
			}
			c, _ := f.core(t, f.log, allowFixturePolicy)
			params := f.params()
			if test.trigger == "deadline" {
				params.TimeoutMS = new(1200)
			}
			if test.behavior == "blocked-input" {
				params.Input = strings.Repeat("x", 900<<10)
			}
			run := f.start(t, c, params)
			var children []net.Conn
			if descendants != nil {
				for range 2 {
					child := acceptCodexDescendant(t, descendants)
					defer child.Close()
					children = append(children, child)
				}
			}
			switch test.behavior {
			case "hold":
				waitCodexFixture(t, func() bool {
					return slices.ContainsFunc(readCodexTree(t, f.log, run.TreeID), func(row session.TreeEvent) bool {
						return row.Type == driverOutput && strings.Contains(string(row.Payload), `"text":"ready"`)
					})
				})
			case "no-turn-id":
				f.awaitMethod(t, "turn/start")
			case "early-turn-id":
				f.awaitMethod(t, "early-turn-id")
			case "blocked-input":
				f.awaitMethod(t, "turn-start-prefix")
			}
			at := time.Now()
			p := localipc.RunParams{TreeID: run.TreeID, RunID: run.RunID}
			switch test.trigger {
			case "cancel":
				if err := c.CancelRun(p); err != nil {
					t.Fatal(err)
				}
			case "race":
				closed := make(chan error, 1)
				go func() { closed <- c.Close() }()
				if err := c.CancelRun(p); err != nil && !errors.Is(err, errClosing) {
					t.Fatal(err)
				}
				if err := <-closed; err != nil {
					t.Fatal(err)
				}
			}
			finish := f.finish(t, run, test.state)
			if !strings.Contains(finish.Error, test.reason) {
				t.Fatalf("wrong cancellation cause: %+v", finish)
			}
			maxWait := closeGrace + 250*time.Millisecond
			if test.trigger == "deadline" || test.trigger == "duration" {
				maxWait += 1200 * time.Millisecond
			}
			if elapsed := time.Since(at); elapsed > maxWait {
				t.Fatalf("shared cutoff exceeded: %v", elapsed)
			}
			methods := f.methods(t)
			if test.behavior == "blocked-input" &&
				(countMethod(methods, "turn-start-prefix") != 1 || slices.Contains(methods, "turn/start")) {
				t.Fatalf("fixture did not stop reading the in-flight turn/start: %v", methods)
			}
			index := slices.Index(methods, "turn/interrupt")
			if test.interrupt {
				if eof := slices.Index(methods, "eof"); index < 0 || eof <= index || countMethod(methods, "turn/interrupt") != 1 {
					t.Fatalf("expected one interrupt before EOF: %v", methods)
				}
			} else if index >= 0 {
				t.Fatalf("sent an interrupt without a known turn: %v", methods)
			}
			for _, child := range children {
				var b [1]byte
				n, err := child.Read(b[:])
				var networkErr net.Error
				if n != 0 || err == nil || (errors.As(err, &networkErr) && networkErr.Timeout()) {
					t.Fatalf("managed descendant retained its independent connection: %v", err)
				}
			}
		})
	}
}

func TestCodexPolicyWaitIsBoundedByStartupAndClose(t *testing.T) {
	install := newCodexInstall(t)
	for _, trigger := range []string{"startup deadline", "Core.Close"} {
		t.Run(trigger, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := install.scenario(t, "", "")
				f.write(t, "requirements.toml", "cli_auth_credentials_store = 'file'")
				resolving := make(chan time.Time, 1)
				release := make(chan struct{})
				defer close(release)
				c, _ := f.core(t, f.log, func(ctx context.Context) error {
					return agentenv.CheckCodexPolicyFile(ctx, func() (string, error) {
						deadline, _ := ctx.Deadline()
						resolving <- deadline
						<-release
						return filepath.Join(f.work, "requirements.toml"), nil
					})
				})
				started := make(chan error, 1)
				go func() {
					_, err := c.StartTurn(f.params())
					started <- err
				}()
				var deadline time.Time
				select {
				case deadline = <-resolving:
					if deadline.IsZero() {
						t.Fatal("policy source did not receive the shared startup deadline")
					}
				case <-time.After(8 * time.Second):
					t.Fatal("Codex never reached the blocked policy source")
				}
				code, cause := localipc.CommandError("engine_error"), context.DeadlineExceeded
				if trigger == "Core.Close" {
					code, cause = errClosing, nil
					deadline = time.Now().Add(closeGrace)
					if err := c.Close(); err != nil {
						t.Fatal(err)
					}
				}
				select {
				case err := <-started:
					requireCode(t, err, code)
					if cause != nil && !errors.Is(err, cause) {
						t.Fatalf("startup returned %v, want %v", err, cause)
					}
					if time.Now().After(deadline.Add(500 * time.Millisecond)) {
						t.Fatal("policy check returned after its startup or shutdown cutoff")
					}
				case <-time.After(time.Until(deadline.Add(500 * time.Millisecond))):
					t.Fatal("StartTurn waited for the blocked policy source")
				}
				if methods := f.methods(t); !slices.Equal(methods, []string{"version"}) {
					t.Fatalf("blocked preflight reached app-server: %v", methods)
				}
			})
		})
	}
}

func acceptCodexDescendant(t *testing.T, listener net.Listener) net.Conn {
	t.Helper()
	if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(6 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.SetDeadline(time.Now().Add(6 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var ready [6]byte
	if _, err := io.ReadFull(conn, ready[:]); err != nil || string(ready[:]) != "ready\n" {
		t.Fatalf("descendant readiness = %q, %v", ready, err)
	}
	return conn
}

func TestCodexCloseWhileInitializing(t *testing.T) {
	install := newCodexInstall(t)
	for _, test := range []struct{ behavior, waiting, eof string }{
		{"hang-version", "version", "version-eof"},
		{"hang-init", "initialize", "eof"},
	} {
		t.Run(test.behavior, func(t *testing.T) {
			f := install.scenario(t, test.behavior, "")
			c, _ := f.core(t, f.log, allowFixturePolicy)
			started := make(chan error, 1)
			go func() {
				_, err := c.StartTurn(f.params())
				started <- err
			}()
			f.awaitMethod(t, test.waiting)
			at := time.Now()
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			requireCode(t, <-started, errClosing)
			methods := f.methods(t)
			if !slices.Contains(methods, test.eof) || slices.Contains(methods, "thread/start") ||
				(test.behavior == "hang-version" && slices.Contains(methods, "launch")) ||
				time.Since(at) >= closeGrace {
				t.Fatalf("startup shutdown bypassed managed EOF or cutoff: %v, %v", methods, time.Since(at))
			}
		})
	}
}

func TestCodexStartupCleanupReportsUnconfirmedAtCutoff(t *testing.T) {
	f := newCodexInstall(t).scenario(t, "bad-config", "")
	var cutoff atomic.Pointer[time.Time]
	c, _ := f.core(t, f.log, func(context.Context) error {
		// Let the version probe finish normally. The app-server cleanup
		// will have no time to confirm exit after its rejected handshake.
		cutoff.Store(new(time.Now().Add(-time.Second)))
		return nil
	})
	c.life = proctree.WithTeardownDeadlineSource(c.life, func() time.Time {
		if deadline := cutoff.Load(); deadline != nil {
			return *deadline
		}
		return time.Time{}
	})
	_, err := c.StartTurn(f.params())
	requireCode(t, err, "engine_error")
	var reclaim *proctree.CleanupError
	if !errors.As(err, &reclaim) || reclaim.Process != "Codex app-server" || reclaim.Result.Scope != proctree.Unconfirmed ||
		!errors.Is(reclaim, context.DeadlineExceeded) || slices.Contains(f.methods(t), "thread/start") {
		t.Fatalf("early cutoff reported unsupported exit evidence: %v", err)
	}
}

func TestCodexClosePreservesVersionProbeReclaimEvidence(t *testing.T) {
	f := newCodexInstall(t).scenario(t, "stuck-version", "")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	f.setup.Child = listener.Addr().String()
	f.setBehavior(t, "stuck-version")
	c, _ := f.core(t, f.log, allowFixturePolicy)
	var cutoff atomic.Pointer[time.Time]
	c.life = proctree.WithTeardownDeadlineSource(c.life, func() time.Time {
		if deadline := cutoff.Load(); deadline != nil {
			return *deadline
		}
		return time.Time{}
	})
	started := make(chan error, 1)
	go func() {
		_, err := c.StartTurn(f.params())
		started <- err
	}()
	probe := acceptCodexDescendant(t, listener)
	defer probe.Close()
	cutoff.Store(new(time.Now().Add(-time.Second)))
	closeErr, startErr := c.Close(), <-started
	requireCode(t, startErr, errClosing)
	for _, got := range []error{closeErr, startErr} {
		var reclaim *proctree.CleanupError
		if !errors.As(got, &reclaim) || reclaim.Process != "Codex version probe" ||
			reclaim.Result.Scope != proctree.Unconfirmed || !errors.Is(reclaim, context.DeadlineExceeded) ||
			!strings.Contains(reclaim.Result.Err.Error(), "confirm managed process tree exit") ||
			!strings.Contains(reclaim.Result.Err.Error(), "drain managed process output") {
			t.Fatalf("version probe reclamation evidence = %v", got)
		}
	}
	if _, err := io.ReadAll(probe); err != nil && errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("version probe retained its loopback connection: %v", err)
	}
	if methods := f.methods(t); !slices.Equal(methods, []string{"version"}) {
		t.Fatalf("unfinished version probe reached app-server: %v", methods)
	}
}

func TestCodexMCPAuthenticationLinkIsRejectedBeforeVersionProbe(t *testing.T) {
	f := newCodexInstall(t).scenario(t, "", "")
	c, _ := f.core(t, f.log, allowFixturePolicy)
	run := f.start(t, c, f.params())
	f.finish(t, run, completed)
	root := filepath.Join(f.config, "platform", "v2", "auth", "codex", "work")
	marker := filepath.Join(root, "synthetic")
	if err := os.WriteFile(marker, []byte("never read the synthetic credential"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(marker, filepath.Join(root, ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	before := len(f.methods(t))
	_, err := c.StartTurn(f.params())
	requireCode(t, err, "config_error")
	if !strings.Contains(err.Error(), ".credentials.json") || len(f.methods(t)) != before {
		t.Fatalf("linked MCP credentials reached the version probe: %v, %v", err, f.methods(t))
	}
}
