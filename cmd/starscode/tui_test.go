package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
	"github.com/yyZe0122/starscode/v2/internal/tui"
)

var tuiOffer = localipc.Hello{Major: 1, Minor: 7, Capabilities: []string{
	"human_interactions", "latest_root", "list_roots", "root_history", "root_view", "tree", "turn_handoff", "turn_selection",
}}

func fixtureTUICommand(ctx context.Context, args []string, errOut io.Writer, connector coreConnector, render coreTUIRun) error {
	_, flags := splitCommand(args)
	return runTUI(ctx, flags, os.Stdout, errOut, func(file *os.File) bool { return file == os.Stdin || file == os.Stdout }, connector, render)
}

func fixtureTUIInput(t *testing.T) (*io.PipeReader, *io.PipeWriter) {
	t.Helper()
	reader, keyboard := io.Pipe()
	t.Cleanup(func() {
		_ = keyboard.Close()
		_ = reader.Close()
	})
	return reader, keyboard
}

func fixtureTUIPipe(t *testing.T, ctx context.Context) (net.Conn, net.Conn) {
	t.Helper()
	conn, peer := net.Pipe()
	t.Cleanup(func() {
		_ = conn.Close()
		_ = peer.Close()
	})
	deadline, _ := ctx.Deadline()
	if err := peer.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	return conn, peer
}

func fixtureTUIConnector(t *testing.T, conn net.Conn) coreConnector {
	t.Helper()
	connector := rejectPersistentCoreCalls(t)
	connector.resolve = resolveCoreEndpoint
	connector.dialOrLaunch = func(context.Context, endpoint.Endpoint, func(context.Context) error) (net.Conn, error) {
		return conn, nil
	}
	return connector
}

func tuiPeerAck(t *testing.T, peer net.Conn, ack localipc.HelloAck) {
	t.Helper()
	frame, err := localipc.ReadFrame(peer)
	if err != nil || !reflect.DeepEqual(frame, tuiOffer) {
		t.Fatalf("TUI hello = %+v, %v, want %+v", frame, err, tuiOffer)
	}
	if err := localipc.WriteFrame(peer, ack); err != nil {
		t.Fatal(err)
	}
}

func tuiPeerResult(t *testing.T, peer net.Conn, method string, params, result any) {
	t.Helper()
	frame, err := localipc.ReadFrame(peer)
	request, ok := frame.(localipc.Request)
	if err != nil || !ok || request.Method != method || !reflect.DeepEqual(request.Params, params) {
		t.Fatalf("received %+v, %v, want %s %+v", frame, err, method, params)
	}
	if err := localipc.WriteFrame(peer, localipc.Result{RequestID: request.RequestID, Value: result}); err != nil {
		t.Fatal(err)
	}
}

func tuiPeerClosed(t *testing.T, peer net.Conn) {
	t.Helper()
	if frame, err := localipc.ReadFrame(peer); frame != nil || !errors.Is(err, io.EOF) {
		t.Fatalf("received %+v, %v, want a closed connection without more frames", frame, err)
	}
}

func TestTUIFlagsAndRedirectedHelp(t *testing.T) {
	for _, prefix := range [][]string{nil, {"tui"}} {
		for _, tc := range []struct {
			flags []string
			want  string
		}{
			{[]string{"--session", strings.ToUpper(fixtureTree)}, "32 lowercase hexadecimal"},
			{[]string{"--session= " + fixtureTree}, "32 lowercase hexadecimal"},
			{[]string{"--session="}, "non-empty session ID"},
			{[]string{"--session", "--continue"}, "not a flag"},
			{[]string{"--session=" + fixtureTree, "--ephemeral"}, "--ephemeral cannot be used"},
			{[]string{"--continue", "--ephemeral"}, "--ephemeral cannot be used"},
			{[]string{"--session=" + fixtureTree, "--continue"}, "use only one"},
			{[]string{"--model=provider/"}, "provider/model format"},
			{[]string{"--model=/model"}, "provider/model format"},
			{[]string{"--model", "--continue"}, "provider/model format"},
			{[]string{"--model", "-provider/model"}, "provider/model format"},
			{[]string{"--mode=PLAN"}, "mode must be plan or agent"},
			{[]string{"--mode="}, "mode must be plan or agent"},
			{[]string{"--config-dir=."}, "flag provided but not defined: -config-dir"},
			{[]string{"--", "extra"}, "usage: starscode tui"},
		} {
			args := slices.Concat(prefix, tc.flags)
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				home := filepath.Join(t.TempDir(), "missing")
				t.Setenv("STARSCODE_HOME", home)
				if err := run(t.Context(), args, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("run(%v) = %v, want %q before the TTY check", args, err, tc.want)
				}
				if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("invalid command touched the configuration directory: %v", err)
				}
			})
		}
		t.Run(strings.Join(prefix, " ")+" help", func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			args := slices.Concat(prefix, []string{"--json", "--help"})
			if err := run(t.Context(), args, &stdout, &stderr); err != nil || stdout.String() != usage || stderr.Len() != 0 {
				t.Fatalf("redirected help = %v, stdout = %q, stderr = %q", err, &stdout, &stderr)
			}
		})
	}
}

