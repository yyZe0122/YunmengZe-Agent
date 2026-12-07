package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/core/testdata/codexfixture"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestCodexHostSerialQueueAndBufferedNotifications(t *testing.T) {
	first := fixtureTask(`42`, `{"prompt":"first","independent":true}`)
	first.Fault = "null-namespace"
	second := fixtureTask(`"42"`, `{"prompt":"second","independent":true}`)
	second.CallID = "item-second"
	f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{"queue": {
		Calls: []codexfixture.HostCall{first, second}, Behavior: "interleave", Tokens: 17, Text: "ordered parent text",
	}})
	provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, input string, last providerapi.Message) {
		if input == "first" && last.Role == providerapi.RoleUser {
			writeSelectionReply(w, "", worktreeTool("ask_user", "gate", `{"question":"release first child"}`))
			return
		}
		writeSelectionReply(w, input+" done")
	})
	f.configFor(t, provider.URL, schedulerChat(1, 2, 8, 0), "test/vendor/native", true)
	c, _ := f.open(t, f.log, worktreeTestHooks{})
	run := f.startOfficial(t, c, "queue", nil)
	child := awaitTaskInteraction(t, c, run, localipc.QuestionKind)
	if child.TaskID == run.TreeID || len(taskTreeView(t, c, run.TreeID).TreeState) != 2 {
		t.Fatal("the waiting task did not have exclusive access to the single worker")
	}
	f.awaitMethod(t, "host-queue-sent")
	f.write(t, ".allow-parallel-notices", "continue")
	f.awaitMethod(t, "host-notices-sent")
	if len(codexReplies(t, f.codexCase)) != 0 {
		t.Fatal("server received a response before the parent regained its slot")
	}
	if err := c.AnswerQuestion(localipc.QuestionParams{TreeID: child.TreeID, TaskID: child.TaskID, QuestionID: child.ID, Answer: "go"}); err != nil {
		t.Fatal(err)
	}
	approval := awaitTaskInteraction(t, c, run, localipc.ApprovalKind)
	if approval.TaskID != run.TreeID || len(taskTreeView(t, c, run.TreeID).TreeState) != 2 {
		t.Fatal("second task crossed the queued approval")
	}
	if err := c.AnswerApproval(localipc.ApprovalParams{TreeID: approval.TreeID, TaskID: approval.TaskID, ApprovalID: approval.ID, Decision: "allow"}); err != nil {
		t.Fatal(err)
	}
	question := awaitTaskInteraction(t, c, run, localipc.QuestionKind)
	if question.TaskID != run.TreeID || len(taskTreeView(t, c, run.TreeID).TreeState) != 2 {
		t.Fatal("second task crossed the queued question")
	}
	if err := c.AnswerQuestion(localipc.QuestionParams{TreeID: question.TreeID, TaskID: question.TaskID, QuestionID: question.ID, Answer: "go"}); err != nil {
		t.Fatal(err)
	}
	f.finish(t, run, completed)
	replies := codexReplies(t, f.codexCase)
	var ids []string
	for _, reply := range replies {
		ids = append(ids, reply.ID)
	}
	if !slices.Equal(ids, []string{`42`, `31`, `"qs"`, `"42"`}) || taskReply(t, replies[0])["result"] != "first done" || taskReply(t, replies[3])["result"] != "second done" {
		t.Fatalf("responses did not follow typed IDs and arrival order: %+v", replies)
	}
	var childEnded, resumed, flushed, parentApproval int64
	var deltas strings.Builder
	var usage, samples int
	for _, row := range readCodexTree(t, f.log, run.TreeID) {
		record, err := decodeVersionedTreeRecord(row, interactionVersion)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(row.Payload), codexfixture.RPCSentinel) {
			t.Fatal("Codex projected a private dynamic tool payload")
		}
		switch rec := record.(type) {
		case outputRecord:
			if rec.Event.Type == "task_end" && rec.Event.TaskID == child.TaskID {
				childEnded = row.Seq
			}
			if rec.Event.TaskID == "" {
				switch rec.Event.Type {
				case "delta":
					deltas.WriteString(rec.Event.Text)
				case "usage":
					flushed = row.Seq
					usage += int(rec.Event.Usage.InputTokens)
					samples++
				}
			}
		case taskStateRecord:
			if rec.TaskID == run.TreeID && rec.State == running && childEnded != 0 && resumed == 0 {
				resumed = row.Seq
			}
		case interactionRequestRecord:
			if rec.TaskID == run.TreeID && rec.Kind == localipc.ApprovalKind {
				parentApproval = row.Seq
			}
		}
	}
	if childEnded == 0 || childEnded >= resumed || resumed >= flushed || flushed >= parentApproval ||
		deltas.String() != "ordered parent text" || usage != 17 || samples != 1 {
		t.Fatalf("wrong notification flush: child end %d, parent running %d, usage %d at %d (%d samples), approval %d, text %q",
			childEnded, resumed, usage, flushed, samples, parentApproval, deltas.String())
	}
}

