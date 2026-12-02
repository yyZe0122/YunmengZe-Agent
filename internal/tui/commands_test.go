package tui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"charm.land/bubbles/v2/textarea"
	"github.com/yyZe0122/yunmengze-agent/internal/agent"
	"github.com/yyZe0122/yunmengze-agent/internal/providerconfig"
)

func TestCommandCompletionSkipsDisabledSkillRoots(t *testing.T) {
	disabled := false
	engine := &agent.Engine{
		ConfigDir: t.TempDir(), Workspace: t.TempDir(),
		Config: providerconfig.ChatConfig{
			Skills:   &providerconfig.ChatFeatureConfig{Enabled: &disabled},
			Commands: map[string]providerconfig.ChatCommandConfig{"review": {Template: "Review this change"}},
		},
	}
	for _, root := range []struct{ path, id string }{
		{filepath.Join(engine.ConfigDir, "skills"), "local-user"},
		{filepath.Join(engine.Workspace, ".yunmengze", "skills"), "local-project"},
	} {
		for id, body := range map[string]string{
			"invalid": "missing frontmatter",
			root.id:   "---\nname: Ready\ndescription: Valid metadata\n---\nRead this text.",
		} {
			dir := filepath.Join(root.path, id)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	m := model{engine: engine, input: textarea.New()}
	m.commandNames()
	m.input.SetValue("/loc")
	if m.status != "" || len(m.suggestions()) != 0 || slices.Contains(m.commands, "skills") {
		t.Fatalf("disabled skill completion = %v, status = %q", m.commands, m.status)
	}
	m.input.SetValue("/rev")
	if got := m.suggestions(); !slices.Equal(got, []string{"review"}) {
		t.Fatalf("template completion = %v", got)
	}
	engine.Config.Skills = nil
	m.commandNames()
	m.input.SetValue("/loc")
	if got := m.suggestions(); !slices.Equal(got, []string{"local-project", "local-user"}) || !strings.HasPrefix(m.status, "2 个技能未加载") {
		t.Fatalf("enabled skill completion = %v, status = %q", got, m.status)
	}
}
