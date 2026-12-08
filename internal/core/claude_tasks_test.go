package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/core/testdata/codexfixture"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/driver/codex"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

const claudeTaskTool = "mcp__starscode__task"

func claudeTask(request, tool string, id any, args claudeFrame) []claudeAction {
	use := claudeRequest(tool, claudeTaskTool, args)[0]
	return []claudeAction{use, {Frame: claudeFrame{
		"type": "control_request", "request_id": request, "request": claudeFrame{
			"subtype": "mcp_message", "server_name": "starscode", "message": claudeFrame{
				"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": claudeFrame{
					"name": "task", "arguments": args, "_meta": claudeFrame{"claudecode/toolUseId": tool},
				},
			},
		},
	}}}
}

func claudeTaskReply(t *testing.T, row claudeTrace, request, id string, wantError bool) map[string]string {
	t.Helper()
	var reply struct {
		MCP struct {
			ID     json.RawMessage
			Result struct {
				Content []struct{ Type, Text string }
				IsError bool
			}
		} `json:"mcp_response"`
	}
	if row.ResponseID != request || json.Unmarshal(row.Reply, &reply) != nil || string(reply.MCP.ID) != id ||
		reply.MCP.Result.IsError != wantError || len(reply.MCP.Result.Content) != 1 || reply.MCP.Result.Content[0].Type != "text" {
		t.Fatalf("unexpected MCP response for %s: %+v", request, row)
	}
	var data map[string]string
	if err := json.Unmarshal([]byte(reply.MCP.Result.Content[0].Text), &data); err != nil {
		t.Fatal(err)
	}
	return data
}

func claudeText(text string) claudeAction {
	return claudeAction{Frame: claudeFrame{"type": "assistant", "session_id": "$root", "message": claudeFrame{
		"role": "assistant", "content": []claudeFrame{{"type": "text", "text": text}},
	}}}
}

func claudeLaunchProfile(t *testing.T, f *claudeCase, index int, source, ref string, registered bool) {
	t.Helper()
	sessions, binding := f.events(t, "session"), f.events(t, "initialize")
	if len(sessions) <= index || len(binding) <= index {
		t.Fatalf("no Claude session and initialize at index %d: %v / %v", index, sessions, binding)
	}
	flag := "--session-id=" + ref
	if source == "resume" {
		flag = "--resume=" + ref
	}
	args := sessions[index].Args
	denied, servers := "Agent,Task,Workflow,SendMessage,mcp__*", ""
	if registered {
		denied, servers = "Agent,Task,Workflow,SendMessage", `["starscode"]`
	}
	deniedAt := slices.Index(args, "--disallowedTools")
	if !claude.ValidSessionID(ref) || !slices.Contains(args, flag) || deniedAt < 0 || deniedAt+1 >= len(args) || args[deniedAt+1] != denied ||
		slices.Contains(args, "--mcp-config") != registered || string(binding[index].SDKMCPServers) != servers ||
		binding[index].SessionID != ref || binding[index].Source != source {
		t.Fatalf("wrong Claude registration or binding: %+v / %+v", sessions[index], binding[index])
	}
}

func TestClaudeRootTaskRegistrationFrozen(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		firstDepth, nextDepth     int
		firstEnabled, nextEnabled bool
		registered, rejected      bool
	}{
		{name: "registered resume", firstDepth: 2, nextDepth: 2, firstEnabled: true, nextEnabled: true, registered: true},
		{name: "task disabled", firstDepth: 2, nextDepth: 2, firstEnabled: true, registered: true, rejected: true},
		{name: "existing tree after global depth becomes zero", firstDepth: 2, nextDepth: 0, firstEnabled: true, nextEnabled: true, registered: true},
		{name: "new tree at depth zero", firstDepth: 0, nextDepth: 0, firstEnabled: true, nextEnabled: true},
		{name: "initially unregistered", firstDepth: 2, nextDepth: 2, nextEnabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaudeCase(t, nil)
			configure := func(depth int, enabled bool) {
				chat := strings.Replace(schedulerChat(1, depth, 8, 0), `"task":{`, fmt.Sprintf(`"task":{"enabled":%t,`, enabled), 1)
				f.configure(t, chat, true)
			}
			configure(tc.firstDepth, tc.firstEnabled)
			hot := f.open(t, f.log)
			peer := claudePeer(t, hot)
			run := handoffStart(t, peer, "open", f.params("first root", nil))
			requireClaudeReclaimed(t, finishClaudeCase(t, hot, peer, run, completed))
			start := claudeRecord[startRecord](t, readTree(t, f.log, run.TreeID)[0])
			claudeLaunchProfile(t, f, 0, "startup", start.Selection.BackendRef, tc.registered)
			if err := hot.Close(); err != nil {
				t.Fatal(err)
			}
			configure(tc.nextDepth, tc.nextEnabled)
			cold := f.open(t, f.log)
			peer = claudePeer(t, cold)
			before := len(f.events(t, ""))
			params := f.params("same root", &run.TreeID)
			if tc.rejected {
				handoffWireError(t, callWire(t, peer, "reject", "start_turn", params), "reject", "permission_unsupported")
				if len(f.events(t, "")) != before || countMethod(eventKinds(readTree(t, f.log, run.TreeID)), runStarted) != 1 {
					t.Fatal("changed registration reached the process or the journal")
				}
				return
			}
			next := handoffStart(t, peer, "resume", params)
			requireClaudeReclaimed(t, finishClaudeCase(t, cold, peer, next, completed))
			claudeLaunchProfile(t, f, 1, "resume", start.Selection.BackendRef, tc.registered)
			if len(f.events(t, "session")) != 2 {
				t.Fatal("root resume started a replacement session")
			}
			if !tc.registered {
				rows := readTree(t, f.log, run.TreeID)
				i := slices.IndexFunc(rows, func(row session.TreeEvent) bool {
					return row.Type == runStarted && claudeRecord[startRecord](t, row).RunID == next.RunID
				})
				if i < 0 {
					t.Fatal("resumed root start is not in the journal")
				}
				forged := claudeRecord[startRecord](t, rows[i])
				forged.Selection.Permission |= driver.Task
				log := cloneClaudeTree(t, run.TreeID, append(slices.Clone(rows[:i]), claudeRow(t, runStarted, forged)))
				if err := cold.Close(); err != nil {
					t.Fatal(err)
				}
				_, err := f.open(t, log).Status(localipc.RunParams(run))
				requireCode(t, err, errStorage)
			}
		})
	}
}

