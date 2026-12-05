package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func schedulerRequest(t *testing.T, r *http.Request) (selectionWireRequest, string, providerapi.Message) {
	t.Helper()
	var request selectionWireRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		t.Error(err)
		return request, "", providerapi.Message{}
	}
	for _, msg := range request.Messages {
		if msg.Role == providerapi.RoleUser {
			return request, msg.Content, request.Messages[len(request.Messages)-1]
		}
	}
	t.Error("provider request omitted the user message")
	return request, "", providerapi.Message{}
}

func hasSchedulerTool(request selectionWireRequest, name string) bool {
	return slices.ContainsFunc(request.Tools, func(tool struct{ Function struct{ Name string } }) bool {
		return tool.Function.Name == name
	})
}

func TestNativeSchedulerSingleSlotRunsThreeLevels(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, first, last := schedulerRequest(t, r)
		mu.Lock()
		requests = append(requests, first)
		mu.Unlock()
		if hasSchedulerTool(request, "write") || hasSchedulerTool(request, "shell") ||
			hasSchedulerTool(request, "task") != (first != "C") {
			t.Errorf("wrong tool permissions for %s: %+v", first, request.Tools)
		}
		if last.Role == providerapi.RoleTool {
			switch first {
			case "A", "B":
				want := "C finished"
				if first == "A" {
					want = "B finished"
				}
				if !strings.Contains(last.Content, want) {
					t.Errorf("%s missed child result %s: %s", first, want, last.Content)
				}
			case "C":
				if !strings.Contains(last.Content, "unavailable") {
					t.Errorf("forged leaf task was accepted: %s", last.Content)
				}
			}
			writeSelectionReply(w, first+" finished")
			return
		}
		switch first {
		case "A":
			writeSelectionReply(w, "", providerapi.ToolCall{ID: "ab", Name: "task", Arguments: `{"prompt":"B","kind":"explore"}`})
		case "B":
			writeSelectionReply(w, "", providerapi.ToolCall{ID: "bc", Name: "task", Arguments: `{"prompt":"C"}`})
		case "C":
			writeSelectionReply(w, "", providerapi.ToolCall{ID: "forged", Name: "task", Arguments: `{"prompt":"never run"}`})
		default:
			t.Errorf("unexpected provider request for %q", first)
			writeSelectionReply(w, "unexpected")
		}
	}))
	defer server.Close()
	writeTaskTreeConfig(t, config, server.URL, schedulerChat(1, 2, 16, 32))
	writeCoreRule(t, config, "AGENTS.md", "Preserve the actual parent and the original evidence.")
	log, l := session.NewMemoryTreeLog(), newTestListener()
	c := startTestCore(t, config, l, log, openNative)
	start, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "A", Mode: new("plan")})
	if err != nil {
		t.Fatal(err)
	}
	awaitTurn(t, l, start, completed)
	mu.Lock()
	if want := []string{"A", "B", "C", "C", "B", "A"}; !slices.Equal(requests, want) {
		t.Errorf("model order = %v, want %v", requests, want)
	}
	mu.Unlock()
	view := taskTreeView(t, c, start.TreeID)
	if len(view.TreeState) != 3 || len(view.PartialText) != 3 {
		t.Fatalf("three-level view = %+v", view)
	}
	a, b, d := view.TreeState[0], view.TreeState[1], view.TreeState[2]
	if b.ParentTaskID != a.TaskID || d.ParentTaskID != b.TaskID {
		t.Fatalf("wrong committed parent edges: %+v", view.TreeState)
	}
	for i, node := range []localipc.TreeNode{d, b, a} {
		if node.State != completed || view.PartialText[i].TaskID != node.TaskID || view.PartialText[i].Text != string(rune('C'-i))+" finished" {
			t.Fatalf("output misattributed: %+v / %+v", node, view.PartialText[i])
		}
	}
	lastStart := int64(0)
	store := nativeV2Store(t, config)
	for _, node := range view.TreeState {
		rows := queryRules(t, c, start, lastStart)
		if len(rows) != 1 || rows[0].TaskID != node.TaskID || rows[0].State != driver.RulesApplied {
			t.Fatalf("rule receipt for %s = %+v", node.TaskID, rows)
		}
		lastStart = rows[0].StartSeq
		private, err := store.Get(t.Context(), node.TaskID)
		if err != nil || private.ParentID != node.ParentTaskID || private.Mode != session.Plan {
			t.Fatalf("private session for %s = %+v, %v", node.TaskID, private, err)
		}
	}
	var transitions []string
	names := map[string]string{a.TaskID: "A", b.TaskID: "B", d.TaskID: "C"}
	for _, row := range readTree(t, log, start.TreeID) {
		record, err := decodeTreeRecord(row)
		if err != nil {
			t.Fatal(err)
		}
		switch record := record.(type) {
		case taskStateRecord:
			transitions = append(transitions, names[record.TaskID]+" "+record.State)
		case outputRecord:
			if record.Event.Type == "task_start" || record.Event.Type == "task_end" {
				transitions = append(transitions, names[record.Event.TaskID]+" "+record.Event.Type)
			}
		}
	}
	want := []string{"A running", "A waiting", "B task_start", "B waiting", "C task_start", "C task_end", "B running", "B task_end", "A running"}
	if !slices.Equal(transitions, want) {
		t.Fatalf("yield and reacquire order = %v, want %v", transitions, want)
	}
	cold := startTestCore(t, config, newTestListener(), log, memoryFactory)
	if got := taskTreeView(t, cold, start.TreeID); !reflect.DeepEqual(got, view) || len(cold.workspaces) != 0 {
		t.Fatalf("cold replay differs or opened an Engine: %+v / %+v", got, view)
	}
}

