package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func nativeV2Store(t *testing.T, config string) *session.Store {
	t.Helper()
	store, err := session.Open(filepath.Join(config, "platform", "v2", "native-sessions"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestNativeTaskLastSlotAndRepeatedRuleReceipts(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	var dispatched atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request selectionWireRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) == 0 {
			t.Errorf("bad request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		last := request.Messages[len(request.Messages)-1]
		switch {
		case strings.HasPrefix(last.Content, "leaf "):
			dispatched.Add(1)
			writeSelectionReply(w, "leaf result")
		case last.Content == "root":
			writeSelectionReply(w, "",
				providerapi.ToolCall{ID: "left", Name: "task", Arguments: `{"prompt":"leaf left","independent":true}`},
				providerapi.ToolCall{ID: "right", Name: "task", Arguments: `{"prompt":"leaf right","independent":true}`},
			)
		case strings.HasPrefix(last.Content, "resume "):
			writeSelectionReply(w, "", providerapi.ToolCall{ID: "resume", Name: "task",
				Arguments: fmt.Sprintf(`{"prompt":"leaf continued","task_id":%q}`, strings.TrimPrefix(last.Content, "resume "))})
		default:
			writeSelectionReply(w, "parent result")
		}
	}))
	defer provider.Close()
	writeTaskTreeConfig(t, config, provider.URL, taskTreeChat(3, 2, 32))
	writeCoreRule(t, config, "AGENTS.md", "Only cite local evidence.")
	l, log := newTestListener(), session.NewMemoryTreeLog()
	c := startTestCore(t, config, l, log, openNative)
	begin := localipc.StartTurnParams{Workspace: dir, Input: "root"}
	first, err := c.StartTurn(begin)
	if err != nil {
		t.Fatal(err)
	}
	awaitTurn(t, l, first, completed)
	var node taskAdmissionRecord
	var admittedRows, startedRows int
	var admissionSeq, startSeq int64
	var sawLimit bool
	for _, row := range readTree(t, log, first.TreeID) {
		switch row.Type {
		case taskAdmitted:
			admittedRows++
			if err := json.Unmarshal(row.Payload, &node); err != nil {
				t.Fatal(err)
			}
			admissionSeq = row.Seq
		case driverOutput:
			if bytes.Contains(row.Payload, []byte("tree_node_limit")) {
				sawLimit = true
			}
			var out outputRecord
			if err := json.Unmarshal(row.Payload, &out); err != nil {
				t.Fatal(err)
			}
			if out.Event.Type == "task_start" {
				startedRows++
				startSeq = row.Seq
				if out.AdmissionSeq == nil || *out.AdmissionSeq != admissionSeq || out.Event.TaskID != node.TaskID {
					t.Fatalf("actual start failed to cite admission: %+v", out)
				}
			}
		}
	}
	if admittedRows != 1 || startedRows != 1 || !sawLimit || dispatched.Load() != 1 {
		t.Fatalf("competing leaves: %d admissions, %d starts, %d requests, denial=%t", admittedRows, startedRows, dispatched.Load(), sawLimit)
	}
	store := nativeV2Store(t, config)
	child, err := store.Get(t.Context(), node.TaskID)
	if err != nil || child.ID != node.TaskID || child.ParentID != first.TreeID {
		t.Fatalf("private child does not match the grant: %+v, %v", child, err)
	}
	entries, err := os.ReadDir(filepath.Join(config, "platform", "v2", "native-sessions"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("last-slot loser created a private session: %v, %v", entries, err)
	}
	firstRule := queryRules(t, c, first, startSeq-1)
	if len(firstRule) != 1 || firstRule[0].StartSeq != startSeq || firstRule[0].State != "applied" {
		t.Fatalf("first rules receipt: %+v", firstRule)
	}
	begin.Input, begin.SessionID = "resume "+child.ID, &first.TreeID
	next, err := c.StartTurn(begin)
	if err != nil {
		t.Fatal(err)
	}
	awaitTurn(t, l, next, completed)
	root := queryRules(t, c, next, 0)
	rules := queryRules(t, c, next, root[0].StartSeq)
	if len(rules) != 1 || rules[0].StartSeq <= startSeq || rules[0].TaskID != child.ID ||
		rules[0].State != "applied" || dispatched.Load() != 2 {
		t.Fatalf("repeat Native start lost its independent receipt: %+v, requests %d", rules, dispatched.Load())
	}
	row := readTree(t, log, first.TreeID)[rules[0].StartSeq-1]
	var secondStart outputRecord
	if row.Type != driverOutput || json.Unmarshal(row.Payload, &secondStart) != nil || secondStart.AdmissionSeq == nil ||
		*secondStart.AdmissionSeq == admissionSeq || *secondStart.AdmissionSeq >= rules[0].StartSeq {
		t.Fatalf("second rule receipt is not anchored to its real start: %+v", row)
	}
}

func TestNativeTaskAdmissionConfirmationAndPrivateCreateFailure(t *testing.T) {
	for _, fault := range []string{"confirmed unknown", "failed confirmation", "private create failure"} {
		t.Run(fault, func(t *testing.T) {
			config, dir := t.TempDir(), t.TempDir()
			var leafRequests atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request selectionWireRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) == 0 {
					t.Errorf("bad request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch request.Messages[len(request.Messages)-1].Content {
				case "root":
					writeSelectionReply(w, "", providerapi.ToolCall{ID: "leaf", Name: "task", Arguments: `{"prompt":"leaf"}`})
				case "leaf":
					leafRequests.Add(1)
					writeSelectionReply(w, "leaf result")
				default:
					writeSelectionReply(w, "parent result")
				}
			}))
			defer provider.Close()
			writeTaskTreeConfig(t, config, provider.URL, taskTreeChat(3, 2, 32))
			store := nativeV2Store(t, config)
			log := session.NewMemoryTreeLog()
			confirmAttempt := make(chan struct{}, 1)
			hook := logHook{TreeLog: log}
			hook.append = func(ctx context.Context, tree string, seq int64, typ string, raw json.RawMessage) (session.TreeEvent, error) {
				row, err := log.AppendEvent(ctx, tree, seq, typ, raw)
				if err != nil || typ != taskAdmitted {
					return row, err
				}
				if fault == "private create failure" {
					var node taskAdmissionRecord
					if err := json.Unmarshal(raw, &node); err != nil {
						t.Error(err)
						return row, err
					}
					// Occupy only the granted name in the temporary private
					// store. Native must report failure and keep the admission.
					_, err := store.CreateChild(ctx, node.TaskID, session.Session{
						ParentID: tree, Workspace: dir, Mode: session.Agent, Model: "test/model", Title: "occupied",
					})
					if err != nil {
						t.Error(err)
					}
					return row, err
				}
				return row, session.ErrTreeCommitUnknown
			}
			hook.confirm = func(ctx context.Context, tree string, candidate session.TreeEvent) (session.TreeEvent, error) {
				if candidate.Type == taskAdmitted {
					confirmAttempt <- struct{}{}
					if fault == "failed confirmation" {
						return session.TreeEvent{}, errors.New("injected confirm failure")
					}
				}
				return log.ConfirmEvent(ctx, tree, candidate)
			}
			l := newTestListener()
			c := startTestCore(t, config, l, hook, openNative)
			start, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "root"})
			if err != nil {
				t.Fatal(err)
			}
			if fault != "private create failure" {
				select {
				case <-confirmAttempt:
				case <-time.After(5 * time.Second):
					t.Fatal("no admission confirmation attempted")
				}
			}
			if fault == "failed confirmation" {
				_, err := c.Status(localipc.RunParams{TreeID: start.TreeID, RunID: start.RunID})
				requireCode(t, err, errStorage)
				tree := c.tree(start.TreeID)
				tree.mu.Lock()
				nodes := len(tree.state.view.TreeState)
				tree.mu.Unlock()
				c.releaseTree(tree)
				entries, err := os.ReadDir(filepath.Join(config, "platform", "v2", "native-sessions"))
				if err != nil || len(entries) != 1 || leafRequests.Load() != 0 || nodes != 1 {
					t.Fatalf("unconfirmed admission became visible or dispatched: %d dirs, %d requests, %d nodes, %v", len(entries), leafRequests.Load(), nodes, err)
				}
				return
			}
			awaitTurn(t, l, start, completed)
			rows := readTree(t, log, start.TreeID)
			view := taskTreeView(t, c, start.TreeID)
			if len(view.TreeState) != 2 {
				t.Fatalf("confirmed node count: %+v", view.TreeState)
			}
			wantStarts, wantState := 0, failed
			if fault == "confirmed unknown" {
				wantStarts, wantState = 1, completed
			}
			var admissions int
			for _, row := range rows {
				if row.Type == taskAdmitted {
					admissions++
				}
			}
			if admissions != 1 || len(taskSelections(t, rows)) != wantStarts || leafRequests.Load() != int32(wantStarts) ||
				view.TreeState[1].State != wantState || view.TreeState[1].ParentTaskID != start.TreeID {
				t.Fatalf("admissions %d, starts %d, requests %d, view %+v", admissions, len(taskSelections(t, rows)), leafRequests.Load(), view.TreeState)
			}
			next, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "another root"})
			if err != nil {
				t.Fatal(err)
			}
			awaitTurn(t, l, next, completed)
		})
	}
}
