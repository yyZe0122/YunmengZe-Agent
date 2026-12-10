package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestOpenPersistentRequiresSessionDirBeforePreparingConfig(t *testing.T) {
	config := filepath.Join(t.TempDir(), "uninitialized")
	engine, err := Open(t.Context(), config, t.TempDir(), OpenOptions{})
	if engine != nil || err == nil || err.Error() != "persistent engine requires SessionDir" {
		t.Fatalf("Open without SessionDir = %v, %v", engine, err)
	}
	if _, err := os.Stat(config); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open prepared configuration without SessionDir: %v", err)
	}
}

func TestOpenWithCoreSnapshotAndPrivateSessions(t *testing.T) {
	snapshotDir := t.TempDir()
	const config = `{"model":"test/model","provider":{"test":{"protocol":"openai-chat",
		"options":{"baseURL":"http://127.0.0.1"},"models":{"model":{}}}}}`
	if err := os.WriteFile(filepath.Join(snapshotDir, providerconfig.Filename), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := providerconfig.LoadSnapshot(snapshotDir)
	if err != nil {
		t.Fatal(err)
	}
	configDir := t.TempDir()
	private := filepath.Join(configDir, "platform", "v2", "native-sessions")
	legacy := filepath.Join(configDir, "sessions")
	if err := os.Mkdir(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	engine, err := Open(t.Context(), configDir, t.TempDir(), OpenOptions{Snapshot: snapshot, SessionDir: private})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	root, err := engine.NewSession(t.Context(), session.Agent, "")
	if err != nil || root.Model != snapshot.Main {
		t.Fatalf("private root = %+v, %v", root, err)
	}
	disk, err := session.Open(private)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	if item, err := disk.Get(t.Context(), root.ID); err != nil || item.ID != root.ID {
		t.Fatalf("private Store = %+v, %v", item, err)
	}
	entries, err := os.ReadDir(configDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !slices.Equal(names, []string{"platform", "sessions"}) {
		t.Fatalf("unexpected config entries: %v", names)
	}
	if entries, err := os.ReadDir(legacy); err != nil || len(entries) != 0 {
		t.Fatalf("legacy Store was touched: %v, %v", entries, err)
	}
}

func TestCloseByTightensExistingCleanupAndSharesTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine := makeTestEngine(t, testBinding(providerapi.CompletionResponse{}), t.TempDir(), session.NewMemory())
		defer engine.store.Close()
		item, err := engine.NewSession(t.Context(), session.Agent, "")
		if err != nil {
			t.Fatal(err)
		}
		caller, cancel := context.WithCancel(t.Context())
		defer cancel()
		run, finish, err := engine.beginRun(caller)
		if err != nil {
			t.Fatal(err)
		}
		defer finish()
		cancel()
		<-run.Done()
		old := proctree.TeardownDeadline(run)
		deadline := time.Now().Add(time.Millisecond)
		if !old.After(deadline) {
			t.Fatalf("initial cleanup deadline = %v", old)
		}
		results := make(chan error, 2)
		go func() { results <- engine.CloseBy(deadline) }()
		synctest.Wait()
		go func() { results <- engine.Close() }()
		synctest.Wait()
		if got := proctree.TeardownDeadline(run); got != deadline {
			t.Fatalf("cleanup deadline = %v, want %v", got, deadline)
		}
		first, second := <-results, <-results
		if !errors.Is(first, context.DeadlineExceeded) || first != second || engine.CloseBy(time.Now()) != first {
			t.Fatalf("first and shared close results = %v, %v", first, second)
		}
		if time.Now() != deadline {
			t.Fatalf("CloseBy returned at %v, want %v", time.Now(), deadline)
		}
		if _, err := engine.store.Get(t.Context(), item.ID); err != nil {
			t.Fatalf("CloseBy released a Store with a writer active: %v", err)
		}
	})
}
