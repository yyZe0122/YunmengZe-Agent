package core

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestClaudeCoreRootAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, code                 string
		mode, role                 *string
		steps                      int
		ephemeral, noMCP, noBridge bool
	}{
		{name: "plan", code: "strict_plan_unsupported", mode: new("plan")},
		{name: "explore", code: "strict_plan_unsupported", role: new("explore")},
		{name: "finite steps", code: "step_limit_unsupported", steps: 1},
		{name: "missing MCP permission", code: "permission_unsupported", noMCP: true},
		{name: "missing bridge", code: "approval_unavailable", noBridge: true},
		{name: "ephemeral", code: "config_error", ephemeral: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaudeCase(t, nil)
			f.configure(t, schedulerChat(1, 2, 12, tc.steps), !tc.noMCP)
			var log treeLog = f.log
			if tc.ephemeral {
				log = session.NewMemoryTreeLog()
				writeCoreRule(t, f.work, ".starscode/AGENTS.md", "<!-- starscode:end -->")
			}
			c := f.open(t, log)
			if tc.noBridge {
				c.bindInteractions = nil
			}
			peer := claudePeer(t, c)
			params := f.params("rejected turn", nil)
			params.Mode, params.Role = tc.mode, tc.role
			handoffWireError(t, callWire(t, peer, "reject", "start_turn", params), "reject", tc.code)
			if _, err := os.Stat(f.authRoot(claudeInstance)); !errors.Is(err, os.ErrNotExist) || len(f.events(t, "")) != 0 {
				t.Fatalf("refused selection reached authentication setup or the executable: %v", err)
			}
			if tc.ephemeral {
				if err := os.Remove(filepath.Join(f.work, ".starscode", "AGENTS.md")); err != nil {
					t.Fatal(err)
				}
				source := handoffStart(t, peer, "native", f.nativeParams("source", nil))
				finishClaudeCase(t, c, peer, source, completed)
				to := f.switchParams(source.TreeID, claude.ID, claudeModel, new(handoffSentinel))
				handoffWireError(t, callWire(t, peer, "prepare", localipc.PrepareHandoff, to), "prepare", "config_error")
				if len(f.events(t, "")) != 0 {
					t.Fatal("refused ephemeral handoff reached the executable")
				}
			}
		})
	}
}