func TestNativeSchedulerDepthZeroRejectsForgedTask(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, first, last := schedulerRequest(t, r)
		if hasSchedulerTool(request, "task") || first != "root" {
			t.Errorf("depth-zero request exposed task or executed a child: %s", first)
		}
		if calls.Add(1) == 1 {
			writeSelectionReply(w, "", providerapi.ToolCall{ID: "forged", Name: "task", Arguments: `{"prompt":"never run"}`})
			return
		}
		if last.Role != providerapi.RoleTool || !strings.Contains(last.Content, "unavailable") {
			t.Errorf("forged task did not return a denied tool result: %+v", last)
		}
		writeSelectionReply(w, "root result")
	}))
	defer server.Close()
	writeTaskTreeConfig(t, config, server.URL, schedulerChat(1, 0, 3, 32))
	log, l := session.NewMemoryTreeLog(), newTestListener()
	c := startTestCore(t, config, l, log, openNative)
	start, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "root"})
	if err != nil {
		t.Fatal(err)
	}
	awaitTurn(t, l, start, completed)
	if calls.Load() != 2 || len(taskTreeView(t, c, start.TreeID).TreeState) != 1 {
		t.Fatal("depth-zero root gained a descendant")
	}
}

func TestNativeSchedulerThreeIndependentChildrenAndSerialBoundary(t *testing.T) {
	config, one, two := t.TempDir(), t.TempDir(), t.TempDir()
	entered := make(chan string, 8)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var active, peak atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		request, first, last := schedulerRequest(t, r)
		switch {
		case strings.HasPrefix(first, "child"):
			entered <- first
			<-release
			writeSelectionReply(w, first+" result")
		case first == "root" && last.Role == providerapi.RoleUser:
			var batch []providerapi.ToolCall
			for i := range 3 {
				batch = append(batch, providerapi.ToolCall{ID: fmt.Sprint(i), Name: "task", Arguments: fmt.Sprintf(`{"prompt":"child%d","independent":true}`, i)})
			}
			batch = append(batch, providerapi.ToolCall{ID: "denied", Name: "task", Arguments: `{"prompt":" ","independent":true}`},
				providerapi.ToolCall{ID: "serial", Name: "glob", Arguments: `{"pattern":"*"}`})
			writeSelectionReply(w, "", batch...)
		case first == "root":
			calls := request.Messages[len(request.Messages)-5:]
			for i, msg := range calls {
				want := []string{"0", "1", "2", "denied", "serial"}[i]
				if msg.Role != providerapi.RoleTool || msg.ToolCallID != want {
					t.Errorf("tool result order at %d = %+v, want %s", i, msg, want)
				}
				if i < 3 && !strings.Contains(msg.Content, fmt.Sprintf("child%d result", i)) {
					t.Errorf("missing successful child result: %+v", msg)
				}
			}
			if !strings.Contains(calls[3].Content, "prompt is required") {
				t.Errorf("validation error was lost: %+v", calls[3])
			}
			writeSelectionReply(w, "root done")
		default:
			entered <- first
			writeSelectionReply(w, "other done")
		}
	}))
	defer server.Close()
	defer unblock()
	writeTaskTreeConfig(t, config, server.URL, schedulerChat(3, 2, 16, 32))
	log, l := session.NewMemoryTreeLog(), newTestListener()
	c := startTestCore(t, config, l, log, openNative)
	root, err := c.StartTurn(localipc.StartTurnParams{Workspace: one, Input: "root"})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		select {
		case name := <-entered:
			if !strings.HasPrefix(name, "child") {
				t.Fatalf("unexpected call %s before batch", name)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("three children did not acquire the three available slots")
		}
	}
	other, err := c.StartTurn(localipc.StartTurnParams{Workspace: two, Input: "other root"})
	if err != nil {
		t.Fatal(err)
	}
	if view := taskTreeView(t, c, other.TreeID); view.TreeState[0].State != queued {
		t.Fatalf("other workspace did not share the global slot limit: %+v", view)
	}
	for _, row := range readTree(t, log, root.TreeID) {
		if row.Type == driverOutput && strings.Contains(string(row.Payload), `"tool":"glob"`) {
			t.Fatal("serial tool ran while the child batch held its slots")
		}
	}
	unblock()
	awaitTurn(t, l, other, completed)
	awaitTurn(t, l, root, completed)
	if peak.Load() != 3 {
		t.Fatalf("global provider concurrency peaked at %d", peak.Load())
	}
}