func TestClaudeInvalidModelRejectedBeforeAdmission(t *testing.T) {
	f := newClaudeCase(t, nil)
	f.configure(t, schedulerChat(1, 1, 2, 0), true)
	const invalidModel = claudeInstance + "/--continue"
	actions := append([]claudeAction{{Init: "default"}}, claudeTask("invalid", "invalid-model", 1,
		claudeFrame{"prompt": "invalid child", "model": invalidModel})...)
	actions = append(actions, claudeAction{Reply: "invalid"}, claudeAction{Signal: "start-valid"}, claudeAction{Wait: "start-valid"})
	actions = append(actions, claudeTask("valid", "valid-model", 2, claudeFrame{"prompt": "valid child", "model": claudeModel})...)
	f.script(t, append(actions, claudeAction{Reply: "valid"}, claudeResult("completed"))...)
	c := f.open(t, f.log)
	peer := claudePeer(t, c)
	bad := f.params("invalid root", nil)
	bad.Model = new(invalidModel)
	handoffWireError(t, callWire(t, peer, "bad-root", "start_turn", bad), "bad-root", string(driver.InvalidSelection))
	if len(f.events(t, "")) != 0 {
		t.Fatal("invalid root selection reached the Claude process")
	}
	run := handoffStart(t, peer, "start", f.params("root with one child slot", nil))
	f.scriptNextProcess(t, "start-valid", claudeAction{Init: "default"}, claudeText("valid child result"), claudeResult("completed"))
	finishClaudeCase(t, c, peer, run, completed)
	admissions, output := codexTaskRecords(t, f.codexTaskFixture, run)
	replies := f.decisions(t)
	if len(admissions) != 1 || admissions[0].Selection.Model != claudeModel || len(taskOutput(output, "task_start")) != 1 || len(replies) != 2 {
		t.Fatalf("invalid selection consumed an admission or blocked the correction: %+v / %+v", admissions, replies)
	}
	if bad := claudeTaskReply(t, replies[0], "invalid", "1", true); bad["error"] != string(driver.InvalidSelection) || bad["task_id"] != "" {
		t.Fatalf("invalid selection was not rejected before admission: %+v", bad)
	}
	if good := claudeTaskReply(t, replies[1], "valid", "2", false); good["task_id"] != admissions[0].TaskID || good["result"] != "valid child result" {
		t.Fatalf("corrected child did not use the remaining node: %+v", good)
	}
}