func TestClaudeIPCApprovalYieldsAndResumes(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(map[bool]string{false: "reacquire slot", true: "absolute deadline"}[timeout], func(t *testing.T) {
			entered, unblock := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(unblock) })
			f := newClaudeCase(t, func(w http.ResponseWriter, input string, _ providerapi.Message) {
				if input == "occupy the released slot" {
					close(entered)
					<-unblock
				}
				writeSelectionReply(w, "Native reply")
			})
			defer release()
			script := claudeApprovalScript()
			script = append(script, claudeAction{Wait: "buffer-output"}, claudeAction{Frame: claudeFrame{"type": "assistant", "session_id": "$root", "message": claudeFrame{
				"role": "assistant", "content": []claudeFrame{{"type": "text", "text": "buffered Claude output"}},
			}}}, claudeAction{Signal: "buffer-output-sent"}, claudeAction{Reply: "shell", Effect: "core-approval"})
			script = append(script, claudeRequest("question", "AskUserQuestion", claudeFrame{"questions": []claudeFrame{{
				"question": claudeQuestion, "header": "Choice", "multiSelect": false, "options": []claudeFrame{
					{"label": "Choice; one", "description": "First"}, {"label": "Choice two", "description": "Second"},
				},
			}}})...)
			f.script(t, append(script, claudeAction{Reply: "question"}, claudeResult("completed"))...)
			c := f.open(t, f.log)
			caps := []string{"tree", localipc.TurnSelection, localipc.HumanInteractions, localipc.TurnDeadline}
			a, _ := dialClaudePeer(t, c, 4, caps...)
			params := f.params("Claude root", nil)
			if timeout {
				params.TimeoutMS = new(3500)
			}
			run := handoffStart(t, a, "start", params)
			pending := awaitTaskInteraction(t, c, run, localipc.ApprovalKind)
			_ = a.Close()
			b, _ := dialClaudePeer(t, c, 4, caps...)
			detail := resultWire[localipc.InteractionResult](t, callWire(t, b, "takeover", localipc.GetInteraction, pending), "takeover").Interaction
			firstSeq := readTree(t, f.log, run.TreeID)[0].Seq
			if detail.RunID != run.RunID || detail.Effects == nil || *detail.Effects != uint8(driver.Shell) ||
				!slices.Equal(detail.Lineage, []localipc.LineageEntry{{TaskID: run.TreeID, AdmissionSeq: firstSeq}}) ||
				strings.Contains(detail.Summary, claudeCommand) {
				t.Fatalf("wrong approval detail after reconnect: %+v", detail)
			}
			blocker := handoffStart(t, b, "blocker", f.nativeParams("occupy the released slot", nil))
			select {
			case <-entered:
			case <-time.After(8 * time.Second):
				t.Fatal("Native did not acquire the slot released by Claude")
			}
			f.write(t, "fixture-buffer-output", "send output while Claude is waiting")
			awaitClaudeCondition(t, "fixture output during approval", func() bool { return len(f.events(t, "buffer-output-sent")) == 1 })

			method, allow := answerParams(pending, "allow")
			_, deny := answerParams(pending, "deny")
			if !timeout {
				for _, minor := range []uint32{3, 4} {
					var offered []string
					if minor == 3 {
						offered = []string{localipc.HumanInteractions}
					}
					assertClaudeUnsupported(t, c, minor, offered, localipc.GetInteraction, pending)
					assertClaudeUnsupported(t, c, minor, offered, method, deny)
				}
			}
			a, _ = dialClaudePeer(t, c, 4, caps...)
			if err := a.Send("choose-allow", method, allow); err != nil {
				t.Fatal(err)
			}
			if err := b.Send("choose-deny", method, deny); err != nil {
				t.Fatal(err)
			}
			allowFrame, denyFrame := readWire(t, a), readWire(t, b)
			winner, winning, changed, behavior := "choose-allow", allow, deny, "allow"
			if _, ok := denyFrame.(localipc.Result); ok {
				resultWire[localipc.Empty](t, denyFrame, "choose-deny")
				handoffWireError(t, allowFrame, "choose-allow", "interaction_not_pending")
				winner, winning, changed, behavior = "choose-deny", deny, allow, "deny"
			} else {
				resultWire[localipc.Empty](t, allowFrame, "choose-allow")
				handoffWireError(t, denyFrame, "choose-deny", "interaction_not_pending")
			}
			resultWire[localipc.Empty](t, callWire(t, b, winner, method, winning), winner)
			handoffWireError(t, callWire(t, b, winner, method, changed), winner, "request_id_conflict")

			view := taskTreeView(t, c, run.TreeID)
			if view.TreeState[0].State != queued || len(view.Pending) != 0 || len(view.PartialText) != 0 || len(f.decisions(t)) != 0 {
				t.Fatalf("consumption ran in the occupied slot: %+v", view)
			}
			if timeout {
				requireClaudeReclaimed(t, finishClaudeCase(t, c, b, run, cancelled))
				if len(f.decisions(t)) != 0 {
					t.Fatal("wall deadline sent a late native decision")
				}
				rows := readTree(t, f.log, run.TreeID)
				if countMethod(eventKinds(rows), interactionAnswered) != 1 || countMethod(eventKinds(rows), taskCancel) != 1 ||
					!slices.ContainsFunc(rows, func(row session.TreeEvent) bool {
						var cancellation taskCancelRecord
						return row.Type == taskCancel && json.Unmarshal(row.Payload, &cancellation) == nil && cancellation.Reason == cancelDeadline
					}) {
					t.Fatal("deadline did not retain the consumed decision and cancel the queued invocation")
				}
			}
			release()
			finishClaudeCase(t, c, b, blocker, completed)
			if timeout {
				return
			}
			question := awaitTaskInteraction(t, c, run, localipc.QuestionKind)
			detail = resultWire[localipc.InteractionResult](t, callWire(t, b, "question", localipc.GetInteraction, question), "question").Interaction
			if !strings.Contains(detail.Question, claudeQuestion) || detail.Multiple == nil || *detail.Multiple ||
				!slices.Equal(detail.Options, []string{"Choice; one", "Choice two"}) {
				t.Fatalf("wrong question detail: %+v", detail)
			}
			method, answer := answerParams(question, claudeAnswer)
			resultWire[localipc.Empty](t, callWire(t, b, "answer", method, answer), "answer")
			requireClaudeReclaimed(t, finishClaudeCase(t, c, b, run, completed))
			replies := f.decisions(t)
			if len(replies) != 2 || replies[0].ResponseID != "shell" || replies[1].ResponseID != "question" ||
				!strings.Contains(string(replies[0].Reply), `"behavior":"`+behavior+`"`) ||
				!strings.Contains(string(replies[1].Reply), `"`+claudeQuestion+`":"`+claudeAnswer+`"`) {
				t.Fatalf("wrong native replies: %+v", replies)
			}
			effect, err := os.ReadFile(filepath.Join(f.work, "fixture-effect-core-approval"))
			if behavior == "allow" && (err != nil || string(effect) != "executed\n") ||
				behavior == "deny" && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("fixture effect for %s = %q (%v)", behavior, effect, err)
			}
			rows := readTree(t, f.log, run.TreeID)
			if countMethod(eventKinds(rows), interactionAnswered) != 2 || countMethod(eventKinds(rows), interactionRequested) != 2 {
				t.Fatal("competing decisions published an extra ledger entry")
			}
			for _, row := range rows {
				for _, secret := range []string{claudeCommand, claudeQuestion, claudeAnswer} {
					if strings.Contains(string(row.Payload), secret) {
						t.Fatalf("private interaction content was journaled in %s", row.Type)
					}
				}
			}
			if got := taskTreeView(t, c, run.TreeID).PartialText; len(got) != 1 || got[0].Text != "buffered Claude output" {
				t.Fatalf("buffered output was lost or published out of order: %+v", got)
			}
		})
	}
}

