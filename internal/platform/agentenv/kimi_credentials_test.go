package agentenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareKimiCodeRejectsAnyInstanceMCPEntry(t *testing.T) {
	for _, kind := range []string{"file", "directory", "file symlink", "dangling symlink", "directory redirect"} {
		t.Run(kind, func(t *testing.T) {
			f, program := newKimiFixture(t)
			a, _ := kimiInstances(t, f, program)
			launch, err := Prepare(a, f.config, f.workspace, false)
			if err != nil {
				t.Fatal(err)
			}
			entry := filepath.Join(launch.AuthDir, "mcp.json")
			target := filepath.Join(f.base, "mcp-target")
			marker := entry
			switch kind {
			case "directory":
				mkdirFixture(t, entry)
				marker = filepath.Join(entry, "marker")
			case "file symlink", "dangling symlink":
				marker = target
				linkTestFile(t, target, entry)
			case "directory redirect":
				mkdirFixture(t, target)
				linkTestDirectory(t, target, entry)
				marker = filepath.Join(target, "marker")
			}
			var security string
			if kind != "dangling symlink" {
				writeFixture(t, marker, "mcp-sentinel")
				security = entrySecurity(t, marker)
			}
			before, err := os.Lstat(entry)
			if err != nil {
				t.Fatal(err)
			}
			requireRejectedLaunch(t, a, f.config, f.workspace, false, "external entry mcp.json is present")
			after, err := os.Lstat(entry)
			if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() {
				t.Fatalf("preparation changed the rejected entry: %v", err)
			}
			if kind == "dangling symlink" {
				requireAbsent(t, target)
			} else {
				checkUnchangedKimiCredential(t, marker, "mcp-sentinel", security)
			}
		})
	}
}

func TestPrepareKimiCodeRejectsAuthenticationParentLink(t *testing.T) {
	f, program := newKimiFixture(t)
	a, b := kimiInstances(t, f, program)
	launch, err := Prepare(b, f.config, f.workspace, false)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(launch.AuthDir, "credentials", "kimi-code.json")
	writeFixture(t, marker, "sibling-login")
	security := entrySecurity(t, marker)
	other := filepath.Join(f.base, "redirected-config")
	mkdirFixture(t, other)
	linkTestDirectory(t, filepath.Join(f.config, "platform"), filepath.Join(other, "platform"))
	requireRejectedLaunch(t, a, other, f.workspace, false, "authentication directory platform")
	requireAbsent(t, f.auth("acp", a.ID()))
	checkUnchangedKimiCredential(t, marker, "sibling-login", security)
}

func TestPrepareKimiCodeRejectsInvalidCredentialFiles(t *testing.T) {
	for _, test := range []struct{ relative, detail string }{
		{"credentials/kimi-code.json", "credentials"},
		{"credentials/other-provider.json", "credentials"},
		{"device_id", "device_id"},
		{"AGENTS.md", "AGENTS.md"},
	} {
		for _, variant := range []string{"symlink", "dangling symlink", "hardlink", "wide access", "foreign owner", "directory redirect"} {
			t.Run(test.relative+"/"+variant, func(t *testing.T) {
				f, program := newKimiFixture(t)
				a, b := kimiInstances(t, f, program)
				alpha, err := Prepare(a, f.config, f.workspace, false)
				if err != nil {
					t.Fatal(err)
				}
				beta, err := Prepare(b, f.config, f.workspace, false)
				if err != nil {
					t.Fatal(err)
				}
				marker := filepath.Join(beta.AuthDir, "credentials", "kimi-code.json")
				writeFixture(t, marker, "sibling-login")
				security := entrySecurity(t, marker)
				entry := filepath.Join(alpha.AuthDir, filepath.FromSlash(test.relative))
				var entryBefore string
				switch variant {
				case "symlink":
					linkTestFile(t, marker, entry)
				case "dangling symlink":
					linkTestFile(t, filepath.Join(f.base, "missing-token"), entry)
				case "hardlink":
					if err := os.Link(marker, entry); err != nil {
						t.Fatal(err)
					}
				case "wide access":
					writeFixture(t, entry, "invalid-entry")
					openCredentialPermissions(t, entry)
					entryBefore = entrySecurity(t, entry)
				case "foreign owner":
					writeFixture(t, entry, "invalid-entry")
					setForeignCredentialOwner(t, entry)
					entryBefore = entrySecurity(t, entry)
				case "directory redirect":
					linkTestDirectory(t, filepath.Dir(marker), entry)
				}
				before, err := os.Lstat(entry)
				if err != nil {
					t.Fatal(err)
				}
				requireRejectedLaunch(t, a, f.config, f.workspace, false, "authentication entry: "+test.detail)
				after, err := os.Lstat(entry)
				if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() {
					t.Fatalf("preparation changed the rejected entry: %v", err)
				}
				if entryBefore != "" {
					checkUnchangedKimiCredential(t, entry, "invalid-entry", entryBefore)
				}
				checkUnchangedKimiCredential(t, marker, "sibling-login", security)
			})
		}
	}
}

func TestPrepareKimiCodeRejectsAdditionalAuthEntryRedirects(t *testing.T) {
	for _, test := range []struct{ name, relative, detail string }{
		{"provider config", "config.toml", "config.toml"},
		{"credentials root", "credentials", "credentials"},
		{"MCP credentials root", "credentials/mcp", "credentials/mcp"},
		{"MCP credential", "credentials/mcp/server.json", "credentials/mcp"},
		{"OAuth root", "oauth", "oauth"},
		{"OAuth target", "oauth/kimi-code", "oauth"},
		{"OAuth lock", "oauth/kimi-code.lock", "oauth"},
		{"session root", "sessions", "sessions"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, program := newKimiFixture(t)
			a, b := kimiInstances(t, f, program)
			beta, err := Prepare(b, f.config, f.workspace, false)
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(beta.AuthDir, "credentials", "kimi-code.json")
			writeFixture(t, marker, "sibling-login")
			security := entrySecurity(t, marker)
			alpha := f.auth("acp", a.ID())
			entry := filepath.Join(alpha, filepath.FromSlash(test.relative))
			policy, err := currentUserDirectories()
			if err != nil {
				t.Fatal(err)
			}
			if err := policy.createPrivateDirectory(alpha); err != nil {
				t.Fatal(err)
			}
			for _, rel := range []string{"credentials", "credentials/mcp", "oauth"} {
				parent := filepath.Join(alpha, filepath.FromSlash(rel))
				if parent != entry && contains(parent, entry) {
					if err := policy.createPrivateDirectory(parent); err != nil {
						t.Fatal(err)
					}
				}
			}
			linkTestDirectory(t, filepath.Dir(marker), entry)
			requireRejectedLaunch(t, a, f.config, f.workspace, false, "authentication entry: "+test.detail)
			requireAbsent(t, filepath.Join(alpha, "tmp"))
			checkUnchangedKimiCredential(t, marker, "sibling-login", security)
		})
	}
}

func checkUnchangedKimiCredential(t *testing.T, path, want, security string) {
	t.Helper()
	if raw, err := os.ReadFile(path); err != nil || string(raw) != want || entrySecurity(t, path) != security {
		t.Fatalf("credential fixture did not retain contents and permissions: %v", err)
	}
}
