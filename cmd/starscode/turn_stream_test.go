package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/core"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

func fixtureRules(t *testing.T, start int64) func(localipc.TurnRulesParams) (localipc.TurnRulesResult, error) {
	t.Helper()
	return func(p localipc.TurnRulesParams) (localipc.TurnRulesResult, error) {
		if p != (localipc.TurnRulesParams{TreeID: fixtureTree, RunID: fixtureRun, AfterSeq: 0}) {
			t.Errorf("turn_rules parameters = %+v", p)
		}
		return localipc.TurnRulesResult{{TaskID: fixtureTree, StartSeq: start, State: localipc.RulesUnrecorded}}, nil
	}
}

func fixtureRunResult(localipc.StartTurnParams) (localipc.StartTurnResult, error) {
	return localipc.StartTurnResult{TreeID: fixtureTree, RunID: fixtureRun}, nil
}

func seedFixtureTree(t *testing.T, server *localipc.Server, head int64) {
	t.Helper()
	if err := server.Seed(fixtureTree, head, localipc.TreeView{TreeID: fixtureTree, Seq: head}); err != nil {
		t.Fatal(err)
	}
}

func publishTurnFixture(t *testing.T, server *localipc.Server, seq int64, kind string, body any, view localipc.TreeView) {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Error(err)
		return
	}
	view.Seq, view.TreeID = seq, fixtureTree
	event := localipc.TreeEvent{TreeID: fixtureTree, Seq: seq, At: "2026-12-09T00:00:00Z", Type: kind, Payload: payload}
	if err := server.Publish(fixtureTree, event, view); err != nil {
		t.Error(err)
	}
}

func publishFixtureDriver(t *testing.T, server *localipc.Server, seq int64, run string, event driver.Event) {
	t.Helper()
	publishTurnFixture(t, server, seq, "driver.event", map[string]any{"run_id": run, "event": event}, localipc.TreeView{})
}

func publishFixtureFinish(t *testing.T, server *localipc.Server, seq int64, run, state string) {
	t.Helper()
	publishTurnFixture(t, server, seq, "run.finished", map[string]string{"run_id": run, "state": state}, localipc.TreeView{})
}

func seedFinishedTurn(t *testing.T, server *localipc.Server) {
	t.Helper()
	seedFixtureTree(t, server, 1)
	publishFixtureDriver(t, server, 2, fixtureRun, driver.Event{Type: "delta", Text: "root text"})
	publishFixtureFinish(t, server, 3, fixtureRun, "completed")
}

func fixtureTurnContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestCLIStreamFollowsOnlyTheReceivedTurn(t *testing.T) {
	for _, jsonMode := range []bool{false, true} {
		name := "text"
		if jsonMode {
			name = "json"
		}
		t.Run(name, func(t *testing.T) {
			const start = 300
			server := newFixtureTurnServer(t, fixtureInstance, fixtureTurnHost{start: fixtureRunResult, rules: fixtureRules(t, start)})
			seedFixtureTree(t, server, start)
			publishFixtureDriver(t, server, start+1, fixtureOtherRun, driver.Event{Type: "delta", Text: "old root"})
			publishFixtureFinish(t, server, start+2, fixtureOtherRun, "failed")
			publishFixtureDriver(t, server, start+3, fixtureRun, driver.Event{Type: "delta", Text: "root "})
			publishFixtureDriver(t, server, start+4, fixtureRun, driver.Event{Type: "assistant_end"})
			publishFixtureDriver(t, server, start+5, fixtureRun, driver.Event{TaskID: fixtureChild, Type: "delta", Text: "child"})
			publishFixtureDriver(t, server, start+6, fixtureRun, driver.Event{TaskID: fixtureChild, Type: "tool_start", Tool: "read"})
			publishFixtureDriver(t, server, start+7, fixtureRun, driver.Event{Type: "info", Text: "diagnostic"})
			publishFixtureDriver(t, server, start+8, fixtureRun, driver.Event{Type: "delta", Text: "answer"})
			publishFixtureDriver(t, server, start+9, fixtureRun, driver.Event{Type: "assistant_end"})
			publishFixtureFinish(t, server, start+10, fixtureRun, "completed")
			publishFixtureDriver(t, server, start+11, fixtureOtherRun, driver.Event{Type: "delta", Text: "new root"})
			var out, diagnostics bytes.Buffer
			args := []string{"--session", fixtureTree, "objective"}
			if jsonMode {
				args = append([]string{"--json"}, args...)
			}
			err := runTurnCommand(fixtureTurnContext(t), "run", args, &out, &diagnostics, fixtureTurnOpen(t, server))
			if err != nil {
				t.Fatalf("run = %v, stdout = %q, stderr = %q", err, out.String(), diagnostics.String())
			}
			got := runReceipt(t, diagnostics.String())
			if got.TreeID != fixtureTree || got.RunID != fixtureRun {
				t.Fatalf("receipt = %+v", got)
			}
			if !jsonMode {
				if out.String() != "root answer\n" || diagnostics.String() != "tree_id="+fixtureTree+" run_id="+fixtureRun+"\n[read]\ndiagnostic\n" {
					t.Fatalf("stdout = %q, stderr = %q", out.String(), diagnostics.String())
				}
				return
			}
			want := []map[string]any{
				{"type": "session", "id": fixtureTree}, {"type": "delta", "text": "root "}, {"type": "assistant_end"},
				{"type": "delta", "task_id": fixtureChild, "text": "child"}, {"type": "tool_start", "tool": "read", "task_id": fixtureChild},
				{"type": "info", "text": "diagnostic"}, {"type": "delta", "text": "answer"}, {"type": "assistant_end"},
				{"type": "done", "session_id": fixtureTree},
			}
			if events := readRunJSONLines(t, out.String()); !reflect.DeepEqual(events, want) {
				t.Fatalf("unexpected JSON events: %s", out.String())
			}
		})
	}
}

