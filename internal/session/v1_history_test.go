package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

const testV1Stamp = "2026-12-04T12:00:00Z"

func testV1Session(id string) Session {
	return Session{ID: id, Kind: "general", Workspace: "workspace", Mode: Agent, Model: "original/model", CreatedAt: testV1Stamp, UpdatedAt: testV1Stamp}
}

func openTestHistory(t *testing.T, config string) *History {
	t.Helper()
	history, err := OpenHistory(config)
	if err != nil {
		t.Fatal(err)
	}
	return history
}

func memoryTestHistory(t *testing.T, sources map[string]V1Files) *History {
	t.Helper()
	history, err := NewMemoryHistory(sources)
	if err != nil {
		t.Fatal(err)
	}
	return history
}

func seedV1Files(t *testing.T, config, id string, files V1Files) string {
	t.Helper()
	dir := filepath.Join(config, "sessions", sessionKey(id))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTreeTestPath(t, filepath.Join(dir, logName), files.Events)
	writeTreeTestPath(t, filepath.Join(dir, lockName), nil)
	if files.Meta != nil {
		writeTreeTestPath(t, filepath.Join(dir, metaName), files.Meta)
	}
	return dir
}

func requireV1PathAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("path %q should be absent: %v", path, err)
	}
}

func testV1Conversation(t *testing.T, config, id string) (*Store, V1Files, []byte) {
	t.Helper()
	ctx := t.Context()
	store := openTestStore(t, filepath.Join(config, "sessions"))
	if err := store.createFile(ctx, testV1Session(id)); err != nil {
		t.Fatal(err)
	}
	dir := store.sessionDir(id)
	stale := readTestFile(t, filepath.Join(dir, metaName))
	if err := store.Configure(ctx, id, Plan, "changed/model"); err != nil {
		t.Fatal(err)
	}
	token := acquireTestTurn(t, store, id)
	replay := &providerapi.Replay{Provider: "original/provider", Model: "changed/model", Data: json.RawMessage(`[{"window":1}]`)}
	appendTestRecord(t, store, id, token, providerapi.Message{
		Role: providerapi.RoleUser, Content: "原来的标题", Replay: replay,
		ToolCalls: []providerapi.ToolCall{{ID: "first", Name: "read", Arguments: `{"path":"source"}`}},
	}, providerapi.Usage{InputTokens: 7})
	appendTestRecord(t, store, id, token, providerapi.Message{Role: providerapi.RoleAssistant, Content: "original body"}, providerapi.Usage{})
	if err := store.SetSummaryWithLease(ctx, id, token, "original summary", 1, replay); err != nil {
		t.Fatal(err)
	}
	if err := store.Release(ctx, id, token); err != nil {
		t.Fatal(err)
	}
	return store, V1Files{
		Events: readTestFile(t, filepath.Join(dir, logName)),
		Meta:   readTestFile(t, filepath.Join(dir, metaName)),
	}, stale
}

