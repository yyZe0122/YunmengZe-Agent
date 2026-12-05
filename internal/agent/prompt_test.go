package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/contextpack"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/skillcatalog"
	"github.com/yyZe0122/starscode/v2/internal/tools"
	"github.com/yyZe0122/starscode/v2/internal/version"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestRunKeepsSystemMessagesAcrossStepsAndOverflow(t *testing.T) {
	const oldSummary = "valid text backup"
	for _, prior := range []struct {
		name, data string
		wantReplay bool
	}{
		{name: "text summary"},
		{name: "matching replay", data: string(oldCompactionReplay().Data), wantReplay: true},
		{name: "empty replay array", data: `[]`},
		{name: "null replay item", data: `[null]`},
		{name: "invalid trailing replay item", data: `[{"type":"compaction"},null]`},
		{name: "missing exact type key", data: `[{"Type":"compaction"}]`},
		{name: "blank replay type", data: `[{"type":" \t"}]`},
		{name: "non-string replay type", data: `[{"type":1}]`},
	} {
		t.Run(prior.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(24*time.Hour - time.Second)
				firstDate := time.Now().UTC().Format("2006-01-02")
				const globalRules, projectRules = "Global test preferences.", "Project test instructions."
				const otherSummary = "second workspace history"
				var priorReplay *providerapi.Replay
				if prior.data != "" {
					priorReplay = oldCompactionReplay()
					priorReplay.Data = json.RawMessage(prior.data)
				}
				description := strings.Repeat("查", 360)
				inbox := make(chan string, 1)
				var requests [][]providerapi.Message
				var toolTokens int64
				var nativeRequests [][]providerapi.Message
				newReplay := oldCompactionReplay()
				newReplay.Data = json.RawMessage(`[{"type":"compaction","encrypted_content":"new-ciphertext"}]`)
				p := nativeCompactionProvider{
					Provider: runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, handle providerapi.StreamHandler) error {
						requests = append(requests, req.Messages)
						switch len(requests) {
						case 1:
							toolTokens = contextpack.EstimateTools(req.Tools)
							time.Sleep(2 * time.Second)
							return providerapi.EmitResponse(providerapi.CompletionResponse{
								Outcome: providerapi.CompletionComplete, FinishReason: "stop",
								ToolCalls: []providerapi.ToolCall{questionCall("first")},
								Usage:     providerapi.Usage{InputTokens: 50_000},
							}, handle)
						case 2:
							inbox <- "follow this correction"
							return respond(handle, "", questionCall("second"))
						case 3:
							return errors.New("context_length_exceeded")
						default:
							return respond(handle, "done")
						}
					}},
					compact: func(_ context.Context, req providerapi.CompletionRequest, _ string) (*providerapi.Replay, error) {
						nativeRequests = append(nativeRequests, req.Messages)
						return newReplay, nil
					},
				}
				b := nativeCompactionBinding(p)
				engine, s := newMemoryTestEngine(t, b)
				engine.Config.Skills, engine.Config.Task, engine.Config.Compaction = nil, nil, nil
				engine.Config.MaxIterations = 5
				writePromptFixture(t, filepath.Join(engine.ConfigDir, providerconfig.AgentsFilename), globalRules)
				writePromptFixture(t, filepath.Join(s.Workspace, ".starscode", providerconfig.AgentsFilename), projectRules)
				writePromptSkill(t, filepath.Join(engine.ConfigDir, "skills"), "review", description, "Review body")
				s = seedCompactionSummary(t, engine, s, oldSummary, priorReplay)
				options := RunOptions{Inbox: inbox, Ask: func(context.Context, Question) (string, error) { return "answer", nil }}
				if got, err := engine.Run(t.Context(), s.ID, "start", options); err != nil || got != "done" {
					t.Fatalf("Run = %q, %v", got, err)
				}
				if len(requests) != 4 || len(nativeRequests) != 1 {
					t.Fatalf("inference requests = %d, compact requests = %d", len(requests), len(nativeRequests))
				}
				first := requests[0]
				if len(first) != 4 || first[0].Role != providerapi.RoleSystem || first[1].Role != providerapi.RoleSystem {
					t.Fatalf("initial inference messages = %+v", first)
				}
				const skillLine = "review: "
				stable, dynamic := first[0].Content, first[1].Content
				wantStableOrder := []string{version.Version, "tool errors as observations", globalRules, projectRules, skillLine + description}
				rest := stable
				for _, part := range wantStableOrder {
					var found bool
					_, rest, found = strings.Cut(rest, part)
					if !found {
						t.Fatalf("stable prompt lacks %q in order: %q", part, stable)
					}
				}
				for _, part := range []string{"UTC date: " + firstDate, "Workspace: " + s.Workspace, "Model: " + s.Model,
					"Mode: agent.", "Agent tools execute directly", "Use task only"} {
					if !strings.Contains(dynamic, part) || strings.Contains(stable, part) {
						t.Fatalf("expected %q only in the runtime system message", part)
					}
				}
				wantPrior := providerapi.Message{Role: providerapi.RoleSystem, Content: "Earlier conversation summary:\n" + oldSummary}
				if prior.wantReplay {
					wantPrior = providerapi.Message{Role: providerapi.RoleAssistant, Replay: priorReplay}
				}
				for i, messages := range requests {
					if len(messages) < 3 || !reflect.DeepEqual(messages[:2], first[:2]) {
						t.Fatalf("inference request %d changed the system messages: %+v", i+1, messages)
					}
					if i < 3 && !reflect.DeepEqual(messages[2], wantPrior) {
						t.Fatalf("inference request %d moved or lost the previous summary: %+v", i+1, messages[2])
					}
				}
				if strings.Contains(stable, oldSummary) || strings.Contains(dynamic, oldSummary) {
					t.Fatal("previous summary appeared in the system messages")
				}
				if got := requests[2][len(requests[2])-1].Content; got != "follow this correction" {
					t.Fatalf("request before overflow ends with %q", got)
				}
				if !reflect.DeepEqual(nativeRequests[0], requests[2][2:]) {
					t.Fatalf("native compaction must send exactly the prior summary and history: %+v", nativeRequests[0])
				}
				if after := requests[3]; len(after) != 3 || !reflect.DeepEqual(after[2].Replay, newReplay) {
					t.Fatalf("retry did not use the new native summary: %+v", after)
				}
				key := calibrationKey{b.config.ProviderID, b.config.ModelID, requestMain}
				window := contextpack.UsableWindow(b.config.ContextWindow, b.config.MaxTokens, 0)
				calibrated := engine.messageBudget(window, key, toolTokens)
				if engine.promptRatio(key) != (promptRatio{1, 2}) || contextpack.EstimateText(skillPromptHeading+skillLine+description+"\n") <= calibrated.Tokens/8 {
					t.Fatal("fixture did not distinguish the initial skill allowance from the calibrated message budget")
				}

				engine.Workspace = t.TempDir()
				writePromptFixture(t, filepath.Join(engine.Workspace, ".starscode", providerconfig.AgentsFilename), projectRules)
				next, err := engine.NewSession(t.Context(), s.Mode, s.Model)
				if err != nil {
					t.Fatal(err)
				}
				nextDate := time.Now().UTC().Format("2006-01-02")
				if nextDate == firstDate {
					t.Fatal("test clock did not cross UTC midnight")
				}
				next = seedCompactionSummary(t, engine, next, otherSummary, nil)
				if got, err := engine.Run(t.Context(), next.ID, "another request", options); err != nil || got != "done" {
					t.Fatalf("next Run = %q, %v", got, err)
				}
				if len(requests) != 5 {
					t.Fatalf("total requests = %d, want 5", len(requests))
				}
				last := requests[4]
				if len(last) != 4 || last[0].Content != stable || last[1].Role != providerapi.RoleSystem ||
					!strings.Contains(last[1].Content, "UTC date: "+nextDate) || !strings.Contains(last[1].Content, "Workspace: "+next.Workspace) ||
					last[2].Role != providerapi.RoleSystem || last[2].Content != "Earlier conversation summary:\n"+otherSummary {
					t.Fatalf("next run changed the stable prefix or misplaced its runtime context and summary: %+v", last)
				}
			})
		})
	}
}

