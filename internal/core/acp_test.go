package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/acp"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/driver/codex"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

const (
	acpTestModel = "kimi/chat"
	acpTestRef   = "  agent/session/会話🧌  "
)

func writeACPCoreConfig(t *testing.T, config string, steps int, mcp, named bool) {
	t.Helper()
	profile := ""
	if named {
		profile = `,"acp_profile":"kimi-code"`
	}
	missing := filepath.Join(config, "never-installed.exe")
	writeSelectionConfig(t, config, fmt.Sprintf(`{"model":"test/model","models":{"subagent":%q},
		"provider":{"test":{"protocol":"openai-chat","options":{"baseURL":"http://127.0.0.1:1"},"models":{"model":{}}},
		"kimi":{"driver":"acp","executable":%q%s},"alternate":{"driver":"acp","executable":%q%s},
		"codex":{"driver":"codex","executable":%q},"claude":{"driver":"claude","executable":%q}},
		"chat":{"max_iterations":%d},"mcp":{"enabled":%t}}`,
		acpTestModel, missing, profile, missing, profile, missing, missing, steps, mcp))
}

func acpStartParams(workspace string) localipc.StartTurnParams {
	return localipc.StartTurnParams{Workspace: workspace, Input: "offline ACP", Driver: new(acp.ID), Model: new(acpTestModel)}
}

func noACPBackend(t *testing.T) engineFactory {
	t.Helper()
	return func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
		t.Error("ACP check opened a Native backend")
		return nil, errors.New("unexpected Native backend")
	}
}

func TestACPCoreRootAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, code                            string
		mode, role                            *string
		steps                                 int
		noMCP, noBridge, ephemeral, noProfile bool
	}{
		{name: "plan", code: "strict_plan_unsupported", mode: new("plan")},
		{name: "explore", code: "strict_plan_unsupported", role: new("explore")},
		{name: "steps", code: "step_limit_unsupported", steps: 1},
		{name: "MCP disabled", code: "permission_unsupported", noMCP: true},
		{name: "bridge missing", code: "approval_unavailable", noBridge: true},
		{name: "ephemeral", code: "config_error", ephemeral: true},
		{name: "profile missing", code: "config_error", noProfile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, workspace := t.TempDir(), t.TempDir()
			writeACPCoreConfig(t, config, tc.steps, !tc.noMCP, !tc.noProfile)
			var log treeLog
			if tc.ephemeral {
				log = session.NewMemoryTreeLog()
			}
			c := startTestCore(t, config, newTestListener(), log, noACPBackend(t))
			if tc.noBridge {
				c.bindInteractions = nil
			}
			p := acpStartParams(workspace)
			p.Mode, p.Role = tc.mode, tc.role
			result, err := c.StartTurn(p)
			requireCode(t, err, localipc.CommandError(tc.code))
			if result != (localipc.StartTurnResult{}) {
				t.Fatalf("rejected request received a tree/run ID: %+v", result)
			}
			requireNoACPCoreDir(t, config, "auth")
			requireNoACPCoreDir(t, config, "trees")
		})
	}
	t.Run("effective permission ceilings", func(t *testing.T) {
		config, workspace := t.TempDir(), t.TempDir()
		writeACPCoreConfig(t, config, 0, true, true)
		c := startTestCore(t, config, newTestListener(), nil, noACPBackend(t))
		for _, tc := range []struct {
			mask driver.Permission
			code driver.SelectionError
		}{{0, driver.StrictPlanUnsupported}, {driver.FileWrite | driver.Shell, driver.PermissionUnsupported}} {
			_, err := c.chooseRoot(acpStartParams(workspace), workspace, driver.Selection{}, &tc.mask, treeLimits{}, false)
			taskFailure(t, err, tc.code)
		}
	})
}

func requireNoACPCoreDir(t *testing.T, config, name string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(config, "platform", "v2", name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s was touched: %v", name, err)
	}
}

