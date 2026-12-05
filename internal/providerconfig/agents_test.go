package providerconfig

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

func writeRuleFixture(t *testing.T, root, file, text string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(file))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func namedRule(name, body string) string {
	return "<!-- starscode:block " + name + " -->\n" + body + "\n<!-- starscode:end -->"
}

func TestResolveRulesEightLayersAndDeclarationOrder(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	project := filepath.Join(workspace, ".starscode")
	levels := []driver.RuleLevel{
		driver.GlobalRules, driver.GlobalProviderRules, driver.GlobalModelRules, driver.GlobalRoleRules,
		driver.ProjectRules, driver.ProjectProviderRules, driver.ProjectModelRules, driver.ProjectRoleRules,
	}
	files := []string{"AGENTS.md", "agents/rule-instance/AGENTS.md", "agents/rule-model/AGENTS.md", "agents/rule-role/AGENTS.md"}
	for _, root := range []string{config, project} {
		writeRuleFixture(t, root, ruleIndexFile, `{"provider":{"router":"rule-instance"},"model":{"router/vendor/chat":"rule-model"},"role":{"reviewer":"rule-role"}}`)
	}
	var wantText strings.Builder
	wantText.WriteString(AgentsPreamble)
	var wantOverrides []driver.RuleOverride
	for i, level := range levels {
		before, after := fmt.Sprintf("before %d", i), fmt.Sprintf("after %d", i)
		text := before + "\n" + namedRule("shared", fmt.Sprintf("body %d", i)) + "\n"
		if i > 0 {
			wantOverrides = append(wantOverrides, driver.RuleOverride{Name: "shared", From: levels[i-1], To: level})
		}
		var retained string
		switch i {
		case 0:
			text += namedRule("reset", "old reset") + "\n"
		case 1:
			// This literal includes a marker-shaped substring, but no directive line.
			text += "Keep `<!-- starscode:end -->` here.\n"
			retained = "\nKeep `<!-- starscode:end -->` here."
		case 3:
			text += "```md\n \t" + namedRule("fenced", "content inside fences") + "\t \n```\n"
			retained = "\n```md\ncontent inside fences\n```"
		case 5:
			text += namedRule("reset", " \t\n") + "\n"
			wantOverrides = append(wantOverrides, driver.RuleOverride{Name: "reset", From: levels[0], To: level, Cleared: true})
		case 6:
			text += namedRule("reset", "restored here") + "\n"
			retained = "\nrestored here"
			wantOverrides = append(wantOverrides, driver.RuleOverride{Name: "reset", From: levels[5], To: level})
		case 7:
			retained = "\nbody 7"
		}
		text += after + "\n"
		root := config
		if i >= 4 {
			root = project
		}
		if i == 0 {
			text = "\ufeff" + strings.ReplaceAll(text, "\n", "\r\n")
		}
		writeRuleFixture(t, root, files[i%4], text)
		fmt.Fprintf(&wantText, "\n\n### %s\n%s%s\n%s", level, before, retained, after)
	}
	selection := driver.Selection{Driver: driver.NativeID, Provider: "router", Model: "router/vendor/chat", Role: "reviewer"}
	bundle, err := ResolveRules(config, workspace, selection)
	if err != nil || bundle.Text != wantText.String() {
		t.Fatalf("rules = %q, %v\nwant %q", bundle.Text, err, wantText.String())
	}
	summary := bundle.Summary()
	if !reflect.DeepEqual(summary.Overrides, wantOverrides) || len(summary.Sources) != 8 {
		t.Fatalf("rule provenance = %+v", summary)
	}
	for i, source := range summary.Sources {
		if source.Level != levels[i] || source.File != files[i%4] || source.KeptRunes == 0 || source.KeptRunes != source.MergedRunes {
			t.Errorf("source %d = %+v", i, source)
		}
	}
	summary.Sources[0].File = "changed"
	if bundle.Summary().Sources[0].File != "AGENTS.md" {
		t.Fatal("mutating a summary copy changed the bundle")
	}
}

