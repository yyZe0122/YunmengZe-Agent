package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/yyZe0122/yunmengze-agent/internal/contextpack"
	"github.com/yyZe0122/yunmengze-agent/internal/skillcatalog"
	"github.com/yyZe0122/yunmengze-agent/internal/tools"
)

func (e *Engine) registerSkills(r *tools.Registry, catalog *skillcatalog.Catalog) {
	if !e.Config.SkillsEnabled() {
		return
	}
	r.Register(tools.Tool{Name: "skills_list", ReadOnly: true, Description: "List file skills and descriptions. Load a selected body with skill_view.", Schema: tools.Schema(`{}`), Handler: func(ctx context.Context, env tools.Env, raw json.RawMessage) (any, error) {
		return catalog.Skills(), nil
	}})
	r.Register(tools.Tool{Name: "skill_view", ReadOnly: true, Description: "Load a SKILL.md body, or a linked file within that skill directory.", Schema: tools.Schema(`{"id":{"type":"string"},"file_path":{"type":"string"}}`, "id"), Handler: func(ctx context.Context, env tools.Env, raw json.RawMessage) (any, error) {
		var a struct {
			ID   string `json:"id"`
			File string `json:"file_path"`
		}
		if err := tools.Decode(raw, &a); err != nil {
			return nil, err
		}
		var b []byte
		var err error
		if a.File != "" {
			b, err = catalog.ReadLinked(a.ID, a.File)
		} else {
			b, err = catalog.Read(a.ID)
		}
		return string(b), err
	}})
}

func (e *Engine) Skills(workspace string) (*skillcatalog.Catalog, []skillcatalog.Diagnostic) {
	if !e.Config.SkillsEnabled() {
		return &skillcatalog.Catalog{}, nil
	}
	return skillcatalog.Discover([]skillcatalog.Root{{Path: filepath.Join(e.ConfigDir, "skills"), Source: skillcatalog.SourceUser}, {Path: filepath.Join(workspace, ".yunmengze", "skills"), Source: skillcatalog.SourceProject}})
}

func expandSkill(catalog *skillcatalog.Catalog, command, id string) (string, error) {
	if _, ok := catalog.Get(id); !ok {
		for _, skill := range catalog.Skills() {
			if len(skill.ID) > len(id) && (command == skill.ID || strings.HasPrefix(command, skill.ID+" ")) {
				id = skill.ID
			}
		}
	}
	body, err := catalog.Read(id)
	if err != nil {
		return "", err
	}
	args := strings.TrimPrefix(command[len(id):], " ")
	return fmt.Sprintf("Use skill %s:\n%s\n\n%s", id, body, args), nil
}

const (
	maxSkillPromptTokens = 1024
	skillPromptHeading   = "\n\nAvailable skills (load with skill_view):\n"
	skillPromptOmitted   = "More skills are available via skills_list and skill_view.\n"
)

func skillCatalogBudget(window contextpack.Budget, toolTokens int64) int64 {
	if !window.Known {
		return maxSkillPromptTokens
	}
	return min(maxSkillPromptTokens, max(0, window.Tokens-toolTokens)/8)
}

func skillPrompt(catalog *skillcatalog.Catalog, budget int64) string {
	skills := catalog.Skills()
	if budget <= 0 || len(skills) == 0 {
		return ""
	}
	const omittedOnly = "\n\n" + skillPromptOmitted
	best := ""
	if contextpack.EstimateText(omittedOnly) <= budget {
		best = omittedOnly
	}
	var prompt strings.Builder
	prompt.WriteString(skillPromptHeading)
	for _, skill := range skills {
		prompt.WriteString(skill.ID)
		prompt.WriteString(": ")
		prompt.WriteString(skill.Description)
		prompt.WriteByte('\n')
		if contextpack.EstimateText(prompt.String()) > budget {
			return best
		}
		if withNotice := prompt.String() + skillPromptOmitted; contextpack.EstimateText(withNotice) <= budget {
			best = withNotice
		}
	}
	return prompt.String()
}
