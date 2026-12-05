package modelcatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestRefreshWritesCacheAndSwaps(t *testing.T) {
	body := `{
  "lab/demo-model": {"id":"lab/demo-model","limit":{"context":12345,"output":678}}
}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "" {
			t.Error("missing user-agent")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)

	orig := SourceURL
	SourceURL = server.URL
	t.Cleanup(func() { SourceURL = orig })

	root := t.TempDir()
	t.Cleanup(func() { loaded.Store(nil) })
	if err := Refresh(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	lim := Lookup("demo-model")
	if lim.Context != 12345 || lim.Output != 678 {
		t.Fatalf("after refresh %+v", lim)
	}
	cached, err := os.ReadFile(filepath.Join(root, CacheDirName, CacheFilename))
	if err != nil {
		t.Fatal(err)
	}
	if len(cached) == 0 {
		t.Fatal("empty cache")
	}
}

func TestInitPrefersLegacyFullCache(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, CacheDirName)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(embeddedModels, &doc); err != nil {
		t.Fatal(err)
	}
	doc["lab/cached-only"] = json.RawMessage(`{
		"id":"lab/cached-only", "name":"Cached Only", "description":"Legacy model metadata",
		"modalities":{"input":["text"],"output":["text"]},
		"limit":{"context":4242,"input":4000,"output":99}
	}`)
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, CacheFilename), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded.Store(nil)
	Init(root)
	t.Cleanup(func() { loaded.Store(nil) })
	lim := Lookup("cached-only")
	if lim.Context != 4242 || lim.Output != 99 {
		t.Fatalf("cache lookup = %+v", lim)
	}
}

func TestInitIgnoresSmallerCache(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, CacheDirName)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"lab/tiny":{"id":"lab/tiny","limit":{"context":7,"output":7}}}`)
	if err := os.WriteFile(filepath.Join(dir, CacheFilename), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded.Store(nil)
	Init(root)
	t.Cleanup(func() { loaded.Store(nil) })
	if Lookup("tiny").Context == 7 {
		t.Fatal("smaller cache must not override embed")
	}
	if Lookup("deepseek-v4-flash") != (Limits{Context: 1_000_000, Output: 384_000}) {
		t.Fatal("embed should remain after smaller cache")
	}
}

func TestCatalogPreservesLiteralConfigDirectory(t *testing.T) {
	const model = "lab/config-directory-fixture"
	fullCatalog := func(t *testing.T, limits Limits) []byte {
		t.Helper()
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(embeddedModels, &doc); err != nil {
			t.Fatal(err)
		}
		doc[model] = json.RawMessage(fmt.Sprintf(`{"id":%q,"limit":{"context":%d,"output":%d}}`, model, limits.Context, limits.Output))
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	plainLimits, literalLimits := Limits{Context: 12000, Output: 1200}, Limits{Context: 24000, Output: 2400}
	for _, sibling := range []string{"with_plain_sibling", "literal_only"} {
		t.Run(sibling, func(t *testing.T) {
			loaded.Store(nil)
			t.Cleanup(func() { loaded.Store(nil) })
			plain := filepath.Join(t.TempDir(), "cfg")
			literal := plain + " "
			if runtime.GOOS == "windows" {
				literal = `\\?\` + literal
			}
			if err := os.Mkdir(literal, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.RemoveAll(literal); err != nil {
					t.Error(err)
				}
			})
			writeFixture := func(dir string, limits Limits) {
				t.Helper()
				cache := filepath.Join(dir, CacheDirName)
				if err := os.MkdirAll(cache, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(cache, CacheFilename), fullCatalog(t, limits), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if sibling == "with_plain_sibling" {
				writeFixture(plain, plainLimits)
				Init(literal)
				if loaded.Load() != nil {
					t.Fatal("Init loaded the plain sibling with no literal cache present")
				}
			}
			writeFixture(literal, literalLimits)
			Init(literal)
			if got := Lookup(model); got != literalLimits {
				t.Fatalf("literal cache limits = %+v, want %+v", got, literalLimits)
			}
			if sibling == "literal_only" {
				refreshed := fullCatalog(t, Limits{Context: 36000, Output: 3600})
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write(refreshed)
				}))
				t.Cleanup(server.Close)
				origin := SourceURL
				SourceURL = server.URL
				t.Cleanup(func() { SourceURL = origin })
				if err := Refresh(t.Context(), literal); err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(filepath.Join(literal, CacheDirName, CacheFilename))
				if err != nil || !bytes.Equal(got, refreshed) {
					t.Fatalf("Refresh did not replace the literal cache: %v", err)
				}
				if _, err := os.Stat(plain); !os.IsNotExist(err) {
					t.Fatalf("Refresh created or accessed the plain sibling: %v", err)
				}
			}
		})
	}
	if err := writeCache("\u3000", []byte(`{}`)); err == nil {
		t.Fatal("writeCache accepted Unicode whitespace config directory")
	}
	loaded.Store(nil)
	t.Cleanup(func() { loaded.Store(nil) })
	Init("\u3000")
	if loaded.Load() != nil {
		t.Fatal("Init accepted Unicode whitespace config directory")
	}
}

func TestEmbedCountIsCached(t *testing.T) {
	if got := embedCount(); got != 361 {
		t.Fatalf("embedded count = %d, want 361", got)
	}
	original := embeddedModels
	t.Cleanup(func() { embeddedModels = original })
	embeddedModels = []byte(`{"lab/tiny":{"id":"lab/tiny","limit":{"context":7,"output":7}}}`)
	if got := embedCount(); got != 361 {
		t.Fatalf("embedded count was recalculated: got %d, want 361", got)
	}
}