func TestClaudeSingleSlotMixedTreeInteractions(t *testing.T) {
	for _, leaf := range []string{codex.ID, driver.NativeID} {
		t.Run(leaf, func(t *testing.T) {
			const middle, root, prompt = "middle Claude result", "Native root", "leaf input"
			const claudeRef = claudeInstance + "/vendor/alpha"
			f := newClaudeCase(t, func(w http.ResponseWriter, input string, last providerapi.Message) {
				switch input {
				case root:
					if last.Role == providerapi.RoleUser {
						writeSelectionReply(w, "", worktreeTask("middle", fmt.Sprintf(`{"prompt":"middle","model":%q}`, claudeRef)))
						return
					}
					if !strings.Contains(last.Content, middle) {
						t.Errorf("root missed Claude's result: %q", last.Content)
					}
				case prompt:
					if leaf != driver.NativeID {
						t.Error("Codex grandchild was routed to Native")
					}
					if last.Role == providerapi.RoleUser {
						writeSelectionReply(w, "", worktreeTool("ask_user", "native-question", `{"question":"Choose with the Native grandchild"}`))
						return
					}
					if !strings.Contains(last.Content, claudeAnswer) {
						t.Errorf("Native grandchild missed the answer: %q", last.Content)
					}
				default:
					t.Errorf("unexpected Native model request: %q", input)
				}
				writeSelectionReply(w, "Native "+input+" result")
			})
			model, kind, answer := "test/vendor/native", localipc.QuestionKind, claudeAnswer
			if leaf == codex.ID {
				model, kind, answer = "work/vendor/model", localipc.ApprovalKind, "allow"
				f.setup.HostTurns[prompt] = codexfixture.HostTurn{Behavior: "approval"}
				f.setBehavior(t, "")
			}
			actions := append([]claudeAction{{Init: "default"}}, claudeTask("dispatch", "leaf-call", "opaque-id", claudeFrame{"prompt": prompt, "model": model})...)
			f.script(t, append(actions, claudeAction{Reply: "dispatch"}, claudeText(middle), claudeResult("completed"))...)
			writeCoreRule(t, f.config, "AGENTS.md", "Apply before executing the mixed tree.")
			marker := filepath.Join(f.work, "fixture-rules-receipt")
			log := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, seq int64, kind string, data json.RawMessage) (session.TreeEvent, error) {
				row, err := f.log.AppendEvent(ctx, id, seq, kind, data)
				if err == nil && kind == rulesApplied {
					err = os.WriteFile(marker, data, 0o600)
				}
				return row, err
			}}
			c := f.open(t, log)
			a, b := claudePeer(t, c), claudePeer(t, c)
			run := handoffStart(t, a, "start", f.nativeParams(root, nil))
			p := awaitTaskInteraction(t, c, run, kind)
			view := taskTreeView(t, c, run.TreeID)
			if len(view.TreeState) != 3 || len(f.decisions(t)) != 0 {
				t.Fatalf("expected a three-node tree with no early reply: %+v", view)
			}
			rootID, middleID, leafID := view.TreeState[0].TaskID, view.TreeState[1].TaskID, view.TreeState[2].TaskID
			if p.TaskID != leafID || view.TreeState[1].ParentTaskID != rootID || view.TreeState[2].ParentTaskID != middleID {
				t.Fatalf("wrong three-node parent chain: %+v", view.TreeState)
			}
			for _, node := range view.TreeState {
				if node.State != waiting {
					t.Fatalf("single-slot yield incomplete: %+v", view.TreeState)
				}
			}
			_ = a.Close()
			detail := resultWire[localipc.InteractionResult](t, callWire(t, b, "takeover", localipc.GetInteraction, p), "takeover").Interaction
			var lineage []localipc.LineageEntry
			for _, row := range readTree(t, f.log, run.TreeID) {
				switch row.Type {
				case runStarted:
					lineage = append(lineage, localipc.LineageEntry{TaskID: rootID, AdmissionSeq: row.Seq})
				case taskAdmitted:
					admission := claudeRecord[taskAdmissionRecord](t, row)
					lineage = append(lineage, localipc.LineageEntry{TaskID: admission.TaskID, AdmissionSeq: row.Seq})
				}
			}
			if len(lineage) != 3 || !slices.Equal(detail.Lineage, lineage) || detail.RunID != run.RunID ||
				(leaf == codex.ID && (detail.Effects == nil || *detail.Effects != uint8(driver.Shell))) {
				t.Fatalf("wrong interaction commit lineage: %+v, want %+v", detail, lineage)
			}
			a = claudePeer(t, c)
			method, body := answerParams(p, answer)
			if err := a.Send("a", method, body); err != nil {
				t.Fatal(err)
			}
			if err := b.Send("b", method, body); err != nil {
				t.Fatal(err)
			}
			replyA, replyB := readWire(t, a), readWire(t, b)
			if _, ok := replyA.(localipc.Result); ok {
				resultWire[localipc.Empty](t, replyA, "a")
				handoffWireError(t, replyB, "b", "interaction_not_pending")
			} else {
				handoffWireError(t, replyA, "a", "interaction_not_pending")
				resultWire[localipc.Empty](t, replyB, "b")
			}
			finishClaudeCase(t, c, b, run, completed)
			rows := readTree(t, f.log, run.TreeID)
			middleReceipt := assertClaudeMixedRestarts(t, rows, lineage)
			admissions, output := codexTaskRecords(t, f.codexTaskFixture, run)
			starts, ends := taskOutput(output, "task_start"), taskOutput(output, "task_end")
			if len(admissions) != 2 || len(starts) != 2 || len(ends) != 2 ||
				admissions[0].ParentID != rootID || admissions[0].Selection.BackendRef != "" || admissions[0].Selection.Model != claudeRef ||
				starts[0].Selection.Driver != claude.ID || starts[0].Selection.Permission != driver.AllEffects ||
				*starts[0].AdmissionSeq != lineage[1].AdmissionSeq || *starts[1].AdmissionSeq != lineage[2].AdmissionSeq ||
				admissions[1].ParentID != middleID || starts[1].Selection.Driver != leaf ||
				starts[1].Selection.Permission != driver.MutatingEffects || ends[1].Event.State != driver.TaskCompleted ||
				ends[1].ReclaimScope != proctree.Tree || ends[1].ReclaimError != "" {
				t.Fatalf("wrong single-slot lifecycle: %+v / %+v / %+v", admissions, starts, ends)
			}
			claudeLaunchProfile(t, f, 0, "startup", starts[0].Selection.BackendRef, true)
			inputs, launches := f.events(t, "input:user"), f.events(t, "session")
			modelAt := slices.Index(launches[0].Args, "--model")
			var seenReceipt rulesReceiptRecord
			if len(inputs) != 1 || json.Unmarshal([]byte(inputs[0].RuleReceipt), &seenReceipt) != nil || seenReceipt != middleReceipt ||
				modelAt < 0 || modelAt+1 >= len(launches[0].Args) || launches[0].Args[modelAt+1] != "vendor/alpha" {
				t.Fatalf("Claude input preceded its rule receipt or split the model incorrectly: %+v / %+v", inputs, launches)
			}
			replies := f.decisions(t)
			if len(replies) != 1 || claudeTaskReply(t, replies[0], "dispatch", `"opaque-id"`, false)["task_id"] != leafID ||
				(leaf == codex.ID && countMethod(f.methods(t), "effect") != 1) {
				t.Fatalf("interaction or tool invocation did not settle once: %+v", replies)
			}
			t.Run("reject leaf terminal usage", func(t *testing.T) {
				i := slices.IndexFunc(rows, func(row session.TreeEvent) bool {
					if row.Type != driverOutput {
						return false
					}
					out := claudeRecord[outputRecord](t, row)
					return out.Event.Type == "task_end" && out.Event.TaskID == leafID
				})
				if i < 0 {
					t.Fatal("missing grandchild terminal row")
				}
				out := claudeRecord[outputRecord](t, rows[i])
				out.Event.Usage = &providerapi.Usage{OutputTokens: -1}
				tampered := slices.Clone(rows)
				tampered[i] = claudeRow(t, driverOutput, out)
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				cold := f.open(t, cloneClaudeTree(t, run.TreeID, tampered))
				_, err := cold.Status(localipc.RunParams(run))
				requireCode(t, err, errStorage)
			})
		})
	}
}

