package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/core/testdata/codexfixture"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/codex"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func officialTaskSpec() NodeSpec {
	return NodeSpec{Selection: driver.Selection{Driver: codex.ID, Provider: "work", Model: "work/vendor/model",
		Role: driver.RoleGeneral, RequestedMode: driver.Agent}}
}

func TestCodexHostChildAdmissionBeforeEffects(t *testing.T) {
	for _, tc := range []struct {
		name, want                 string
		mode                       driver.Mode
		steps                      int
		noMCP, noBridge, ephemeral bool
		change                     func(*NodeSpec)
	}{
		{name: "read-only ancestor", mode: driver.Plan, want: string(driver.StrictPlanUnsupported)},
		{name: "requested plan", change: func(s *NodeSpec) { s.Selection.RequestedMode = driver.Plan }, want: string(driver.StrictPlanUnsupported)},
		{name: "explore", change: func(s *NodeSpec) { s.Selection.Role = driver.RoleExplore }, want: string(driver.StrictPlanUnsupported)},
		{name: "missing MCP", noMCP: true, want: string(driver.PermissionUnsupported)},
		{name: "explicit subset", change: func(s *NodeSpec) { s.Permission = new(driver.Shell) }, want: string(driver.PermissionUnsupported)},
		{name: "own worktree", change: func(s *NodeSpec) { s.Worktree = new(true) }, want: string(driver.PermissionUnsupported)},
		{name: "ancestor finite", steps: 4, want: string(codex.LimitedSteps)},
		{name: "requested finite", change: func(s *NodeSpec) { s.Budget.Steps = new(1) }, want: string(codex.LimitedSteps)},
		{name: "exhausted ancestor", steps: 1, want: string(driver.TaskBudgetExceeded)},
		{name: "excess steps", steps: 2, change: func(s *NodeSpec) { s.Budget.Steps = new(3) }, want: string(driver.TaskBudgetExceeded)},
		{name: "duration exceeds remaining", change: func(s *NodeSpec) { s.Budget.Duration = new(10 * time.Minute) }, want: string(driver.TaskBudgetExceeded)},
		{name: "missing approval bridge", noBridge: true, want: string(driver.ApprovalUnavailable)},
		{name: "ephemeral", ephemeral: true, want: "config_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{})
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			provider := worktreeProvider(t, func(w http.ResponseWriter, r *http.Request, _ selectionWireRequest, _ string, _ providerapi.Message) {
				close(entered)
				select {
				case <-r.Context().Done():
				case <-release:
					writeSelectionReply(w, "done")
				}
			})
			t.Cleanup(unblock)
			f.configFor(t, provider.URL, schedulerChat(1, 2, 8, tc.steps), "test/vendor/native", !tc.noMCP)
			var log treeLog = f.log
			if tc.ephemeral {
				log = session.NewMemoryTreeLog()
			}
			var git atomic.Int32
			c, l := f.open(t, log, worktreeTestHooks{command: func(*exec.Cmd) { git.Add(1) }})
			if tc.noBridge {
				c.bindInteractions = nil
			}
			p := localipc.StartTurnParams{Workspace: f.work, Input: "root"}
			if tc.mode != "" {
				p.Mode = new(string(tc.mode))
			}
			run := f.start(t, c, p)
			select {
			case <-entered:
			case <-time.After(4 * time.Second):
				t.Fatal("Native root did not start")
			}
			spec := officialTaskSpec()
			if tc.change != nil {
				tc.change(&spec)
			}
			_, err := c.AdmitChild(codexRootCall(t, c, run).ref, spec)
			requireCode(t, err, localipc.CommandError(tc.want))
			if len(f.trace(t)) != 0 || git.Load() != 0 || len(taskTreeView(t, c, run.TreeID).TreeState) != 1 {
				t.Fatal("a rejected Codex admission produced an external effect or a child")
			}
			unblock()
			awaitTurn(t, l, run, completed)
			if countMethod(eventKinds(readCodexTree(t, log, run.TreeID)), taskAdmitted) != 0 {
				t.Fatal("rejected task was written to the tree log")
			}
		})
	}
}