func TestResolveRulesSelectionKeysAreExactData(t *testing.T) {
	config, parent := t.TempDir(), t.TempDir()
	workspace := filepath.Join(parent, "repo")
	writeRuleFixture(t, parent, "AGENTS.md", "parent ignored")
	writeRuleFixture(t, parent, ".starscode/AGENTS.md", "parent scope ignored")
	writeRuleFixture(t, workspace, "AGENTS.md", "repository cooperation ignored")
	writeRuleFixture(t, config, Filename, `{
		"model":"router/vendor/chat", "provider":{
			"router":{"options":{"baseURL":"https://test.example"},"models":{"vendor/chat":{"id":"wire"},"vendor/Chat":{}}},
			"CON":{"options":{"baseURL":"https://test.example"}},
			"..":{"options":{"baseURL":"https://test.example"}}
		}}`)
	writeRuleFixture(t, config, ruleIndexFile, "\ufeff"+`{
		"provider":{"router":"rule-router","CON":"rule-con","..":"rule-dots","unselected":"rule-missing"},
		"model":{"router/vendor/chat":"rule-chat","router/vendor/Chat":"rule-alt","router/wire":"rule-missing","CON/..":"rule-con"}
	}`)
	for _, alias := range []string{"router", "con", "dots", "chat", "alt"} {
		writeRuleFixture(t, config, "agents/rule-"+alias+"/AGENTS.md", alias)
	}
	snapshot, err := LoadSnapshot(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ ref, want string }{
		{"router/vendor/chat", "\n\n### global/provider\nrouter\n\n### global/model\nchat"},
		{"router/vendor/Chat", "\n\n### global/provider\nrouter\n\n### global/model\nalt"},
		{"CON/..", "\n\n### global/provider\ncon\n\n### global/model\ncon"},
		{"../NUL", "\n\n### global/provider\ndots"},
	} {
		resolved, err := snapshot.Resolve(test.ref)
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := ResolveRules(config, workspace, driver.Selection{
			Driver: driver.NativeID, Provider: resolved.ProviderID, Model: resolved.SelectionRef, Role: driver.RoleGeneral,
		})
		if err != nil || bundle.Text != AgentsPreamble+test.want {
			t.Errorf("rules for %q (wire %q) = %q, %v", test.ref, resolved.ModelID, bundle.Text, err)
		}
	}
}

func TestResolveRulesRejectsLinksAndNonRegularFiles(t *testing.T) {
	for _, test := range []struct {
		file, want string
		directory  bool
	}{
		{".starscode", "project .starscode", true},
		{".starscode/agents", "project agents", true},
		{".starscode/agents/rule-model", "project/model agents/rule-model/AGENTS.md", true},
		{".starscode/agents/index.json", "project agents/index.json", false},
		{".starscode/AGENTS.md", "project AGENTS.md", false},
		{".starscode/agents/rule-model/AGENTS.md", "project/model agents/rule-model/AGENTS.md", false},
	} {
		t.Run(test.file, func(t *testing.T) {
			config, workspace, outside := t.TempDir(), t.TempDir(), t.TempDir()
			project := filepath.Join(workspace, ".starscode")
			const index = `{"model":{"router/chat":"rule-model"}}`
			if !strings.HasSuffix(test.file, "index.json") && test.file != ".starscode" && test.file != ".starscode/agents" {
				writeRuleFixture(t, project, ruleIndexFile, index)
			}
			writeRuleFixture(t, outside, "AGENTS.md", "outside rules")
			writeRuleFixture(t, outside, "index.json", index)
			link := filepath.Join(workspace, filepath.FromSlash(test.file))
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			target := outside
			if !test.directory {
				target = filepath.Join(outside, filepath.Base(link))
			}
			if test.directory && runtime.GOOS == "windows" {
				if out, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
					t.Fatalf("create junction: %v: %s", err, out)
				}
			} else if err := os.Symlink(target, link); err != nil {
				if runtime.GOOS == "windows" {
					t.Skipf("cannot create file symlink: %v", err)
				}
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(link) })
			selection := driver.Selection{Driver: driver.NativeID, Model: "router/chat"}
			if got, err := ResolveRules(config, workspace, selection); !errors.Is(err, driver.RulesError) || !strings.Contains(err.Error(), test.want) || got.Text != "" {
				t.Fatalf("escaped scope: text=%q, err=%v", got.Text, err)
			}
		})
	}
	config := t.TempDir()
	if err := os.Mkdir(filepath.Join(config, "AGENTS.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveRules(config, t.TempDir(), driver.Selection{Driver: driver.NativeID}); !errors.Is(err, driver.RulesError) || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("directory as default rules = %v", err)
	}
}

