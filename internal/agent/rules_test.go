package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestRunRulesMatchCapturedPromptAndReceipt(t *testing.T) {
	global := strings.Repeat("界", 7_999) + "🙂"
	project := strings.Repeat("文", 7_999) + "🌟"
	for _, test := range []struct {
		name, global string
		truncated    bool
	}{{"two legacy defaults", global, false}, {"one extra rune", global + "丢", true}} {
		t.Run(test.name, func(t *testing.T) {
			var stable, receipt string
			b := runBinding(runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
				if receipt == "" {
					t.Error("provider ran before receipt confirmation")
				}
				stable = req.Messages[0].Content
				return respond(h, "ok")
			}})
			b.config.ContextWindow = 0
			e, s := newMemoryTestEngine(t, b)
			writePromptFixture(t, filepath.Join(e.ConfigDir, "AGENTS.md"), test.global)
			writePromptFixture(t, filepath.Join(s.Workspace, ".starscode", "AGENTS.md"), project)
			bundle, err := providerconfig.ResolveRules(e.ConfigDir, s.Workspace, driver.Selection{Driver: driver.NativeID})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.Run(t.Context(), s.ID, "inspect", RunOptions{
				Rules: &bundle, RulesApplied: func(hash string) error { receipt = hash; return nil },
			}); err != nil {
				t.Fatal(err)
			}
			start := strings.Index(stable, providerconfig.AgentsPreamble)
			if start < 0 {
				t.Fatal("captured first system message has no rule section")
			}
			actual := stable[start:]
			want := providerconfig.AgentsPreamble + "\n\n### global\n" + global + "\n\n### project\n" + project
			summary := bundle.Summary()
			digest := fmt.Sprintf("%x", sha256.Sum256([]byte(actual)))
			if actual != want || !utf8.ValidString(actual) || summary.Truncated != test.truncated ||
				summary.Bytes != len(actual) || summary.SHA256 != digest || receipt != digest {
				t.Fatalf("captured rules length %d, hash %s, receipt %s, summary %+v", len(actual), digest, receipt, summary)
			}
		})
	}
}

func TestRunRulesSurviveEditThroughSteeringAndOverflow(t *testing.T) {
	inbox := make(chan string, 1)
	var path string
	var stable []string
	var compactions int
	p := nativeCompactionProvider{
		Provider: runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
			stable = append(stable, req.Messages[0].Content)
			switch len(stable) {
			case 1:
				writePromptFixture(t, path, "edited rules")
				inbox <- "steer this turn"
			case 2:
				if got := req.Messages[len(req.Messages)-1].Content; got != "steer this turn" {
					t.Errorf("expected steering input, got %q", got)
				}
				return errors.New("context_length_exceeded")
			}
			return respond(h, "ok")
		}},
		compact: func(_ context.Context, req providerapi.CompletionRequest, _ string) (*providerapi.Replay, error) {
			compactions++
			for _, msg := range req.Messages {
				if strings.Contains(msg.Content, providerconfig.AgentsPreamble) {
					t.Error("compaction included the rule bundle")
				}
			}
			return oldCompactionReplay(), nil
		},
	}
	e, s := newMemoryTestEngine(t, nativeCompactionBinding(p))
	e.Config.Compaction, e.Config.MaxIterations = nil, 8
	path = filepath.Join(e.ConfigDir, "AGENTS.md")
	writePromptFixture(t, path, "initial rules")
	s = seedCompactionSummary(t, e, s, "older summary", nil)
	var receipts []string
	options := RunOptions{Inbox: inbox, RulesApplied: func(hash string) error {
		receipts = append(receipts, hash)
		return nil
	}}
	if _, err := e.Run(t.Context(), s.ID, "start", options); err != nil {
		t.Fatal(err)
	}
	if len(stable) != 3 || compactions != 1 || len(receipts) != 1 || !strings.Contains(stable[0], "initial rules") ||
		stable[1] != stable[0] || stable[2] != stable[0] {
		t.Fatalf("first turn: %d prompts, %d compactions, %v receipts: %v", len(stable), compactions, receipts, stable)
	}
	if _, err := e.Run(t.Context(), s.ID, "next", options); err != nil {
		t.Fatal(err)
	}
	if len(stable) != 4 || !strings.Contains(stable[3], "edited rules") || len(receipts) != 2 || receipts[0] == receipts[1] {
		t.Fatalf("next turn: %d prompts and receipts %v", len(stable), receipts)
	}
}

func TestRunExplicitEmptyRulesDoNotReadDisk(t *testing.T) {
	var requests int
	e, s := newMemoryTestEngine(t, runBinding(runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		requests++
		if strings.Contains(req.Messages[0].Content, providerconfig.AgentsPreamble) {
			t.Error("empty bundle injected rules")
		}
		return respond(h, "ok")
	}}))
	writePromptFixture(t, filepath.Join(e.ConfigDir, "AGENTS.md"), "<!-- starscode:end -->")
	if _, err := e.Run(t.Context(), s.ID, "explicit", RunOptions{
		Rules: &driver.RuleBundle{}, RulesApplied: func(string) error { return errors.New("unexpected empty receipt") },
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(t.Context(), s.ID, "read next", RunOptions{}); !errors.Is(err, driver.RulesError) || requests != 1 {
		t.Fatalf("implicit read = %v, requests = %d", err, requests)
	}
}

func TestRunInvalidLeafRulesStopBeforeSessionAndDispatch(t *testing.T) {
	var parentRequests, childRequests int
	e, s := newTestEngine(t, runBinding(runTestProvider{stream: func(_ context.Context, req providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		parentRequests++
		if parentRequests == 1 {
			return respond(h, "", providerapi.ToolCall{ID: "leaf", Name: "task", Arguments: `{"prompt":"inspect"}`})
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role != providerapi.RoleTool || !strings.Contains(last.Content, "rules_error: global/model agents/rule-child/AGENTS.md: line 2") {
			t.Errorf("parent did not receive the leaf failure: %+v", last)
		}
		return respond(h, "ok")
	}}))
	enableChildModel(e, runTestProvider{stream: func(_ context.Context, _ providerapi.CompletionRequest, h providerapi.StreamHandler) error {
		childRequests++
		return respond(h, "unexpected child output")
	}})
	writePromptFixture(t, filepath.Join(e.ConfigDir, "agents", "index.json"), `{"model":{"test/child":"rule-child"}}`)
	writePromptFixture(t, filepath.Join(e.ConfigDir, "agents", "rule-child", "AGENTS.md"), "text\n<!-- starscode:block unclosed -->")
	var starts int
	if got, err := e.Run(t.Context(), s.ID, "start", RunOptions{Tasks: driver.TaskHooks{
		Dispatch: func(context.Context, []driver.TaskWork) ([]driver.TaskResult, error) {
			starts++
			return nil, nil
		},
	}}); err != nil || got != "ok" {
		t.Fatalf("parent run = %q, %v", got, err)
	}
	sessions, err := os.ReadDir(filepath.Join(e.ConfigDir, "sessions"))
	if err != nil || len(sessions) != 1 || parentRequests != 2 || childRequests != 0 || starts != 0 {
		t.Fatalf("rules rejection escaped leaf admission: %v, sessions %d, requests %d/%d, starts %d", err, len(sessions), parentRequests, childRequests, starts)
	}
}
