package session

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func testV1Backends(t *testing.T, sources map[string]V1Files, f func(*testing.T, *History)) {
	t.Helper()
	t.Run("disk", func(t *testing.T) {
		config := t.TempDir()
		for id, files := range sources {
			seedV1Files(t, config, id, files)
		}
		f(t, openTestHistory(t, config))
	})
	t.Run("memory", func(t *testing.T) { f(t, memoryTestHistory(t, sources)) })
}

func testV1Create(t *testing.T, id string) V1Files {
	t.Helper()
	return V1Files{Events: testEventLine(t, newCreateEvent(testV1Session(id)))}
}

func resumeTestV1(t *testing.T, h *History, id string) RootResolution {
	t.Helper()
	result, err := h.ResumeRoot(t.Context(), id)
	if err != nil || result.Kind != BranchedV2 || result.Anchor == nil {
		t.Fatalf("resume %q = %+v, %v", id, result, err)
	}
	return result
}

func expectedV1Anchor(item Session, events []byte, lastMessageID int64) V1Anchor {
	return V1Anchor{
		V1SessionID: item.ID, ParentID: item.ParentID, Kind: item.Kind, Workspace: item.Workspace,
		Mode: item.Mode, Model: item.Model, Title: item.Title, CreatedAt: item.CreatedAt,
		UpdatedAt: item.UpdatedAt, LastMessageID: lastMessageID,
		End: int64(len(events)), PrefixSHA256: fmt.Sprintf("%x", sha256.Sum256(events)),
	}
}

func assertV1Anchor(t *testing.T, got *V1Anchor, want V1Anchor) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("v1 anchor = %+v, want %+v", got, want)
	}
}

func assertV1BranchEvent(t *testing.T, h *History, treeID string, expected V1Anchor) TreeEvent {
	t.Helper()
	replay := openTestTreeReplay(t, h.Trees(), treeID, 0)
	page := nextTestTreePage(t, replay, 64)
	if len(page) != 1 || page[0].Seq != 1 || page[0].Type != "v1.branch" {
		t.Fatalf("tree %q first and only event = %+v", treeID, page)
	}
	wantFields := map[string]any{
		"v1_session_id": expected.V1SessionID, "parent_id": expected.ParentID,
		"kind": expected.Kind, "workspace": expected.Workspace, "mode": expected.Mode,
		"model": expected.Model, "title": expected.Title, "created_at": expected.CreatedAt,
		"updated_at": expected.UpdatedAt, "last_message_id": expected.LastMessageID,
		"end": expected.End, "prefix_sha256": expected.PrefixSHA256,
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(page[0].Payload, &fields); err != nil || len(fields) != len(wantFields) {
		t.Fatalf("tree %q first event payload = %s, %v", treeID, page[0].Payload, err)
	}
	for key, want := range wantFields {
		encoded, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(fields[key], encoded) {
			t.Errorf("tree %q field %s = %s, want %s", treeID, key, fields[key], encoded)
		}
	}
	return page[0]
}

func testV1Payload(t *testing.T, anchor V1Anchor) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(anchor)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestV1BridgeRootIdentities(t *testing.T) {
	const raw = ` ../legacy\根:分支 `
	const native = otherTestTreeID
	upper := strings.ToUpper(testTreeID)
	child := testV1Session("child")
	child.ParentID = raw
	sources := map[string]V1Files{
		raw: testV1Create(t, raw), testTreeID: testV1Create(t, testTreeID), upper: testV1Create(t, upper),
		child.ID: {Events: testEventLine(t, newCreateEvent(child))},
	}
	testV1Backends(t, sources, func(t *testing.T, h *History) {
		ctx := t.Context()
		for _, input := range []string{"", "\xff"} {
			if _, err := h.ResolveRoot(ctx, input); !errors.Is(err, ErrInvalidTreeInput) {
				t.Fatalf("invalid ID %q = %v", input, err)
			}
			if _, err := NewMemoryHistory(map[string]V1Files{input: {}}); !errors.Is(err, ErrInvalidTreeInput) {
				t.Fatalf("invalid memory key %q = %v", input, err)
			}
		}
		if got, _, err := h.ReadV1(ctx, child.ID, nil); err != nil || got.ParentID != raw {
			t.Fatalf("child browse = %+v, %v", got, err)
		}
		if _, err := h.ResolveRoot(ctx, child.ID); err == nil || !strings.Contains(err.Error(), "is a child") {
			t.Fatalf("child resolution = %v", err)
		}
		if _, err := h.ResumeRoot(ctx, child.ID); err == nil || !strings.Contains(err.Error(), "is a child") {
			t.Fatalf("child publication = %v", err)
		}
		if _, err := h.Trees().OpenReplay(ctx, wantTreeForV1(child.ID), 0); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("child tree = %v", err)
		}

		for _, tc := range []struct{ id, treeID string }{
			{testTreeID, testTreeID}, {raw, wantTreeForV1(raw)}, {upper, wantTreeForV1(upper)},
		} {
			want := expectedV1Anchor(testV1Session(tc.id), sources[tc.id].Events, 0)
			resolved, err := h.ResolveRoot(ctx, tc.id)
			if err != nil || resolved.Kind != LegacyV1 || resolved.TreeID != "" {
				t.Fatalf("legacy resolution for %q = %+v, %v", tc.id, resolved, err)
			}
			assertV1Anchor(t, resolved.Anchor, want)
			resume := resumeTestV1(t, h, tc.id)
			if resume.TreeID != tc.treeID {
				t.Fatalf("resume for %q = tree %q, anchor %+v", tc.id, resume.TreeID, resume.Anchor)
			}
			assertV1Anchor(t, resume.Anchor, want)
			if alias, err := h.ResolveRoot(ctx, tc.treeID); err != nil || !reflect.DeepEqual(alias, resume) {
				t.Fatalf("physical tree ID %q = %+v, %v", tc.treeID, alias, err)
			}
			if again := resumeTestV1(t, h, tc.treeID); !reflect.DeepEqual(again, resume) {
				t.Fatalf("repeat resume for %q = %+v", tc.treeID, again)
			}
			assertV1BranchEvent(t, h, tc.treeID, want)
		}

		appendTestTree(t, h.Trees(), native, 0, `null`)
		if _, err := h.Trees().Append(ctx, native, 1, v1BranchType, json.RawMessage(`{"ignored":true}`)); err != nil {
			t.Fatal(err)
		}
		if got, err := h.ResolveRoot(ctx, native); err != nil || got != (RootResolution{Kind: NativeV2, TreeID: native}) {
			t.Fatalf("native resolution = %+v, %v", got, err)
		}
		if got, err := h.ResumeRoot(ctx, native); err != nil || got != (RootResolution{Kind: NativeV2, TreeID: native}) {
			t.Fatalf("native resume = %+v, %v", got, err)
		}
		if page := nextTestTreePage(t, openTestTreeReplay(t, h.Trees(), native, 0), 64); len(page) != 2 {
			t.Fatalf("resume changed the native tree: %+v", page)
		}
	})
}

