package agentenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCodexManagedCredentialPolicyTOML(t *testing.T) {
	for _, test := range []struct {
		name, policy string
		reject       bool
	}{
		{"absent", "", false},
		{"file", "cli_auth_credentials_store = \"file\"\nmcp_oauth_credentials_store = 'file' # mandatory\n", false},
		{"unrelated lists and tables", "allowed_sandbox_modes = [\n 'read-only',\n 'workspace-write',\n]\n[network]\nenabled = false", false},
		{"literal names in comments and a multiline string", "# cli_auth_credentials_store = 'keyring'\nunrelated = '''\ncli_auth_credentials_store = 'keyring'\n'''\ncli_auth_credentials_store = 'file'", false},
		{"ordinary policy table", "[other]\nmcp_oauth_credentials_store = 'keyring'", false},
		{"table comments and quoted segments", "[\"network#settings\".allowed] # comment\r\nports = [443, 0x1F90,]\r\n", false},
		{"valid nested values", "x = [{a.b = 1_000, expires = 2026-12-07 00:00:00Z}, false]\ncli_auth_credentials_store = \"fi\\u006ce\"", false},
		{"array table fields can repeat across elements", "[[entries]]\nname = 'one'\n[[entries]]\nname = 'two'", false},
		{"toml 1.1 inline trailing comma and hex escape", "features = {\n  multi_agent_v2 = false,\n}\ncli_auth_credentials_store = \"\\x66ile\"\nnote = \"\\e\\x21\"", false},
		{"toml 1.1 hex escape keyring conflict", "cli_auth_credentials_store = \"\\x6beyring\"", true},
		{"keyring", "cli_auth_credentials_store = 'keyring'", true},
		{"automatic MCP", "mcp_oauth_credentials_store = 'auto'", true},
		{"quoted key", "'mcp_oauth_credentials_store' = 'keyring'", true},
		{"escaped key", "\"cli_auth_credentials_\\u0073tore\" = 'keyring'", true},
		{"wrong type", "mcp_oauth_credentials_store = true", true},
		{"invalid multiline", "other = [\ncli_auth_credentials_store = 'keyring'", true},
		{"conflicting table", "[cli_auth_credentials_store]\n mode = 'keyring'", true},
		{"dotted setting", "cli_auth_credentials_store.mode = 'keyring'", true},
		{"duplicate", "cli_auth_credentials_store = 'file'\ncli_auth_credentials_store = 'file'", true},
		{"invalid TOML", "[unterminated", true},
		{"table suffix", "[network] trailing-text", true},
		{"array table suffix", "[[network]] trailing-text", true},
		{"mismatched table", "[[network]", true},
		{"unescaped key", "[network bad]\nvalue = true", true},
		{"unclosed quoted key", "\"network = true", true},
		{"bad dotted key", "network..enable = true", true},
		{"empty value", "allowed_sandbox_modes =", true},
		{"comment only value", "allowed_sandbox_modes = # no value\n[network]", true},
		{"unclosed string", "value = \"before", true},
		{"unclosed inline table", "value = {enabled = true", true},
		{"empty inline assignment", "value = {enabled = }", true},
		{"missing array separator", "value = [1 2]", true},
		{"invalid scalar", "value = tru", true},
		{"invalid escape", "value = \"bad\\q\"", true},
		{"duplicate table", "[network]\nenable = true\n[network]", true},
		{"duplicate nested key", "[network]\nenable = true\n'enable' = false", true},
		{"inline table redefinition", "network = {enabled = true}\n[network.extra]\nrequire = false", true},
		{"invalid UTF-8", "# \xff", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := verifyPolicy([]byte(test.policy)); (err != nil) != test.reject {
				t.Fatalf("policy result = %v, reject = %t", err, test.reject)
			}
		})
	}
}

func TestCodexManagedCredentialPolicyFileAvailability(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "requirements.toml")
	if _, err := readPolicyFile(policyFile{path: path}); err != nil {
		t.Fatalf("optional policy: %v", err)
	}
	if _, err := readPolicyFile(policyFile{path: path, required: true}); err == nil {
		t.Fatal("explicit policy path was unavailable and accepted")
	}
	if _, err := readPolicyFile(policyFile{path: dir}); err == nil {
		t.Fatal("unreadable policy accepted")
	}
	if err := os.WriteFile(path, []byte("cli_auth_credentials_store = 'keyring'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := readPolicyFile(policyFile{path: path, required: true})
	if err != nil || verifyPolicy(data) == nil {
		t.Fatalf("file-backed conflict missed: %v", err)
	}
}
