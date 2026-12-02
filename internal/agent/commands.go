package agent

import (
	"errors"
	"fmt"
	"strings"

	"github.com/yyZe0122/yunmengze-agent/internal/providerconfig"
	"github.com/yyZe0122/yunmengze-agent/internal/skillcatalog"
)

func (e *Engine) expandInput(text string, catalog *skillcatalog.Catalog) (string, error) {
	if command, ok := strings.CutPrefix(text, "/"); ok {
		var err error
		text, err = e.expandCommand(command, catalog)
		if err != nil {
			return "", err
		}
	}
	if strings.TrimSpace(text) == "" {
		return "", nil
	}
	return text, nil
}

func (e *Engine) expandCommand(command string, catalog *skillcatalog.Catalog) (string, error) {
	id, args, _ := strings.Cut(command, " ")
	if cmd, ok := e.Config.LookupCommand(id); ok {
		return providerconfig.ExpandChatCommandTemplate(cmd.Template, args), nil
	}
	text, err := expandSkill(catalog, command, id)
	if errors.Is(err, skillcatalog.ErrSkillNotFound) {
		return "", fmt.Errorf("unknown command /%s", id)
	}
	return text, err
}
