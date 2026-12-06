package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func TestNativeInteractionsRootAndGrandchildAcrossIPC(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	prompts := []string{"private-root-free", "private-root-options " + strings.Repeat("问", 500), "private-leaf-single", "private-leaf-multiple"}
	answers := []string{"  private free text\n", "private manual entry", "private second", "private first; label; private second"}
	otherAnswers := []string{"  private other free text\n", "", "private first", "private first; label; private third"}
	questions := []providerapi.ToolCall{
		worktreeTool("ask_user", "root-free", questionJSON(prompts[0], nil, false)),
		worktreeTool("ask_user", "root-options", questionJSON(prompts[1], []string{"private listed"}, false)),
		worktreeTool("ask_user", "leaf-single", questionJSON(prompts[2], []string{"private first", "private second"}, false)),
		worktreeTool("ask_user", "leaf-multiple", questionJSON(prompts[3], []string{"private first; label", "private second", "private third"}, true)),
	}
	results := make(chan providerapi.Message, 8)
	provider := worktreeProvider(t, func(w http.ResponseWriter, _ *http.Request, req selectionWireRequest, user string, last providerapi.Message) {
		write := func(text string, calls ...providerapi.ToolCall) { writeSelectionReply(w, text, calls...) }
		if last.Role == providerapi.RoleTool && slices.ContainsFunc(questions, func(q providerapi.ToolCall) bool { return q.ID == last.ToolCallID }) {
			results <- last
			count := 0
			for _, msg := range req.Messages {
				if msg.Role == providerapi.RoleTool && msg.ToolCallID == last.ToolCallID {
					count++
				}
			}
			if count != 1 {
				t.Errorf("provider saw %d results for %q", count, last.ToolCallID)
			}
		}
		switch user {
		case "root":
			switch last.ToolCallID {
			case "":
				if !slices.ContainsFunc(req.Tools, func(t struct{ Function struct{ Name string } }) bool { return t.Function.Name == "ask_user" }) {
					t.Error("Core Native root did not register ask_user")
				}
				// Make after_seq=0 exercise a real snapshot after this history
				// is no longer retained by the IPC server.
				w.Header().Set("Content-Type", "text/event-stream")
				for range 70 {
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
				}
				write("", worktreeTool("ask_user", "invalid", `{"question":"private-invalid-question","private-invalid-field":true}`))
			case "invalid":
				if !strings.Contains(last.Content, "private-invalid-field") {
					t.Errorf("expected registry validation to reject invalid arguments, got %s", last.Content)
				}
				write("", worktreeTool("ask_user", "invalid-unicode", `{"question":"private-invalid-unicode\ud800"}`))
			case "invalid-unicode":
				if !strings.Contains(last.Content, "question arguments must be UTF-8") {
					t.Errorf("expected ask_user to reject the lone surrogate, got %s", last.Content)
				}
				write("", questions[0])
			case "root-free":
				write("", questions[1])
			case "root-options":
				write("", worktreeTask("branch-task", `{"prompt":"branch"}`))
			case "branch-task":
				write("root complete")
			}
		case "branch":
			if last.Role == providerapi.RoleTool {
				write("branch complete")
			} else {
				write("", worktreeTask("leaf-task", `{"prompt":"leaf"}`))
			}
		case "leaf":
			switch last.ToolCallID {
			case "":
				write("", questions[2])
			case "leaf-single":
				write("", questions[3])
			case "leaf-multiple":
				write("leaf complete")
			}
		default:
			t.Errorf("unexpected fake provider input %q", user)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	writeTaskTreeConfig(t, config, provider.URL, schedulerChat(2, 3, 16, 24))
	log, l := session.NewMemoryTreeLog(), newTestListener()
	c := startTestCore(t, config, l, log, openNative)
	connect := func() *localipc.Client { return versionedPeer(t, l, 4, "tree", localipc.HumanInteractions) }
	a, b, observer := connect(), connect(), connect()
	start := resultWire[localipc.StartTurnResult](t, callWire(t, a, "start", "start_turn",
		localipc.StartTurnParams{Workspace: dir, Input: "root"}), "start")
	deadline := time.Now().Add(5 * time.Second)
	for len(taskTreeView(t, c, start.TreeID).Pending) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("Native root did not produce a pending question")
		}
		time.Sleep(time.Millisecond)
	}
	// Follow the first request independently of the starting client.
	boundary := subscribeWire(t, observer, "progress", start.TreeID, 0)
	var item localipc.Pending
	if boundary.Mode == "snapshot" {
		view := readWire(t, observer).(localipc.Snapshot).View
		if len(view.Pending) != 0 {
			item = view.Pending[0]
		}
	}
	for i, expected := range answers {
		if i > 0 || item.ID == "" {
			item = readInteractionEvent(t, observer, interactionRequested)
		}
		if i == 0 {
			_ = a.Close()
			another := connect()
			result := subscribeWire(t, another, strings.Repeat("s", 64), start.TreeID, 0)
			if result.Mode != "snapshot" {
				t.Fatalf("old cursor returned %q, want snapshot", result.Mode)
			}
			view := readWire(t, another).(localipc.Snapshot).View
			if len(view.Pending) != 1 || view.Pending[0] != item {
				t.Fatalf("snapshot pending = %v, want %v", view.Pending, item)
			}
			resultWire[localipc.Empty](t, callWire(t, another, "unsubscribe", "unsubscribe",
				localipc.UnsubscribeParams{SubscriptionID: strings.Repeat("s", 64)}), "unsubscribe")
			_ = another.Close()
			a = connect()
		}
		p := localipc.InteractionParams{TreeID: start.TreeID, TaskID: item.TaskID, Kind: item.Kind, ID: item.ID}
		detail := resultWire[localipc.InteractionResult](t, callWire(t, b, "get", localipc.GetInteraction, p), "get").Interaction
		wantDepth := 1
		if i >= 2 {
			wantDepth = 3
		}
		if detail.RunID != start.RunID || detail.Question != prompts[i] || len(detail.Lineage) != wantDepth ||
			detail.Lineage[0].TaskID != start.TreeID || detail.Lineage[wantDepth-1].TaskID != p.TaskID ||
			*detail.Multiple != (i == 3) {
			t.Fatalf("detail %d = %+v", i, detail)
		}
		method, payload := answerParams(p, expected)
		firstID, secondID := "first-"+p.ID, "second-"+p.ID
		if i == 1 {
			if err := a.Send(firstID, method, payload); err != nil {
				t.Fatal(err)
			}
			_ = a.Close()
			if got := readInteractionEvent(t, observer, interactionAnswered); got != item {
				t.Fatalf("committed answer = %v, want %v", got, item)
			}
			resultWire[localipc.Empty](t, callWire(t, b, firstID, method, payload), firstID)
			a = connect()
		} else {
			_, otherPayload := answerParams(p, otherAnswers[i])
			if err := a.Send(firstID, method, payload); err != nil {
				t.Fatal(err)
			}
			if err := b.Send(secondID, method, otherPayload); err != nil {
				t.Fatal(err)
			}
			left, right := readWire(t, a), readWire(t, b)
			if _, ok := right.(localipc.Result); ok {
				left, right, firstID, secondID = right, left, secondID, firstID
				expected, payload = otherAnswers[i], otherPayload
			}
			resultWire[localipc.Empty](t, left, firstID)
			if right != (localipc.Error{RequestID: secondID, Code: string(errInteractionNotPending)}) {
				t.Fatalf("second decision = %#v", right)
			}
			resultWire[localipc.Empty](t, callWire(t, b, firstID, method, payload), firstID)
		}
		_, altered := answerParams(p, "another answer")
		if got := callWire(t, a, firstID, method, altered); got != (localipc.Error{RequestID: firstID, Code: "request_id_conflict"}) {
			t.Fatalf("changed same-ID answer = %#v", got)
		}
		alteredMethod, altered := answerParams(localipc.InteractionParams{TreeID: p.TreeID, TaskID: p.TaskID, Kind: localipc.ApprovalKind, ID: p.ID}, "allow")
		if got := callWire(t, a, firstID, alteredMethod, altered); got != (localipc.Error{RequestID: firstID, Code: "request_id_conflict"}) {
			t.Fatalf("changed same-ID method = %#v", got)
		}
		result := <-results
		if result.ToolCallID != questions[i].ID || result.Content != expected {
			t.Fatalf("provider result %d = %+v, want %q", i, result, expected)
		}
	}
	_ = observer.Close()
	awaitTurn(t, l, start, completed)
	var requests, answered, starts, ends int
	for _, row := range readTree(t, log, start.TreeID) {
		if strings.Contains(string(row.Payload), "private-") || strings.Contains(string(row.Payload), "private ") {
			t.Fatalf("display text in v2 row %d (%s)", row.Seq, row.Type)
		}
		switch row.Type {
		case interactionRequested:
			requests++
		case interactionAnswered:
			answered++
		case driverOutput:
			record, err := decodeTreeRecord(row)
			if err != nil {
				t.Fatal(err)
			}
			e := record.(outputRecord).Event
			if e.Tool == "ask_user" && e.Type == "tool_start" {
				starts++
			}
			if e.Tool == "ask_user" && e.Type == "tool_end" {
				ends++
			}
		}
	}
	if requests != 4 || answered != 4 || starts != 6 || ends != 6 || len(results) != 0 {
		t.Fatalf("requests=%d answered=%d starts=%d ends=%d extra results=%d", requests, answered, starts, ends, len(results))
	}
}

func questionJSON(question string, options []string, multiple bool) string {
	body, _ := json.Marshal(struct {
		Question string   `json:"question"`
		Options  []string `json:"options,omitempty"`
		Multiple bool     `json:"multiple,omitempty"`
	}{question, options, multiple})
	return string(body)
}

func readInteractionEvent(t *testing.T, client *localipc.Client, kind string) localipc.Pending {
	t.Helper()
	for {
		e := readWire(t, client).(localipc.Event).Event
		if e.Type == runFinished {
			t.Fatalf("run ended before %s: %s", kind, e.Payload)
		}
		if e.Type == kind {
			record, err := decodeTreeRecord(session.TreeEvent{Type: kind, Payload: e.Payload})
			if err != nil {
				t.Fatal(err)
			}
			switch row := record.(type) {
			case interactionRequestRecord:
				return row.pending()
			case interactionAnswerRecord:
				return row.pending()
			}
		}
	}
}