func TestCLISilentSubscriptionReportsTreeCommitFailure(t *testing.T) {
	release := make(chan struct{})
	home, workspace := configureRunTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		startGatedProviderTurn(w)
		select {
		case <-release:
			writeRunTestStream(w, `{"content":"uncommittable"}`, "stop")
		case <-r.Context().Done():
		}
	})
	ctx := fixtureTurnContext(t)
	server, err := core.Start(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	connection, err := openCoreConnection(ctx, home, false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestCoreConnection(t, connection)
	client, err := openTurnIPC(ctx, connection.conn)
	if err != nil {
		t.Fatal(err)
	}
	defer client.close()
	target, err := startTurn(client, connection, workspace, agentRunOptions{objective: "objective"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	first := &notifiedTurnOutput{first: make(chan struct{})}
	var diagnostics bytes.Buffer
	stream := turnStream{target: target, out: newTurnOutput(ctx, first), diagnostics: newTurnOutput(ctx, &diagnostics)}
	done := make(chan error, 1)
	go func() { done <- stream.follow(client, false, false, 20*time.Millisecond) }()
	waitTurnOutput(t, ctx, first)

	// The first event reached the subscriber. Break the disposable log's
	// commit metadata before the next append, leaving the IPC connection open.
	head := filepath.Join(home, "platform", "v2", "trees", target.TreeID, "commit.json")
	if err := os.WriteFile(head, []byte("corrupt commit metadata"), 0o600); err != nil {
		t.Fatal(err)
	}
	close(release)
	assertTurnCode(t, waitForTurnExit(t, done), "storage_error")
	if first.String() != "first " {
		t.Fatalf("stream after failed commit = %q", first.String())
	}
}

func TestCLISilentSubscriptionKeepsFollowingAndPreservesFrameOrder(t *testing.T) {
	for _, tc := range []struct {
		name          string
		terminalFrame bool
		statusError   bool
	}{
		{name: "status only"},
		{name: "terminal frame before receipt", terminalFrame: true},
		{name: "error receipt after queued output", statusError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := localipc.RunParams{TreeID: fixtureTree, RunID: fixtureRun}
			var checks atomic.Int32
			var server *localipc.Server
			host := fixtureTurnHost{
				rules: fixtureRules(t, 1),
				status: func(p localipc.RunParams) (localipc.StatusResult, error) {
					if p != target {
						t.Errorf("status target = %+v", p)
					}
					if checks.Add(1) == 1 {
						return localipc.StatusResult{State: "running"}, nil
					}
					publishFixtureDriver(t, server, 2, fixtureRun, driver.Event{Type: "delta", Text: "late "})
					publishFixtureDriver(t, server, 3, fixtureRun, driver.Event{Type: "delta", Text: "output"})
					if tc.statusError {
						return localipc.StatusResult{}, localipc.CommandError("storage_error")
					}
					if tc.terminalFrame {
						publishTurnFixture(t, server, 4, "run.finished",
							map[string]string{"run_id": fixtureRun, "state": "failed", "error": "committed failure"}, localipc.TreeView{})
						return localipc.StatusResult{State: "failed"}, nil
					}
					return localipc.StatusResult{State: "completed"}, nil
				},
			}
			server = newFixtureTurnServer(t, fixtureInstance, host)
			seedFixtureTree(t, server, 1)
			ctx := fixtureTurnContext(t)
			client, err := openTurnIPC(ctx, connectFixtureTurnServer(t, server, false))
			if err != nil {
				t.Fatal(err)
			}
			defer client.close()
			var out, diagnostics bytes.Buffer
			stream := turnStream{target: target, out: newTurnOutput(ctx, &out), diagnostics: newTurnOutput(ctx, &diagnostics)}
			err = stream.follow(client, false, false, 20*time.Millisecond)
			wantOut := "late output\n"
			if tc.statusError {
				wantOut = "late output"
			}
			if checks.Load() != 2 || out.String() != wantOut {
				t.Fatalf("status checks = %d, stdout = %q, want %q, error = %v", checks.Load(), out.String(), wantOut, err)
			}
			switch {
			case tc.statusError:
				var reply localipc.Error
				if !errors.As(err, &reply) || reply.Code != "storage_error" {
					t.Fatalf("status error receipt = %v, want storage_error", err)
				}
			case tc.terminalFrame:
				if err == nil || err.Error() != "committed failure" {
					t.Fatalf("terminal frame detail = %v", err)
				}
			default:
				if err != nil || !strings.Contains(diagnostics.String(), "state=completed") {
					t.Fatalf("status-only terminal = %v, stderr = %q", err, diagnostics.String())
				}
			}
		})
	}
}

func TestCLISnapshotChecksTheTargetAfterReceipt(t *testing.T) {
	for _, test := range []struct {
		name       string
		byteLimit  bool
		jsonMode   bool
		terminated bool
	}{
		{name: "frame eviction with live pending items"},
		{name: "byte eviction fails active JSON", byteLimit: true, jsonMode: true},
		{name: "newer turn snapshot is never shown", terminated: true},
		{name: "newer turn snapshot still fails JSON", byteLimit: true, jsonMode: true, terminated: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var queries, interactions atomic.Int32
			var server *localipc.Server
			head := int64(68)
			var filler any
			if test.byteLimit {
				head, filler = 8, strings.Repeat("x", 750<<10)
			}
			view := localipc.TreeView{
				PartialText: []localipc.PartialText{
					{TaskID: fixtureTree, Text: "snapshot root ", Truncated: true}, {TaskID: fixtureChild, Text: "snapshot child"},
				},
				Pending: []localipc.Pending{
					{TaskID: fixtureTree, Kind: localipc.ApprovalKind, ID: "keep"},
					{TaskID: fixtureTree, Kind: localipc.ApprovalKind, ID: "gone"},
					{TaskID: fixtureTree, Kind: localipc.ApprovalKind, ID: "other"},
				},
			}
			host := fixtureTurnHost{
				rules: fixtureRules(t, 1),
				status: func(p localipc.RunParams) (localipc.StatusResult, error) {
					if p.TreeID != fixtureTree || p.RunID != fixtureRun {
						t.Errorf("status target = %+v", p)
					}
					if queries.Add(1) == 1 {
						return localipc.StatusResult{State: "running"}, nil
					}
					if test.terminated {
						publishFixtureDriver(t, server, head+1, fixtureOtherRun, driver.Event{Type: "delta", Text: "newer live turn"})
						return localipc.StatusResult{State: "completed"}, nil
					}
					if !test.jsonMode {
						ids := []string{"keep", "question", "gone-live"}
						for i, id := range ids {
							kind, task := localipc.ApprovalKind, fixtureTree
							if id == "question" {
								kind, task = localipc.QuestionKind, fixtureChild
							}
							publishTurnFixture(t, server, head+int64(i)+1, "interaction.requested",
								map[string]string{"run_id": fixtureRun, "task_id": task, "kind": kind, "id": id}, localipc.TreeView{})
						}
						publishFixtureDriver(t, server, head+int64(len(ids))+1, fixtureRun, driver.Event{Type: "delta", Text: "live tail"})
						publishFixtureFinish(t, server, head+int64(len(ids))+2, fixtureRun, "completed")
					}
					return localipc.StatusResult{State: "running"}, nil
				},
				interaction: func(p localipc.InteractionParams) (localipc.InteractionResult, error) {
					interactions.Add(1)
					if p.TreeID != fixtureTree || p.TaskID != fixtureTree && p.TaskID != fixtureChild {
						t.Errorf("interaction target = %+v", p)
					}
					detail := localipc.InteractionDetail{InteractionParams: p, RunID: fixtureRun, Lineage: []localipc.LineageEntry{{TaskID: fixtureTree, AdmissionSeq: 1}}}
					switch p.ID {
					case "gone", "gone-live":
						return localipc.InteractionResult{}, localipc.CommandError("interaction_not_pending")
					case "other":
						detail.RunID, detail.Summary = fixtureOtherRun, "private to another turn"
						detail.Effects = new(uint8(1))
					case "keep":
						detail.Summary, detail.Effects = "write requested", new(uint8(1))
					case "question":
						detail.Question, detail.Multiple = "Which option?", new(false)
						detail.Lineage = append(detail.Lineage, localipc.LineageEntry{TaskID: fixtureChild, AdmissionSeq: 2})
					default:
						t.Errorf("unexpected pending ID %s", p.ID)
					}
					return localipc.InteractionResult{Interaction: detail}, nil
				},
			}
			server = newFixtureTurnServer(t, fixtureInstance, host)
			seedFixtureTree(t, server, 1)
			for seq := int64(2); seq <= head; seq++ {
				publishTurnFixture(t, server, seq, "fixture.event", filler, view)
			}
			var out, diagnostics bytes.Buffer
			args := []string{fixtureTree, fixtureRun}
			if test.jsonMode {
				args = append([]string{"--json"}, args...)
			}
			err := runTurnCommand(fixtureTurnContext(t), "attach", args, &out, &diagnostics, fixtureTurnOpen(t, server))
			if queries.Load() != 2 {
				t.Fatalf("status queries = %d, want one before and one after snapshot", queries.Load())
			}
			switch {
			case test.jsonMode:
				if !errors.Is(err, errIncompleteTurnStream) || strings.Contains(out.String(), "snapshot") {
					t.Fatalf("evicted JSON stream = %q, stderr = %q, error = %v", out.String(), diagnostics.String(), err)
				}
				events := readRunJSONLines(t, out.String())
				if test.terminated {
					if len(events) != 2 || events[1]["type"] != "done" || events[1]["error"] != errIncompleteTurnStream.Error() || interactions.Load() != 0 {
						t.Fatalf("terminal JSON snapshot events = %v", events)
					}
				} else if len(events) != 1 || events[0]["type"] != "session" || interactions.Load() != 3 ||
					!strings.Contains(diagnostics.String(), "Pending approval keep: write requested") {
					t.Fatalf("active JSON snapshot events = %v", events)
				}
			case test.terminated:
				if err != nil || out.Len() != 0 || !strings.Contains(diagnostics.String(), "state=completed") || interactions.Load() != 0 {
					t.Fatalf("newer snapshot = %q, stderr = %q, error = %v", out.String(), diagnostics.String(), err)
				}
			default:
				if err != nil || out.String() != "snapshot root live tail\n" || interactions.Load() != 5 {
					t.Fatalf("snapshot and live stream = %q, stderr = %q, error = %v, interactions = %d", out.String(), diagnostics.String(), err, interactions.Load())
				}
				stderr := diagnostics.String()
				if !strings.Contains(stderr, "Truncated") || strings.Count(stderr, "Pending approval keep: write requested") != 1 ||
					!strings.Contains(stderr, "Pending question question: Which option?") || strings.Contains(stderr, "private to another turn") || strings.Contains(stderr, "gone") {
					t.Fatalf("snapshot pending diagnostics = %q", stderr)
				}
			}
		})
	}
}