func assertClaudeMixedRestarts(t *testing.T, rows []session.TreeEvent, lineage []localipc.LineageEntry) rulesReceiptRecord {
	t.Helper()
	root, middle, leaf := lineage[0].TaskID, lineage[1].TaskID, lineage[2].TaskID
	var steps []string
	var middleStart int64
	var middleReceipt rulesReceiptRecord
	for _, row := range rows {
		switch row.Type {
		case taskState:
			state := claudeRecord[taskStateRecord](t, row)
			switch state.TaskID {
			case root, middle, leaf:
				steps = append(steps, state.TaskID+" "+state.State)
			}
		case driverOutput:
			out := claudeRecord[outputRecord](t, row)
			if out.Event.Type == "task_start" && out.Event.TaskID == middle {
				middleStart = row.Seq
			}
			if out.Event.Type == "task_end" {
				steps = append(steps, out.Event.TaskID+" end")
			}
		case rulesApplied:
			receipt := claudeRecord[rulesReceiptRecord](t, row)
			if receipt.TaskID == middle {
				middleReceipt = receipt
			}
		}
	}
	want := []string{root + " running", root + " waiting", middle + " waiting", leaf + " running", leaf + " end", middle + " running", middle + " end", root + " running"}
	if !slices.Equal(steps, want) || middleStart <= lineage[1].AdmissionSeq || middleReceipt.StartSeq != middleStart ||
		countMethod(eventKinds(rows), interactionRequested) != 1 || countMethod(eventKinds(rows), interactionAnswered) != 1 {
		t.Fatalf("wrong FIFO restart order, rule receipt or consumption: %v, want %v", steps, want)
	}
	return middleReceipt
}

