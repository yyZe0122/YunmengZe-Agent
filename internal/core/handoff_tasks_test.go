package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/core/testdata/codexfixture"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestHandoffUsesThreadLocalUsageAndRegistrationWithTreeWideChildren(t *testing.T) {
	f := newHandoffCase(t, func(w http.ResponseWriter, _ string, last providerapi.Message) {
		if last.Role == providerapi.RoleUser {
			switch last.Content {
			case "seed tree":
				writeSelectionReply(w, "", worktreeTask("first", `{"prompt":"direct child","kind":"explore"}`))
				return
			case "direct child":
				writeSelectionReply(w, "", worktreeTask("nested", `{"prompt":"nested child"}`))
				return
			}
		}
		writeSelectionReply(w, "fixture child result")
	})
	f.configure(t, schedulerChat(1, 2, 3, 0))
	c, l, peer := f.open(t, f.log)
	seed := handoffStart(t, peer, "seed", f.nativeParams("seed tree", nil))
	handoffFinish(t, c, l, seed, completed)
	nodes := taskTreeView(t, c, seed.TreeID).TreeState
	if len(nodes) != 3 || nodes[1].ParentTaskID != seed.TreeID || nodes[2].ParentTaskID != nodes[1].TaskID {
		t.Fatalf("seed tree = %+v", nodes)
	}
	direct, nested := nodes[1].TaskID, nodes[2].TaskID
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	// Keep the tree limits while turning off dynamic task registration on the
	// first official thread. Switch back on in the succeeding generation.
	f.configure(t, strings.Replace(schedulerChat(1, 2, 3, 0), `"task":{`, `"task":{"enabled":false,`, 1))
	f.setup.HostTurns[handoffMessage("old context", "first official")] = codexfixture.HostTurn{Tokens: 100}
	f.setBehavior(t, "")
	c, l, peer = f.open(t, f.log)
	to := f.switchParams(seed.TreeID, "codex", "work/vendor/old", new("old context"))
	old := handoffStart(t, peer, "switch-old", confirmedHandoff(to, handoffPrepare(t, peer, to), "first official"))
	handoffFinish(t, c, l, old, completed)
	oldBinding := handoffQueryRun(t, peer, old).Target
	if driver.Permission(oldBinding.Permission)&driver.Task != 0 {
		t.Fatal("disabled dynamic task registered on the old thread")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	f.configure(t, schedulerChat(1, 4, 16, 0))
	bad := func(id, args string) codexfixture.HostCall {
		call := fixtureTask(id, args)
		call.Expect = "failure"
		return call
	}
	f.setup.HostTurns[handoffMessage("new context", "second official")] = codexfixture.HostTurn{Tokens: 7, Calls: []codexfixture.HostCall{
		fixtureTask(`"resume"`, fmt.Sprintf(`{"prompt":"resume direct","task_id":%q}`, direct)),
		bad(`"wrong-parent"`, fmt.Sprintf(`{"prompt":"wrong parent","task_id":%q}`, nested)),
		bad(`"changed-model"`, fmt.Sprintf(`{"prompt":"rebind","task_id":%q,"model":"test/vendor/new"}`, direct)),
		bad(`"too-many"`, `{"prompt":"new child at capacity","model":"test/vendor/native"}`),
	}}
	f.setup.HostTurns["ordinary resume"] = codexfixture.HostTurn{Tokens: 11, NextTokens: 11, UsageGate: ".allow-usage-return"}
	f.setBehavior(t, "")
	c, l, peer = f.open(t, f.log)
	to = f.switchParams(seed.TreeID, "codex", "work/vendor/new", new("new context"))
	switched := handoffStart(t, peer, "switch-new", confirmedHandoff(to, handoffPrepare(t, peer, to), "second official"))
	handoffFinish(t, c, l, switched, completed)
	newBinding := handoffQueryRun(t, peer, switched).Target
	if driver.Permission(newBinding.Permission)&driver.Task == 0 || newBinding.BackendRef == oldBinding.BackendRef {
		t.Fatal("new official thread inherited the old registration or reference")
	}
	var registrations []bool
	for _, row := range f.trace(t) {
		if row.Method == "thread/start" {
			registrations = append(registrations, row.DynamicTools != "")
		}
	}
	if !slices.Equal(registrations, []bool{false, true}) {
		t.Fatalf("actual thread registration bits = %v", registrations)
	}
	replies := codexReplies(t, f.codexCase)
	if len(replies) != 4 {
		t.Fatalf("dynamic task replies = %d", len(replies))
	}
	if got := taskReply(t, replies[0]); got["task_id"] != direct || got["result"] != "fixture child result" {
		t.Fatalf("the new root did not resume its historical child: %+v", got)
	}
	for i, reason := range []driver.SelectionError{driver.TaskParentMismatch, driver.BindingMismatch, driver.TreeNodeLimit} {
		if got := taskReply(t, replies[i+1]); !strings.Contains(got["error"], string(reason)) {
			t.Fatalf("refused historical task %d = %+v, expected %s", i, got, reason)
		}
	}
	admissions, _ := codexTaskRecords(t, f.codexTaskFixture, switched)
	if len(admissions) != 1 || admissions[0].TaskID != direct || admissions[0].Op != "resume" || admissions[0].ParentID != seed.TreeID ||
		admissions[0].Selection.Permission&driver.MutatingEffects != 0 {
		t.Fatalf("child continuation changed its binding, permission or node count: %+v", admissions)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c, l, peer = f.open(t, f.log)
	continued := handoffStart(t, peer, "resume-new", f.nativeParams("ordinary resume", &seed.TreeID))
	waitCodexFixture(t, func() bool {
		_, records := codexTaskRecords(t, f.codexTaskFixture, continued)
		return len(taskOutput(records, "usage")) == 1
	})
	var startSeq int64
	for _, row := range readTree(t, f.log, seed.TreeID) {
		if row.Type != runStarted {
			continue
		}
		var record startRecord
		if err := json.Unmarshal(row.Payload, &record); err != nil {
			t.Fatal(err)
		}
		if record.RunID == continued.RunID {
			startSeq = row.Seq
		}
	}
	parent := driver.ParentRef{TreeID: seed.TreeID, TaskID: seed.TreeID, RunID: continued.RunID, Seq: startSeq}
	permission := driver.FileWrite
	_, err := c.AdmitChild(parent, driver.NodeSpec{TaskID: direct, Permission: &permission})
	requireCode(t, err, "permission_escalation")
	parent.Seq--
	_, err = c.AdmitChild(parent, driver.NodeSpec{TaskID: direct})
	requireCode(t, err, "task_parent_mismatch")
	f.write(t, ".allow-usage-return", "release last sample")
	handoffFinish(t, c, l, continued, completed)
	for i, run := range []localipc.StartTurnResult{old, switched, continued} {
		_, records := codexTaskRecords(t, f.codexTaskFixture, run)
		usage := slices.DeleteFunc(taskOutput(records, "usage"), func(row outputRecord) bool { return row.Event.TaskID != "" })
		if len(usage) != 1 || usage[0].Event.Usage.TotalTokens != []providerapi.TokenCount{100, 7, 4}[i] {
			t.Fatalf("wrong session-local usage for run %d: %+v", i, usage)
		}
	}
	if history := f.officialHistory(t, newBinding); !slices.Equal(history, []string{handoffMessage("new context", "second official"), "ordinary resume"}) {
		t.Fatal("ordinary resume or history used the obsolete official thread")
	}
}
