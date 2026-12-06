package providerconfig

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/modelcatalog"
)

func TestSnapshotUsesConfigDirLocalFirst(t *testing.T) {
	root := t.TempDir()
	t.Setenv("STARSCODE_TEST_SNAPSHOT_KEY", "process-key")
	t.Setenv("STARSCODE_TEST_SNAPSHOT_HEADER", "")
	if err := os.WriteFile(filepath.Join(root, EnvFilename), []byte("STARSCODE_TEST_SNAPSHOT_KEY=file-key\nSTARSCODE_TEST_SNAPSHOT_HEADER=file-header\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, filepath.Join(root, Filename), "user-provider/user-model", "https://user.example")
	const config = `{
		"model":"deepseek/deepseek-v4-flash",
		"models":{"subagent":"deepseek/deepseek-v4-flash"},
		"provider":{"deepseek":{"options":{
			"baseURL":"https://local.example", "apiKey":"{env:STARSCODE_TEST_SNAPSHOT_KEY}",
			"headers":{"X-Test":"{env:STARSCODE_TEST_SNAPSHOT_HEADER}"}
		}}}
	}`
	if err := os.WriteFile(filepath.Join(root, LocalFilename), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := snapshot.Resolve(snapshot.Main)
	if err != nil {
		t.Fatal(err)
	}
	if resolved == nil || resolved.ProviderID != "deepseek" || resolved.ModelID != "deepseek-v4-flash" {
		t.Fatalf("resolved = %+v", resolved)
	}
	if resolved.SelectionRef != "deepseek/deepseek-v4-flash" {
		t.Fatalf("selection = %q", resolved.SelectionRef)
	}
	if resolved.Source != filepath.Join(root, LocalFilename) {
		t.Fatalf("source = %q", resolved.Source)
	}
	if resolved.APIKey != "process-key" || resolved.Headers["X-Test"] != "file-header" {
		t.Fatalf("resolved credential references = %q, %q", resolved.APIKey, resolved.Headers["X-Test"])
	}
	if len(snapshot.Models) != 1 || len(snapshot.resolutions) != 1 {
		t.Fatalf("resolved models = %+v, cached resolutions = %d", snapshot.Models, len(snapshot.resolutions))
	}
	if _, err := snapshot.Resolve("user-provider/user-model"); err == nil {
		t.Fatal("local snapshot inherited the regular config")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("read-only snapshot changed the config directory: %v", entries)
	}
}

func TestConfigDirectoryPreservesTrailingSpace(t *testing.T) {
	const key = "STARSCODE_TEST_LITERAL_CONFIG"
	embedded, err := os.ReadFile(filepath.Join("..", "modelcatalog", "data", "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var models map[string]json.RawMessage
	if err := json.Unmarshal(embedded, &models); err != nil {
		t.Fatal(err)
	}
	writeCatalog := func(t *testing.T, dir string, raw []byte) {
		t.Helper()
		cache := filepath.Join(dir, modelcatalog.CacheDirName)
		if err := os.MkdirAll(cache, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cache, modelcatalog.CacheFilename), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reset := t.TempDir()
	writeCatalog(t, reset, embedded)
	plainLimits, literalLimits := modelcatalog.Limits{Context: 12000, Output: 1200}, modelcatalog.Limits{Context: 24000, Output: 2400}
	for _, sibling := range []string{"with_plain_sibling", "literal_only"} {
		t.Run(sibling, func(t *testing.T) {
			t.Cleanup(func() { modelcatalog.Init(reset) })
			plain := filepath.Join(t.TempDir(), "cfg")
			literal := plain + " "
			if runtime.GOOS == "windows" {
				literal = `\\?\` + literal
			}
			write := func(path, value string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			setup := func(dir, suffix string, limits modelcatalog.Limits) {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(dir, ".starscode"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeConfig(t, filepath.Join(dir, Filename), "provider/"+suffix, "https://"+suffix+".example")
				write(filepath.Join(dir, EnvFilename), key+"="+suffix+"\n")
				write(filepath.Join(dir, AgentsFilename), "Use "+suffix+" global rules.")
				write(filepath.Join(dir, ".starscode", AgentsFilename), "Use "+suffix+" project rules.")
				models["provider/literal"] = json.RawMessage(fmt.Sprintf(`{"id":"provider/literal","limit":{"context":%d,"output":%d}}`, limits.Context, limits.Output))
				raw, err := json.Marshal(models)
				if err != nil {
					t.Fatal(err)
				}
				writeCatalog(t, dir, raw)
			}
			if sibling == "with_plain_sibling" {
				setup(plain, "plain", plainLimits)
			}
			t.Cleanup(func() {
				if err := os.RemoveAll(literal); err != nil {
					t.Error(err)
				}
			})
			setup(literal, "literal", literalLimits)

			t.Setenv(key, "")
			snapshot, err := LoadSnapshot(literal)
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.Main != "provider/literal" || snapshot.path != filepath.Join(literal, Filename) || os.Getenv(key) != "" {
				t.Fatalf("literal snapshot = %q at %q, env %q", snapshot.Main, snapshot.path, os.Getenv(key))
			}
			resolved, err := snapshot.Resolve("provider/literal")
			if err != nil || resolved.ContextWindow != literalLimits.Context || resolved.MaxTokens != literalLimits.Output {
				t.Fatalf("literal model limits = %+v, %v; want %+v", resolved, err, literalLimits)
			}
			if values, err := LoadEnvFromConfigDir(literal); err != nil || values[key] != "literal" {
				t.Fatalf("literal directory env = %q, %v", values[key], err)
			}
			envPath := filepath.Join(literal, "alternate-env ")
			write(envPath, key+"=literal-file\n")
			if values, err := LoadEnvFile(envPath); err != nil || values[key] != "literal-file" {
				t.Fatalf("literal env filename = %q, %v", values[key], err)
			}
			want := AgentsPreamble + "\n\n### global\nUse literal global rules.\n\n### project\nUse literal project rules."
			if got, err := ResolveRules(literal, literal, driver.Selection{Driver: driver.NativeID}); err != nil || got.Text != want {
				t.Fatalf("literal overlay = %q, %v", got.Text, err)
			}
			for _, file := range []string{EnvFilename, AgentsFilename} {
				if err := os.Remove(filepath.Join(literal, file)); err != nil {
					t.Fatal(err)
				}
			}
			got, err := EnsureConfig(literal)
			if err != nil || got.Created || got.Path != snapshot.path {
				t.Fatalf("ensure literal directory = %+v, %v", got, err)
			}
			for _, file := range []string{EnvFilename, AgentsFilename} {
				if _, err := os.Stat(filepath.Join(literal, file)); err != nil {
					t.Fatal(err)
				}
			}
			if sibling == "literal_only" {
				if _, err := os.Stat(plain); !os.IsNotExist(err) {
					t.Fatalf("plain sibling unexpectedly exists: %v", err)
				}
			}
		})
	}
}

func TestSnapshotIgnoresProjectDirectory(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	projectDir := filepath.Join(root, "project")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, filepath.Join(projectDir, LocalFilename), "deepseek/deepseek-v4-flash", "https://api.deepseek.com")
	_, err := LoadSnapshot(configDir)
	if err == nil || !strings.Contains(err.Error(), "provider config not found") {
		t.Fatalf("expected missing config when only project has config, got %v", err)
	}
}

func TestSnapshotResolvesFileAPIKey(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "key.txt"), []byte("secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := `{
  "model": "deepseek/deepseek-v4-flash",
  "provider": {
    "deepseek": {
      "type": "openai-compatible",
      "options": {
        "baseURL": "https://api.deepseek.com",
        "apiKey": "{file:key.txt}",
        "responseFormat": "json_object"
      },
      "models": {"deepseek-v4-flash": {}}
    }
  }
}`
	if err := os.WriteFile(filepath.Join(root, LocalFilename), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := snapshot.Resolve(snapshot.Main)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.APIKey != "secret-value" || resolved.ResponseFormat != "json_object" {
		t.Fatalf("resolved = %+v", resolved)
	}
}

func TestSnapshotRejectsUnknownModel(t *testing.T) {
	root := t.TempDir()
	writeConfig(t, filepath.Join(root, LocalFilename), "deepseek/missing", "https://api.deepseek.com")
	if _, err := LoadSnapshot(root); err == nil {
		t.Fatal("expected model validation error")
	}
}

func TestSnapshotAcceptsMistypedCatalogKeyWithProviderPrefix(t *testing.T) {
	root := t.TempDir()
	// Mistaken catalog key "provider/model" while selection model segment is bare.
	config := `{
  "model": "deepseek/deepseek-v4-flash",
  "provider": {
    "deepseek": {
      "type": "openai-compatible",
      "options": {
        "baseURL": "https://llm.example.com",
        "apiKey": "sk-test"
      },
      "models": {
        "deepseek/deepseek-v4-flash": { "name": "Flash" }
      }
    }
  }
}`
	if err := os.WriteFile(filepath.Join(root, LocalFilename), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := snapshot.Resolve(snapshot.Main)
	if err != nil {
		t.Fatal(err)
	}
	// Wire id is the selection model segment (OpenCode api.id default), not the mistaken key.
	if resolved.ProviderID != "deepseek" || resolved.ModelID != "deepseek-v4-flash" {
		t.Fatalf("resolved = %+v", resolved)
	}
	if resolved.SelectionRef != "deepseek/deepseek-v4-flash" {
		t.Fatalf("selection = %q", resolved.SelectionRef)
	}
}

func TestSnapshotNestedModelIDWirePreserved(t *testing.T) {
	root := t.TempDir()
	// OpenCode/NewAPI: model segment may contain '/' (e.g. deepseek/deepseek-v4-flash).
	config := `{
  "model": "ziy/deepseek/deepseek-v4-flash",
  "provider": {
    "ziy": {
      "type": "openai-compatible",
      "options": {
        "baseURL": "https://llm.example.com/v1",
        "apiKey": "sk-test"
      },
      "models": {
        "deepseek/deepseek-v4-flash": { "name": "Flash" }
      }
    }
  }
}`
	if err := os.WriteFile(filepath.Join(root, LocalFilename), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := snapshot.Resolve(snapshot.Main)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ProviderID != "ziy" {
		t.Fatalf("provider = %q", resolved.ProviderID)
	}
	if resolved.SelectionRef != "ziy/deepseek/deepseek-v4-flash" {
		t.Fatalf("selection = %q", resolved.SelectionRef)
	}
	if resolved.ModelID != "deepseek/deepseek-v4-flash" {
		t.Fatalf("wire model = %q want deepseek/deepseek-v4-flash", resolved.ModelID)
	}
	selected, refs, err := ListModelRefs(root)
	if err != nil {
		t.Fatal(err)
	}
	if selected != "ziy/deepseek/deepseek-v4-flash" {
		t.Fatalf("selected = %q", selected)
	}
	var found bool
	for _, r := range refs {
		if r.ID == "ziy/deepseek/deepseek-v4-flash" {
			found = true
		}
	}
	if !found {
		t.Fatalf("refs = %+v", refs)
	}
}

func TestSnapshotModelIDOverride(t *testing.T) {
	root := t.TempDir()
	config := `{
  "model": "ziy/flash",
  "provider": {
    "ziy": {
      "type": "openai-compatible",
      "options": {
        "baseURL": "https://llm.example.com/v1",
        "apiKey": "sk-test"
      },
      "models": {
        "flash": {
          "name": "Flash",
          "id": "deepseek/deepseek-v4-flash"
        }
      }
    }
  }
}`
	if err := os.WriteFile(filepath.Join(root, LocalFilename), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := snapshot.Resolve(snapshot.Main)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.SelectionRef != "ziy/flash" {
		t.Fatalf("selection = %q", resolved.SelectionRef)
	}
	if resolved.ModelID != "deepseek/deepseek-v4-flash" {
		t.Fatalf("wire model = %q", resolved.ModelID)
	}
}

func TestSnapshotEmptyCatalogPassThrough(t *testing.T) {
	root := t.TempDir()
	config := `{
  "model": "provider-a/any-model-id",
  "provider": {
    "provider-a": {
      "type": "openai-compatible",
      "options": {
        "baseURL": "https://a.example.com",
        "apiKey": "sk-a"
      }
    }
  }
}`
	if err := os.WriteFile(filepath.Join(root, LocalFilename), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := snapshot.Resolve(snapshot.Main)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ProviderID != "provider-a" || resolved.ModelID != "any-model-id" {
		t.Fatalf("resolved = %+v", resolved)
	}
}

func TestSnapshotTwoProvidersSameModelID(t *testing.T) {
	root := t.TempDir()
	config := `{
  "model": "provider-b/shared-model",
  "provider": {
    "provider-a": {
      "type": "openai-compatible",
      "options": { "baseURL": "https://a.example.com", "apiKey": "sk-a" },
      "models": { "shared-model": { "name": "A" } }
    },
    "provider-b": {
      "type": "openai-compatible",
      "options": { "baseURL": "https://b.example.com", "apiKey": "sk-b" },
      "models": { "shared-model": { "name": "B" } }
    }
  }
}`
	if err := os.WriteFile(filepath.Join(root, LocalFilename), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := snapshot.Resolve(snapshot.Main)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ProviderID != "provider-b" || resolved.BaseURL != "https://b.example.com" {
		t.Fatalf("resolved = %+v", resolved)
	}
	selected, refs, err := ListModelRefs(root)
	if err != nil {
		t.Fatal(err)
	}
	if selected != "provider-b/shared-model" {
		t.Fatalf("selected = %q", selected)
	}
	var hasA, hasB bool
	for _, r := range refs {
		if r.ID == "provider-a/shared-model" {
			hasA = true
		}
		if r.ID == "provider-b/shared-model" {
			hasB = true
		}
	}
	if !hasA || !hasB {
		t.Fatalf("refs = %+v", refs)
	}
}

func TestEnsureConfigDoesNotCopyFromOtherDirs(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	projectDir := filepath.Join(root, "project")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, filepath.Join(projectDir, LocalFilename), "deepseek/deepseek-v4-pro", "https://api.deepseek.com")
	result, err := EnsureConfig(configDir)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Created || result.Path != filepath.Join(configDir, Filename) {
		t.Fatalf("ensure = %+v", result)
	}
}

func TestEnsureConfigWritesDefaultWhenEmpty(t *testing.T) {
	root := t.TempDir()
	result, err := EnsureConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Created || result.Path != filepath.Join(root, Filename) {
		t.Fatalf("ensure = %+v", result)
	}
	// template uses env key; LoadSnapshot fails without env — but ListModelRefs works
	selected, models, err := ListModelRefs(root)
	if err != nil {
		t.Fatal(err)
	}
	if selected != "deepseek1/deepseek-chat" || len(models) == 0 {
		t.Fatalf("selected=%q models=%v", selected, models)
	}
	rawCfg, err := os.ReadFile(result.Path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawCfg), `"permission"`) || len(models) != 1 {
		t.Fatalf("default template must contain one model and no permission settings: %s", rawCfg)
	}
	agents := filepath.Join(root, AgentsFilename)
	raw, err := os.ReadFile(agents)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "plan 只读分析") {
		t.Fatalf("default AGENTS.md missing rules: %s", raw)
	}
	if !strings.Contains(string(raw), "agent 直接执行工具") {
		t.Fatalf("default AGENTS.md missing direct execution semantics: %s", raw)
	}
	if strings.Contains(string(raw), "\t4.") || strings.Contains(string(raw), "\t5.") {
		t.Fatalf("default AGENTS.md has indented list items: %s", raw)
	}
	created, err := EnsureAgentsFile(root)
	if err != nil || created {
		t.Fatalf("second ensure created=%v err=%v", created, err)
	}
}

func TestPreparedSnapshotReusesConfigPathAndEnv(t *testing.T) {
	root := t.TempDir()
	t.Setenv("STARSCODE_TEST_PREPARED_KEY", "")
	envPath := filepath.Join(root, EnvFilename)
	if err := os.WriteFile(envPath, []byte("STARSCODE_TEST_PREPARED_KEY=prepared-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const config = `{"model":"test/model","provider":{"test":{"options":{
		"baseURL":"https://test.example", "apiKey":"{env:STARSCODE_TEST_PREPARED_KEY}"
	}}}}`
	if err := os.WriteFile(filepath.Join(root, Filename), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	prepared, err := EnsureConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(envPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(envPath, 0o700); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, filepath.Join(root, LocalFilename), "other/model", "https://other.example")
	snapshot, err := loadSnapshot(prepared.Path, prepared.env)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := snapshot.Resolve(snapshot.Main)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.SelectionRef != "test/model" || resolved.APIKey != "prepared-key" || os.Getenv("STARSCODE_TEST_PREPARED_KEY") != "" {
		t.Fatalf("prepared resolution = %q, %q", resolved.SelectionRef, resolved.APIKey)
	}
}

func writeConfig(t *testing.T, path, model, baseURL string) {
	t.Helper()
	providerID, _, _ := strings.Cut(model, "/")
	content := `{
  "model": %q,
  "provider": {
    %q: {
      "options": {"baseURL": %q},
      "models": {"configured-model": {}}
    }
  }
}`
	if model == "deepseek/missing" {
		content = fmt.Sprintf(content, model, providerID, baseURL)
	} else {
		_, modelID, _ := strings.Cut(model, "/")
		content = `{
  "model": %q,
  "provider": {
    %q: {
      "options": {"baseURL": %q},
      "models": {%q: {}}
    }
  }
}`
		content = fmt.Sprintf(content, model, providerID, baseURL, modelID)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestResolveProtocolAliases(t *testing.T) {
	tests := map[string]string{
		"openai-compatible": ProtocolOpenAIChat,
		"openai-compat":     ProtocolOpenAIChat,
		"ollama":            ProtocolOpenAIChat,
		"openai":            ProtocolOpenAIResponses,
		"responses":         ProtocolOpenAIResponses,
		"anthropic":         ProtocolAnthropicMessages,
		"claude":            ProtocolAnthropicMessages,
		"gemini":            ProtocolGeminiGenerate,
		"google":            ProtocolGeminiGenerate,
	}
	for alias, expected := range tests {
		t.Run(alias, func(t *testing.T) {
			resolved, err := resolveProtocol("", alias)
			if err != nil {
				t.Fatal(err)
			}
			if resolved != expected {
				t.Fatalf("resolved = %q, want %q", resolved, expected)
			}
		})
	}
}

func TestResolveProtocolRejectsConflictingFields(t *testing.T) {
	if _, err := resolveProtocol(ProtocolAnthropicMessages, "openai-compatible"); err == nil {
		t.Fatal("expected conflict error")
	}
}

func TestSnapshotResolvesHeaderPlaceholders(t *testing.T) {
	root := t.TempDir()
	t.Setenv("STARSCODE_TEST_HEADER", "header-secret")
	config := `{
  "model": "custom/model",
  "provider": {
    "custom": {
      "type": "anthropic",
      "options": {
        "baseURL": "https://provider.example",
        "headers": {"X-Custom-Token": "{env:STARSCODE_TEST_HEADER}"}
      },
      "models": {"model": {}}
    }
  }
}`
	if err := os.WriteFile(filepath.Join(root, LocalFilename), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := snapshot.Resolve(snapshot.Main)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Protocol != ProtocolAnthropicMessages || resolved.Headers["X-Custom-Token"] != "header-secret" {
		t.Fatalf("resolved = %+v", resolved)
	}
}

func TestSnapshotChatCompactionAndMaxIterations(t *testing.T) {
	root := t.TempDir()
	config := `{
  "model": "deepseek/deepseek-chat",
  "provider": {
    "deepseek": {
      "type": "openai-compatible",
      "options": {"baseURL": "https://api.deepseek.com"},
      "models": {"deepseek-chat": {}}
    }
  },
  "chat": {
    "compaction": {"enabled": false},
    "max_iterations": 32
  }
}`
	if err := os.WriteFile(filepath.Join(root, Filename), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Chat.CompactionEnabled() {
		t.Fatal("expected compaction disabled")
	}
	if snapshot.Chat.MaxIterations != 32 {
		t.Fatalf("max_iterations = %d", snapshot.Chat.MaxIterations)
	}

	badIter := `{
  "model": "deepseek/deepseek-chat",
  "provider": {
    "deepseek": {
      "type": "openai-compatible",
      "options": {"baseURL": "https://api.deepseek.com"},
      "models": {"deepseek-chat": {}}
    }
  },
  "chat": {"max_iterations": 300}
}`
	if err := os.WriteFile(filepath.Join(root, Filename), []byte(badIter), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSnapshot(root); err == nil {
		t.Fatal("expected max_iterations range error")
	}
}

func TestSnapshotChatWeb(t *testing.T) {
	root := t.TempDir()
	write := func(web string) {
		t.Helper()
		body := fmt.Sprintf(`{
  "model": "deepseek/deepseek-chat",
  "provider": {"deepseek": {"type": "openai-compatible", "options": {"baseURL": "https://api.deepseek.com"}, "models": {"deepseek-chat": {}}}},
  "chat": {"web": %s}
}`, web)
		if err := os.WriteFile(filepath.Join(root, Filename), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{}`)
	snapshot, err := LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Chat.WebSearchBackend() != WebSearchDDG {
		t.Fatalf("default backend = %q", snapshot.Chat.WebSearchBackend())
	}
	write(`{"search": "searxng"}`)
	if _, err := LoadSnapshot(root); err == nil {
		t.Fatal("expected missing searxng_url")
	}
	write(`{"search": "searxng", "searxng_url": "http://127.0.0.1:8888"}`)
	snapshot, err = LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Chat.WebSearchBackend() != WebSearchSearxNG || snapshot.Chat.Web.SearxNGURL != "http://127.0.0.1:8888" {
		t.Fatalf("searxng = %+v", snapshot.Chat.Web)
	}
	t.Setenv("STARSCODE_TEST_TAVILY", "tvly-test")
	write(`{"search": "tavily", "tavily_key": "{env:STARSCODE_TEST_TAVILY}"}`)
	snapshot, err = LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Chat.Web.TavilyKey != "tvly-test" {
		t.Fatalf("tavily key = %q", snapshot.Chat.Web.TavilyKey)
	}
	write(`{"search": "bing"}`)
	if _, err := LoadSnapshot(root); err == nil {
		t.Fatal("expected unknown backend")
	}
}

func TestSnapshotChatRunLimitDefaultsAndBounds(t *testing.T) {
	const base = `{"model":"test/model","provider":{"test":{"options":{"baseURL":"http://127.0.0.1"}}}`
	for _, test := range []struct {
		name, fields string
		iterations   int
		duration     time.Duration
		repeat       int
	}{
		{"missing chat", "", 32, 30 * time.Minute, 3},
		{"empty chat", `,"chat":{}`, 32, 30 * time.Minute, 3},
		{"null chat", `,"chat":null`, 32, 30 * time.Minute, 3},
		{"missing iterations", `,"chat":{"max_duration":"1.5s","repeat_limit":2}`, 32, 1500 * time.Millisecond, 2},
		{"missing duration", `,"chat":{"max_iterations":0,"repeat_limit":8}`, 0, 30 * time.Minute, 8},
		{"missing repeat limit", `,"chat":{"max_iterations":256,"max_duration":"24h"}`, 256, 24 * time.Hour, 3},
		{"minimum duration", `,"chat":{"max_duration":"1s"}`, 32, time.Second, 3},
		{"compound duration", `,"chat":{"max_duration":"1m30s"}`, 32, 90 * time.Second, 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, Filename), []byte(base+test.fields+"}"), 0o600); err != nil {
				t.Fatal(err)
			}
			snapshot, err := LoadSnapshot(dir)
			if err != nil {
				t.Fatal(err)
			}
			got := snapshot.Chat
			if got.MaxIterations != test.iterations || got.MaxDuration != test.duration || got.RepeatLimit != test.repeat {
				t.Fatalf("chat limits = %d, %s, %d; want %d, %s, %d", got.MaxIterations, got.MaxDuration, got.RepeatLimit, test.iterations, test.duration, test.repeat)
			}
		})
	}
}

func TestSnapshotRejectsInvalidChatRunLimits(t *testing.T) {
	const base = `{"model":"test/model","provider":{"test":{"options":{"baseURL":"http://127.0.0.1"}}}`
	for _, test := range []struct{ fields, want string }{
		{`,"chat":{"max_iterations":-1}`, "max_iterations"},
		{`,"chat":{"max_iterations":257}`, "max_iterations"},
		{`,"chat":{"max_iterations":null}`, "max_iterations"},
		{`,"chat":{"max_iterations":"32"}`, "max_iterations"},
		{`,"chat":{"max_iterations":1.5}`, "max_iterations"},
		{`,"chat":{"max_iterations":null,"max_iterations":32}`, "max_iterations"},
		{`,"chat":{"max_duration":"999ms"}`, "max_duration"},
		{`,"chat":{"max_duration":"24h1ns"}`, "max_duration"},
		{`,"chat":{"max_duration":1000000000}`, "max_duration"},
		{`,"chat":{"max_duration":""}`, "max_duration"},
		{`,"chat":{"max_duration":"-1s"}`, "max_duration"},
		{`,"chat":{"max_duration":"9999999999999999999999h"}`, "max_duration"},
		{`,"chat":{"max_duration":null}`, "max_duration"},
		{`,"chat":{"max_duration":false}`, "max_duration"},
		{`,"chat":{"repeat_limit":1}`, "repeat_limit"},
		{`,"chat":{"repeat_limit":9}`, "repeat_limit"},
		{`,"chat":{"repeat_limit":null}`, "repeat_limit"},
		{`,"chat":{"repeat_limit":[]}`, "repeat_limit"},
		{`,"chat":{"unknown":1}`, `unknown field "unknown"`},
		{`,"chat":{"skills":{"unknown":1}}`, `unknown field "unknown"`},
		{`,"unknown":1`, `unknown field "unknown"`},
	} {
		t.Run(test.fields, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, Filename), []byte(base+test.fields+"}"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadSnapshot(dir); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("LoadSnapshot = %v; want %q", err, test.want)
			}
		})
	}
	t.Run("trailing value", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, Filename), []byte(base+`,"chat":{}} {}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadSnapshot(dir); err == nil || !strings.Contains(err.Error(), "multiple JSON values") {
			t.Fatalf("LoadSnapshot = %v", err)
		}
	})
}

func TestSnapshotModelRolesAndValidation(t *testing.T) {
	root := t.TempDir()
	base := `{
  "model": "deepseek/deepseek-chat",
  "models": %s,
  "provider": {
    "deepseek": {
      "type": "openai-compatible",
      "options": {"baseURL": "https://api.deepseek.com"},
      "models": {
        "deepseek-chat": {},
        "deepseek-flash": {}
      }
    },
    "openai": {
      "type": "openai",
      "options": {"baseURL": "https://api.openai.com"},
      "models": {"gpt-cheap": {}}
    }
  }
}`
	write := func(modelsJSON string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, Filename), []byte(fmt.Sprintf(base, modelsJSON)), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write(`{}`)
	snapshot, err := LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Main != "deepseek/deepseek-chat" || len(snapshot.Roles) != 0 {
		t.Fatalf("main=%q roles=%v", snapshot.Main, snapshot.Roles)
	}

	write(`{"compact": "openai/gpt-cheap", "subagent": "deepseek/deepseek-flash"}`)
	snapshot, err = LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Main != "deepseek/deepseek-chat" {
		t.Fatalf("main = %q", snapshot.Main)
	}
	if snapshot.Roles[RoleCompact] != "openai/gpt-cheap" || snapshot.Roles[RoleSubagent] != "deepseek/deepseek-flash" {
		t.Fatalf("roles = %v", snapshot.Roles)
	}

	write(`{"compact": ""}`)
	snapshot, err = LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Main != "deepseek/deepseek-chat" || len(snapshot.Roles) != 0 {
		t.Fatalf("empty compact should omit role: main=%q roles=%v", snapshot.Main, snapshot.Roles)
	}

	write(`{"main": "deepseek/deepseek-flash"}`)
	if _, err := LoadSnapshot(root); err == nil {
		t.Fatal("expected models.main rejection")
	}
	write(`{"tts": "deepseek/deepseek-chat"}`)
	if _, err := LoadSnapshot(root); err == nil {
		t.Fatal("expected unknown role rejection")
	}
	write(`{"web": "deepseek/deepseek-flash"}`)
	snapshot, err = LoadSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Main != "deepseek/deepseek-chat" || snapshot.Roles[RoleWeb] != "deepseek/deepseek-flash" {
		t.Fatalf("web role: main=%q roles=%v", snapshot.Main, snapshot.Roles)
	}
	write(`{"compact": "missing/model"}`)
	if _, err := LoadSnapshot(root); err == nil {
		t.Fatal("expected missing provider rejection")
	}
	write(`{"compact": "deepseek/nope"}`)
	if _, err := LoadSnapshot(root); err == nil {
		t.Fatal("expected missing model rejection")
	}
	write(`{"compact": "not-a-ref"}`)
	if _, err := LoadSnapshot(root); err == nil {
		t.Fatal("expected bad ref format rejection")
	}
}
