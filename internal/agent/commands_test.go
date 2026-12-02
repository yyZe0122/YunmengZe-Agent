package agent

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yyZe0122/yunmengze-agent/internal/providerconfig"
	"github.com/yyZe0122/yunmengze-agent/internal/skillcatalog"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func TestRunTemplatesAndRulesWithSkillsDisabled(t *testing.T) {
	var request providerapi.CompletionRequest
	b := runBinding(runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, handle providerapi.StreamHandler) error {
		request = req
		return respond(handle, "done")
	}})
	engine, s := newMemoryTestEngine(t, b)
	engine.Config.Commands = map[string]providerconfig.ChatCommandConfig{
		"review": {Template: "Review $ARGUMENTS"},
	}
	project := filepath.Join(s.Workspace, ".yunmengze")
	for _, dir := range []string{engine.ConfigDir, project} {
		writePromptFixture(t, filepath.Join(dir, "skills", "invalid", skillcatalog.SkillFileName), "missing frontmatter")
	}
	writePromptFixture(t, filepath.Join(engine.ConfigDir, providerconfig.AgentsFilename), "Global test rule.")
	writePromptFixture(t, filepath.Join(project, providerconfig.AgentsFilename), "Project test rule.")
	catalog, diagnostics := engine.Skills(s.Workspace)
	if len(catalog.Skills()) != 0 || len(diagnostics) != 0 {
		t.Fatalf("disabled skills = %+v, diagnostics = %+v", catalog.Skills(), diagnostics)
	}
	var events []Event
	answer, err := engine.Run(t.Context(), s.ID, "/REVIEW changes", RunOptions{Emit: func(event Event) {
		events = append(events, event)
	}})
	if err != nil || answer != "done" {
		t.Fatalf("Run = %q, %v", answer, err)
	}
	if slices.ContainsFunc(events, func(event Event) bool { return event.Type == "info" }) {
		t.Fatalf("unexpected skill diagnostic: %+v", events)
	}
	if len(request.Messages) != 3 || request.Messages[2].Role != providerapi.RoleUser || request.Messages[2].Content != "Review changes" {
		t.Fatalf("template request = %+v", request.Messages)
	}
	stable := request.Messages[0].Content
	if !strings.Contains(stable, "Global test rule.") || !strings.Contains(stable, "Project test rule.") ||
		strings.Contains(stable, skillPromptHeading) || strings.Contains(stable, skillPromptOmitted) {
		t.Fatalf("stable prompt = %q", stable)
	}
	for _, tool := range request.Tools {
		if tool.Name == "skill_view" || tool.Name == "skills_list" {
			t.Fatalf("disabled skill tool was registered: %s", tool.Name)
		}
	}

	engine.Config.Skills = nil
	catalog, diagnostics = engine.Skills(s.Workspace)
	if len(catalog.Skills()) != 0 || len(diagnostics) != 2 {
		t.Fatalf("both roots should fail when discovery is enabled: %+v, %+v", catalog.Skills(), diagnostics)
	}
}

func TestTemplateMatchDoesNotReadSkillBody(t *testing.T) {
	engine, s := newMemoryTestEngine(t, runBinding(runTestProvider{}))
	engine.Config.Skills = nil
	writePromptSkill(t, filepath.Join(engine.ConfigDir, "skills"), "review", "A skill with invalid body", "\x00")
	catalog, diagnostics := engine.Skills(s.Workspace)
	if len(catalog.Skills()) != 1 || len(diagnostics) != 0 {
		t.Fatalf("body should be discovered without being read: %+v, %+v", catalog.Skills(), diagnostics)
	}
	_, readErr := catalog.Read("review")
	if !errors.Is(readErr, skillcatalog.ErrInvalidSkill) {
		t.Fatalf("fixture body error = %v", readErr)
	}
	engine.Config.Commands = map[string]providerconfig.ChatCommandConfig{
		"review": {Template: "lower $ARGUMENTS"},
		"Review": {Template: "upper $ARGUMENTS"},
	}
	if got, err := engine.expandInput("/review now", catalog); err != nil || got != "lower now" {
		t.Fatalf("exact lowercase = %q, %v", got, err)
	}
	if got, err := engine.expandInput("/Review now", catalog); err != nil || got != "upper now" {
		t.Fatalf("exact mixed case = %q, %v", got, err)
	}
	delete(engine.Config.Commands, "Review")
	if got, err := engine.expandInput("/REVIEW now", catalog); err != nil || got != "lower now" {
		t.Fatalf("case-insensitive template = %q, %v", got, err)
	}
	engine.Config.Commands["review"] = providerconfig.ChatCommandConfig{Template: " \t$0\n"}
	if got, err := engine.expandInput("/review", catalog); err != nil || got != "" {
		t.Fatalf("blank template with broken skill = %q, %v", got, err)
	}
	delete(engine.Config.Commands, "review")
	if got, err := engine.expandInput("/review", catalog); got != "" || !errors.Is(err, skillcatalog.ErrInvalidSkill) || err.Error() != readErr.Error() {
		t.Fatalf("skill error = %q, %v, want %v", got, err, readErr)
	}
	if got, err := engine.expandInput("/REVIEW", catalog); got != "" || err == nil || err.Error() != "unknown command /REVIEW" {
		t.Fatalf("nonmatching skill case = %q, %v", got, err)
	}
}