func TestTUIRequiresExistingConfigBeforeStartup(t *testing.T) {
	for _, args := range [][]string{nil, {"tui"}, {"--ephemeral"}, {"tui", "--ephemeral"}} {
		for _, exists := range []bool{false, true} {
			home := t.TempDir()
			if !exists {
				home = filepath.Join(home, "missing")
			}
			t.Setenv("STARSCODE_HOME", home)
			connector := defaultCoreConnector()
			if slices.Contains(args, "--ephemeral") {
				connector = rejectPersistentCoreCalls(t)
			} else {
				connector.launch = func(ctx context.Context, dir string) error {
					_, err := launchCore(ctx, dir, func() (string, error) {
						t.Error("looked up the Core executable without configuration")
						return "", errors.New("unexpected Core launch")
					})
					return err
				}
			}
			err := fixtureTUICommand(fixtureTurnContext(t), args, io.Discard, connector, nil)
			if err == nil || !strings.Contains(err.Error(), coreConfigHint) ||
				(!strings.Contains(err.Error(), home) && !strings.Contains(err.Error(), fmt.Sprintf("%q", home))) {
				t.Fatalf("missing config with args %v, dir %q: %v", args, home, err)
			}
			entries, err := os.ReadDir(home)
			if exists && (err != nil || len(entries) != 0) || !exists && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("startup touched the configuration directory: %v, %v", entries, err)
			}
		}
	}
}

func TestTUIHandshakeRequiresOnlyTreeAndRootView(t *testing.T) {
	cases := []struct {
		name, missing, code string
		major, minor        uint32
	}{
		{name: "all", major: 1, minor: 7},
		{name: "minor too low", major: 1, minor: 6, code: "unsupported_command"},
		{name: "another major", major: 2, minor: 7, code: "version_mismatch"},
	}
	for _, cap := range tuiOffer.Capabilities {
		tc := cases[0]
		tc.name, tc.missing = "missing "+cap, cap
		if cap == localipc.RootView || cap == "tree" {
			tc.code = "unsupported_command"
		}
		cases = append(cases, tc)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := fixtureTurnContext(t)
			home := t.TempDir()
			t.Setenv("STARSCODE_HOME", home)
			workspace := t.TempDir()
			t.Chdir(workspace)
			conn, peer := fixtureTUIPipe(t, ctx)
			caps := slices.DeleteFunc(slices.Clone(tuiOffer.Capabilities), func(cap string) bool { return cap == tc.missing })
			render := func(ctx context.Context, cfg tui.CoreConfig) (tui.CoreExit, error) {
				if tc.code != "" {
					return tui.CoreExit{}, errors.New("renderer started after failed negotiation")
				}
				if got := cfg.Client.Negotiated().Capabilities; !slices.Equal(got, caps) {
					t.Errorf("negotiated capabilities = %v, want %v", got, caps)
				}
				checkTUIOptionalGate(t, ctx, cfg, tc.missing)
				_, _, err := cfg.Client.StartTurn(ctx, localipc.StartTurnParams{Workspace: cfg.Workspace, Input: "plain draft"})
				return tui.CoreExit{}, err
			}
			done := make(chan error, 1)
			go func() {
				done <- fixtureTUICommand(ctx, []string{"tui"}, io.Discard, fixtureTUIConnector(t, conn), render)
			}()
			tuiPeerAck(t, peer, localipc.HelloAck{Major: tc.major, Minor: tc.minor, Capabilities: caps, InstanceID: fixtureInstance})
			if tc.code != "" {
				tuiPeerClosed(t, peer)
				assertTurnCode(t, waitForTurnExit(t, done), tc.code)
				if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
					t.Fatalf("rejected handshake wrote files: %v, %v", entries, err)
				}
				return
			}
			tuiPeerResult(t, peer, "start_turn", localipc.StartTurnParams{Workspace: workspace, Input: "plain draft"},
				localipc.StartTurnResult{TreeID: fixtureTree, RunID: fixtureRun})
			if err := waitForTurnExit(t, done); err != nil {
				t.Fatal(err)
			}
			tuiPeerClosed(t, peer)
		})
	}
}