func TestNativeSchedulerResumesLegacyNativeSyncWithoutDelegation(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	rootID, leafID := "", session.NewID()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, user, last := schedulerRequest(t, r)
		switch {
		case user == "resume old" && last.Role == providerapi.RoleUser:
			writeSelectionReply(w, "", providerapi.ToolCall{ID: "resume", Name: "task",
				Arguments: fmt.Sprintf(`{"prompt":"legacy leaf","task_id":%q}`, leafID)})
		case user == "legacy leaf":
			if hasSchedulerTool(request, "task") || hasSchedulerTool(request, "write") {
				t.Errorf("legacy leaf %s from %s gained effects", leafID, rootID)
			}
			writeSelectionReply(w, "legacy result")
		default:
			if !strings.Contains(last.Content, "legacy result") {
				t.Errorf("old child did not return its result: %+v", last)
			}
			writeSelectionReply(w, "continued")
		}
	}))
	defer server.Close()
	writeTaskTreeConfig(t, config, server.URL, schedulerChat(1, 3, 8, 32))
	path, _, wsID, err := resolveWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	store := nativeV2Store(t, config)
	root, err := store.Create(t.Context(), session.Session{Workspace: path, Mode: session.Agent, Model: "test/model"})
	if err != nil {
		t.Fatal(err)
	}
	rootID = root.ID
	if _, err := store.CreateChild(t.Context(), leafID, session.Session{
		ParentID: rootID, Workspace: path, Mode: session.Plan, Model: "test/model", Kind: driver.RoleExplore,
	}); err != nil {
		t.Fatal(err)
	}
	log, l := session.NewMemoryTreeLog(), newTestListener()
	runID := session.NewID()
	limits := treeLimits{3, 8}
	full := budgetRecord{Steps: 32, LimitedSteps: true, Duration: 2 * time.Minute}
	ceiling := budgetRecord{Steps: 4, LimitedSteps: true, Duration: time.Minute}
	rules := rulesRecord(emptyTaskRules())
	rootSelection := recordedRuleSelection(rootID, driver.FileWrite|driver.Shell|driver.Task)
	leafSelection := recordedRuleSelection(leafID, 0)
	leafSelection.Role, leafSelection.Mode = driver.RoleExplore, driver.Plan
	appendSelectionTestRow(t, log, rootID, 0, runStarted, startRecord{
		RunID: runID, InstanceID: session.NewID(), Workspace: path, WorkspaceID: wsID,
		Selection: rootSelection, Rules: &rules, Limits: &limits, Budget: &full,
	})
	appendSelectionTestRow(t, log, rootID, 1, taskAdmitted, taskAdmissionRecord{
		RunID: runID, TaskID: leafID, ParentID: rootID, ParentSeq: 1, Depth: 1, Op: "create", Source: nativeTask,
		Selection: leafSelection, SampledAt: utcTime(time.Now().UTC()), Remaining: full, Budget: ceiling,
	})
	appendSelectionTestRow(t, log, rootID, 2, driverOutput, outputRecord{
		RunID: runID, Event: driver.Event{Type: "task_start", TaskID: leafID, Text: driver.RoleExplore},
		Selection: leafSelection, Rules: &rules, AdmissionSeq: new(int64(2)),
	})
	appendSelectionTestRow(t, log, rootID, 3, driverOutput, outputRecord{
		RunID: runID, Event: driver.Event{Type: "task_end", TaskID: leafID, Text: completed},
	})
	orphan := session.NewID()
	neverStarted := leafSelection
	neverStarted.BackendRef = orphan
	appendSelectionTestRow(t, log, rootID, 4, taskAdmitted, taskAdmissionRecord{
		RunID: runID, TaskID: orphan, ParentID: rootID, ParentSeq: 1, Depth: 1, Op: "create", Source: nativeTask,
		Selection: neverStarted, SampledAt: utcTime(time.Now().UTC()), Remaining: full, Budget: ceiling,
	})
	appendSelectionTestRow(t, log, rootID, 5, runFinished, finishRecord{RunID: runID, State: completed})
	before := readTree(t, log, rootID)
	c := startTestCore(t, config, l, log, openNative)
	if old := taskTreeView(t, c, rootID); len(old.TreeState) != 3 || old.TreeState[2].State != admitted || len(c.workspaces) != 0 {
		t.Fatalf("legacy view or just-admitted state was changed: %+v", old)
	}
	start, err := c.StartTurn(localipc.StartTurnParams{Workspace: path, Input: "resume old", SessionID: &rootID})
	if err != nil {
		t.Fatal(err)
	}
	awaitTurn(t, l, start, completed)
	after := readTree(t, log, rootID)
	if !reflect.DeepEqual(before, after[:len(before)]) {
		t.Fatal("scheduled continuation rewrote historical events")
	}
	var resumed taskAdmissionRecord
	for _, row := range after[len(before):] {
		if row.Type == taskAdmitted {
			if err := json.Unmarshal(row.Payload, &resumed); err != nil {
				t.Fatal(err)
			}
		}
	}
	if resumed.Op != "resume" || resumed.Source != hostTask || resumed.TaskID != leafID || resumed.ParentID != rootID ||
		resumed.Selection != leafSelection || !resumed.Budget.within(ceiling) {
		t.Fatalf("legacy host continuation changed its binding or ceiling: %+v", resumed)
	}
	want := taskTreeView(t, c, rootID)
	cold := startTestCore(t, config, newTestListener(), log, memoryFactory)
	if got := taskTreeView(t, cold, rootID); !reflect.DeepEqual(got, want) || len(cold.workspaces) != 0 {
		t.Fatalf("mixed cold replay = %+v, want %+v", got, want)
	}
}