func TestV1BridgePublishesCapturedFields(t *testing.T) {
	const id = "captured/字段"
	const updatedAt = "2026-12-04T12:05:00.123Z"
	files := testV1Create(t, id)
	files.Events = append(files.Events, testEventLine(t, logEvent{Configure: &configuration{
		Mode: Plan, Model: "configured/model", UpdatedAt: "2026-12-04T12:04:00Z",
	}})...)
	files.Events = append(files.Events, testEventLine(t, logEvent{Message: &logMessage{
		ID: 1, CreatedAt: updatedAt, Message: providerapi.Message{Role: providerapi.RoleUser, Content: "标题来自消息"},
	}})...)
	want := V1Anchor{
		V1SessionID: id, ParentID: "", Kind: "general", Workspace: "workspace",
		Mode: Plan, Model: "configured/model", Title: "标题来自消息",
		CreatedAt: testV1Stamp, UpdatedAt: updatedAt, LastMessageID: 1,
		End: int64(len(files.Events)), PrefixSHA256: fmt.Sprintf("%x", sha256.Sum256(files.Events)),
	}
	treeID := wantTreeForV1(id)
	testV1Backends(t, map[string]V1Files{id: files}, func(t *testing.T, h *History) {
		before, err := h.ResolveRoot(t.Context(), id)
		if err != nil || before.Kind != LegacyV1 || before.TreeID != "" {
			t.Fatalf("legacy resolution = %+v, %v", before, err)
		}
		assertV1Anchor(t, before.Anchor, want)
		published := resumeTestV1(t, h, id)
		if published.TreeID != treeID {
			t.Fatalf("published tree = %q, want %q", published.TreeID, treeID)
		}
		assertV1Anchor(t, published.Anchor, want)
		assertV1BranchEvent(t, h, treeID, want)
		resolved, err := h.ResolveRoot(t.Context(), id)
		if err != nil || resolved.Kind != BranchedV2 || resolved.TreeID != treeID {
			t.Fatalf("branch resolution = %+v, %v", resolved, err)
		}
		assertV1Anchor(t, resolved.Anchor, want)
	})
}

func TestV1BridgeRejectsOccupiedCandidateAndAmbiguousID(t *testing.T) {
	const old = "older/原件"
	treeID := wantTreeForV1(old)
	sources := map[string]V1Files{old: testV1Create(t, old), treeID: testV1Create(t, treeID)}
	for _, action := range []string{"native", "different origin", "ambiguous alias"} {
		t.Run(action, func(t *testing.T) {
			testV1Backends(t, sources, func(t *testing.T, h *History) {
				request := old
				switch action {
				case "native":
					appendTestTree(t, h.Trees(), treeID, 0, `null`)
				case "different origin":
					resumeTestV1(t, h, treeID)
				case "ambiguous alias":
					resumeTestV1(t, h, old)
					request = treeID
				}
				before := nextTestTreePage(t, openTestTreeReplay(t, h.Trees(), treeID, 0), 64)
				if _, err := h.ResolveRoot(t.Context(), request); !errors.Is(err, ErrTreeSeqConflict) {
					t.Fatalf("conflicting resolution of %q = %v", request, err)
				}
				if _, err := h.ResumeRoot(t.Context(), request); !errors.Is(err, ErrTreeSeqConflict) {
					t.Fatalf("conflicting resume of %q = %v", request, err)
				}
				after := nextTestTreePage(t, openTestTreeReplay(t, h.Trees(), treeID, 0), 64)
				if !reflect.DeepEqual(before, after) {
					t.Fatal("conflict changed the candidate tree")
				}
			})
		})
	}
}