func checkTUIOptionalGate(t *testing.T, ctx context.Context, cfg tui.CoreConfig, missing string) {
	t.Helper()
	c := cfg.Client
	target := localipc.RunParams{TreeID: fixtureTree, RunID: fixtureRun}
	var failures []error
	switch missing {
	case localipc.LatestRoot:
		_, err := c.LatestRoot(ctx, localipc.LatestRootParams{Workspace: cfg.Workspace})
		failures = append(failures, err)
	case localipc.ListRoots:
		_, err := c.ListRoots(ctx, localipc.ListRootsParams{Workspace: cfg.Workspace})
		failures = append(failures, err)
	case localipc.RootHistory:
		_, err := c.RootHistory(ctx, localipc.RootHistoryParams{Workspace: cfg.Workspace, TreeID: fixtureTree, HeadSeq: 1})
		failures = append(failures, err)
	case localipc.HumanInteractions:
		_, detailErr := c.GetInteraction(ctx, localipc.InteractionParams{TreeID: fixtureTree, TaskID: fixtureTree, Kind: localipc.QuestionKind, ID: "1"})
		_, answerErr := c.AnswerQuestion(ctx, localipc.QuestionParams{TreeID: fixtureTree, TaskID: fixtureTree, QuestionID: "1", Answer: "yes"})
		_, approvalErr := c.AnswerApproval(ctx, localipc.ApprovalParams{TreeID: fixtureTree, TaskID: fixtureTree, ApprovalID: "2", Decision: "approve"})
		failures = append(failures, detailErr, answerErr, approvalErr)
	case localipc.TurnSelection, localipc.TurnHandoff:
		prepare := localipc.PrepareHandoffParams{Workspace: cfg.Workspace, TreeID: fixtureTree, Driver: "codex", Model: "desk/model"}
		_, prepareErr := c.PrepareHandoff(ctx, prepare)
		start := localipc.StartTurnParams{Workspace: cfg.Workspace, SessionID: &prepare.TreeID, Input: "handoff",
			Driver: &prepare.Driver, Model: &prepare.Model, Handoff: &localipc.HandoffConfirmation{
				Confirmed: true, BaseSeq: 1, Body: "context", ConfirmationSHA256: strings.Repeat("a", 64),
			},
		}
		_, _, handoffErr := c.StartTurn(ctx, start)
		failures = append(failures, prepareErr, handoffErr)
		if missing == localipc.TurnHandoff {
			_, err := c.GetTurnHandoff(ctx, target)
			failures = append(failures, err)
		} else {
			_, _, err := c.StartTurn(ctx, localipc.StartTurnParams{Workspace: cfg.Workspace, Input: "selected", Mode: new("plan")})
			failures = append(failures, err)
		}
	}
	for _, err := range failures {
		var ipcErr localipc.Error
		if !errors.As(err, &ipcErr) || ipcErr.Code != "unsupported_command" {
			t.Errorf("missing %s = %v, want unsupported_command", missing, err)
		}
	}
}

type tuiDiagnostics func([]byte) (int, error)

func (w tuiDiagnostics) Write(data []byte) (int, error) { return w(data) }