func TestCodexHostRejectsMalformedAndUnownedCalls(t *testing.T) {
	for _, mode := range []string{"arguments", "tool", "namespace", "turn", "thread", "missing-item", "duplicate", "duplicate-rpc-queued", "unregistered", "frame-limit"} {
		t.Run(mode, func(t *testing.T) {
			call := fixtureTask(`"reject"`, fmt.Sprintf(`{"prompt":%q}`, codexfixture.RPCSentinel))
			call.Fault, call.Expect = mode, "rpc error"
			turn := codexfixture.HostTurn{Calls: []codexfixture.HostCall{call}}
			depth, want := 2, failed
			switch mode {
			case "arguments":
				want = completed
				turn.Calls = nil
				for i, args := range []string{`null`, `{"prompt":" "}`, `{"prompt":5}`, `{"prompt":"x","extra":"secret"}`, `{"prompt":"a","prompt":"b"}`, `{"prompt":"x","worktree":null}`} {
					call := fixtureTask(fmt.Sprint(i+1), args)
					call.Expect = "failure"
					turn.Calls = append(turn.Calls, call)
				}
			case "frame-limit":
				turn = codexfixture.HostTurn{Behavior: mode}
			case "unregistered":
				depth = 0
			case "duplicate":
				first := fixtureTask("19", `{"prompt":"first accepted task"}`)
				call.CallID = first.CallID
				turn.Calls = []codexfixture.HostCall{first, call}
				turn.Behavior = mode
			case "duplicate-rpc-queued":
				first := call
				first.Fault, first.Expect = "", ""
				call.Fault = "duplicate"
				turn.Calls = []codexfixture.HostCall{first, call}
				turn.Behavior = mode
			}
			f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{"reject": turn})
			var nativeCalls atomic.Int32
			provider := worktreeProvider(t, func(_ http.ResponseWriter, r *http.Request, _ selectionWireRequest, input string, _ providerapi.Message) {
				nativeCalls.Add(1)
				if input != "first accepted task" {
					t.Errorf("invalid dynamic call reached the Native provider: %s", input)
				}
				<-r.Context().Done()
			})
			f.configFor(t, provider.URL, schedulerChat(1, depth, 8, 0), "test/vendor/native", true)
			c, _ := f.open(t, f.log, worktreeTestHooks{})
			run := f.startOfficial(t, c, "reject", nil)
			finish := f.finish(t, run, want)
			replies := codexReplies(t, f.codexCase)
			rows, _ := codexTaskRecords(t, f, run)
			switch mode {
			case "arguments":
				if len(replies) != len(turn.Calls) {
					t.Fatalf("ordinary argument failures received %d responses", len(replies))
				}
				for _, reply := range replies {
					if body := taskReply(t, reply); body["error"] != "invalid_selection" || body["task_id"] != "" {
						t.Fatalf("wrong ordinary tool error: %+v", body)
					}
				}
			case "frame-limit":
				if len(replies) != 0 || !strings.Contains(finish.Error, "line exceeds") {
					t.Fatalf("oversized request was not rejected by the transport: %+v / %+v", finish, replies)
				}
			case "duplicate-rpc-queued":
				if len(replies) != 1 || replies[0].ID != call.ID || !strings.Contains(replies[0].Text, `"code":-32602`) ||
					!strings.Contains(finish.Error, "repeated a server request ID") ||
					countMethod(f.methods(t), "unexpected-task-reply") != 0 {
					t.Fatalf("duplicate RPC had no single associated error: %+v / %+v", finish, f.trace(t))
				}
			default:
				if len(replies) != 1 || replies[0].ID != call.ID || !strings.Contains(replies[0].Text, `"code":-3260`) {
					t.Fatalf("expected one associated RPC error: %+v", replies)
				}
			}
			if mode == "duplicate" {
				if len(rows) > 1 || nativeCalls.Load() > 1 {
					t.Fatal("duplicate call ID triggered a second host dispatch")
				}
			} else if len(rows) != 0 || nativeCalls.Load() != 0 {
				t.Fatal("invalid dynamic request dispatched a host task")
			}
			if strings.Contains(finish.Error, codexfixture.RPCSentinel) {
				t.Fatalf("protocol failure leaked task arguments: %+v", finish)
			}
			if view := taskTreeView(t, c, run.TreeID); len(view.Pending) != 0 {
				t.Fatalf("invalid callback left an active wait: %+v", view.Pending)
			}
		})
	}
}