func TestClaudeChildColdResumeKeepsBindingAndRegistration(t *testing.T) {
	for _, registered := range []bool{true, false} {
		t.Run(map[bool]string{true: "host", false: "leaf"}[registered], func(t *testing.T) {
			entered := make(chan chan struct{})
			done := make(chan struct{})
			defer close(done)
			var childID string
			var f *claudeCase
			f = newClaudeCase(t, func(w http.ResponseWriter, _ string, last providerapi.Message) {
				requests := f.requestsSeen()
				users := userMessages(requests[len(requests)-1])
				input := users[len(users)-1]
				switch input {
				case "seed", "inspect":
					release := make(chan struct{})
					select {
					case entered <- release:
					case <-done:
						return
					}
					select {
					case <-release:
					case <-done:
						return
					}
				case "resume", "wrong UUID":
					if last.Role == providerapi.RoleUser {
						writeSelectionReply(w, "", worktreeTask("resume", fmt.Sprintf(`{"prompt":"again","task_id":%q}`, childID)))
						return
					}
					if input == "wrong UUID" && !strings.Contains(last.Content, "Claude Code") {
						t.Errorf("wrong UUID did not reach the Native parent as a binding failure: %q", last.Content)
					}
				case "try from sibling":
					if last.Role == providerapi.RoleUser {
						writeSelectionReply(w, "", worktreeTask("other", `{"prompt":"wrong parent","model":"test/vendor/native"}`))
						return
					}
				case "wrong parent":
					if last.Role == providerapi.RoleUser {
						writeSelectionReply(w, "", worktreeTask("wrong-parent", fmt.Sprintf(`{"prompt":"must not run","task_id":%q}`, childID)))
						return
					}
					if !strings.Contains(last.Content, string(driver.TaskParentMismatch)) {
						t.Errorf("another parent continued Claude's binding: %q", last.Content)
					}
				default:
					t.Errorf("unexpected Native prompt %q", input)
				}
				writeSelectionReply(w, "Native done")
			})
			awaitRoot := func() chan struct{} {
				t.Helper()
				select {
				case release := <-entered:
					return release
				case <-time.After(8 * time.Second):
					t.Fatal("Native parent did not reach its gate")
					return nil
				}
			}
			rulesPath := filepath.Join(f.config, "AGENTS.md")
			writeCoreRule(t, f.config, "AGENTS.md", "First Claude child rule.")
			hot := f.open(t, f.log)
			peer := claudePeer(t, hot)
			run := handoffStart(t, peer, "seed", f.nativeParams("seed", nil))
			release := awaitRoot()
			root := codexRootCall(t, hot, run)
			spec := NodeSpec{Selection: driver.Selection{Driver: claude.ID, Provider: claudeInstance, Model: claudeModel,
				Role: driver.RoleGeneral, RequestedMode: driver.Agent}}
			unbound, err := hot.AdmitChild(root.ref, spec)
			if err != nil || unbound.Selection.BackendRef != "" {
				t.Fatalf("create did not reserve an unbound ID: %+v (%v)", unbound, err)
			}
			_, err = hot.AdmitChild(root.ref, NodeSpec{TaskID: unbound.TaskID})
			taskFailure(t, err, driver.TaskParentMismatch)
			if !registered {
				spec.Permission = new(driver.MutatingEffects)
			}
			results, err := hot.dispatchBatch(root.ctx, root, []driver.TaskWork{{Spec: spec, Prompt: "first child"}})
			if err != nil || len(results) != 1 || results[0].Err != nil || !results[0].Executed {
				t.Fatalf("explicit Claude dispatch failed: %+v (%v)", results, err)
			}
			child := results[0].Node
			childID = child.TaskID
			ref := child.Selection.BackendRef
			claudeLaunchProfile(t, f, 0, "startup", ref, registered)
			close(release)
			finishClaudeCase(t, hot, peer, run, completed)
			if err := hot.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(rulesPath); err != nil {
				t.Fatal(err)
			}
			cold := f.open(t, f.log)
			peer = claudePeer(t, cold)
			probe := handoffStart(t, peer, "inspect", f.nativeParams("inspect", &run.TreeID))
			proceed := awaitRoot()
			parent := codexRootCall(t, cold, probe).ref
			before := len(f.events(t, ""))
			_, err = cold.AdmitChild(parent, NodeSpec{TaskID: unbound.TaskID})
			taskFailure(t, err, driver.BindingMismatch)
			_, err = cold.AdmitChild(parent, NodeSpec{TaskID: childID, Selection: driver.Selection{BackendRef: "25b8502b-277d-47bb-b26e-20d2f7803bc9"}})
			taskFailure(t, err, driver.BindingMismatch)
			_, err = cold.AdmitChild(parent, NodeSpec{TaskID: childID, Selection: driver.Selection{Provider: claudeAlt}})
			taskFailure(t, err, driver.BindingMismatch)
			if registered {
				_, err = cold.AdmitChild(parent, NodeSpec{TaskID: childID, Permission: new(driver.MutatingEffects)})
				taskFailure(t, err, driver.PermissionUnsupported)
			}
			if len(f.events(t, "")) != before {
				t.Fatal("rejected continuation executed a Claude process")
			}
			close(proceed)
			finishClaudeCase(t, cold, peer, probe, completed)
			f.script(t, claudeAction{Init: "default"}, claudeAction{Signal: "bound-child-busy"}, claudeAction{Wait: "finish-resume"}, claudeResult("completed"))
			resumed := handoffStart(t, peer, "resume", f.nativeParams("resume", &run.TreeID))
			awaitClaudeCondition(t, "resumed Claude child to be running", func() bool { return len(f.events(t, "bound-child-busy")) == 1 })
			_, err = cold.AdmitChild(codexRootCall(t, cold, resumed).ref, NodeSpec{TaskID: childID})
			taskFailure(t, err, driver.TaskParentMismatch)
			f.write(t, "fixture-finish-resume", "release")
			finishClaudeCase(t, cold, peer, resumed, completed)
			claudeLaunchProfile(t, f, 1, "resume", ref, registered)
			admissions, outputs := codexTaskRecords(t, f.codexTaskFixture, resumed)
			starts := taskOutput(outputs, "task_start")
			if len(admissions) != 1 || admissions[0].Op != "resume" || admissions[0].TaskID != childID ||
				admissions[0].Selection.BackendRef != ref || len(starts) != 1 || starts[0].Selection.BackendRef != ref ||
				*starts[0].AdmissionSeq <= child.Seq || starts[0].Rules.Delivery != (driver.RuleDelivery{Method: driver.DriverInput, State: driver.RulesEmpty}) {
				t.Fatalf("resumed selection, rules or admission were not binding-local: %+v / %+v", admissions, outputs)
			}
			tree := cold.tree(run.TreeID)
			tree.mu.Lock()
			count := len(tree.state.nodes)
			tree.mu.Unlock()
			cold.releaseTree(tree)
			init := f.events(t, "initialize")
			if count != 3 || len(init) != 2 || init[1].AppendSystemPrompt == nil || *init[1].AppendSystemPrompt != "" {
				t.Fatalf("resume allocated a node or retained old rules: nodes=%d, init=%+v", count, init)
			}
			wrongParent := handoffStart(t, peer, "wrong-parent", f.nativeParams("try from sibling", &run.TreeID))
			finishClaudeCase(t, cold, peer, wrongParent, completed)
			if len(f.events(t, "session")) != 2 {
				t.Fatal("wrong parent reached Claude")
			}
			f.mode(t, claudeInstance, "wrong-uuid")
			wrongUUID := handoffStart(t, peer, "wrong-uuid", f.nativeParams("wrong UUID", &run.TreeID))
			finishClaudeCase(t, cold, peer, wrongUUID, completed)
			claudeLaunchProfile(t, f, 2, "resume", ref, registered)
			admissions, outputs = codexTaskRecords(t, f.codexTaskFixture, wrongUUID)
			view := taskTreeView(t, cold, run.TreeID)
			if len(f.events(t, "input:user")) != 2 || len(f.events(t, "session")) != 3 || len(admissions) != 1 ||
				len(taskOutput(outputs, "task_start")) != 0 || len(taskOutput(outputs, "task_end")) != 0 ||
				len(view.TreeState) != 2 || view.TreeState[1].State != failed {
				t.Fatalf("failed handshake did not retire the unstarted admission: %+v / %+v", admissions, view)
			}
			if registered {
				if err := cold.Close(); err != nil {
					t.Fatal(err)
				}
				f.configure(t, strings.Replace(schedulerChat(1, 2, 12, 0), `"task":{`, `"task":{"enabled":false,`, 1), true)
				narrow := f.open(t, f.log)
				peer = claudePeer(t, narrow)
				current := handoffStart(t, peer, "narrow", f.nativeParams("inspect", &run.TreeID))
				resumeParent := awaitRoot()
				_, err := narrow.AdmitChild(codexRootCall(t, narrow, current).ref, NodeSpec{TaskID: childID})
				taskFailure(t, err, driver.PermissionUnsupported)
				close(resumeParent)
				finishClaudeCase(t, narrow, peer, current, completed)
				if len(f.events(t, "session")) != 3 {
					t.Fatal("a parent without Task reached Claude resume")
				}
			}
		})
	}
}

