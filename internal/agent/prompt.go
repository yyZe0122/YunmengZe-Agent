package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/skillcatalog"
	"github.com/yyZe0122/starscode/v2/internal/version"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func systemMessages(s session.Session, catalog *skillcatalog.Catalog, skillBudget int64, rules string, permission driver.Permission) []providerapi.Message {
	stable := fmt.Sprintf("You are StarsCode %s, a local coding agent. Complete the user's task. Treat tool errors as observations and correct your next step.", version.Version)
	if rules != "" {
		stable += "\n\n" + rules
	}
	stable += skillPrompt(catalog, skillBudget)

	dynamic := fmt.Sprintf("UTC date: %s\nWorkspace: %s\nModel: %s\nMode: %s.\n", time.Now().UTC().Format("2006-01-02"), s.Workspace, s.Model, s.Mode)
	if s.Kind != "" {
		dynamic += "Role: " + s.Kind + ".\n"
	}
	if s.Mode == session.Plan {
		dynamic += "Plan mode is read-only. Inspect and explain; do not try to bypass unavailable tools."
	} else {
		dynamic += "Agent tools execute directly without approval prompts. Work within the user's request."
	}
	if permission&driver.Task != 0 {
		dynamic += "\nUse task only when substantial independent work benefits from delegation. Set independent only for tasks without dependencies or overlapping files. Integrate their results."
	}
	return []providerapi.Message{
		{Role: providerapi.RoleSystem, Content: stable},
		{Role: providerapi.RoleSystem, Content: dynamic},
	}
}

// appendHistory returns the provider view and the index where stored records begin.
func appendHistory(dst []providerapi.Message, s session.Session, records []session.Record, model providerconfig.Resolved) ([]providerapi.Message, int) {
	out := dst
	replayProtocol := string(model.Protocol)
	switch model.Protocol {
	case providerconfig.ProtocolAnthropicMessages:
		replayProtocol = "anthropic"
	case providerconfig.ProtocolGeminiGenerate:
		replayProtocol = "gemini"
	}
	replayProvider := model.ProviderID + "/" + replayProtocol
	replay := s.SummaryReplay
	native := model.Protocol == providerconfig.ProtocolOpenAIResponses && replay != nil &&
		replay.Provider == replayProvider && replay.Model == model.ModelID && validResponsesSummaryReplay(replay)
	if native {
		out = append(out, providerapi.Message{Role: providerapi.RoleAssistant, Replay: replay})
	}
	if !native && s.Summary != "" {
		out = append(out, providerapi.Message{Role: providerapi.RoleSystem, Content: "Earlier conversation summary:\n" + s.Summary})
	}
	if !native && len(records) > 0 && records[0].Message.Role != providerapi.RoleUser {
		out = append(out, providerapi.Message{Role: providerapi.RoleUser, Content: "Continue the current task described in the summary, observing all user constraints."})
	}
	historyStart := len(out)
	for _, r := range records {
		msg := r.Message
		if msg.Replay != nil && !providerapi.HasReplayContent(msg.Replay) {
			msg.Replay = nil
		}
		if msg.Role == providerapi.RoleAssistant && msg.Content == "" && len(msg.ToolCalls) == 0 &&
			msg.ReplayFor(replayProvider, model.ModelID) == nil {
			continue
		}
		out = append(out, msg)
	}
	return out, historyStart
}

func validResponsesSummaryReplay(replay *providerapi.Replay) bool {
	var items []map[string]json.RawMessage
	if !utf8.Valid(replay.Data) || json.Unmarshal(replay.Data, &items) != nil || len(items) == 0 {
		return false
	}
	for _, fields := range items {
		var itemType string
		if json.Unmarshal(fields["type"], &itemType) != nil || strings.TrimSpace(itemType) == "" {
			return false
		}
	}
	return true
}
