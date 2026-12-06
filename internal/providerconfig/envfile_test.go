package providerconfig

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadEnvFileDoesNotModifyHost(t *testing.T) {
	t.Setenv("AZE_TEST_EXISTING", "keep-me")
	t.Setenv("AZE_TEST_NEW", "")
	t.Setenv("AZE_TEST_QUOTED", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "env")
	content := `
# comment
export AZE_TEST_NEW=hello
AZE_TEST_EXISTING=should-not-win
AZE_TEST_QUOTED="quoted value"
AZE_TEST_EMPTY=
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	values, err := LoadEnvFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if values["AZE_TEST_NEW"] != "hello" || values["AZE_TEST_QUOTED"] != "quoted value" || values["AZE_TEST_EXISTING"] != "should-not-win" {
		t.Fatalf("unexpected parsed values: %v", values)
	}
	if os.Getenv("AZE_TEST_EXISTING") != "keep-me" || os.Getenv("AZE_TEST_NEW") != "" || os.Getenv("AZE_TEST_QUOTED") != "" {
		t.Fatal("parsing env changed the host environment")
	}
}

func TestLoadEnvFileMissingOK(t *testing.T) {
	if values, err := LoadEnvFile(filepath.Join(t.TempDir(), "nope")); err != nil || len(values) != 0 {
		t.Fatalf("missing env file = %v, %v", values, err)
	}
}

func TestEnsureEnvFileIdempotent(t *testing.T) {
	dir := t.TempDir()
	created, path, err := EnsureEnvFile(dir)
	if err != nil || !created {
		t.Fatalf("created=%v path=%s err=%v", created, path, err)
	}
	if err := os.WriteFile(path, []byte("AZE_MARK=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	created2, _, err := EnsureEnvFile(dir)
	if err != nil || created2 {
		t.Fatalf("second ensure created=%v err=%v", created2, err)
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != "AZE_MARK=1\n" {
		t.Fatalf("template overwrote user env: %q", raw)
	}
}