func TestClaudeIsolatedNativeChildAndInheritedRefusals(t *testing.T) {
	var f *claudeCase
	f = newClaudeCase(t, func(w http.ResponseWriter, input string, last providerapi.Message) {
		if input != "isolated Native" {
			t.Errorf("unexpected Native prompt: %q", input)
		}
		requests := f.requestsSeen()
		req := requests[len(requests)-1]
		if hasSchedulerTool(req, "shell") || hasSchedulerTool(req, "mcp") || !hasSchedulerTool(req, "task") {
			t.Errorf("isolated task has wrong capabilities: %+v", req.Tools)
		}
		if last.Role == providerapi.RoleUser {
			writeSelectionReply(w, "",
				worktreeTask("inherited", fmt.Sprintf(`{"prompt":"rejected","model":%q,"independent":true}`, claudeModel)),
				worktreeTask("nested", fmt.Sprintf(`{"prompt":"rejected","model":%q,"worktree":true,"independent":true}`, claudeModel)))
			return
		}
		tools := req.Messages[len(req.Messages)-2:]
		if !strings.Contains(tools[0].Content, string(driver.PermissionUnsupported)) ||
			!strings.Contains(tools[1].Content, string(driver.WorktreeNested)) {
			t.Errorf("incorrect rejection under a retained worktree: %+v", tools)
		}
		writeSelectionReply(w, "isolated result")
	})
	base := worktreeFixtureRepo(t, f.work, map[string]string{"fixture.txt": "seed"})
	actions := append([]claudeAction{{Init: "default"}}, claudeTask("isolate", "native", 8, claudeFrame{
		"prompt": "isolated Native", "model": "test/vendor/native", "worktree": true,
	})...)
	f.script(t, append(actions, claudeAction{Reply: "isolate"}, claudeResult("completed"))...)
	c := f.open(t, f.log)
	peer := claudePeer(t, c)
	run := handoffStart(t, peer, "start", f.params("isolate Native", nil))
	requireClaudeReclaimed(t, finishClaudeCase(t, c, peer, run, completed))
	admissions, out := codexTaskRecords(t, f.codexTaskFixture, run)
	replies := f.decisions(t)
	if len(admissions) != 1 || len(taskOutput(out, "task_start")) != 1 || len(replies) != 1 ||
		admissions[0].Worktree == nil || admissions[0].Worktree.BaseCommit != base ||
		countMethod(eventKinds(readTree(t, f.log, run.TreeID)), worktreeAllocated) != 1 || len(f.events(t, "session")) != 1 {
		t.Fatalf("isolated child or rejected grandchildren left the wrong state: %+v / %+v", admissions, out)
	}
	if result := claudeTaskReply(t, replies[0], "isolate", "8", false); result["task_id"] != admissions[0].TaskID ||
		result["result"] != "isolated result" || result["worktree_key"] != admissions[0].Worktree.Key || result["base_commit"] != base {
		t.Fatalf("wrong isolated result: %+v", result)
	}
}

func claudeWithdraw(request string) claudeAction {
	return claudeAction{Frame: claudeFrame{"type": "control_cancel_request", "request_id": request}}
}