func TestTUIEntryAndTakeoverAfterTerminalRestoration(t *testing.T) {
	writeErr := errors.New("stderr write failed")
	runErr := errors.New("renderer failed after settling the view")
	closeErr := errors.New("transport close failed")
	for _, tc := range []struct {
		name, state, keys string
		args              []string
		target            tui.CoreTarget
		model             string
		mode              driver.Mode
		reconnect         bool
		stderrErr         error
		renderErr         error
		closeErr          error
	}{
		{name: "blank", keys: "\x03"},
		{name: "session", state: "running", keys: "\x03",
			args:   []string{"--session=" + fixtureTree, "--model=provider/vendor/model", "--mode=plan"},
			target: tui.CoreTarget{TreeID: fixtureTree}, model: "provider/vendor/model", mode: driver.Plan},
		{name: "continue and dial-only recovery", state: "running", keys: "/quit\r",
			args: []string{"tui", "--continue", "--mode=agent"}, target: tui.CoreTarget{Continue: true}, mode: driver.Agent, reconnect: true},
		{name: "stderr failure", state: "running", keys: "\x03", stderrErr: writeErr,
			args: []string{"tui", "--session=" + fixtureTree}, target: tui.CoreTarget{TreeID: fixtureTree}},
		{name: "keep first error", state: "running", keys: "\x03", stderrErr: writeErr, renderErr: runErr,
			args: []string{"tui", "--session=" + fixtureTree}, target: tui.CoreTarget{TreeID: fixtureTree}},
		{name: "transport close before stderr failure", state: "running", keys: "\x03", stderrErr: writeErr, closeErr: closeErr,
			args: []string{"tui", "--session=" + fixtureTree}, target: tui.CoreTarget{TreeID: fixtureTree}},
		{name: "terminal", state: "completed", keys: "\x03",
			args: []string{"tui", "--session=" + fixtureTree, "--model=provider/model", "--model="}, target: tui.CoreTarget{TreeID: fixtureTree}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := fixtureTurnContext(t)
			home, workspace := t.TempDir(), t.TempDir()
			t.Setenv("STARSCODE_HOME", home)
			t.Setenv("TERM", "xterm-256color")
			t.Chdir(workspace)
			for name, contents := range map[string]string{"agent.json": "{", "sessions": "old Store path is a file"} {
				if err := os.WriteFile(filepath.Join(home, name), []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			conn, peer := fixtureTUIPipe(t, ctx)
			var closes atomic.Int32
			if tc.closeErr != nil {
				conn = failCoreTransportClose{conn, tc.closeErr, &closes}
			}
			connector := fixtureTUIConnector(t, conn)
			var redials int
			var nextPeer net.Conn
			if tc.reconnect {
				var nextConn net.Conn
				nextConn, nextPeer = fixtureTUIPipe(t, ctx)
				connector.dial = func(_ context.Context, ep endpoint.Endpoint) (net.Conn, error) {
					redials++
					if redials != 1 || ep.ConfigDir() == "" {
						return nil, errors.New("unexpected redial")
					}
					return nextConn, nil
				}
			}
			reader, keyboard := fixtureTUIInput(t)
			var terminal, stderr bytes.Buffer
			render := func(ctx context.Context, cfg tui.CoreConfig) (tui.CoreExit, error) {
				if cfg.ConfigDir != home || cfg.Workspace != workspace || cfg.Target != tc.target ||
					cfg.InitialModel != tc.model || cfg.InitialMode != tc.mode || !cfg.Persistent ||
					cfg.Input != os.Stdin || cfg.Output != os.Stdout {
					t.Errorf("unexpected assembled TUI config: %+v", cfg)
				}
				cfg.Input, cfg.Output = reader, &terminal
				exit, err := tui.RunCore(ctx, cfg)
				if err == nil {
					err = tc.renderErr
				}
				return exit, err
			}
			var writes int
			diagnostics := tuiDiagnostics(func(data []byte) (int, error) {
				writes++
				if !strings.Contains(terminal.String(), ansi.ResetModeAltScreenSaveCursor) {
					t.Error("takeover written before the alternate screen was restored")
				}
				if tc.stderrErr != nil {
					return 0, tc.stderrErr
				}
				return stderr.Write(data)
			})
			done := make(chan error, 1)
			go func() { done <- fixtureTUICommand(ctx, tc.args, diagnostics, connector, render) }()
			ack := localipc.HelloAck{Major: 1, Minor: 7, Capabilities: tuiOffer.Capabilities, InstanceID: fixtureInstance}
			if tc.reconnect {
				ack.Capabilities = slices.DeleteFunc(slices.Clone(ack.Capabilities), func(cap string) bool { return cap == localipc.RootHistory })
			}
			tuiPeerAck(t, peer, ack)
			if tc.target.Continue {
				tuiPeerResult(t, peer, localipc.LatestRoot, localipc.LatestRootParams{Workspace: workspace}, localipc.LatestRootResult{RootID: fixtureTree})
			}
			if tc.state != "" {
				root := localipc.RootViewSnapshot{
					TreeID: fixtureTree, RunID: fixtureRun, State: tc.state, StartSeq: 1, HeadSeq: 1,
					RootReply: localipc.RootReply{Text: "first screen"},
					TreeState: []localipc.TreeNode{{TaskID: fixtureTree, State: tc.state}},
					Selection: localipc.HandoffSelection{Driver: "native", Provider: "test", Model: "test/model", Role: "general",
						RequestedMode: "agent", Mode: "agent", BackendRef: fixtureTree},
				}
				tuiPeerResult(t, peer, localipc.RootView, localipc.RootViewParams{Workspace: workspace, TreeID: fixtureTree}, localipc.RootViewResult{RootView: root})
				tuiPeerResult(t, peer, "subscribe", localipc.SubscribeParams{TreeID: fixtureTree, AfterSeq: 1}, localipc.SubscribeResult{Mode: "replay", HeadSeq: 1})
				if slices.Contains(ack.Capabilities, localipc.RootHistory) {
					tuiPeerResult(t, peer, localipc.RootHistory, localipc.RootHistoryParams{Workspace: workspace, TreeID: fixtureTree, HeadSeq: 1},
						localipc.RootHistoryResult{RootHistory: localipc.RootHistoryPage{
							TreeID: fixtureTree, HeadSeq: 1, NextBeforeSeq: 1, NextAfterSeq: 1,
							Records: []localipc.RootHistoryRecord{{Seq: 1, At: "2026-12-09T00:00:00Z", RunID: fixtureRun, Type: "run.started"}},
						}})
				}
			}
			if tc.reconnect {
				_ = peer.Close()
				peer = nextPeer
				ack.Capabilities = slices.DeleteFunc(slices.Clone(ack.Capabilities), func(cap string) bool { return cap == localipc.ListRoots })
				tuiPeerAck(t, peer, ack)
				tuiPeerResult(t, peer, "subscribe", localipc.SubscribeParams{TreeID: fixtureTree, AfterSeq: 1}, localipc.SubscribeResult{Mode: "replay", HeadSeq: 1})
			}
			go func() { _, _ = io.WriteString(keyboard, tc.keys) }()
			wantErr := tc.renderErr
			if wantErr == nil {
				wantErr = tc.closeErr
			}
			if wantErr == nil {
				wantErr = tc.stderrErr
			}
			if err := waitForTurnExit(t, done); !errors.Is(err, wantErr) {
				t.Fatalf("TUI exit = %v, want %v", err, wantErr)
			}
			tuiPeerClosed(t, peer)
			if tc.closeErr != nil && closes.Load() != 1 {
				t.Fatalf("transport close calls = %d, want 1", closes.Load())
			}
			if tc.reconnect && redials != 1 {
				t.Fatalf("redials = %d, want 1", redials)
			}
			want := ""
			wantWrites := 0
			if tc.state == "running" {
				wantWrites = 1
			}
			if tc.state == "running" && tc.stderrErr == nil {
				want = "starscode attach " + fixtureTree + " " + fixtureRun + "\nstarscode cancel " + fixtureTree + " " + fixtureRun + "\n"
			}
			if stderr.String() != want || writes != wantWrites || strings.Contains(terminal.String(), "starscode attach ") {
				t.Fatalf("takeover diagnostics = %q, want %q; terminal = %q", &stderr, want, &terminal)
			}
			if got, err := os.ReadFile(filepath.Join(home, "sessions")); err != nil || string(got) != "old Store path is a file" {
				t.Fatalf("legacy sessions path = %q, %v", got, err)
			}
		})
	}
}