func TestACPCoreChildAdmissionBlocksExplicitAndInferredDrivers(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	writeACPCoreConfig(t, config, 0, true, true)
	calls := make(chan driverCall, 1)
	c, err := start(t.Context(), config, startOptions{
		listen: newTestListener().listen, log: session.NewMemoryTreeLog(),
		worktreeTests: worktreeTestHooks{command: func(*exec.Cmd) { t.Error("ACP child consulted Git") }},
		factory: func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			return &testEngine{dir: dir, store: session.NewMemory(), run: controlledRunner(calls)}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	run, root, finish := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: workspace})
	defer finish()
	before := taskTreeView(t, c, run.TreeID).Seq
	for _, req := range []NodeSpec{
		{Selection: driver.Selection{Driver: acp.ID, Model: acpTestModel,
			Provider: "kimi", Role: driver.RoleGeneral, RequestedMode: driver.Agent}},
		{Selection: driver.Selection{Model: acpTestModel}},
		{}, // Model and driver come from the subagent configuration.
		{Worktree: new(true)},
	} {
		_, err := c.AdmitChild(root.tasks.Parent, req)
		taskFailure(t, err, driver.PermissionUnsupported)
	}
	if got := taskTreeView(t, c, run.TreeID).Seq; got != before {
		t.Fatalf("refused child changed the committed head from %d to %d", before, got)
	}
	requireNoACPCoreDir(t, config, "auth")
}

func TestACPCoreHandoffBlockedInBothDirections(t *testing.T) {
	for _, edge := range []struct{ source, target, model string }{
		{acp.ID, driver.NativeID, "test/model"},
		{acp.ID, codex.ID, "codex/chat"},
		{acp.ID, claude.ID, "claude/chat"},
		{acp.ID, acp.ID, "kimi/other"},
		{acp.ID, acp.ID, "alternate/chat"},
		{driver.NativeID, acp.ID, acpTestModel},
		{codex.ID, acp.ID, acpTestModel},
		{claude.ID, acp.ID, acpTestModel},
	} {
		t.Run(edge.source+" to "+edge.target+"/"+edge.model, func(t *testing.T) {
			config, workspace := t.TempDir(), t.TempDir()
			writeACPCoreConfig(t, config, 0, true, true)
			log, err := session.OpenTreeLog(config)
			if err != nil {
				t.Fatal(err)
			}
			treeID := session.NewID()
			begin := acpJournalStart(t, config, workspace, treeID, edge.source)
			finish := finishRecord{RunID: begin.RunID, State: completed}
			if isOfficialDriver(edge.source) {
				finish.ReclaimScope = proctree.Tree
			}
			for i, row := range []session.TreeEvent{
				claudeRow(t, runStarted, begin),
				claudeRow(t, taskState, taskStateRecord{RunID: begin.RunID, TaskID: treeID, Seq: 1, State: running}),
				claudeRow(t, runFinished, finish),
			} {
				if _, err := (handoffSeedLog{log}).AppendEvent(t.Context(), treeID, int64(i), row.Type, row.Payload); err != nil {
					t.Fatal(err)
				}
			}
			c := startTestCore(t, config, newTestListener(), log, noACPBackend(t))
			p := localipc.PrepareHandoffParams{TreeID: treeID, Workspace: workspace, Driver: edge.target, Model: edge.model}
			_, err = c.PrepareHandoff(p)
			taskFailure(t, err, driver.HandoffUnsupported)
			start := localipc.StartTurnParams{Workspace: workspace, SessionID: &treeID, Driver: &p.Driver, Model: &p.Model,
				Input: "new prompt", Handoff: &localipc.HandoffConfirmation{BaseSeq: 3, Body: "original handoff", Confirmed: true}}
			_, err = c.StartTurn(start)
			taskFailure(t, err, driver.HandoffUnsupported)
			if got := taskTreeView(t, c, treeID).Seq; got != 3 {
				t.Fatalf("handoff changed the tree head to %d", got)
			}
			requireNoACPCoreDir(t, config, "auth")

			// Replay the same unsupported edge with a valid digest and source.
			target := acpJournalStart(t, config, workspace, treeID, edge.target)
			target.InstanceID = c.InstanceID()
			target.Selection.Model = edge.model
			target.Selection.Provider, _, _ = driver.SplitModelRef(edge.model)
			if target.Selection.BackendRef == begin.Selection.BackendRef {
				target.Selection.BackendRef = session.NewID()
			}
			payload, err := driver.NewHandoff(start.Handoff.Body)
			if err != nil {
				t.Fatal(err)
			}
			tree := c.tree(treeID)
			tree.mu.Lock()
			forged := c.prepareHandoffRecord(tree.state, driver.Selection(target.Selection), payload)
			tree.mu.Unlock()
			c.releaseTree(tree)
			target.Handoff = &forged
			row := claudeRow(t, runStarted, target)
			if _, err := (handoffSeedLog{log}).AppendEvent(t.Context(), treeID, 3, row.Type, row.Payload); err != nil {
				t.Fatal(err)
			}
			cold := startTestCore(t, config, newTestListener(), log, noACPBackend(t))
			_, err = cold.Status(localipc.RunParams{TreeID: treeID, RunID: begin.RunID})
			requireCode(t, err, errStorage)
		})
	}
}