func TestCodexHostThreadRegistrationCannotChangeOnResume(t *testing.T) {
	for _, initiallyRegistered := range []bool{true, false} {
		t.Run(fmt.Sprint(initiallyRegistered), func(t *testing.T) {
			f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{"first": {}, "again": {}})
			chat := func(enabled bool) string {
				return strings.Replace(schedulerChat(1, 2, 8, 0), `"task":{`, fmt.Sprintf(`"task":{"enabled":%t,`, enabled), 1)
			}
			f.configFor(t, "http://127.0.0.1:1", chat(initiallyRegistered), "test/vendor/native", true)
			c, _ := f.open(t, f.log, worktreeTestHooks{})
			run := f.startOfficial(t, c, "first", nil)
			f.finish(t, run, completed)
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			before := len(f.trace(t))
			f.configFor(t, "http://127.0.0.1:1", chat(!initiallyRegistered), "test/vendor/native", true)
			cold, _ := f.open(t, f.log, worktreeTestHooks{})
			if initiallyRegistered {
				_, err := cold.StartTurn(localipc.StartTurnParams{Workspace: f.work, Input: "again", SessionID: &run.TreeID})
				requireCode(t, err, "permission_unsupported")
				if len(f.trace(t)) != before || countMethod(eventKinds(readCodexTree(t, f.log, run.TreeID)), runStarted) != 1 {
					t.Fatal("lost task permission reached the official resume or committed a new root")
				}
				return
			}
			resumed := f.startOfficial(t, cold, "again", &run.TreeID)
			f.finish(t, resumed, completed)
			if countMethod(f.methods(t), "thread/resume") != 1 || countMethod(f.methods(t), "thread/start") != 1 {
				t.Fatal("first unregistered thread was replaced")
			}
			for _, row := range readCodexTree(t, f.log, run.TreeID) {
				if row.Type == runStarted {
					var start startRecord
					if err := json.Unmarshal(row.Payload, &start); err != nil || start.Selection.Permission != driver.MutatingEffects {
						t.Fatalf("initially unregistered thread gained task permission: %s", row.Payload)
					}
				}
			}
		})
	}
}

func TestCodexHostIsolatedNativeChildAndInheritedRefusals(t *testing.T) {
	f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{"official": {
		Calls: []codexfixture.HostCall{fixtureTask(`"checkout"`, `{"prompt":"isolated","worktree":true}`)},
	}})
	oid := worktreeFixtureRepo(t, f.work, map[string]string{"fixture.txt": "initial"})
	provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, req selectionWireRequest, input string, last providerapi.Message) {
		if input != "isolated" || hasSchedulerTool(req, "shell") || hasSchedulerTool(req, "mcp") || !hasSchedulerTool(req, "task") {
			t.Errorf("unexpected isolated Native call: %s %+v", input, req.Tools)
		}
		if last.Role == providerapi.RoleUser {
			writeSelectionReply(w, "", worktreeTask("inherit", `{"prompt":"refused","model":"work/vendor/model","independent":true}`),
				worktreeTask("nested", `{"prompt":"refused","model":"work/vendor/model","worktree":true,"independent":true}`))
			return
		}
		messages := req.Messages[len(req.Messages)-2:]
		if !strings.Contains(messages[0].Content, "permission_unsupported") || !strings.Contains(messages[1].Content, "worktree_nested_forbidden") {
			t.Errorf("isolated descendants were not rejected correctly: %+v", messages)
		}
		writeSelectionReply(w, "isolated result")
	})
	f.configFor(t, provider.URL, schedulerChat(1, 3, 8, 0), "test/vendor/native", true)
	var allocations atomic.Int32
	c, _ := f.open(t, f.log, worktreeTestHooks{systemDirectories: worktreeTestDirectories, allocated: func(worktreeAllocationRecord) { allocations.Add(1) }})
	run := f.startOfficial(t, c, "official", nil)
	f.finish(t, run, completed)
	rows, outputs := codexTaskRecords(t, f, run)
	if len(rows) != 1 || allocations.Load() != 1 || countMethod(f.methods(t), "launch") != 1 ||
		len(taskOutput(outputs, "task_start")) != 1 || rows[0].Worktree == nil || rows[0].Worktree.BaseCommit != oid {
		t.Fatalf("wrong isolated child allocation: %+v / %v", rows, f.methods(t))
	}
	result := taskReply(t, codexReplies(t, f.codexCase)[0])
	if result["worktree_key"] != rows[0].Worktree.Key || result["base_commit"] != oid || result["result"] != "isolated result" {
		t.Fatalf("worktree metadata missing from task response: %+v", result)
	}
}