func TestV1HistoryAbsentAndReadOnly(t *testing.T) {
	ctx := t.Context()
	config := filepath.Join(t.TempDir(), "absent", "config")
	history := openTestHistory(t, config)
	for _, h := range []*History{history, memoryTestHistory(t, nil)} {
		if list, err := h.ListV1(ctx, ""); err != nil || len(list) != 0 {
			t.Fatalf("empty list = %+v, %v", list, err)
		}
		if _, _, err := h.ReadV1(ctx, "absent", nil); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("absent history = %v", err)
		}
		if _, err := h.ResolveRoot(ctx, "absent"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("absent resolution = %v", err)
		}
		if _, err := h.ResumeRoot(ctx, "absent"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("absent resume = %v", err)
		}
	}
	requireV1PathAbsent(t, filepath.Dir(config))

	const id = ` ../legacy\路径:会话 `
	store, files, stale := testV1Conversation(t, t.TempDir(), id)
	wantSession := getTestSession(t, store, id)
	wantRecords, err := store.Records(ctx, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	var cached publishedMeta
	if err := json.Unmarshal(files.Meta, &cached); err != nil {
		t.Fatal(err)
	}
	mismatched := cached
	mismatched.Model = "wrong/model"
	mismatched.CRC = mismatched.checksum()
	mismatch, err := json.Marshal(mismatched)
	if err != nil {
		t.Fatal(err)
	}
	cached.Version++
	cached.CRC = cached.checksum()
	wrongVersion, err := json.Marshal(cached)
	if err != nil {
		t.Fatal(err)
	}
	replaceParent := func(raw string) []byte {
		return bytes.Replace(files.Meta, []byte(`"parent_id":"",`), []byte(raw), 1)
	}
	wantAnchor := expectedV1Anchor(wantSession, files.Events, 2)
	tests := []struct {
		name      string
		cache     []byte
		wantError string
		offset    int64
	}{
		{name: "missing"},
		{name: "valid stale", cache: stale},
		{name: "valid current", cache: files.Meta},
		{name: "malformed", cache: []byte("{"), wantError: "read meta.json"},
		{name: "empty", cache: []byte{}, wantError: "read meta.json"},
		{name: "invalid UTF-8 key", cache: replaceParent("\"parent_i\xff\":\"\","), wantError: "invalid UTF-8"},
		{name: "case variant key", cache: replaceParent(`"Parent_ID":"",`), wantError: `unknown field "Parent_ID"`},
		{name: "unknown key", cache: replaceParent(`"parent_id":"","extra":false,`), wantError: `unknown field "extra"`},
		{name: "duplicate key", cache: replaceParent(`"parent_id":"","parent_id":"",`), wantError: `duplicate field "parent_id"`},
		{name: "escaped duplicate key", cache: replaceParent(`"parent_id":"","parent_\u0069d":"",`), wantError: `duplicate field "parent_id"`},
		{name: "missing key", cache: replaceParent(""), wantError: `missing field "parent_id"`},
		{name: "null value", cache: replaceParent(`"parent_id":null,`), wantError: "expected non-null field"},
		{name: "trailing bytes", cache: bytes.Join([][]byte{files.Meta, []byte("{}")}, nil), wantError: "invalid JSON"},
		{name: "version", cache: wrongVersion, wantError: "meta.json format version"},
		{name: "checksum", cache: bytes.Replace(files.Meta, []byte("changed/model"), []byte("altered/model"), 1), wantError: "CRC32C"},
		{name: "valid CRC but mismatched", cache: mismatch, wantError: "does not match the log", offset: int64(len(files.Events))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			config := t.TempDir()
			source := V1Files{Events: files.Events, Meta: tc.cache}
			dir := seedV1Files(t, config, id, source)
			before := readTreeTestFiles(t, dir)
			for _, h := range []*History{openTestHistory(t, config), memoryTestHistory(t, map[string]V1Files{id: source})} {
				item, records, err := h.ReadV1(ctx, id, nil)
				if err != nil || !reflect.DeepEqual(item, wantSession) || !reflect.DeepEqual(records, wantRecords) {
					t.Fatalf("v1 read = %+v, %+v, %v", item, records, err)
				}
				if list, err := h.ListV1(ctx, wantSession.Workspace); err != nil || !reflect.DeepEqual(list, []Session{wantSession}) {
					t.Fatalf("v1 list = %+v, %v", list, err)
				}
				if _, _, err := h.ReadV1(ctx, strings.TrimSpace(id), nil); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("trimmed ID matched: %v", err)
				}
				resolved, err := h.ResolveRoot(ctx, id)
				requireV1PathAbsent(t, filepath.Join(config, "platform"))
				if tc.wantError != "" {
					assertDamage(t, err, id, tc.offset, tc.wantError)
					_, err := h.ResumeRoot(ctx, id)
					assertDamage(t, err, id, tc.offset, tc.wantError)
					if _, err := h.Trees().OpenReplay(ctx, wantTreeForV1(id), 0); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("invalid cache left a branch: %v", err)
					}
					requireV1PathAbsent(t, filepath.Join(config, "platform"))
					continue
				}
				if err != nil || resolved.Kind != LegacyV1 || resolved.TreeID != "" {
					t.Fatalf("legacy anchor = %+v, %v, detail %+v", resolved, err, resolved.Anchor)
				}
				assertV1Anchor(t, resolved.Anchor, wantAnchor)
				if _, _, err := h.ReadV1(ctx, id, resolved.Anchor); err != nil {
					t.Fatal(err)
				}
				// The memory branch goes first so the disk may still be checked for absent v2 paths.
				if h.sources != nil {
					result := resumeTestV1(t, h, id)
					assertV1Anchor(t, result.Anchor, wantAnchor)
				}
			}
			if tc.wantError == "" {
				h := openTestHistory(t, config)
				result := resumeTestV1(t, h, id)
				assertV1Anchor(t, result.Anchor, wantAnchor)
			}
			assertTreeFilesUnchanged(t, dir, before)
		})
	}

	t.Run("missing turn lock", func(t *testing.T) {
		config := t.TempDir()
		dir := seedV1Files(t, config, id, files)
		if err := os.Remove(filepath.Join(dir, lockName)); err != nil {
			t.Fatal(err)
		}
		before := readTreeTestFiles(t, dir)
		h := openTestHistory(t, config)
		if _, _, err := h.ReadV1(ctx, id, nil); err != nil {
			t.Fatal(err)
		}
		for _, operation := range []func() (RootResolution, error){
			func() (RootResolution, error) { return h.ResolveRoot(ctx, id) },
			func() (RootResolution, error) { return h.ResumeRoot(ctx, id) },
		} {
			if _, err := operation(); err == nil || !strings.Contains(err.Error(), lockName) {
				t.Fatalf("missing turn lock = %v", err)
			}
		}
		requireV1PathAbsent(t, filepath.Join(config, "platform"))
		assertTreeFilesUnchanged(t, dir, before)
	})
}