func TestExpandCommandWithSpacesInSkillID(t *testing.T) {
	engine, s := newMemoryTestEngine(t, runBinding(runTestProvider{}))
	engine.Config.Skills = nil
	root := filepath.Join(engine.ConfigDir, "skills")
	writePromptSkill(t, root, "code review", "Review code", "Review body")
	writePromptSkill(t, root, "code review deep", "Review code thoroughly", "Deep review body")
	catalog, diagnostics := engine.Skills(s.Workspace)
	if len(diagnostics) != 0 {
		t.Fatal(diagnostics)
	}
	for _, test := range []struct{ input, want string }{
		{"/code review", "Use skill code review:\nReview body\n\n"},
		{"/code review fix bug", "Use skill code review:\nReview body\n\nfix bug"},
		{"/code review deep fix bug", "Use skill code review deep:\nDeep review body\n\nfix bug"},
	} {
		if got, err := engine.expandInput(test.input, catalog); err != nil || got != test.want {
			t.Errorf("expand %q = %q, %v, want %q", test.input, got, err, test.want)
		}
	}
	if got, err := engine.expandInput("/code reviewer", catalog); got != "" || err == nil || err.Error() != "unknown command /code" {
		t.Errorf("partial skill ID = %q, %v", got, err)
	}
	engine.Config.Commands = map[string]providerconfig.ChatCommandConfig{"code": {Template: "Template: $ARGUMENTS"}}
	if got, err := engine.expandInput("/code review", catalog); err != nil || got != "Template: review" {
		t.Errorf("first-word template = %q, %v", got, err)
	}
	delete(engine.Config.Commands, "code")
	writePromptSkill(t, root, "code", "Work on code", "Code body")
	catalog, diagnostics = engine.Skills(s.Workspace)
	if len(diagnostics) != 0 {
		t.Fatal(diagnostics)
	}
	if got, err := engine.expandInput("/code review", catalog); err != nil || got != "Use skill code:\nCode body\n\nreview" {
		t.Errorf("first-word skill = %q, %v", got, err)
	}
}

