package agentenv

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func TestCodexWindowsManagedPolicySelection(t *testing.T) {
	dir := t.TempDir()
	custom := filepath.Join(dir, "policy.toml")
	defaultPath := filepath.Join(dir, "OpenAI", "Codex", "requirements.toml")
	for _, test := range []struct {
		name, path  string
		registry    error
		knownFolder error
		body        string
		wantPath    string
		required    bool
		reject      bool
	}{
		{name: "selected and conflicting", path: custom, body: "cli_auth_credentials_store = 'keyring'", wantPath: custom, required: true, reject: true},
		{name: "selected and file-only", path: custom, body: "cli_auth_credentials_store = 'file'", wantPath: custom, required: true},
		{name: "selected and unreadable", path: filepath.Join(dir, "missing.toml"), wantPath: filepath.Join(dir, "missing.toml"), required: true, reject: true},
		{name: "selected and not a file", path: dir, wantPath: dir, required: true, reject: true},
		{name: "selected but invalid", path: "relative.toml", reject: true},
		{name: "unexpected registry type rejected", registry: registry.ErrUnexpectedType, reject: true},
		{name: "unexpected registry error", registry: errors.New("unavailable"), reject: true},
		{name: "default path unavailable", registry: registry.ErrNotExist, knownFolder: errors.New("unavailable"), reject: true},
		{name: "default absent", registry: registry.ErrNotExist, wantPath: defaultPath},
		{name: "default MCP conflict", registry: registry.ErrNotExist, body: "mcp_oauth_credentials_store = 'auto'", wantPath: defaultPath, reject: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			files, err := windowsCodexPolicyFiles(func() (string, error) { return test.path, test.registry }, func() (string, error) {
				if test.registry == nil {
					t.Fatal("explicit policy unexpectedly used ProgramData")
				}
				return dir, test.knownFolder
			})
			if test.wantPath == "" {
				if err == nil {
					t.Fatal("unverifiable policy source accepted")
				}
				return
			}
			if err != nil || len(files) != 1 || files[0].path != test.wantPath || files[0].required != test.required {
				t.Fatalf("policy sources = %+v, %v", files, err)
			}
			if test.body != "" {
				if err := os.MkdirAll(filepath.Dir(test.wantPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(test.wantPath, []byte(test.body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			data, err := readPolicyFile(files[0])
			if err == nil {
				err = verifyPolicy(data)
			}
			if (err != nil) != test.reject {
				t.Fatalf("policy probe = %v, want rejection=%t", err, test.reject)
			}
		})
	}
}

func TestCodexWindowsRequirementsReadMaskAndAccessDeniedFallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "OpenAI", "Codex", "requirements.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("cli_auth_credentials_store = 'keyring'"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := windowsCodexPolicyFiles(func() (string, error) {
		return windowsRequirementsPath(func(root registry.Key, key string, access uint32) (registry.Key, error) {
			if root != registry.LOCAL_MACHINE || key != `SOFTWARE\Policies\OpenAI\Codex` ||
				access != registry.READ|registry.WOW64_64KEY {
				t.Fatalf("registry open = %v, %q, %#x", root, key, access)
			}
			return 0, windows.ERROR_ACCESS_DENIED
		})
	}, func() (string, error) { return dir, nil })
	if err != nil || len(files) != 1 || files[0].path != path || files[0].required {
		t.Fatalf("policy sources = %+v, %v", files, err)
	}
	data, err := readPolicyFile(files[0])
	if err != nil || verifyPolicy(data) == nil {
		t.Fatalf("conflict in ProgramData fallback was not detected: %v", err)
	}
}