func TestV1BridgeRejectsForgedFirstEvent(t *testing.T) {
	const id = testTreeID
	sources := map[string]V1Files{id: testV1Create(t, id)}
	anchor := expectedV1Anchor(testV1Session(id), sources[id].Events, 0)
	valid := string(testV1Payload(t, anchor))
	for _, tc := range []struct{ name, from, to string }{
		{"case", `"title":`, `"Title":`},
		{"duplicate", `"title":""`, `"title":"","title":""`},
		{"escaped duplicate", `"title":""`, `"title":"","t\u0069tle":""`},
		{"unknown", `"title":""`, `"title":"","extra":false`},
		{"missing", `,"title":""`, ``},
		{"null scalar text", `"parent_id":""`, `"parent_id":null`},
		{"null scalar number", `"last_message_id":0`, `"last_message_id":null`},
		{"wrong type", `"last_message_id":0`, `"last_message_id":"0"`},
		{"negative ID", `"last_message_id":0`, `"last_message_id":-1`},
		{"child", `"parent_id":""`, `"parent_id":"parent"`},
		{"foreign tree", id, otherTestTreeID},
		{"uppercase digest", anchor.PrefixSHA256, strings.ToUpper(anchor.PrefixSHA256)},
		{"nonhex digest", anchor.PrefixSHA256, strings.Repeat("g", 64)},
		{"short digest", anchor.PrefixSHA256, "abcd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := strings.Replace(valid, tc.from, tc.to, 1)
			if payload == valid {
				t.Fatal("forgery did not change the payload")
			}
			for _, backend := range []*History{openTestHistory(t, t.TempDir()), memoryTestHistory(t, sources)} {
				if _, err := backend.Trees().Append(t.Context(), id, 0, v1BranchType, json.RawMessage(payload)); err != nil {
					t.Fatal(err)
				}
				if _, err := backend.ResolveRoot(t.Context(), id); !errors.Is(err, ErrTreeCorrupt) {
					t.Fatalf("resolve forged branch = %v", err)
				}
				if _, err := backend.ResumeRoot(t.Context(), id); !errors.Is(err, ErrTreeCorrupt) {
					t.Fatalf("resume forged branch = %v", err)
				}
				page := nextTestTreePage(t, openTestTreeReplay(t, backend.Trees(), id, 0), 64)
				if len(page) != 1 || string(page[0].Payload) != payload {
					t.Fatalf("forged branch changed: %+v", page)
				}
			}
		})
	}
	for _, tc := range []struct {
		name string
		seq  int64
	}{
		{name: "wrong sequence", seq: 2},
		{name: "invalid commit marker", seq: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := t.TempDir()
			v1dir := seedV1Files(t, config, id, sources[id])
			beforeV1 := readTreeTestFiles(t, v1dir)
			disk := openTestHistory(t, config)
			dir, _ := seedTreeWireFiles(t, disk.Trees(), treeTestEnvelope(2, "event", treeTestEvent(tc.seq, testTreeStamp, v1BranchType, valid)))
			if tc.seq == 1 {
				writeTreeTestPath(t, filepath.Join(dir, treeCommitName), []byte(`{"head":null}`))
			}
			before := readTreeTestFiles(t, dir)
			if _, err := disk.ResolveRoot(t.Context(), id); !errors.Is(err, ErrTreeCorrupt) {
				t.Fatalf("resolve corrupt tree = %v", err)
			}
			if _, err := disk.ResumeRoot(t.Context(), id); !errors.Is(err, ErrTreeCorrupt) {
				t.Fatalf("resume corrupt tree = %v", err)
			}
			assertTreeFilesUnchanged(t, dir, before)
			assertTreeFilesUnchanged(t, v1dir, beforeV1)
		})
	}
	t.Run("original prefix with forged metadata", func(t *testing.T) {
		forged := anchor
		forged.Model = "forged/model"
		testV1Backends(t, sources, func(t *testing.T, backend *History) {
			if _, err := backend.Trees().Append(t.Context(), id, 0, v1BranchType, testV1Payload(t, forged)); err != nil {
				t.Fatal(err)
			}
			if got, err := backend.ResolveRoot(t.Context(), id); err != nil || got.Kind != BranchedV2 {
				t.Fatalf("protocol-valid branch should remain locatable: %+v, %v", got, err)
			}
			_, err := backend.ResumeRoot(t.Context(), id)
			assertDamage(t, err, id, anchor.End, "anchor metadata does not match")
			assertV1BranchEvent(t, backend, id, forged)
		})
	})
}

func TestV1BridgeRejectsOversizeFirstEvent(t *testing.T) {
	const id = "oversize"
	h := memoryTestHistory(t, map[string]V1Files{id: testV1Create(t, id)})
	legacy, err := h.ResolveRoot(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	item := testV1Session(id)
	item.Model += strings.Repeat("x", treeMaxLineBytes-len(testV1Payload(t, *legacy.Anchor))-16)
	files := V1Files{Events: testEventLine(t, newCreateEvent(item))}
	testV1Backends(t, map[string]V1Files{id: files}, func(t *testing.T, h *History) {
		resolved, err := h.ResolveRoot(t.Context(), id)
		if err != nil || len(testV1Payload(t, *resolved.Anchor)) >= treeMaxLineBytes {
			t.Fatalf("fixture should fit the raw payload cap: %v", err)
		}
		if _, err := h.ResumeRoot(t.Context(), id); !errors.Is(err, ErrInvalidTreeInput) || !strings.Contains(err.Error(), "event line exceeds 262144 bytes") {
			t.Fatalf("oversize branch = %v", err)
		}
		if _, err := h.Trees().OpenReplay(t.Context(), wantTreeForV1(id), 0); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("oversize case left a tree: %v", err)
		}
		if h.sessionsDir != "" {
			assertTreeFilesUnchanged(t, h.v1Dir(id), map[string][]byte{logName: files.Events, lockName: {}})
			requireV1PathAbsent(t, filepath.Join(filepath.Dir(h.sessionsDir), "platform"))
		}
	})
}