func TestV1HistoryDetectsDamageBeforePublication(t *testing.T) {
	ctx := t.Context()
	const id = "damaged:v1"
	_, good, _ := testV1Conversation(t, t.TempDir(), id)
	lines := bytes.SplitAfter(good.Events, []byte{'\n'})
	create := lines[0]
	var userOffset int64
	for _, line := range lines[:2] {
		userOffset += int64(len(line))
	}
	config := &configuration{Mode: Plan, UpdatedAt: testV1Stamp}
	mixed, err := json.Marshal(logEvent{Configure: config, Summary: &logSummary{}})
	if err != nil {
		t.Fatal(err)
	}
	msg := testEventLine(t, logEvent{Message: &logMessage{ID: 1, CreatedAt: testV1Stamp}})
	joined := func(line []byte) []byte { return bytes.Join([][]byte{create, line}, nil) }
	coveredDamage := bytes.Replace(good.Events, []byte("source"), []byte("broken"), 1)
	tests := []struct {
		name, reason string
		offset       int64
		events, meta []byte
	}{
		{"covered CRC", "CRC32C", userOffset, coveredDamage, good.Meta},
		{"version", "format version 2", int64(len(create)), joined(bytes.Replace(msg, []byte(`"v":1`), []byte(`"v":2`), 1)), nil},
		{"mixed", "expected exactly one", int64(len(create)), joined(treeTestEnvelope(1, "event", string(mixed))), nil},
		{"jump", "message_id 2, want 1", int64(len(create)), joined(testEventLine(t, logEvent{Message: &logMessage{ID: 2, CreatedAt: testV1Stamp}})), nil},
		{"summary", "summary_through 1", int64(len(create)), joined(testEventLine(t, logEvent{Summary: &logSummary{Through: 1}})), nil},
		{"wrong ID", "unexpected create event or session ID", 0, testEventLine(t, newCreateEvent(testV1Session("other"))), nil},
		{"no create", "first event must create", 0, testEventLine(t, logEvent{Configure: config}), nil},
		{"empty", "missing create event", 0, nil, nil},
		{"tail", "unterminated event", int64(len(create)), joined(msg[:len(msg)-1]), nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			config := t.TempDir()
			files := V1Files{Events: tc.events, Meta: tc.meta}
			dir := seedV1Files(t, config, id, files)
			before := readTreeTestFiles(t, dir)
			for _, h := range []*History{openTestHistory(t, config), memoryTestHistory(t, map[string]V1Files{id: files})} {
				if tc.name == "tail" {
					if _, records, err := h.ReadV1(ctx, id, nil); err != nil || len(records) != 0 {
						t.Fatalf("browse complete lines = %+v, %v", records, err)
					}
				}
				_, err := h.ResolveRoot(ctx, id)
				assertDamage(t, err, id, tc.offset, tc.reason)
				_, err = h.ResumeRoot(ctx, id)
				assertDamage(t, err, id, tc.offset, tc.reason)
			}
			assertTreeFilesUnchanged(t, dir, before)
			requireV1PathAbsent(t, filepath.Join(config, "platform"))
		})
	}
}

