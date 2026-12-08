package providerconfig

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestOfficialDeclarationRejectsInvalidShapes(t *testing.T) {
	const secret = "redaction-sentinel"
	const codex = `{"driver":"codex","executable":"codex"}`
	sep := string(filepath.Separator)
	traversal := filepath.Join(t.TempDir(), "bin") + sep + ".." + sep + secret
	for _, test := range []struct{ name, providers, detail string }{
		{"auth_dir", `"work":{"driver":"codex","executable":"codex","auth_dir":"` + secret + `"}`, "auth_dir"},
		{"duplicate_id", `"work":` + codex + `,"\u0077ork":` + codex, `duplicate field "work"`},
		{"duplicate_driver", `"work":{"driver":"codex","driver":"` + secret + `","executable":"codex"}`, `duplicate field "driver"`},
		{"duplicate_locale", `"work":{"driver":"codex","executable":"codex","env":{"LANG":"C","LANG":"` + secret + `"}}`, `duplicate field "LANG"`},
		{"bad_id", `"Work":` + codex, `provider["Work"]`},
		{"traversal_id", `"../work":` + codex, `provider["../work"]`},
		{"device_id", `"com9":` + codex, `provider["com9"]`},
		{"unknown_field", `"work":{"driver":"codex","executable":"codex","extra":"` + secret + `"}`, `.extra`},
		{"unknown_driver", `"work":{"driver":"` + secret + `","executable":"codex"}`, `.driver`},
		{"missing_driver", `"work":{"executable":"codex"}`, `.driver`},
		{"missing_program", `"work":{"driver":"codex"}`, `.executable`},
		{"empty_program", `"work":{"driver":"codex","executable":""}`, `.executable`},
		{"invalid_bare_name", `"work":{"driver":"claude","executable":"` + secret + `"}`, `.executable`},
		{"acp_bare_name", `"work":{"driver":"acp","executable":"acp"}`, `.executable`},
		{"relative_program", `"work":{"driver":"codex","executable":"./` + secret + `"}`, `.executable`},
		{"program_traversal", `"work":{"driver":"codex","executable":` + strconv.Quote(traversal) + `}`, `.executable`},
		{"null_instance", `"work":null`, `provider["work"]`},
		{"null_driver", `"work":{"driver":null,"executable":"codex"}`, `.driver`},
		{"null_program", `"work":{"driver":"codex","executable":null}`, `.executable`},
		{"null_env", `"work":{"driver":"codex","executable":"codex","env":null}`, `.env`},
		{"null_locale", `"work":{"driver":"codex","executable":"codex","env":{"LANG":null}}`, `.env["LANG"]`},
		{"http_options", `"work":{"driver":"codex","executable":"codex","options":{"apiKey":"` + secret + `"}}`, `.options`},
		{"http_type", `"work":{"driver":"claude","executable":"claude","type":"` + secret + `"}`, `.type`},
		{"http_catalog", `"work":{"driver":"codex","executable":"codex","models":null}`, `.models`},
		{"http_protocol", `"work":{"driver":"codex","executable":"codex","protocol":"` + secret + `"}`, `.protocol`},
		{"cross_name", `"work":{"driver":"codex","executable":"codex","env":{"LANG":"{env:` + secret + `}"}}`, `.env["LANG"]`},
		{"file_reference", `"work":{"driver":"codex","executable":"codex","env":{"LC_ALL":"{file:` + secret + `}"}}`, `.env["LC_ALL"]`},
		{"reserved_key", `"work":{"driver":"codex","executable":"codex","env":{"CoDeX_HoMe":"` + secret + `"}}`, `.env["CoDeX_HoMe"]`},
		{"arbitrary_key", `"work":{"driver":"codex","executable":"codex","env":{"OPENAI_API_KEY":"` + secret + `"}}`, `.env["OPENAI_API_KEY"]`},
		{"wrong_case", `"work":{"Driver":"codex","executable":"codex"}`, `."Driver"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			writeOfficialConfig(t, dir, `{"model":"work/chat","provider":{`+test.providers+`}}`)
			_, err := LoadSnapshot(dir)
			if !errors.Is(err, ConfigError) || !strings.Contains(err.Error(), test.detail) || strings.Contains(err.Error(), secret) {
				t.Fatalf("expected redacted config_error for %s, got %v", test.detail, err)
			}
		})
	}
}

func TestOfficialConfigurationExample(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "configs", "agent.json.example"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEEPSEEK1_API_KEY", "example-fixture")
	dir := t.TempDir()
	writeOfficialConfig(t, dir, string(raw))
	snapshot, err := LoadSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = snapshot.OfficialInstance(CodexDriver, "codex-work"); err != nil {
		t.Fatal(err)
	}
}

func TestACPProfileDeclaration(t *testing.T) {
	const sentinel = "profile-secret-sentinel"
	program, err := json.Marshal(filepath.Join(t.TempDir(), "kimi-code.exe"))
	if err != nil {
		t.Fatal(err)
	}
	const configPrefix = `{"model":"work/chat","provider":{"work":{`
	const configSuffix = `}}}`
	acp := `"driver":"acp","executable":` + string(program)
	for _, test := range []struct{ name, fields, profile, wantError string }{
		{"named", acp + `,"acp_profile":"kimi-code"`, KimiCodeACPProfile, ""},
		{"omitted", acp, "", ""},
		{"null", acp + `,"acp_profile":null`, "", "acp_profile"},
		{"empty", acp + `,"acp_profile":""`, "", "acp_profile"},
		{"blank", acp + `,"acp_profile":" \t "`, "", "acp_profile"},
		{"padded", acp + `,"acp_profile":" kimi-code "`, "", "acp_profile"},
		{"case", acp + `,"acp_profile":"Kimi-Code"`, "", "acp_profile"},
		{"number", acp + `,"acp_profile":17`, "", "acp_profile"},
		{"boolean", acp + `,"acp_profile":false`, "", "acp_profile"},
		{"array", acp + `,"acp_profile":["` + sentinel + `"]`, "", "acp_profile"},
		{"object", acp + `,"acp_profile":{"value":"` + sentinel + `"}`, "", "acp_profile"},
		{"unknown", acp + `,"acp_profile":"` + sentinel + `"`, "", "acp_profile"},
		{"duplicate", acp + `,"acp_profile":"kimi-code","\u0061cp_profile":"` + sentinel + `"`, "", `duplicate field "acp_profile"`},
		{"codex", `"driver":"codex","executable":"codex","acp_profile":"kimi-code"`, "", "acp_profile"},
		{"claude", `"driver":"claude","executable":"claude","acp_profile":null`, "", "acp_profile"},
		{"http", `"options":{"baseURL":"https://example.invalid"},"acp_profile":"` + sentinel + `"`, "", "acp_profile"},
		{"args", acp + `,"args":["` + sentinel + `"]`, "", "args"},
		{"auth_dir", acp + `,"auth_dir":"` + sentinel + `"`, "", "auth_dir"},
		{"env", acp + `,"env":{"KIMI_CODE_HOME":"` + sentinel + `"}`, "", "KIMI_CODE_HOME"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			writeOfficialConfig(t, dir, configPrefix+test.fields+configSuffix)
			snapshot, err := LoadSnapshot(dir)
			if test.wantError != "" {
				if !errors.Is(err, ConfigError) || !strings.Contains(err.Error(), `provider["work"]`) ||
					!strings.Contains(err.Error(), test.wantError) || strings.Contains(err.Error(), sentinel) ||
					strings.Contains(err.Error(), "Kimi-Code") || strings.Contains(err.Error(), `"kimi-code"`) {
					t.Fatalf("expected redacted config_error for %s, got %v", test.wantError, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			instance, err := snapshot.OfficialInstance(ACPDriver, "work")
			if err != nil || instance.ACPProfile() != test.profile {
				t.Fatalf("ACP profile = %q, error = %v", instance.ACPProfile(), err)
			}
		})
	}
}

func TestACPProfileSchema(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "configs", "agent.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	type instanceSchema struct {
		AdditionalProperties *bool
		Properties           map[string]struct{ Enum []string }
		Required             []string
		DependentSchemas     map[string]struct {
			Properties map[string]struct{ Const string }
		}
	}
	var schema struct {
		Definitions struct {
			Official instanceSchema `json:"officialInstance"`
			HTTP     instanceSchema `json:"httpProvider"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	official := schema.Definitions.Official
	allowed := official.Properties["acp_profile"].Enum
	if len(allowed) != 1 || allowed[0] != KimiCodeACPProfile || official.DependentSchemas["acp_profile"].Properties["driver"].Const != ACPDriver {
		t.Fatal("official schema must restrict the profile to kimi-code and ACP")
	}
	for _, required := range official.Required {
		if required == "acp_profile" {
			t.Fatal("profile must stay optional in declarations")
		}
	}
	http := schema.Definitions.HTTP
	if _, allowed := http.Properties["acp_profile"]; allowed || http.AdditionalProperties == nil || *http.AdditionalProperties {
		t.Fatal("HTTP schema must reject acp_profile")
	}
}

func TestOfficialAndHTTPProviderShapes(t *testing.T) {
	const native = `"http":{"type":"claude","options":{"baseURL":"https://native.example.invalid"}}`
	const official = `"work":{"driver":"codex","executable":"codex","env":{"LANG":"{env:LANG}"}}`
	for _, test := range []struct {
		name, model, providers string
		http, official         bool
	}{
		{"http", "http/chat", native, true, false},
		{"mixed", "http/chat", native + "," + official, true, true},
		{"official", "work/chat", official, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			writeOfficialConfig(t, dir, `{"model":"`+test.model+`","provider":{`+test.providers+`}}`)
			snapshot, err := LoadSnapshot(dir)
			if err != nil || snapshot.Main != test.model {
				t.Fatalf("configured model %s was rejected: %v", test.model, err)
			}
			if test.http {
				resolved, err := snapshot.Resolve("http/chat")
				if err != nil || resolved.Protocol != ProtocolAnthropicMessages {
					t.Fatalf("HTTP claude protocol was lost: %v", err)
				}
			}
			instance, err := snapshot.OfficialInstance(CodexDriver, "work")
			if test.official {
				if err != nil || instance.Executable() != "codex" || instance.ID() != "work" {
					t.Fatalf("official declaration lookup: %v", err)
				}
				instance.env["LANG"] = "edited-copy"
				fresh, err := snapshot.OfficialInstance(CodexDriver, "work")
				if locale, ok := fresh.Locale("LANG"); err != nil || !ok || locale != "{env:LANG}" {
					t.Fatalf("the declaration shares its environment with the snapshot: %v", err)
				}
				if resolved, err := snapshot.Resolve("work/chat"); resolved != nil || !errors.Is(err, ConfigError) {
					t.Fatalf("official declaration reached Native resolution: %v", err)
				}
			} else if !errors.Is(err, ConfigError) || !strings.Contains(err.Error(), `provider["work"].driver`) {
				t.Fatalf("undeclared official instance lookup: %v", err)
			}
			if _, err := snapshot.OfficialInstance(ClaudeDriver, "work"); !errors.Is(err, ConfigError) {
				t.Fatalf("lookup accepted a different driver: %v", err)
			}
		})
	}
}

func TestOfficialMixedConfigurationRequiresHTTPOptions(t *testing.T) {
	const mixed = `{"model":"http/chat","provider":{"http":{"options":{"baseURL":"https://native.example.invalid"}},"work":{"driver":"codex","executable":"codex"},"spare":`
	for _, test := range []struct{ name, declaration string }{
		{"empty", `{}`},
		{"null options", `{"options":null}`},
		{"non-object options", `{"options":[]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			writeOfficialConfig(t, dir, mixed+test.declaration+`}}`)
			_, err := LoadSnapshot(dir)
			if !errors.Is(err, ConfigError) || !strings.Contains(err.Error(), `provider["spare"].options`) {
				t.Fatalf("expected a config_error identifying the unused provider's options, got %v", err)
			}
		})
	}
}

func writeOfficialConfig(t *testing.T, dir, raw string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, Filename), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}