func TestV1BridgeVerifiesFrozenPrefixAfterV1Writes(t *testing.T) {
	ctx := t.Context()
	const id = "continued/会话"
	config := t.TempDir()
	store, files, _ := testV1Conversation(t, config, id)
	want := expectedV1Anchor(getTestSession(t, store, id), files.Events, 2)
	h := openTestHistory(t, config)
	branch := resumeTestV1(t, h, id)
	assertV1Anchor(t, branch.Anchor, want)
	first := assertV1BranchEvent(t, h, branch.TreeID, want)
	original, records, err := h.ReadV1(ctx, id, branch.Anchor)
	if err != nil || original.Summary != "original summary" || len(records) != 2 {
		t.Fatalf("original anchored read = %+v, %+v, %v", original, records, err)
	}
	if err := store.Configure(ctx, id, Agent, "later/model"); err != nil {
		t.Fatal(err)
	}
	token := acquireTestTurn(t, store, id)
	if err := store.SetSummaryWithLease(ctx, id, token, "later summary", 2, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Release(ctx, id, token); err != nil {
		t.Fatal(err)
	}
	if item, _, err := h.ReadV1(ctx, id, nil); err != nil || item.Model != "later/model" || item.Summary != "later summary" {
		t.Fatalf("current read after append = %+v, %v", item, err)
	}
	for _, damage := range []func(*V1Anchor){
		func(a *V1Anchor) { a.Model = "forged" },
		func(a *V1Anchor) { a.End-- },
		func(a *V1Anchor) { a.V1SessionID = "other" },
		func(a *V1Anchor) { a.PrefixSHA256 = strings.Repeat("0", 64) },
	} {
		forged := *branch.Anchor
		damage(&forged)
		if _, _, err := h.ReadV1(ctx, id, &forged); err == nil {
			t.Fatalf("accepted altered anchor %+v", forged)
		}
	}
	path := filepath.Join(store.sessionDir(id), logName)
	appendTestBytes(t, path, []byte("incomplete later line"))
	afterWrites := readTreeTestFiles(t, store.sessionDir(id))
	if again := resumeTestV1(t, h, branch.TreeID); !reflect.DeepEqual(again, branch) {
		t.Fatalf("suffix moved the branch: %+v", again)
	}
	if got, gotRecords, err := h.ReadV1(ctx, id, branch.Anchor); err != nil || !reflect.DeepEqual(got, original) || !reflect.DeepEqual(gotRecords, records) {
		t.Fatalf("frozen read after append = %+v, %+v, %v", got, gotRecords, err)
	}
	assertTreeFilesUnchanged(t, store.sessionDir(id), afterWrites)

	var rewrittenPrefix []byte
	for line := range bytes.SplitAfterSeq(files.Events, []byte{'\n'}) {
		if bytes.Contains(line, []byte("original body")) {
			event, _, err := decodeEvent(line)
			if err != nil {
				t.Fatal(err)
			}
			event.Message.Message.Content = "modified body"
			line = testEventLine(t, event)
		}
		rewrittenPrefix = append(rewrittenPrefix, line...)
	}
	if len(rewrittenPrefix) != len(files.Events) || bytes.Equal(rewrittenPrefix, files.Events) {
		t.Fatal("CRC-valid rewrite must change bytes without changing the anchored length")
	}
	for _, tc := range []struct {
		name   string
		data   []byte
		reason string
	}{
		{"same length and valid CRC", append(rewrittenPrefix, afterWrites[logName][branch.Anchor.End:]...), "SHA-256 mismatch"},
		{"shortened", files.Events[:len(files.Events)-1], "past EOF"},
		{"removed", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.data == nil {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				writeTreeTestPath(t, path, tc.data)
			}
			beforeV1 := readTreeTestFiles(t, store.sessionDir(id))
			_, _, readErr := h.ReadV1(ctx, id, branch.Anchor)
			_, resumeErr := h.ResumeRoot(ctx, id)
			for _, err := range []error{readErr, resumeErr} {
				if tc.data == nil {
					if !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("removed source = %v", err)
					}
				} else {
					assertDamage(t, err, id, branch.Anchor.End, tc.reason)
				}
			}
			if got, err := h.ResolveRoot(ctx, id); err != nil || !reflect.DeepEqual(got, branch) {
				t.Fatalf("published branch is no longer locatable: %+v, %v", got, err)
			}
			if event := assertV1BranchEvent(t, h, branch.TreeID, want); !reflect.DeepEqual(event, first) {
				t.Fatal("failed resume changed the first branch event")
			}
			assertTreeFilesUnchanged(t, store.sessionDir(id), beforeV1)
		})
	}
}