func TestClaudeTaskApprovalAndQueuedWithdrawal(t *testing.T) {
	var executions atomic.Int32
	f := newClaudeCase(t, func(w http.ResponseWriter, input string, _ providerapi.Message) {
		if input != "same input" {
			t.Errorf("withdrawn task reached Native: %q", input)
		}
		executions.Add(1)
		writeSelectionReply(w, "task completed")
	})
	args := claudeFrame{"prompt": "same input", "model": "test/vendor/native", "independent": true}
	approval := claudeRequest("approved-tool", claudeTaskTool, args)
	approval[1].Frame["request"].(claudeFrame)["mcp_server"] = claudeFrame{"name": "starscode", "source": "sdk"}
	actions := append([]claudeAction{{Init: "default"}}, approval...)
	actions = append(actions, claudeAction{Wait: "send-queued"})
	actions = append(actions, claudeTask("drop", "drop-tool", 1, claudeFrame{"prompt": "must not execute", "model": "test/vendor/native"})...)
	actions = append(actions, claudeWithdraw("drop"), claudeAction{Signal: "queued-withdrawn"}, claudeAction{Reply: "approved-tool"})
	actions = append(actions, claudeTask("first", "approved-tool", 2, args)[1], claudeAction{Reply: "first"})
	actions = append(actions, claudeTask("second", "unreviewed-tool", 3, args)...)
	f.script(t, append(actions, claudeAction{Reply: "second"}, claudeResult("completed"))...)
	c := f.open(t, f.log)
	a, b := claudePeer(t, c), claudePeer(t, c)
	run := handoffStart(t, a, "start", f.params("MCP approval and FIFO", nil))
	p := awaitTaskInteraction(t, c, run, localipc.ApprovalKind)
	detail := resultWire[localipc.InteractionResult](t, callWire(t, b, "get", localipc.GetInteraction, p), "get").Interaction
	if detail.Effects == nil || *detail.Effects != uint8(driver.Task) || detail.TaskID != run.TreeID || len(detail.Lineage) != 1 ||
		countMethod(eventKinds(readTree(t, f.log, run.TreeID)), taskAdmitted) != 0 {
		t.Fatalf("approval admitted work or had the wrong effects: %+v", detail)
	}
	f.write(t, "fixture-send-queued", "release")
	awaitClaudeCondition(t, "queued withdrawal", func() bool { return len(f.events(t, "queued-withdrawn")) == 1 })
	method, body := answerParams(p, "allow")
	resultWire[localipc.Empty](t, callWire(t, b, "allow", method, body), "allow")
	handoffWireError(t, callWire(t, a, "repeat", method, body), "repeat", "interaction_not_pending")
	requireClaudeReclaimed(t, finishClaudeCase(t, c, b, run, completed))
	rows := readTree(t, f.log, run.TreeID)
	admissions, _ := codexTaskRecords(t, f.codexTaskFixture, run)
	replies := f.decisions(t)
	if len(replies) != 3 || replies[0].ResponseID != "approved-tool" || executions.Load() != 2 || len(admissions) != 2 ||
		admissions[0].TaskID == admissions[1].TaskID ||
		countMethod(eventKinds(rows), interactionRequested) != 1 || countMethod(eventKinds(rows), interactionAnswered) != 1 {
		t.Fatalf("wrong approval, withdrawal or distinct-IDs execution count: %+v / %+v", replies, admissions)
	}
	if claudeTaskReply(t, replies[1], "first", "2", false)["task_id"] != admissions[0].TaskID ||
		claudeTaskReply(t, replies[2], "second", "3", false)["task_id"] != admissions[1].TaskID {
		t.Fatal("identical input caused the invocation results to cross")
	}
}

func TestClaudeTaskActiveWithdrawalCancelsDescendants(t *testing.T) {
	f := newClaudeCase(t, func(w http.ResponseWriter, _ string, _ providerapi.Message) {
		writeSelectionReply(w, "", worktreeTool("ask_user", "question", `{"question":"Pending child question"}`))
	})
	actions := append([]claudeAction{{Init: "default"}}, claudeTask("dispatch", "pending", 9,
		claudeFrame{"prompt": "pending grandchild", "model": "test/vendor/native"})...)
	f.script(t, append(actions, claudeAction{Wait: "withdraw"}, claudeWithdraw("dispatch"))...)
	c := f.open(t, f.log)
	peer := claudePeer(t, c)
	run := handoffStart(t, peer, "start", f.params("withdraw active dispatch", nil))
	p := awaitTaskInteraction(t, c, run, localipc.QuestionKind)
	root := codexRootCall(t, c, run)
	c.mu.Lock()
	child := root.run.calls[p.TaskID]
	pausedOnlyChild := child.effectiveDeadline.IsZero() && !root.effectiveDeadline.IsZero()
	c.mu.Unlock()
	if !pausedOnlyChild {
		t.Fatal("the child's question paused the wrong budget")
	}
	f.write(t, "fixture-withdraw", "release")
	finish := finishClaudeCase(t, c, peer, run, failed)
	requireClaudeReclaimed(t, finish)
	_, out := codexTaskRecords(t, f.codexTaskFixture, run)
	ends := taskOutput(out, "task_end")
	rootDeadline, _ := root.cleanup.Deadline()
	childDeadline, _ := child.cleanup.Deadline()
	var cause driver.Cancellation
	if !strings.Contains(finish.Error, "withdrew") || finish.BackendInterrupted || len(f.decisions(t)) != 0 ||
		len(ends) != 1 || ends[0].Event.TaskID != p.TaskID || ends[0].Event.State != driver.TaskCancelled ||
		len(taskTreeView(t, c, run.TreeID).Pending) != 0 || !errors.As(context.Cause(root.ctx), &cause) ||
		!rootDeadline.Equal(cause.At.Add(closeGrace)) || !childDeadline.Equal(rootDeadline) {
		t.Fatalf("active withdrawal diverged from the scheduler cutoff or settlement: %+v / %+v", finish, ends)
	}
}