func TestClaudeChildAdmissionHasNoSideEffects(t *testing.T) {
	for _, tc := range []struct {
		name, code                 string
		mode                       driver.Mode
		steps                      int
		noMCP, noBridge, ephemeral bool
		edit                       func(*NodeSpec)
	}{
		{name: "read-only ancestor", mode: driver.Plan, code: "strict_plan_unsupported"},
		{name: "requested plan", edit: func(s *NodeSpec) { s.Selection.RequestedMode = driver.Plan }, code: "strict_plan_unsupported"},
		{name: "inferred explore", edit: func(s *NodeSpec) { s.Selection.Driver, s.Selection.Role = "", driver.RoleExplore }, code: "strict_plan_unsupported"},
		{name: "missing MCP", noMCP: true, code: "permission_unsupported"},
		{name: "missing write", edit: func(s *NodeSpec) { s.Permission = new(driver.Shell | driver.MCP) }, code: "permission_unsupported"},
		{name: "explicit worktree", edit: func(s *NodeSpec) { s.Worktree = new(true) }, code: "permission_unsupported"},
		{name: "inferred worktree", edit: func(s *NodeSpec) { s.Selection.Driver, s.Worktree = "", new(true) }, code: "permission_unsupported"},
		{name: "limited ancestor", steps: 4, code: "step_limit_unsupported"},
		{name: "limited request", edit: func(s *NodeSpec) { s.Budget.Steps = new(1) }, code: "step_limit_unsupported"},
		{name: "budget exhausted", steps: 1, code: "task_budget_exceeded"},
		{name: "steps exceed budget", steps: 2, edit: func(s *NodeSpec) { s.Budget.Steps = new(3) }, code: "task_budget_exceeded"},
		{name: "duration exceeds budget", edit: func(s *NodeSpec) { s.Budget.Duration = new(time.Hour) }, code: "task_budget_exceeded"},
		{name: "approval unavailable", noBridge: true, code: "approval_unavailable"},
		{name: "ephemeral", ephemeral: true, code: "config_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, unblock := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(unblock) })
			f := newClaudeCase(t, func(w http.ResponseWriter, _ string, _ providerapi.Message) {
				close(entered)
				<-unblock
				writeSelectionReply(w, "Native reply")
			})
			defer release()
			f.configure(t, schedulerChat(1, 2, 12, tc.steps), !tc.noMCP)
			var log treeLog = f.log
			if tc.ephemeral {
				log = session.NewMemoryTreeLog()
			}
			c := f.open(t, log)
			if tc.noBridge {
				c.bindInteractions = nil
			}
			peer := claudePeer(t, c)
			params := f.nativeParams("running parent", nil)
			if tc.mode != "" {
				params.Mode = new(string(tc.mode))
			}
			run := handoffStart(t, peer, "start", params)
			select {
			case <-entered:
			case <-time.After(8 * time.Second):
				t.Fatal("Native parent did not start")
			}
			spec := NodeSpec{Selection: driver.Selection{Driver: claude.ID, Model: claudeModel, Provider: claudeInstance,
				Role: driver.RoleGeneral, RequestedMode: driver.Agent}}
			if tc.edit != nil {
				tc.edit(&spec)
			}
			_, err := c.AdmitChild(codexRootCall(t, c, run).ref, spec)
			requireCode(t, err, localipc.CommandError(tc.code))
			if _, err := os.Stat(f.authRoot(claudeInstance)); !errors.Is(err, os.ErrNotExist) ||
				f.gitCalls.Load() != 0 || len(f.events(t, "")) != 0 ||
				countMethod(eventKinds(readCodexTree(t, log, run.TreeID)), taskAdmitted) != 0 {
				t.Fatalf("refused child touched authentication, Git, the fixture or the tree: %v", err)
			}
			release()
			finishClaudeCase(t, c, peer, run, completed)
		})
	}
}
