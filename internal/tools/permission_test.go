package tools

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

func TestRegistryPermissionMasksDefinitionsAndDispatch(t *testing.T) {
	for _, grant := range []driver.Permission{0, driver.FileWrite, driver.Shell, driver.MCP, driver.Task, driver.AllEffects} {
		r := &Registry{tools: map[string]Tool{}, Timeout: time.Second, MaxOutput: 1024}
		calls := make(map[string]int)
		effects := map[string]driver.Permission{"read": 0, "write": driver.FileWrite, "edit": driver.FileWrite, "shell": driver.Shell, "mcp_test": driver.MCP, "task": driver.Task}
		for name, effect := range effects {
			r.Register(Tool{Name: name, Effects: effect, Schema: Schema(`{}`), Handler: func(context.Context, Env, json.RawMessage) (any, error) {
				calls[name]++
				return "ran", nil
			}})
		}
		env := Env{Permission: &grant}
		advertised := make(map[string]bool)
		for _, def := range r.Definitions(env) {
			advertised[def.Name] = true
		}
		for tool, effect := range effects {
			_, err := r.Execute(t.Context(), env, tool, json.RawMessage(`{}`))
			allowed := effect&^grant == 0
			if advertised[tool] != allowed || allowed != (err == nil) || allowed && calls[tool] != 1 || !allowed && calls[tool] != 0 {
				t.Fatalf("mask %d, %s: advertised=%t, calls=%d, error=%v", grant, tool, advertised[tool], calls[tool], err)
			}
		}
	}
}
