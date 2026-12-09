package providerconfig

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

func TestSnapshotProviderInstances(t *testing.T) {
	dir := t.TempDir()
	program, err := json.Marshal(filepath.Join(dir, "uninstalled.exe"))
	if err != nil {
		t.Fatal(err)
	}
	writeOfficialConfig(t, dir, fmt.Sprintf(`{
		"model":"router/vendor/model",
		"provider":{
			"worker":{"driver":"codex","executable":%[1]s},
			"router":{"type":"claude","options":{"baseURL":"https://example.invalid","apiKey":"test-only"}},
			"desk":{"driver":"claude","executable":%[1]s,"env":{"LANG":"C"}},
			"bridge":{"driver":"acp","executable":%[1]s,"acp_profile":"kimi-code"}
		}
	}`, program))
	snapshot, err := LoadSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []ProviderInstance{
		{ID: "bridge", Driver: ACPDriver},
		{ID: "desk", Driver: ClaudeDriver},
		{ID: "router", Driver: driver.NativeID},
		{ID: "worker", Driver: CodexDriver},
	}
	got := snapshot.ProviderInstances()
	if !slices.Equal(got, want) {
		t.Fatalf("instances = %+v, want %+v", got, want)
	}
	got[0] = ProviderInstance{ID: "router", Driver: ClaudeDriver}
	if again := snapshot.ProviderInstances(); !slices.Equal(again, want) {
		t.Fatalf("editing the projection altered the snapshot: %+v", again)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != Filename {
		t.Fatalf("loading and listing changed config directory: %v (%v)", entries, err)
	}
}
