package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/mcp"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/tools"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

type countedToolSession struct{ list, call int }

func (s *countedToolSession) ListTools(context.Context) ([]mcp.ToolDesc, error) {
	s.list++
	return nil, nil
}

func (s *countedToolSession) CallTool(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	s.call++
	return json.RawMessage(`{}`), nil
}

func (*countedToolSession) Close() error { return nil }

func TestDeniedMCPNeverReusesConnection(t *testing.T) {
	e, root := newMemoryTestEngine(t, testBinding(providerapi.CompletionResponse{}))
	e.mcp.Servers = map[string]providerconfig.MCPServer{"cached": {Type: providerconfig.MCPTypeHTTP, URL: "http://127.0.0.1"}}
	saved := &countedToolSession{}
	e.mcpClients[root.ID+"/cached"] = &mcpConnection{session: saved, cancel: func() {}}
	r := e.registry(root, RunOptions{}, nil, nil)
	for _, args := range []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{"tool":"call"}`)} {
		if _, err := r.Execute(t.Context(), tools.Env{SessionID: root.ID, Permission: new(driver.Permission(0))}, "mcp_cached", args); err == nil {
			t.Fatal("MCP tool bypassed the effect permission")
		}
	}
	if saved.list != 0 || saved.call != 0 {
		t.Fatalf("denied MCP used the cached connection: %+v", saved)
	}
	if _, err := r.Execute(t.Context(), tools.Env{SessionID: root.ID, Permission: new(driver.MCP)}, "mcp_cached", json.RawMessage(`{}`)); err != nil || saved.list != 1 {
		t.Fatalf("allowed MCP list = %v, calls=%+v", err, saved)
	}
}

func TestTaskModelDefaultsAndFeatureAdmission(t *testing.T) {
	b := testBinding(providerapi.CompletionResponse{})
	b.config.ProviderID = "test"
	e, root := newMemoryTestEngine(t, b)
	e.Config.Task, e.Config.Web = nil, nil
	e.taskRoles = []string{"reviewer"}
	for _, ref := range []string{"test/sub", "test/web", "test/explicit"} {
		model := b
		model.config.SelectionRef = ref
		e.providers[ref] = model
	}
	for _, tc := range []struct {
		request     taskRequest
		models      map[string]string
		model, role string
	}{
		{taskRequest{}, nil, "test/model", driver.RoleGeneral},
		{taskRequest{Kind: new("reviewer")}, map[string]string{providerconfig.RoleSubagent: "test/sub"}, "test/sub", "reviewer"},
		{taskRequest{Kind: new(driver.RoleWeb)}, map[string]string{providerconfig.RoleWeb: "test/web", providerconfig.RoleSubagent: "test/sub"}, "test/web", driver.RoleWeb},
		{taskRequest{Kind: new(driver.RoleWeb)}, map[string]string{providerconfig.RoleSubagent: "test/sub"}, "test/sub", driver.RoleWeb},
		{taskRequest{Kind: new(driver.RoleWeb)}, nil, "test/model", driver.RoleWeb},
		{taskRequest{Kind: new(driver.RoleWeb), Model: new("test/explicit")}, map[string]string{providerconfig.RoleWeb: "test/web"}, "test/explicit", driver.RoleWeb},
	} {
		e.Roles = tc.models
		got, err := e.selectTask(t.Context(), root, tools.Env{}, driver.TaskHooks{}, tc.request)
		if err != nil || got.Model != tc.model || got.Role != tc.role || got.Permission&driver.Task != 0 {
			t.Fatalf("task selection = %+v, %v; want %s %s", got, err, tc.model, tc.role)
		}
	}
	if _, err := e.selectTask(t.Context(), root, tools.Env{}, driver.TaskHooks{}, taskRequest{Kind: new("unknown")}); !errors.Is(err, driver.UnknownRole) {
		t.Fatalf("unknown leaf role = %v", err)
	}
	child, err := e.store.Create(t.Context(), session.Session{ParentID: root.ID, Workspace: root.Workspace, Kind: driver.RoleWeb, Mode: session.Plan, Model: "test/web"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.selectTask(t.Context(), root, tools.Env{}, driver.TaskHooks{}, taskRequest{ID: child.ID, Model: new("test/explicit")}); !errors.Is(err, driver.BindingMismatch) {
		t.Fatalf("changed child model = %v", err)
	}
	e.Config.Web = &providerconfig.ChatWebConfig{Enabled: new(false)}
	if _, err := e.selectTask(t.Context(), root, tools.Env{}, driver.TaskHooks{}, taskRequest{ID: child.ID}); err == nil || !strings.Contains(err.Error(), "web tasks are disabled") {
		t.Fatalf("disabled web continuation = %v", err)
	}
	e.Config.Task = &providerconfig.ChatFeatureConfig{Enabled: new(false)}
	if _, err := e.registry(root, RunOptions{}, nil, nil).Execute(t.Context(), tools.Env{Permission: new(driver.Task)}, "task", json.RawMessage(`{"prompt":"run"}`)); err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("disabled task dispatched = %v", err)
	}
}

func TestTaskResumeMatchesCanonicalLegacyModel(t *testing.T) {
	dir := t.TempDir()
	const config = `{"model":"test/model","provider":{"test":{"options":{"baseURL":"http://127.0.0.1"},"models":{"model":{},"explicit":{}}}}}`
	if err := os.WriteFile(filepath.Join(dir, providerconfig.Filename), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	e, err := Open(t.Context(), dir, dir, OpenOptions{Ephemeral: true})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	root, err := e.NewSession(t.Context(), session.Agent, "")
	if err != nil {
		t.Fatal(err)
	}
	child, err := e.store.Create(t.Context(), session.Session{
		ParentID: root.ID, Workspace: root.Workspace, Kind: driver.RoleGeneral, Mode: session.Agent, Model: "test / model",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.selectTask(t.Context(), root, tools.Env{}, driver.TaskHooks{}, taskRequest{ID: child.ID, Model: new("test/model")})
	if err != nil || got.Model != "test/model" || got.BackendRef != child.ID {
		t.Fatalf("legacy task selection = %+v, %v", got, err)
	}
	if _, err := e.selectTask(t.Context(), root, tools.Env{}, driver.TaskHooks{}, taskRequest{ID: child.ID, Model: new("test/explicit")}); !errors.Is(err, driver.BindingMismatch) {
		t.Fatalf("changed legacy task model = %v, want %v", err, driver.BindingMismatch)
	}
}