func TestRunDelegationHintFollowsEffectiveTaskPermission(t *testing.T) {
	for _, test := range []struct {
		name    string
		depth   int
		enabled bool
		child   bool
		granted *driver.Permission
		want    bool
	}{
		{name: "enabled root", depth: 5, enabled: true, want: true},
		{name: "enabled child", depth: 5, enabled: true, child: true},
		{name: "zero depth", enabled: true},
		{name: "Core strips task", depth: 5, enabled: true, granted: new(driver.Permission(0))},
		{name: "Core keeps frozen permission", enabled: true, granted: new(driver.Task), want: true},
		{name: "disabled root", depth: 5},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				hint := strings.Contains(req.Messages[1].Content, "Use task only")
				tool := slices.ContainsFunc(req.Tools, func(tool providerapi.ToolDefinition) bool { return tool.Name == "task" })
				if hint != test.want || tool != test.want || !strings.Contains(req.Messages[1].Content, "Plan mode is read-only.") {
					t.Errorf("task hint=%t, task tool=%t, prompt=%q", hint, tool, req.Messages[1].Content)
				}
				return respond(h, "done")
			}}
			engine, s := newMemoryTestEngine(t, runBinding(p))
			engine.Config.Task = &providerconfig.ChatTaskConfig{Enabled: &test.enabled, MaxDepth: test.depth}
			if test.child {
				item := session.Session{ParentID: s.ID, Workspace: s.Workspace, Mode: session.Plan, Model: s.Model, Kind: driver.RoleGeneral}
				child, err := engine.store.Create(t.Context(), item)
				if err != nil {
					t.Fatal(err)
				}
				s = child
			} else if err := engine.ConfigureSession(t.Context(), s.ID, session.Plan, s.Model); err != nil {
				t.Fatal(err)
			}
			var options RunOptions
			if test.granted != nil {
				options.Selection = &driver.Selection{Mode: driver.Plan, Model: s.Model, Permission: *test.granted}
			}
			if answer, err := engine.Run(t.Context(), s.ID, "start", options); answer != "done" || err != nil {
				t.Fatalf("Run = %q, %v", answer, err)
			}
		})
	}
}