func TestV1BridgeResolveSeesBranchPublishedBeforeCapture(t *testing.T) {
	const id = "resolve-before-capture"
	config := t.TempDir()
	files := testV1Create(t, id)
	dir := seedV1Files(t, config, id, files)
	resolver := openTestHistory(t, config)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reached := make(chan struct{})
	proceed := make(chan struct{})
	resolver.beforeCaptureLock = func() {
		close(reached)
		select {
		case <-proceed:
		case <-ctx.Done():
		}
	}
	type completion struct {
		root RootResolution
		err  error
	}
	done := make(chan completion, 1)
	go func() {
		root, err := resolver.ResolveRoot(ctx, id)
		done <- completion{root, err}
	}()
	select {
	case <-reached:
	case result := <-done:
		t.Fatalf("resolver completed before reaching the capture lock: %+v, %v", result.root, result.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	treeID := wantTreeForV1(id)
	want := expectedV1Anchor(testV1Session(id), files.Events, 0)
	winner := resumeTestV1(t, openTestHistory(t, config), id)
	assertV1Anchor(t, winner.Anchor, want)
	store := openTestStore(t, filepath.Join(config, "sessions"))
	if err := store.Configure(ctx, id, Plan, "appended/model"); err != nil {
		t.Fatal(err)
	}
	current := readTestFile(t, filepath.Join(dir, logName))
	if len(current) <= len(files.Events) || !bytes.HasPrefix(current, files.Events) {
		t.Fatal("v1 configuration did not extend the original prefix")
	}
	close(proceed)
	select {
	case result := <-done:
		if result.err != nil || result.root.Kind != BranchedV2 || result.root.TreeID != treeID {
			t.Fatalf("late resolver = %+v, %v", result.root, result.err)
		}
		assertV1Anchor(t, result.root.Anchor, want)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestV1BridgeSeesPublishedBranchAfterCaptureError(t *testing.T) {
	const id = "published-before-capture-error"
	for _, operation := range []struct {
		name string
		call func(*History, context.Context, string) (RootResolution, error)
	}{
		{"resolve", (*History).ResolveRoot},
		{"resume", (*History).ResumeRoot},
	} {
		for _, obstruction := range []string{"legacy writer", "unterminated tail"} {
			t.Run(operation.name+"/"+obstruction, func(t *testing.T) {
				config := t.TempDir()
				files := testV1Create(t, id)
				dir := seedV1Files(t, config, id, files)
				logPath := filepath.Join(dir, logName)
				publisher, h := openTestHistory(t, config), openTestHistory(t, config)
				want := expectedV1Anchor(testV1Session(id), files.Events, 0)
				wantLog := files.Events
				var published RootResolution
				h.beforeCaptureLock = func() {
					published = resumeTestV1(t, publisher, id)
					if obstruction == "legacy writer" {
						store := openTestStore(t, filepath.Join(config, "sessions"))
						acquireTestTurn(t, store, id)
					} else {
						tail := []byte("unterminated suffix")
						appendTestBytes(t, logPath, tail)
						wantLog = append(bytes.Clone(wantLog), tail...)
					}
				}
				got, err := operation.call(h, t.Context(), id)
				if err != nil || got.Kind != BranchedV2 || got.TreeID != wantTreeForV1(id) || !reflect.DeepEqual(got, published) {
					t.Fatalf("resolved root = %+v, %v, published %+v", got, err, published)
				}
				assertV1Anchor(t, got.Anchor, want)
				assertV1BranchEvent(t, h, got.TreeID, want)
				if log := readTestFile(t, logPath); !bytes.Equal(log, wantLog) {
					t.Fatal("legacy log bytes changed")
				}
			})
		}
	}
}

const v1BridgeTestExit = 47

func v1BridgeProcess(t *testing.T, config, id, action string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestV1BridgeProcessHelper$")
	cmd.Env = append(os.Environ(), "STARSCODE_TEST_V1_BRIDGE_ACTION="+action,
		"STARSCODE_TEST_V1_BRIDGE_CONFIG="+config, "STARSCODE_TEST_V1_BRIDGE_ID="+id)
	return cmd
}

type v1BridgeChildResult struct {
	Root        RootResolution
	ParentSyncs int
}

func TestV1BridgeProcessHelper(t *testing.T) {
	action := os.Getenv("STARSCODE_TEST_V1_BRIDGE_ACTION")
	if action == "" {
		return
	}
	config := os.Getenv("STARSCODE_TEST_V1_BRIDGE_CONFIG")
	id := os.Getenv("STARSCODE_TEST_V1_BRIDGE_ID")
	wait := func() {
		fmt.Fprintln(os.Stdout, "ready")
		if signal, err := bufio.NewReader(os.Stdin).ReadByte(); err != nil || signal != 'g' {
			t.Fatalf("bridge process signal = %q, %v", signal, err)
		}
	}
	if action == "hold-v1-turn" {
		store := openTestStore(t, filepath.Join(config, "sessions"))
		acquireTestTurn(t, store, id)
		wait()
		return
	}
	h := openTestHistory(t, config)
	tree := filepath.Join(h.Trees().dir, wantTreeForV1(id))
	staged := false
	var result v1BridgeChildResult
	h.Trees().syncDirectory = func(path string) error {
		if err := syncDir(path); err != nil {
			return err
		}
		if strings.HasPrefix(filepath.Base(path), ".create-") {
			staged = true
			if action == "exit-before-publication" {
				os.Exit(v1BridgeTestExit)
			}
			if action == "race" {
				wait()
			}
		}
		if staged && path == h.Trees().dir {
			if _, err := os.Stat(tree); err != nil {
				return err
			}
			if action == "exit-after-publication" {
				os.Exit(v1BridgeTestExit)
			}
			result.ParentSyncs++
		}
		return nil
	}
	result.Root = resumeTestV1(t, h, id)
	if action != "race" {
		t.Fatalf("bridge process %q returned before injected exit", action)
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		t.Fatal(err)
	}
}

type runningV1Bridge struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func startV1Bridge(t *testing.T, config, id, action string) runningV1Bridge {
	t.Helper()
	cmd := v1BridgeProcess(t, config, id, action)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	reader := bufio.NewReader(stdout)
	if line, err := reader.ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("bridge process %q readiness = %q, %v", action, line, err)
	}
	return runningV1Bridge{cmd: cmd, in: stdin, out: reader}
}

func (p runningV1Bridge) proceed(t *testing.T) {
	t.Helper()
	if _, err := io.WriteString(p.in, "g"); err != nil {
		t.Fatal(err)
	}
	if err := p.in.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestV1BridgeConcurrentProcessesExcludeV1Writer(t *testing.T) {
	const id = "racing/旧会话"
	config := t.TempDir()
	store, files, _ := testV1Conversation(t, config, id)
	want := expectedV1Anchor(getTestSession(t, store, id), files.Events, 2)
	h := openTestHistory(t, config)
	ctx := t.Context()
	before := readTreeTestFiles(t, store.sessionDir(id))
	treeID := wantTreeForV1(id)

	writer := startV1Bridge(t, config, id, "hold-v1-turn")
	if _, err := h.ResumeRoot(ctx, id); !errors.Is(err, ErrBusy) {
		t.Fatalf("bridge while old writer holds lock = %v", err)
	}
	requireV1PathAbsent(t, filepath.Join(config, "platform"))
	writer.proceed(t)
	if err := writer.cmd.Wait(); err != nil {
		t.Fatal(err)
	}

	first := startV1Bridge(t, config, id, "race")
	second := startV1Bridge(t, config, id, "race")
	if _, err := store.Acquire(ctx, id); !errors.Is(err, ErrBusy) {
		t.Fatalf("old writer while both bridges hold the shared lock = %v", err)
	}
	if _, err := h.Trees().OpenReplay(ctx, treeID, 0); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("candidate is visible while both processes are staging: %v", err)
	}
	assertTreeFilesUnchanged(t, store.sessionDir(id), before)
	first.proceed(t)
	second.proceed(t)
	var results []v1BridgeChildResult
	for _, p := range []runningV1Bridge{first, second} {
		line, err := p.out.ReadBytes('\n')
		if err != nil {
			t.Fatalf("bridge process output = %s, %v", line, err)
		}
		if err := p.cmd.Wait(); err != nil {
			t.Fatalf("bridge child exit = %v, output %s", err, line)
		}
		var result v1BridgeChildResult
		if err := json.Unmarshal(line, &result); err != nil {
			t.Fatal(err)
		}
		if result.Root.Kind != BranchedV2 || result.Root.TreeID != treeID || result.Root.Anchor == nil || result.ParentSyncs != 1 {
			t.Fatalf("bridge process result = %+v", result)
		}
		assertV1Anchor(t, result.Root.Anchor, want)
		results = append(results, result)
	}
	if !reflect.DeepEqual(results[0].Root, results[1].Root) {
		t.Fatalf("processes disagreed: %+v", results)
	}
	assertV1BranchEvent(t, h, treeID, want)
	if entries, err := os.ReadDir(h.Trees().dir); err != nil || len(entries) != 1 || entries[0].Name() != treeID {
		t.Fatalf("tree directories after race = %v, %v", entries, err)
	}
	assertTreeFilesUnchanged(t, store.sessionDir(id), before)
	acquireTestTurn(t, store, id)
}

func TestV1BridgeProcessExitAndRetry(t *testing.T) {
	const id = "interrupted"
	for _, action := range []string{"exit-before-publication", "exit-after-publication"} {
		t.Run(action, func(t *testing.T) {
			config := t.TempDir()
			files := testV1Create(t, id)
			dir := seedV1Files(t, config, id, files)
			want := expectedV1Anchor(testV1Session(id), files.Events, 0)
			before := readTreeTestFiles(t, dir)
			output, err := v1BridgeProcess(t, config, id, action).CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != v1BridgeTestExit {
				t.Fatalf("bridge process exit = %v, %s", err, output)
			}
			h := openTestHistory(t, config)
			resolved, err := h.ResolveRoot(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			assertV1Anchor(t, resolved.Anchor, want)
			treeID := wantTreeForV1(id)
			var published TreeEvent
			if action == "exit-before-publication" {
				if resolved.Kind != LegacyV1 {
					t.Fatalf("resolution before publication = %+v", resolved)
				}
				requireV1PathAbsent(t, filepath.Join(h.Trees().dir, treeID))
			} else {
				if resolved.Kind != BranchedV2 || resolved.TreeID != treeID {
					t.Fatalf("resolution after lost response = %+v", resolved)
				}
				published = assertV1BranchEvent(t, h, treeID, want)
			}
			resumed := resumeTestV1(t, h, id)
			if resumed.TreeID != treeID {
				t.Fatalf("retry = %+v, initial %+v", resumed, resolved)
			}
			assertV1Anchor(t, resumed.Anchor, want)
			event := assertV1BranchEvent(t, h, treeID, want)
			if published.Seq != 0 && !reflect.DeepEqual(event, published) {
				t.Fatal("retry replaced a published first event")
			}
			assertTreeFilesUnchanged(t, dir, before)
		})
	}
}

func TestV1BridgeRequiresParentSyncAfterVisiblePublication(t *testing.T) {
	const id = "result-unknown"
	config := t.TempDir()
	files := testV1Create(t, id)
	dir := seedV1Files(t, config, id, files)
	want := expectedV1Anchor(testV1Session(id), files.Events, 0)
	beforeV1 := readTreeTestFiles(t, dir)
	h := openTestHistory(t, config)
	treeID := wantTreeForV1(id)
	treeDir := filepath.Join(h.Trees().dir, treeID)
	failure := errors.New("cannot sync trees directory")
	cause := errors.New("caller canceled after the first publication")
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	h.Trees().syncDirectory = func(path string) error {
		if path == h.Trees().dir {
			if _, err := os.Stat(treeDir); err == nil {
				cancel(cause)
				return failure
			}
		}
		return syncDir(path)
	}
	if got, err := h.ResumeRoot(ctx, id); got.Kind != 0 || !errors.Is(err, ErrTreeCommitUnknown) || !errors.Is(err, failure) || context.Cause(ctx) != cause {
		t.Fatalf("failed initial parent sync with cancellation = %+v, %v, cause %v", got, err, context.Cause(ctx))
	}

	reopened := openTestHistory(t, config)
	beforeTree := readTreeTestFiles(t, treeDir)
	var synced []string
	reopened.syncTrees = func(path string) error {
		synced = append(synced, path)
		return failure
	}
	visible, err := reopened.ResolveRoot(t.Context(), id)
	if err != nil || visible.Kind != BranchedV2 || visible.TreeID != treeID || len(synced) != 0 {
		t.Fatalf("read-only resolution = %+v, %v, syncs %v", visible, err, synced)
	}
	if got, err := reopened.ResumeRoot(t.Context(), treeID); got.Kind != 0 || !errors.Is(err, ErrTreeCommitUnknown) || !errors.Is(err, failure) {
		t.Fatalf("visible branch returned a success before a successful sync: %+v, %v", got, err)
	}
	if !reflect.DeepEqual(synced, []string{reopened.Trees().dir}) {
		t.Fatalf("retry synced %v", synced)
	}
	reopened.syncTrees = nil
	reopened.Trees().syncDirectory = func(path string) error {
		synced = append(synced, path)
		return syncDir(path)
	}
	if again := resumeTestV1(t, reopened, id); !reflect.DeepEqual(again, visible) || len(synced) != 2 || synced[1] != reopened.Trees().dir {
		t.Fatalf("durable retry = %+v, syncs %v", again, synced)
	}
	assertV1Anchor(t, visible.Anchor, want)
	assertV1BranchEvent(t, reopened, treeID, want)
	assertTreeFilesUnchanged(t, treeDir, beforeTree)
	assertTreeFilesUnchanged(t, dir, beforeV1)
}

func TestV1BridgeLoserPreservesCancelCause(t *testing.T) {
	const id = "cancel-conflicting-first-append"
	for _, stage := range []string{"after conflict", "during winner replay"} {
		t.Run(stage, func(t *testing.T) {
			config := t.TempDir()
			seedV1Files(t, config, id, testV1Create(t, id))
			winner, loser := openTestHistory(t, config), openTestHistory(t, config)
			loser.beforeCaptureLock = func() { resumeTestV1(t, winner, id) }
			cause := errors.New("caller canceled competing resume")
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			var conflict bool
			loser.afterV1Append = func(err error) {
				if !errors.Is(err, ErrTreeSeqConflict) {
					t.Fatalf("competing append = %v", err)
				}
				conflict = true
				if stage == "after conflict" {
					cancel(cause)
				}
			}
			if stage == "during winner replay" {
				ctx = v1WaitContext{ctx, func() {
					if conflict {
						cancel(cause)
					}
				}}
			}
			if got, err := loser.ResumeRoot(ctx, id); got.Kind != 0 || err != cause || !conflict {
				t.Fatalf("canceled competing resume = %+v, %v, saw conflict %t", got, err, conflict)
			}
		})
	}
}

func TestV1BridgeWindowsResumeWritesNoParentTempFiles(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows resume path")
	}
	const id = "windows-resume-no-temp-files"
	for _, tc := range []struct {
		name           string
		compete, moved bool
	}{
		{name: "retry"},
		{name: "competing resume", compete: true},
		{name: "retry with parent moved after replay", moved: true},
		{name: "competing resume with parent moved after replay", compete: true, moved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := t.TempDir()
			files := testV1Create(t, id)
			seedV1Files(t, config, id, files)
			publisher, h := openTestHistory(t, config), openTestHistory(t, config)
			treeID := wantTreeForV1(id)
			want := expectedV1Anchor(testV1Session(id), files.Events, 0)
			var appendErr error
			if tc.compete {
				h.beforeCaptureLock = func() { resumeTestV1(t, publisher, id) }
				h.afterV1Append = func(err error) { appendErr = err }
			} else {
				resumeTestV1(t, publisher, id)
			}
			ctx := t.Context()
			treesDir := h.Trees().dir
			movedDir := treesDir + ".moved"
			if tc.moved {
				// After the first event is read, make any temporary file
				// creation under the original path fail.
				moveParent := sync.OnceFunc(func() {
					if err := os.Rename(treesDir, movedDir); err != nil {
						t.Fatal(err)
					}
				})
				ctx = v1ScanContext{ctx, func() {
					if !tc.compete || appendErr != nil {
						moveParent()
					}
				}}
			}
			got, err := h.ResumeRoot(ctx, id)
			if err != nil || got.Kind != BranchedV2 || got.TreeID != treeID {
				t.Fatalf("Windows resume = %+v, %v", got, err)
			}
			if tc.moved {
				requireV1PathAbsent(t, treesDir)
				if err := os.Rename(movedDir, treesDir); err != nil {
					t.Fatal(err)
				}
			}
			if tc.compete && !errors.Is(appendErr, ErrTreeSeqConflict) {
				t.Fatalf("competing append = %v", appendErr)
			}
			assertV1Anchor(t, got.Anchor, want)
			assertV1BranchEvent(t, h, treeID, want)
			if entries, err := os.ReadDir(treesDir); err != nil || len(entries) != 1 || entries[0].Name() != treeID {
				t.Fatalf("tree entries after Windows resume = %v, %v", entries, err)
			}
		})
	}
}

type v1WaitContext struct {
	context.Context
	wait func()
}

func (c v1WaitContext) Done() <-chan struct{} {
	c.wait()
	return c.Context.Done()
}

func TestV1BridgeCancelsWaitForLegacyIO(t *testing.T) {
	const id = "waiting"
	config := t.TempDir()
	dir := seedV1Files(t, config, id, testV1Create(t, id))
	path := filepath.Join(dir, ioLockName)
	writeTreeTestPath(t, path, nil)
	before := readTreeTestFiles(t, dir)
	ioLock, err := lockIO(t.Context(), path, true)
	if err != nil {
		t.Fatal(err)
	}
	releaseIO := sync.OnceValue(func() error { return unlockFile(ioLock) })
	defer releaseIO()
	h := openTestHistory(t, config)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	wait, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	entered := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		_, err := h.ResumeRoot(v1WaitContext{wait, sync.OnceFunc(func() { close(entered) })}, id)
		finished <- err
	}()
	select {
	case <-entered:
	case err := <-finished:
		t.Fatalf("bridge completed before waiting on v1 I/O: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	why := errors.New("caller canceled while waiting for v1 I/O")
	cancel(why)
	select {
	case err := <-finished:
		if !errors.Is(err, why) {
			t.Fatalf("cancel cause = %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	deadline, stopDeadline := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stopDeadline()
	if _, err := h.ResumeRoot(deadline, id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline while waiting for legacy I/O = %v", err)
	}
	store := openTestStore(t, filepath.Join(config, "sessions"))
	token := acquireTestTurn(t, store, id)
	if err := store.Release(ctx, id, token); err != nil {
		t.Fatal(err)
	}
	if err := releaseIO(); err != nil {
		t.Fatal(err)
	}
	requireV1PathAbsent(t, filepath.Join(config, "platform"))
	assertTreeFilesUnchanged(t, dir, before)
}

type v1ScanContext struct {
	context.Context
	scan func()
}

func (c v1ScanContext) Err() error {
	// Context checks also happen before measurement. Gate the line scan itself.
	if pc, _, _, ok := runtime.Caller(1); ok && strings.HasSuffix(runtime.FuncForPC(pc).Name(), ".scanLines") {
		c.scan()
	}
	return c.Context.Err()
}

func TestV1BridgeChecksPhysicalEndAfterCapture(t *testing.T) {
	const id = "changed-end"
	config := t.TempDir()
	files := testV1Create(t, id)
	dir := seedV1Files(t, config, id, files)
	extra := testEventLine(t, logEvent{Configure: &configuration{Mode: Plan, UpdatedAt: testV1Stamp}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	changed := v1ScanContext{ctx, sync.OnceFunc(func() { appendTestBytes(t, filepath.Join(dir, logName), extra) })}
	h := openTestHistory(t, config)
	_, err := h.ResumeRoot(changed, id)
	assertDamage(t, err, id, int64(len(files.Events)), "log end changed")
	assertTreeFilesUnchanged(t, dir, map[string][]byte{logName: append(files.Events, extra...), lockName: {}})
	requireV1PathAbsent(t, filepath.Join(config, "platform"))
}

func TestV1BridgeConcurrentFirstResumeInMemory(t *testing.T) {
	const id = "memory-race"
	files := testV1Create(t, id)
	h := memoryTestHistory(t, map[string]V1Files{id: files})
	want := expectedV1Anchor(testV1Session(id), files.Events, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type completion struct {
		root RootResolution
		err  error
	}
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	done := make(chan completion, 2)
	for range 2 {
		go func() {
			start := v1ScanContext{ctx, sync.OnceFunc(func() {
				ready <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
			})}
			root, err := h.ResumeRoot(start, id)
			done <- completion{root, err}
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("both memory bridges must reach the initial scan")
		}
	}
	close(release)
	treeID := wantTreeForV1(id)
	for range 2 {
		select {
		case result := <-done:
			if result.err != nil || result.root.Kind != BranchedV2 || result.root.TreeID != treeID || result.root.Anchor == nil {
				t.Fatalf("competing memory resume = %+v, %v", result.root, result.err)
			}
			assertV1Anchor(t, result.root.Anchor, want)
		case <-ctx.Done():
			t.Fatal("memory resume did not complete")
		}
	}
	assertV1BranchEvent(t, h, treeID, want)
}