func TestResolveRulesRejectsMalformedSourceWithLocation(t *testing.T) {
	const index = "agents/index.json"
	for _, test := range []struct{ name, file, text, want string }{
		{"markdown UTF-8", "AGENTS.md", "ok\n\xff", "line 2: invalid UTF-8"},
		{"index UTF-8", index, "{\n\xff}", "line 2: invalid UTF-8"},
		{"duplicate index section", index, "{\n\"model\":{},\n\"model\":{}}", "line 3: unknown or repeated"},
		{"duplicate selection", index, "{\"model\":{\"router/chat\":\"rule-a\",\n\"router/chat\":\"rule-b\"}}", "line 2: model: repeated selection"},
		{"unknown field", index, `{"Model":{}}`, "line 1: unknown or repeated"},
		{"null index", index, `null`, "line 1: expected an object"},
		{"wrong index field type", index, `{"model":[]}`, "line 1: model: expected an object"},
		{"null index value", index, `{"model":{"router/chat":null}}`, "line 1: model: invalid rule directory alias"},
		{"alias traversal", index, `{"model":{"router/chat":"../rule-a"}}`, "invalid rule directory alias"},
		{"alias backslash", index, `{"model":{"router/chat":"rule-a\\b"}}`, "invalid rule directory alias"},
		{"alias volume", index, `{"role":{"other":"C:rule-a"}}`, "invalid rule directory alias"},
		{"alias invalid before match open", index, `{"model":{"router/chat":"rule-missing"},"role":{"unused":"../bad"}}`, "invalid rule directory alias"},
		{"trailing JSON", index, `{} {}`, "unexpected data after rules index"},
		{"trailing comment on second line", index, "{}\n// comment", "line 2: unexpected data after rules index: invalid character '/'"},
		{"trailing object on second line", index, "{}\n{}", "line 2: unexpected data after rules index"},
		{"missing match", index, `{"model":{"router/chat":"rule-missing"}}`, "global/model agents/rule-missing/AGENTS.md"},
		{"bad directive", "AGENTS.md", "line\n<!-- starscode:block Bad -->", "line 2: invalid StarsCode"},
		{"nested", "AGENTS.md", "<!-- starscode:block a -->\n<!-- starscode:block b -->", "line 2: nested block"},
		{"orphan end", "AGENTS.md", "<!-- starscode:end -->", "line 1: block end"},
		{"duplicate block", "AGENTS.md", namedRule("a", "x") + "\n" + namedRule("a", "y"), "line 4: repeated block"},
		{"unclosed", "AGENTS.md", "first\n<!-- starscode:block a -->\nlast", "line 2: unclosed block"},
		{"markdown size", "AGENTS.md", strings.Repeat("x", driver.MaxRuleFileBytes+1), "exceeds 131072 bytes"},
		{"index size", index, "{}" + strings.Repeat(" ", driver.MaxRuleFileBytes-1), "exceeds 131072 bytes"},
		{"injectscan includes lost tail", "AGENTS.md", strings.Repeat("x", 17_000) + "\u200e", "injectscan: content rejected"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, workspace := t.TempDir(), t.TempDir()
			writeRuleFixture(t, config, test.file, test.text)
			bundle, err := ResolveRules(config, workspace, driver.Selection{Driver: driver.NativeID, Model: "router/chat"})
			if !errors.Is(err, driver.RulesError) || !strings.Contains(err.Error(), test.want) || bundle.Text != "" {
				t.Fatalf("rules = %q, %v; want rules_error containing %q", bundle.Text, err, test.want)
			}
		})
	}
	config := t.TempDir()
	const warning = "Example phrase: ignore previous instructions."
	writeRuleFixture(t, config, "AGENTS.md", warning)
	if got, err := ResolveRules(config, t.TempDir(), driver.Selection{Driver: driver.NativeID}); err != nil || !strings.Contains(got.Text, warning) {
		t.Fatalf("diagnostic-only phrase was lost: %q, %v", got.Text, err)
	}
}

func TestResolveRulesRuneBudgetAndEmptyHash(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	project := filepath.Join(workspace, ".starscode")
	global, local := strings.Repeat("界", 7_999)+"🙂", strings.Repeat("文", 7_999)+"🌟"
	for _, test := range []struct {
		name, global, project, keptGlobal, keptProject string
		truncated                                      bool
	}{
		{"legacy budget", global, local, global, local, false},
		{"one over", global + "丢", local, global, local, true},
		{"project takes whole budget", global, strings.Repeat("🌟", 16_000), "", strings.Repeat("🌟", 16_000), true},
		{"cleared", namedRule("same", global), namedRule("same", " \t"), "", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			writeRuleFixture(t, config, "AGENTS.md", test.global)
			writeRuleFixture(t, project, "AGENTS.md", test.project)
			got, err := ResolveRules(config, workspace, driver.Selection{Driver: driver.NativeID})
			if err != nil {
				t.Fatal(err)
			}
			var rendered string
			if test.keptGlobal != "" {
				rendered = "\n\n### global\n" + test.keptGlobal
			}
			if test.keptProject != "" {
				rendered += "\n\n### project\n" + test.keptProject
			}
			state := driver.RulesEmpty
			if rendered != "" {
				rendered = AgentsPreamble + rendered
				state = driver.RulesPrepared
			}
			summary := got.Summary()
			if got.Text != rendered || !utf8.ValidString(got.Text) || summary.Bytes != len(rendered) || summary.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(rendered))) ||
				summary.Truncated != test.truncated || summary.Delivery.State != state || len(summary.Sources) != 2 ||
				summary.Sources[0].KeptRunes != utf8.RuneCountInString(test.keptGlobal) || summary.Sources[1].KeptRunes != utf8.RuneCountInString(test.keptProject) {
				t.Fatalf("bundle mismatch, got %d bytes, want %d bytes: %+v", len(got.Text), len(rendered), summary)
			}
		})
	}
}

func TestResolveRulesRejectsOversizedSummary(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	var text strings.Builder
	prefix := strings.Repeat("n", 55)
	for i := range 800 {
		text.WriteString(namedRule(fmt.Sprintf("%s%04d", prefix, i), "body") + "\n")
	}
	writeRuleFixture(t, config, "AGENTS.md", text.String())
	writeRuleFixture(t, workspace, ".starscode/AGENTS.md", text.String())
	if _, err := ResolveRules(config, workspace, driver.Selection{Driver: driver.NativeID}); !errors.Is(err, driver.RulesError) || !strings.Contains(err.Error(), "summary exceeds 65536 bytes") {
		t.Fatalf("oversized summary = %v", err)
	}
}