func TestCodexHostUnboundAndCompetingResumes(t *testing.T) {
	f := newCodexTaskFixture(t, map[string]codexfixture.HostTurn{"bound": {Behavior: "approval"}})
	firstGate, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	checkGate := make(chan chan struct{}, 1)
	var target atomic.Pointer[string]
	var bound atomic.Pointer[string]
	provider := worktreeProvider(t, func(w http.ResponseWriter, r *http.Request, _ selectionWireRequest, input string, last providerapi.Message) {
		switch {
		case input == "seed":
			close(firstGate)
			select {
			case <-r.Context().Done():
			case <-release:
				writeSelectionReply(w, "seeded")
			}
		case input == "check" || input == "foreign":
			proceed := make(chan struct{})
			checkGate <- proceed
			select {
			case <-r.Context().Done():
			case <-proceed:
				writeSelectionReply(w, "checked")
			}
		case input == "misbound" && last.Role == providerapi.RoleUser:
			writeSelectionReply(w, "", worktreeTask("resume", fmt.Sprintf(`{"prompt":"wrong binding","task_id":%q}`, *bound.Load())))
		case input == "misbound":
			if !strings.Contains(last.Content, "incompatible thread binding") {
				t.Errorf("wrong official thread was not rejected: %q", last.Content)
			}
			writeSelectionReply(w, "rejected")
		case last.Role == providerapi.RoleUser:
			writeSelectionReply(w, "", worktreeTask("unbound", fmt.Sprintf(`{"prompt":"refused","task_id":%q}`, *target.Load())))
		case last.ToolCallID == "unbound":
			if !strings.Contains(last.Content, "binding_mismatch") {
				t.Errorf("unconfirmed official thread reached resume: %q", last.Content)
			}
			writeSelectionReply(w, "", worktreeTask("bound", `{"prompt":"bound","model":"work/vendor/model"}`))
		default:
			writeSelectionReply(w, "done")
		}
	})
	t.Cleanup(unblock)
	f.configFor(t, provider.URL, schedulerChat(1, 2, 8, 0), "test/vendor/native", true)
	c, l := f.open(t, f.log, worktreeTestHooks{})
	run := worktreeStart(t, c, f.work, "seed", nil)
	select {
	case <-firstGate:
	case <-time.After(4 * time.Second):
		t.Fatal("seed root did not enter provider")
	}
	parent := codexRootCall(t, c, run).ref
	spec := officialTaskSpec()
	node, err := c.AdmitChild(parent, spec)
	if err != nil || node.Selection.BackendRef != "" {
		t.Fatalf("initial admission did not reserve an unbound identity: %+v, %v", node, err)
	}
	spec.TaskID = node.TaskID
	target.Store(&node.TaskID)
	_, err = c.AdmitChild(parent, spec)
	taskFailure(t, err, driver.TaskParentMismatch)
	unblock()
	awaitTurn(t, l, run, completed)
	waitTaskLease(t, c, run)
	resumed := worktreeStart(t, c, f.work, "new bound", &run.TreeID)
	p := awaitTaskInteraction(t, c, resumed, localipc.ApprovalKind)
	bound.Store(&p.TaskID)
	active := codexRootCall(t, c, resumed).ref
	spec.TaskID = p.TaskID
	_, err = c.AdmitChild(active, spec)
	taskFailure(t, err, driver.TaskParentMismatch)
	if err := c.AnswerApproval(localipc.ApprovalParams{TreeID: p.TreeID, TaskID: p.TaskID, ApprovalID: p.ID, Decision: "allow"}); err != nil {
		t.Fatal(err)
	}
	awaitTurn(t, l, resumed, completed)
	waitTaskLease(t, c, resumed)
	for _, input := range []string{"check", "foreign"} {
		var sessionID *string
		if input == "check" {
			sessionID = &run.TreeID
		}
		probe := worktreeStart(t, c, f.work, input, sessionID)
		select {
		case proceed := <-checkGate:
			boundParent := codexRootCall(t, c, probe).ref
			if input == "foreign" {
				_, err := c.AdmitChild(boundParent, spec)
				taskFailure(t, err, driver.TaskParentMismatch)
			} else {
				for _, change := range []func(*NodeSpec){
					func(s *NodeSpec) { s.Selection.Model = "work/vendor/other" },
					func(s *NodeSpec) { s.Selection.Role = "reviewer" },
					func(s *NodeSpec) { s.Selection.Model, s.Selection.Provider = "alt/vendor/model", "alt" },
					func(s *NodeSpec) { s.Selection.BackendRef = codexfixture.AltThread },
				} {
					changed := spec
					change(&changed)
					_, err := c.AdmitChild(boundParent, changed)
					taskFailure(t, err, driver.BindingMismatch)
				}
				withoutTask := spec
				withoutTask.Permission = new(driver.MutatingEffects)
				_, err := c.AdmitChild(boundParent, withoutTask)
				taskFailure(t, err, driver.PermissionUnsupported)
			}
			close(proceed)
		case <-time.After(4 * time.Second):
			t.Fatal("resume probe did not reach Native parent")
		}
		awaitTurn(t, l, probe, completed)
	}
	if countMethod(f.methods(t), "thread/start") != 1 || countMethod(f.methods(t), "thread/resume") != 0 ||
		countMethod(eventKinds(readCodexTree(t, f.log, run.TreeID)), taskAdmitted) != 2 {
		t.Fatalf("an invalid continuation started a replacement thread: %v", f.methods(t))
	}
	waitTaskLease(t, c, resumed)
	f.setBehavior(t, "wrong-id")
	wrong := worktreeStart(t, c, f.work, "misbound", &run.TreeID)
	waitTaskLease(t, c, wrong)
	requireStatus(t, c, localipc.RunParams(wrong), completed)
	rows, out := codexTaskRecords(t, f, wrong)
	if len(rows) != 1 || rows[0].Op != "resume" || len(taskOutput(out, "task_start")) != 0 ||
		countMethod(f.methods(t), "thread/start") != 1 || countMethod(f.methods(t), "thread/resume") != 1 ||
		countMethod(f.methods(t), "turn/start") != 1 || countMethod(f.methods(t), "eof") != 2 ||
		taskTreeView(t, c, wrong.TreeID).TreeState[1].State != failed {
		t.Fatalf("unmatched official UUID escaped pre-start closeout: %+v / %+v", rows, f.trace(t))
	}
}