func TestSkillPromptFitsCompleteCatalogEntries(t *testing.T) {
	user, project := t.TempDir(), t.TempDir()
	const short = "m-short: short\n"
	firstDescription := strings.Repeat("检查 this change ", 16)
	lastDescription := strings.Repeat("配置 documentation ", 100)
	writePromptSkill(t, user, "z-last", lastDescription, "Last body")
	writePromptSkill(t, user, "m-short", "short", "Short body")
	writePromptSkill(t, user, "a-first", "user description", "User body")
	writePromptSkill(t, project, "a-first", firstDescription, "Project body")
	catalog, diagnostics := skillcatalog.Discover([]skillcatalog.Root{
		{Path: user, Source: skillcatalog.SourceUser}, {Path: project, Source: skillcatalog.SourceProject},
	})
	if len(diagnostics) != 0 {
		t.Fatal(diagnostics)
	}
	first := skillPromptHeading + "a-first: " + strings.TrimSpace(firstDescription) + "\n"
	prefix := first + short
	full := prefix + "z-last: " + strings.TrimSpace(lastDescription) + "\n"
	const omittedOnly = "\n\n" + skillPromptOmitted
	for _, test := range []struct {
		name       string
		budget     int64
		wantPrompt string
	}{
		{"full catalog at exact limit", contextpack.EstimateText(full), full},
		{"budget short by one token", contextpack.EstimateText(full) - 1, prefix + skillPromptOmitted},
		{"notice and longest prefix at exact limit", contextpack.EstimateText(prefix + skillPromptOmitted), prefix + skillPromptOmitted},
		{"notice requires dropping the second entry", contextpack.EstimateText(prefix+skillPromptOmitted) - 1, first + skillPromptOmitted},
		{"short second item fits but first does not", contextpack.EstimateText(skillPromptHeading + short + skillPromptOmitted), omittedOnly},
		{"notice at exact limit", contextpack.EstimateText(omittedOnly), omittedOnly},
		{"notice exceeds limit", contextpack.EstimateText(omittedOnly) - 1, ""},
		{"zero budget", 0, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := skillPrompt(catalog, test.budget)
			if got != test.wantPrompt || contextpack.EstimateText(got) > test.budget {
				t.Fatalf("catalog at %d tokens = %q, want %q", test.budget, got, test.wantPrompt)
			}
		})
	}
}

