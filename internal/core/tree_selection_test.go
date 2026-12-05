package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func TestLegacyRootSelectionIsRecoveredOnlyOnTurn(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	path, _, workspaceID, err := resolveWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.Open(filepath.Join(config, "platform", "v2", "native-sessions"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	root, err := store.Create(t.Context(), session.Session{Workspace: path, Kind: driver.RoleExplore, Mode: session.Plan, Model: "test / model"})
	if err != nil {
		t.Fatal(err)
	}
	log := session.NewMemoryTreeLog()
	old := localipc.RunParams{TreeID: root.ID, RunID: session.NewID()}
	appendSelectionTestRow(t, log, root.ID, 0, runStarted, startRecord{RunID: old.RunID, InstanceID: session.NewID(), Workspace: path, WorkspaceID: workspaceID})
	appendSelectionTestRow(t, log, root.ID, 1, runFinished, finishRecord{RunID: old.RunID, State: completed})
	before := readTree(t, log, root.ID)
	l := newTestListener()
	c := startTestCore(t, config, l, log, func(ctx context.Context, config, dir string, opts agent.OpenOptions) (workspaceEngine, error) {
		engine, err := agent.Open(ctx, config, dir, opts)
		return quietEngine{engine}, err
	})
	requireStatus(t, c, old, completed)
	if len(c.workspaces) != 0 || c.snapshot != nil {
		t.Fatal("historical lookup opened configuration or an Engine")
	}
	got, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "resume legacy", SessionID: &root.ID})
	if err != nil {
		t.Fatal(err)
	}
	awaitTurn(t, l, got, completed)
	rows := readTree(t, log, root.ID)
	if len(rows) != 5 || !bytes.Equal(rows[0].Payload, before[0].Payload) || !bytes.Equal(rows[1].Payload, before[1].Payload) {
		t.Fatalf("legacy rows changed: before=%+v after=%+v", before, rows)
	}
	var started startRecord
	if err := json.Unmarshal(rows[2].Payload, &started); err != nil {
		t.Fatal(err)
	}
	want := driver.Selection{Driver: driver.NativeID, Provider: "test", Model: "test/model", Role: root.Kind, RequestedMode: driver.Plan, Mode: driver.Plan, BackendRef: root.ID}
	if driver.Selection(started.Selection) != want {
		t.Fatalf("legacy binding = %+v, want %+v", started.Selection, want)
	}
}