func TestCodexHostDuplicateRPCDoesNotResendWrittenReply(t *testing.T) {
	call := fixtureTask("19", `{"prompt":"child"}`)
	f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{"run": {
		Calls: []codexfixture.HostCall{call}, Behavior: "duplicate-rpc-written",
	}})
	provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, _ string, _ providerapi.Message) {
		writeSelectionReply(w, "child done")
	})
	f.configFor(t, provider.URL, schedulerChat(1, 2, 8, 0), "test/vendor/native", true)
	c, _ := f.open(t, f.log, worktreeTestHooks{})
	run := f.startOfficial(t, c, "run", nil)
	finish := f.finish(t, run, failed)
	replies := codexReplies(t, f.codexCase)
	admissions, _ := codexTaskRecords(t, f, run)
	if len(admissions) != 1 || len(replies) != 1 || replies[0].ID != call.ID || taskReply(t, replies[0])["result"] != "child done" ||
		!strings.Contains(finish.Error, "repeated a server request ID") || countMethod(f.methods(t), "unexpected-task-reply") != 0 {
		t.Fatalf("duplicate RPC resent a complete response: %+v / %+v", finish, f.trace(t))
	}
}

func TestCodexHostDoesNotReplyWhenParentRunningCommitFails(t *testing.T) {
	f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{"run": {
		Calls: []codexfixture.HostCall{fixtureTask(`"handoff"`, `{"prompt":"child"}`)},
	}})
	provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, _ string, _ providerapi.Message) {
		writeSelectionReply(w, "child result")
	})
	f.configFor(t, provider.URL, schedulerChat(1, 2, 8, 0), "test/vendor/native", true)
	var waitingParent string
	var recoveryFault atomic.Bool
	hook := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
		if typ == taskState {
			var state taskStateRecord
			if err := json.Unmarshal(raw, &state); err != nil {
				return session.TreeEvent{}, err
			}
			if state.State == waiting && state.TaskID == id {
				waitingParent = id
			}
			if state.State == running && state.TaskID == waitingParent {
				recoveryFault.Store(true)
				return session.TreeEvent{}, session.ErrInvalidTreeInput
			}
		}
		return f.log.AppendEvent(ctx, id, seq, typ, raw)
	}}
	c, _ := f.open(t, hook, worktreeTestHooks{})
	run := f.startOfficial(t, c, "run", nil)
	finish := f.finish(t, run, failed)
	if !recoveryFault.Load() || !strings.Contains(finish.Error, "storage_error") || len(codexReplies(t, f.codexCase)) != 0 {
		t.Fatalf("failed parent recovery got a tool result: %+v / %+v", finish, f.trace(t))
	}
	_, output := codexTaskRecords(t, f, run)
	if ends := taskOutput(output, "task_end"); len(ends) != 1 || ends[0].Event.State != driver.TaskCompleted {
		t.Fatalf("settled child was changed by parent recovery failure: %+v", ends)
	}
	if pending := taskTreeView(t, c, run.TreeID).Pending; len(pending) != 0 {
		t.Fatalf("parent recovery failure left pending work: %+v", pending)
	}
}

func TestCodexHostSingleBranchCancellationPreservesNextTask(t *testing.T) {
	first := fixtureTask("1", `{"prompt":"cancel just this child"}`)
	first.Expect = "failure"
	f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{"run": {
		Calls: []codexfixture.HostCall{first, fixtureTask("2", `{"prompt":"next child"}`)},
	}})
	provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, _ selectionWireRequest, input string, _ providerapi.Message) {
		if input == "cancel just this child" {
			writeSelectionReply(w, "", worktreeTool("ask_user", "asked", `{"question":"wait until cancelled"}`))
			return
		}
		writeSelectionReply(w, "healthy result")
	})
	f.configFor(t, provider.URL, schedulerChat(1, 2, 8, 0), "test/vendor/native", true)
	c, _ := f.open(t, f.log, worktreeTestHooks{})
	run := f.startOfficial(t, c, "run", nil)
	p := awaitTaskInteraction(t, c, run, localipc.QuestionKind)
	detail, err := c.GetInteraction(p)
	if err != nil {
		t.Fatal(err)
	}
	entry := detail.Interaction.Lineage[1]
	if err := c.CancelSubtree(ParentRef{TreeID: run.TreeID, RunID: run.RunID, TaskID: entry.TaskID, Seq: entry.AdmissionSeq}); err != nil {
		t.Fatal(err)
	}
	f.finish(t, run, completed)
	replies := codexReplies(t, f.codexCase)
	if len(replies) != 2 || taskReply(t, replies[0])["error"] != "cancelled" || taskReply(t, replies[0])["task_id"] != p.TaskID ||
		taskReply(t, replies[1])["result"] != "healthy result" {
		t.Fatalf("branch cancellation damaged the healthy task: %+v", replies)
	}
	_, outputs := codexTaskRecords(t, f, run)
	ends := taskOutput(outputs, "task_end")
	if len(ends) != 2 || ends[0].Event.State != driver.TaskCancelled || ends[1].Event.State != driver.TaskCompleted ||
		len(taskTreeView(t, c, run.TreeID).Pending) != 0 {
		t.Fatalf("wrong terminal states after branch cancellation: %+v", ends)
	}
	if _, err := c.GetInteraction(p); !errors.Is(err, errInteractionNotPending) {
		t.Fatalf("cancelled child kept a pending question: %v", err)
	}
}