func TestRunUsesSameInputExpansionForSubmissionAndSteering(t *testing.T) {
	for _, test := range []struct {
		name, input, expanded, wantError string
	}{
		{name: "template", input: "/edit  当前修改 \t", expanded: " \nEdit 当前修改\n"},
		{name: "plain text", input: " \nKeep my original text.\t", expanded: " \nKeep my original text.\t"},
		{name: "blank input", input: " \t\u3000"},
		{name: "empty arguments", input: "/empty \t\u3000"},
		{name: "blank zero placeholder with a same-name broken skill", input: "/blank"},
		{name: "unknown command", input: "/unknown", wantError: "unknown command /unknown"},
		{name: "skill body read error", input: "/broken", wantError: "invalid skill: skill \"broken\" body: injectscan: content rejected: control character U+0000"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, phase := range []string{"first", "inbox"} {
				t.Run(phase, func(t *testing.T) {
					var requests [][]providerapi.Message
					b := runBinding(runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, handle providerapi.StreamHandler) error {
						requests = append(requests, req.Messages)
						return respond(handle, "done")
					}})
					engine, s := newMemoryTestEngine(t, b)
					engine.Config.Skills = nil
					engine.Config.Commands = map[string]providerconfig.ChatCommandConfig{
						"edit":  {Template: " \nEdit $ARGUMENTS\n"},
						"empty": {Template: "$ARGUMENTS"},
						"blank": {Template: " \t$0\n"},
					}
					root := filepath.Join(engine.ConfigDir, "skills")
					writePromptSkill(t, root, "blank", "Skill should never be read on a template match", "\x00")
					writePromptSkill(t, root, "broken", "Skill body read fails", "\x00")
					inbox := make(chan string, 1)
					var steering []string
					input, wantError := test.input, test.wantError
					var wantUsers []string
					if phase == "inbox" {
						input = "start"
						wantUsers = append(wantUsers, input)
					} else if wantError == "" && test.expanded == "" {
						wantError = "message is required"
					}
					if test.expanded != "" {
						wantUsers = append(wantUsers, test.expanded)
					}
					_, err := engine.Run(t.Context(), s.ID, input, RunOptions{Inbox: inbox, Emit: func(event Event) {
						if phase == "inbox" && event.Type == "assistant_end" && len(requests) == 1 {
							inbox <- test.input
						}
						if event.Type == "steer" {
							steering = append(steering, event.Text)
						}
					}})
					gotError := ""
					if err != nil {
						gotError = err.Error()
					}
					if gotError != wantError || len(requests) != len(wantUsers) {
						t.Fatalf("Run = %v with %d requests, want error %q and %d requests", err, len(requests), wantError, len(wantUsers))
					}
					records := sessionRecords(t, engine, s.ID)
					if len(records) != 2*len(wantUsers) {
						t.Fatalf("saved records = %+v, want %d", records, 2*len(wantUsers))
					}
					for i, want := range wantUsers {
						messages := requests[i]
						if sent, saved := messages[len(messages)-1], records[2*i].Message; sent.Role != providerapi.RoleUser ||
							saved.Role != providerapi.RoleUser || sent.Content != want || saved.Content != want {
							t.Fatalf("user message %d = %q in request, %q in storage, want %q", i, sent.Content, saved.Content, want)
						}
					}
					var wantSteering []string
					if phase == "inbox" {
						wantSteering = wantUsers[1:]
					}
					if !slices.Equal(steering, wantSteering) {
						t.Fatalf("steer events = %q, want %q", steering, wantSteering)
					}
				})
			}
		})
	}
}

func TestRunRecoversToolResultsOnlyAfterValidFirstInput(t *testing.T) {
	requests := 0
	b := runBinding(runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, handle providerapi.StreamHandler) error {
		requests++
		return respond(handle, "continued")
	}})
	engine, s := newTestEngine(t, b)
	engine.Config.Commands = map[string]providerconfig.ChatCommandConfig{"empty": {Template: " \t$ARGUMENTS\n"}}
	call := questionCall("interrupted")
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleUser, Content: "start"})
	appendTestMessage(t, engine, s.ID, providerapi.Message{Role: providerapi.RoleAssistant, ToolCalls: []providerapi.ToolCall{call}})
	before := len(sessionRecords(t, engine, s.ID))
	for _, test := range []struct{ input, wantError string }{
		{"/empty", "message is required"},
		{"/missing", "unknown command /missing"},
	} {
		_, err := engine.Run(t.Context(), s.ID, test.input, RunOptions{})
		if err == nil || err.Error() != test.wantError {
			t.Fatalf("Run %q = %v, want %q", test.input, err, test.wantError)
		}
		if added := len(sessionRecords(t, engine, s.ID)) - before; added != 0 || requests != 0 {
			t.Fatalf("Run %q added %d records and made %d requests, want zero", test.input, added, requests)
		}
	}
	if got, err := engine.Run(t.Context(), s.ID, "resume", RunOptions{}); err != nil || got != "continued" || requests != 1 {
		t.Fatalf("Run with valid input = %q, %v, requests = %d", got, err, requests)
	}
	records := sessionRecords(t, engine, s.ID)
	if len(records) != before+3 {
		t.Fatalf("resumed run added %d records, want 3", len(records)-before)
	}
	assertUnknownToolResult(t, records[before].Message, call)
	if user := records[before+1].Message; user.Role != providerapi.RoleUser || user.Content != "resume" {
		t.Fatalf("message following recovered tool result = %+v", user)
	}
}