func TestReplayRejectsDamagedSelectionBeforeOpeningEngine(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	path, _, workspaceID, err := resolveWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	type event struct {
		typ    string
		record any
	}
	for _, fault := range []string{
		"null", "partial", "missing-zero-permission", "duplicate-field", "disappeared", "driver changed", "legacy driver changed", "role changed", "backend changed",
		"conflicting instance", "invalid mode", "plan write", "explore shell", "explore task escalation", "invalid permission bit",
		"task missing", "task role changed", "child ceiling", "child output without task permission", "child output before task start this run",
	} {
		t.Run(fault, func(t *testing.T) {
			log := session.NewMemoryTreeLog()
			treeID, first, next, childID := session.NewID(), session.NewID(), session.NewID(), session.NewID()
			parent := driver.Selection{Driver: driver.NativeID, Provider: "test", Model: "test/model", Role: driver.RoleGeneral, RequestedMode: driver.Agent,
				Mode: driver.Agent, Permission: driver.AllEffects, BackendRef: treeID}
			root := startRecord{RunID: first, InstanceID: session.NewID(), Workspace: path, WorkspaceID: workspaceID, Selection: selectionRecord(parent)}
			later := root
			later.RunID = next
			events := []event{{runStarted, root}, {runFinished, finishRecord{RunID: first, State: completed}}}
			var tail []event
			switch fault {
			case "null", "partial", "missing-zero-permission", "duplicate-field":
				raw, err := json.Marshal(later)
				if err != nil {
					t.Fatal(err)
				}
				var record map[string]json.RawMessage
				if err := json.Unmarshal(raw, &record); err != nil {
					t.Fatal(err)
				}
				selection := record["selection"]
				switch fault {
				case "null":
					selection = json.RawMessage(`null`)
				case "partial":
					selection = json.RawMessage(`{"driver":"native"}`)
				case "missing-zero-permission":
					selection = bytes.Replace(selection, []byte(`"effective_permission":15,`), nil, 1)
				case "duplicate-field":
					selection = bytes.Replace(selection, []byte(`"role":"general"`), []byte(`"role":"explore","role":"general"`), 1)
				}
				record["selection"] = selection
				tail = []event{{runStarted, record}}
			case "disappeared":
				later.Selection = selectionRecord{}
			case "driver changed":
				later.Selection.Driver = "fake"
			case "legacy driver changed":
				root.Selection = selectionRecord{}
				events[0].record = root
				later.Selection.Driver = "fake"
			case "role changed":
				later.Selection.Role = "reviewer"
			case "backend changed":
				later.Selection.BackendRef = session.NewID()
			case "conflicting instance":
				later.Selection.Provider = "other"
			case "invalid mode":
				later.Selection.RequestedMode = "other"
			case "plan write":
				later.Selection.RequestedMode, later.Selection.Mode, later.Selection.Permission = driver.Plan, driver.Plan, driver.FileWrite
			case "explore shell":
				later.Selection.Role, later.Selection.Mode, later.Selection.Permission = driver.RoleExplore, driver.Plan, driver.Shell
			case "explore task escalation":
				root.Selection.Role, root.Selection.Mode, root.Selection.Permission = driver.RoleExplore, driver.Plan, 0
				events[0].record = root
				later.Selection = root.Selection
				later.Selection.Permission = driver.Task
			case "invalid permission bit":
				later.Selection.Permission |= 0x80
			case "child output without task permission":
				later.Selection.Permission = driver.MutatingEffects
				delta := driver.Event{TaskID: childID, Type: "delta", Text: "unexpected child output"}
				tail = []event{{runStarted, later}, {driverOutput, outputRecord{RunID: next, Event: delta}}}
			case "task missing", "task role changed", "child ceiling", "child output before task start this run":
				start := driver.Event{TaskID: childID, Type: "task_start", Text: driver.RoleGeneral}
				child := driver.Selection{Driver: driver.NativeID, Provider: "test", Model: "test/model", Role: driver.RoleGeneral,
					RequestedMode: driver.Agent, Mode: driver.Plan, BackendRef: childID}
				events = []event{{runStarted, root}, {driverOutput, outputRecord{RunID: first, Event: start, Selection: selectionRecord(child)}}, {runFinished, finishRecord{RunID: first, State: completed}}}
				switch fault {
				case "task missing":
					child = driver.Selection{}
				case "task role changed":
					child.Role, start.Text = "reviewer", "reviewer"
				case "child ceiling":
					child.RequestedMode, child.Mode, child.Permission = driver.Agent, driver.Agent, driver.MCP
				case "child output before task start this run":
					start = driver.Event{TaskID: childID, Type: "delta", Text: "output without a start this run"}
					child = driver.Selection{}
				}
				tail = []event{{runStarted, later}, {driverOutput, outputRecord{RunID: next, Event: start, Selection: selectionRecord(child)}}}
			}
			if tail == nil {
				tail = []event{{runStarted, later}}
			}
			for i, e := range append(events, tail...) {
				appendSelectionTestRow(t, log, treeID, int64(i), e.typ, e.record)
			}
			c := startTestCore(t, config, newTestListener(), log, func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
				t.Error("corrupt replay reached the Engine factory")
				return nil, errors.New("unexpected Engine open")
			})
			_, err := c.Status(localipc.RunParams{TreeID: treeID, RunID: first})
			requireCode(t, err, errStorage)
			_, err = c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "cannot fall back to legacy", SessionID: &treeID})
			requireCode(t, err, errStorage)
		})
	}
}