func TestV1HistoryListsRootsInUpdateOrder(t *testing.T) {
	sources := make(map[string]V1Files)
	for i := range 205 {
		id := fmt.Sprintf("root-%03d", i)
		sources[id] = V1Files{Events: testEventLine(t, newCreateEvent(testV1Session(id)))}
	}
	newer := testV1Session("newer")
	sources[newer.ID] = V1Files{Events: append(testEventLine(t, newCreateEvent(newer)), testEventLine(t, logEvent{
		Configure: &configuration{Mode: Plan, UpdatedAt: "2026-12-04T12:00:00.1Z"},
	})...)}
	elsewhere := testV1Session("other-workspace")
	elsewhere.Workspace = "elsewhere"
	sources[elsewhere.ID] = V1Files{Events: testEventLine(t, newCreateEvent(elsewhere))}
	child := testV1Session("child")
	child.ParentID = newer.ID
	sources[child.ID] = V1Files{Events: testEventLine(t, newCreateEvent(child))}
	h := memoryTestHistory(t, sources)
	items, err := h.ListV1(t.Context(), newer.Workspace)
	if err != nil || len(items) != 200 || items[0].ID != newer.ID {
		t.Fatalf("workspace list length = %d, %v", len(items), err)
	}
	for i, item := range items[1:] {
		if want := fmt.Sprintf("root-%03d", i); item.ID != want {
			t.Fatalf("item %d = %q, want %q", i+1, item.ID, want)
		}
	}
	if other, err := h.ListV1(t.Context(), "elsewhere"); err != nil || !reflect.DeepEqual(other, []Session{elsewhere}) {
		t.Fatalf("other workspace = %+v, %v", other, err)
	}
}

func TestV1HistoryMemoryOwnsSourcesAndResults(t *testing.T) {
	ctx := t.Context()
	const id = "memory/历史"
	config := t.TempDir()
	store, source, _ := testV1Conversation(t, config, id)
	wantSession := getTestSession(t, store, id)
	wantRecords, err := store.Records(ctx, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	disk := openTestHistory(t, config)
	legacy, err := disk.ResolveRoot(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	wantAnchor := expectedV1Anchor(wantSession, source.Events, 2)
	assertV1Anchor(t, legacy.Anchor, wantAnchor)
	isolated := t.TempDir()
	blockingFile := filepath.Join(isolated, "file")
	writeTreeTestPath(t, blockingFile, []byte("blocks the config directory"))
	before := readTreeTestFiles(t, isolated)
	t.Chdir(isolated)
	t.Setenv("STARSCODE_HOME", filepath.Join(blockingFile, "config"))
	sources := map[string]V1Files{id: source}
	h := memoryTestHistory(t, sources)
	clear(source.Events)
	clear(source.Meta)
	delete(sources, id)
	item, records, err := h.ReadV1(ctx, id, nil)
	if err != nil || !reflect.DeepEqual(item, wantSession) || !reflect.DeepEqual(records, wantRecords) {
		t.Fatalf("memory history changed with inputs: %+v, %+v, %v", item, records, err)
	}
	item.SummaryReplay.Data[0] = '!'
	records[0].Message.ToolCalls[0].Name = "changed"
	records[0].Message.Replay.Data[0] = '!'
	listed, err := h.ListV1(ctx, "")
	if err != nil || !reflect.DeepEqual(listed, []Session{wantSession}) {
		t.Fatalf("memory list aliases a prior read: %+v, %v", listed, err)
	}
	listed[0].SummaryReplay.Data[0] = '!'
	branch := resumeTestV1(t, h, id)
	if branch.TreeID != wantTreeForV1(id) {
		t.Fatalf("memory tree ID = %q", branch.TreeID)
	}
	assertV1Anchor(t, branch.Anchor, wantAnchor)
	branch.Anchor.Title = "changed"
	resolved, err := h.ResolveRoot(ctx, id)
	if err != nil || resolved.Kind != BranchedV2 || resolved.TreeID != branch.TreeID {
		t.Fatalf("memory branch aliases a result: %+v, %v", resolved.Anchor, err)
	}
	assertV1Anchor(t, resolved.Anchor, wantAnchor)
	item, records, err = h.ReadV1(ctx, id, resolved.Anchor)
	if err != nil || !reflect.DeepEqual(item, wantSession) || !reflect.DeepEqual(records, wantRecords) {
		t.Fatalf("memory values alias a prior result: %+v, %+v, %v", item, records, err)
	}
	assertTreeFilesUnchanged(t, isolated, before)
}

func wantTreeForV1(id string) string {
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%x", sum[:16])
}