func TestSkillCatalogBudgetUsesUncalibratedInputAfterTools(t *testing.T) {
	for _, test := range []struct {
		window           contextpack.Budget
		toolTokens, want int64
	}{
		{contextpack.Budget{}, 20_000, 1024},
		{contextpack.Budget{Known: true, Tokens: 20_000}, 800, 1024},
		{contextpack.Budget{Known: true, Tokens: 215}, 96, 14},
		{contextpack.Budget{Known: true, Tokens: 96}, 96, 0},
		{contextpack.Budget{Known: true}, 96, 0},
	} {
		if got := skillCatalogBudget(test.window, test.toolTokens); got != test.want {
			t.Errorf("allowance for %+v and %d tool tokens = %d, want %d", test.window, test.toolTokens, got, test.want)
		}
	}
}

func TestRunSkillPromptBudget(t *testing.T) {
	const body = "Body of the omitted skill."
	var request providerapi.CompletionRequest
	b := runBinding(runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, handle providerapi.StreamHandler) error {
		request = req
		return respond(handle, "done")
	}})
	b.config.ContextWindow, b.config.MaxTokens = 0, 256
	engine, s := newMemoryTestEngine(t, b)
	engine.Config.Skills = nil
	root := filepath.Join(engine.ConfigDir, "skills")
	writePromptSkill(t, root, "a-large", strings.Repeat("查", 1025), "Large body")
	writePromptSkill(t, root, "z-small", "short", body)
	toolTokens := compactionTestToolTokens(engine, s)

	const omittedOnly = "\n\n" + skillPromptOmitted
	noticeTokens := contextpack.EstimateText(omittedOnly)
	for _, test := range []struct {
		name       string
		known      bool
		budget     int64
		wantPrompt string
	}{
		{name: "unknown window", wantPrompt: omittedOnly},
		{name: "small window fits notice", known: true, budget: noticeTokens, wantPrompt: omittedOnly},
		{name: "small window cannot fit notice", known: true, budget: noticeTokens - 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := b
			if test.known {
				usable := toolTokens + 8*test.budget + 7
				model.config.ContextWindow = model.config.MaxTokens + usable + min(1024, usable/3)
			}
			engine.providers[s.Model] = model
			current, err := engine.NewSession(t.Context(), s.Mode, s.Model)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := engine.Run(t.Context(), current.ID, "start", RunOptions{}); err != nil || got != "done" {
				t.Fatalf("Run = %q, %v", got, err)
			}
			stable := request.Messages[0].Content
			if strings.Contains(stable, "a-large") || strings.Contains(stable, "z-small") ||
				(test.wantPrompt == "" && strings.Contains(stable, skillPromptOmitted)) ||
				(test.wantPrompt != "" && !strings.HasSuffix(stable, test.wantPrompt)) {
				t.Fatalf("stable prompt contains the wrong skill directory: %q", stable)
			}
			for _, name := range []string{"skills_list", "skill_view"} {
				if !slices.ContainsFunc(request.Tools, func(tool providerapi.ToolDefinition) bool { return tool.Name == name }) {
					t.Fatalf("%s not available in the model request", name)
				}
			}
		})
	}

	catalog, _ := engine.Skills(s.Workspace)
	registry := engine.registry(s, RunOptions{}, catalog, nil)
	env := tools.Env{Workspace: s.Workspace, SessionID: s.ID}
	list, err := registry.Execute(t.Context(), env, "skills_list", json.RawMessage(`{}`))
	if err != nil || !strings.Contains(list.Text, "a-large") || !strings.Contains(list.Text, "z-small") {
		t.Fatalf("skills_list = %+v, %v", list, err)
	}
	view, err := registry.Execute(t.Context(), env, "skill_view", json.RawMessage(`{"id":"z-small"}`))
	var loaded string
	if err != nil || json.Unmarshal([]byte(view.Text), &loaded) != nil || loaded != body {
		t.Fatalf("skill_view = %+v, %v", view, err)
	}
	engine.providers[s.Model] = b
	if got, err := engine.Run(t.Context(), s.ID, "/z-small topic", RunOptions{}); err != nil || got != "done" {
		t.Fatalf("Run = %q, %v", got, err)
	}
	if got := request.Messages[2]; got.Role != providerapi.RoleUser || got.Content != "Use skill z-small:\n"+body+"\n\ntopic" {
		t.Fatalf("explicit skill command was not expanded: %+v", got)
	}
}

func writePromptFixture(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writePromptSkill(t *testing.T, root, id, description, body string) {
	t.Helper()
	writePromptFixture(t, filepath.Join(root, id, skillcatalog.SkillFileName),
		"---\nname: Display name\ndescription: "+description+"\n---\n"+body)
}