func TestClaudeTaskSettledBeforeParentSlot(t *testing.T) {
	for _, expire := range []bool{false, true} {
		t.Run(map[bool]string{false: "withdraw", true: "tool deadline"}[expire], func(t *testing.T) {
			childAt, otherAt := make(chan struct{}), make(chan struct{})
			childRelease, otherRelease := make(chan struct{}), make(chan struct{})
			endChild := sync.OnceFunc(func() { close(childRelease) })
			endOther := sync.OnceFunc(func() { close(otherRelease) })
			f := newClaudeCase(t, func(w http.ResponseWriter, input string, _ providerapi.Message) {
				entered, release := childAt, childRelease
				if input == "other root" {
					entered, release = otherAt, otherRelease
				}
				close(entered)
				<-release
				writeSelectionReply(w, input+" completed")
			})
			defer endChild()
			defer endOther()
			actions := append([]claudeAction{{Init: "default"}}, claudeTask("dispatch", "child", 3,
				claudeFrame{"prompt": "child", "model": "test/vendor/native"})...)
			if expire {
				actions = append(actions, claudeAction{Reply: "dispatch"}, claudeResult("completed"))
			} else {
				actions = append(actions, claudeAction{Wait: "withdraw-settled"}, claudeWithdraw("dispatch"))
			}
			f.script(t, actions...)
			c := f.open(t, f.log)
			deadlines := make(chan time.Time, 1)
			if expire {
				bind := c.bindInteractions
				c.bindInteractions = func(call *scheduledCall, opts *driver.TurnOptions) {
					bind(call, opts)
					dispatch := opts.Tasks.Dispatch
					opts.Tasks.ToolTimeout = 2 * time.Second
					opts.Tasks.Dispatch = func(ctx context.Context, work []driver.TaskWork) ([]driver.TaskResult, error) {
						deadlines <- work[0].Deadline
						return dispatch(ctx, work)
					}
				}
			}
			peer := claudePeer(t, c)
			run := handoffStart(t, peer, "start", f.params("settled before slot", nil))
			awaitProviderGate(t, childAt)
			other := handoffStart(t, peer, "other", f.nativeParams("other root", nil))
			endChild()
			awaitProviderGate(t, otherAt)
			view := taskTreeView(t, c, run.TreeID)
			if len(view.TreeState) != 2 || view.TreeState[0].State != queued || view.TreeState[1].State != completed || len(f.decisions(t)) != 0 {
				t.Fatalf("result escaped before FIFO reacquisition: %+v", view)
			}
			if !expire {
				f.write(t, "fixture-withdraw-settled", "release")
				finish := finishClaudeCase(t, c, peer, run, failed)
				if len(f.decisions(t)) != 0 || !strings.Contains(finish.Error, "withdrew") {
					t.Fatalf("withdrawn result reached stdin: %+v / %+v", finish, f.decisions(t))
				}
			} else {
				remaining := time.Until(<-deadlines)
				if remaining <= 0 {
					t.Fatal("child failed to settle before its tool deadline")
				}
				<-time.After(remaining)
				if len(f.decisions(t)) != 0 {
					t.Fatal("tool deadline bypassed the occupied slot")
				}
			}
			endOther()
			finishClaudeCase(t, c, peer, other, completed)
			if expire {
				finishClaudeCase(t, c, peer, run, completed)
				replies := f.decisions(t)
				if len(replies) != 1 {
					t.Fatalf("expected one timeout reply: %+v", replies)
				}
				body := claudeTaskReply(t, replies[0], "dispatch", "3", true)
				if body["error"] != "deadline_exceeded" || body["result"] != "" || body["task_id"] != view.TreeState[1].TaskID {
					t.Fatalf("expired tool sent its successful result or lost its child identity: %+v", body)
				}
			}
		})
	}
}

func TestClaudeTaskReplySealsOnWriteWithdrawalOrRestoreFailure(t *testing.T) {
	for _, writing := range []bool{true, false} {
		t.Run(map[bool]string{true: "write withdrawal", false: "failed running append"}[writing], func(t *testing.T) {
			f := newClaudeCase(t, func(w http.ResponseWriter, _ string, _ providerapi.Message) {
				writeSelectionReply(w, strings.Repeat("\x01", 12000))
			})
			actions := append([]claudeAction{{Init: "default"}}, claudeTask("dispatch", "large", 4,
				claudeFrame{"prompt": "large reply", "model": "test/vendor/native"})...)
			if writing {
				actions = append(actions, claudeAction{Peek: true}, claudeAction{Signal: "write-prefix"},
					claudeWithdraw("dispatch"), claudeAction{Wait: "never-read-the-rest"})
			} else {
				actions = append(actions, claudeAction{Reply: "dispatch"}, claudeResult("completed"))
			}
			f.script(t, actions...)
			var restores atomic.Int32
			log := logHook{TreeLog: f.log, append: func(ctx context.Context, id string, head int64, kind string, data json.RawMessage) (session.TreeEvent, error) {
				var state taskStateRecord
				if !writing && kind == taskState && json.Unmarshal(data, &state) == nil && state.TaskID == id &&
					state.State == running && restores.Add(1) == 2 {
					return session.TreeEvent{}, session.ErrInvalidTreeInput
				}
				return f.log.AppendEvent(ctx, id, head, kind, data)
			}}
			c := f.open(t, log)
			peer := claudePeer(t, c)
			run := handoffStart(t, peer, "start", f.params("seal task reply", nil))
			finish := finishClaudeCase(t, c, peer, run, failed)
			requireClaudeReclaimed(t, finish)
			_, out := codexTaskRecords(t, f.codexTaskFixture, run)
			ends := taskOutput(out, "task_end")
			if len(ends) != 1 || ends[0].Event.State != driver.TaskCompleted || len(f.decisions(t)) != 0 || finish.ReclaimError != "" {
				t.Fatalf("terminal pipe failure rewrote a finished child or sent a reply: %+v / %+v", finish, ends)
			}
			if writing {
				if len(f.events(t, "write-prefix")) != 1 || !strings.Contains(finish.Error, "withdrew") ||
					!strings.Contains(finish.Error, "write outcome is unknown") {
					t.Fatalf("did not seal a partial response: %+v", finish)
				}
			} else if restores.Load() != 2 || !strings.Contains(finish.Error, "storage_error") {
				t.Fatalf("failed running commit did not seal the invocation: %+v", finish)
			}
		})
	}
}
