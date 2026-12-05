package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func writeCoreRule(t *testing.T, root, relative, text string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func queryRules(t *testing.T, c *Core, run localipc.StartTurnResult, after int64) localipc.TurnRulesResult {
	t.Helper()
	rows, err := c.TurnRules(localipc.TurnRulesParams{TreeID: run.TreeID, RunID: run.RunID, AfterSeq: after})
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestCoreInvalidRulesStopBeforeOpenAndResume(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	backend := &countingDriver{caps: driver.Capabilities{Modes: []driver.Mode{driver.Agent}, Effects: driver.AllEffects, NativeResume: true}}
	log, l := session.NewMemoryTreeLog(), newTestListener()
	c, err := start(t.Context(), config, startOptions{
		listen: l.listen, log: log, drivers: []driverRegistration{{id: "fixture", backend: backend}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	p := localipc.StartTurnParams{Workspace: workspace, Input: "start", Driver: new("fixture")}
	writeCoreRule(t, workspace, ".starscode/AGENTS.md", "<!-- starscode:end -->")
	_, err = c.StartTurn(p)
	requireCode(t, err, "rules_error")
	if !strings.Contains(err.Error(), "project AGENTS.md: line 1") || backend.open.Load() != 0 || backend.run.Load() != 0 || len(c.trees) != 0 {
		t.Fatalf("invalid fresh rules touched a driver or tree: %v, opens %d, runs %d, trees %d", err, backend.open.Load(), backend.run.Load(), len(c.trees))
	}
	writeCoreRule(t, workspace, ".starscode/AGENTS.md", "accepted rules")
	start, err := c.StartTurn(p)
	if err != nil {
		t.Fatal(err)
	}
	awaitTurn(t, l, start, completed)
	before := readTree(t, log, start.TreeID)
	rows := queryRules(t, c, start, 0)
	var summary rulesRecord
	if len(rows) != 1 || rows[0].State != driver.RulesPrepared || json.Unmarshal(rows[0].Rules, &summary) != nil || summary.Delivery.Method != driver.DriverInput {
		t.Fatalf("external input summary = %+v", rows)
	}
	p.SessionID, p.Input = &start.TreeID, "resume"
	writeCoreRule(t, workspace, ".starscode/agents/index.json", `{"model":{"test/model":"rule-missing"}}`)
	_, err = c.StartTurn(p)
	requireCode(t, err, "rules_error")
	if backend.open.Load() != 1 || backend.resume.Load() != 0 || backend.run.Load() != 1 || len(readTree(t, log, start.TreeID)) != len(before) {
		t.Fatalf("bad resumed rules touched a driver or tree: opens %d, resumes %d, runs %d", backend.open.Load(), backend.resume.Load(), backend.run.Load())
	}
}

type rulesRecordingConn struct {
	net.Conn
	reader io.Reader
}

func (c rulesRecordingConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func TestCoreStartTurnRulesErrorDetailAcrossIPCVersions(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	writeCoreConfig(t, config, "http://127.0.0.1")
	const source = ".starscode/AGENTS.md"
	const end = "<!-- starscode:end -->"
	writeCoreRule(t, workspace, source, end)
	l := newTestListener()
	startTestCore(t, config, l, session.NewMemoryTreeLog(), func(context.Context, string, string, agent.OpenOptions) (workspaceEngine, error) {
		t.Error("invalid rules reached the Engine")
		return nil, errors.New("unexpected Engine")
	})
	const id = "bad-rules"
	params := localipc.StartTurnParams{Workspace: workspace, Input: "start"}
	exchange := func(minor uint32) localipc.Error {
		t.Helper()
		server, peer := net.Pipe()
		l.incoming <- server
		var received bytes.Buffer
		conn := rulesRecordingConn{Conn: peer, reader: io.TeeReader(peer, &received)}
		client, err := localipc.NewClient(conn, localipc.Hello{Major: 1, Minor: minor, Capabilities: []string{localipc.TurnRules}})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		received.Reset()
		frame := callWire(t, client, id, "start_turn", params)
		reply, ok := frame.(localipc.Error)
		if !ok || reply.RequestID != id || reply.Code != "rules_error" || received.Len() > 1<<10 {
			t.Fatalf("1.%d receipt = %#v (%d bytes)", minor, frame, received.Len())
		}
		if hasDetail := bytes.Contains(received.Bytes(), []byte(`"detail":`)); hasDetail != (minor == 2) {
			t.Fatalf("1.%d detail on wire = %t", minor, hasDetail)
		}
		return reply
	}
	first := exchange(2)
	if !strings.Contains(first.Detail, "project AGENTS.md: line 1: block end without an open block") ||
		strings.Contains(first.Detail, workspace) || !strings.Contains(first.Error(), first.Detail) {
		t.Fatalf("detail = %q", first.Detail)
	}
	writeCoreRule(t, workspace, source, "\n"+end)
	for _, minor := range []uint32{0, 1} {
		if got := exchange(minor); got.Detail != "" {
			t.Fatalf("1.%d reconnect detail = %q", minor, got.Detail)
		}
	}
	if got := exchange(2); got != first {
		t.Fatalf("1.2 reconnect after editing rules: %#v, want %#v", got, first)
	}
}

type rulesGatedEngine struct {
	workspaceEngine
	entered chan<- struct{}
}

func (e rulesGatedEngine) Run(ctx context.Context, id, text string, opts agent.RunOptions) (string, error) {
	close(e.entered)
	<-ctx.Done()
	return e.workspaceEngine.Run(ctx, id, text, opts)
}

func TestCoreRulesReceiptCommitAndCancellation(t *testing.T) {
	for _, scenario := range []string{"cancel before first request", "receipt unconfirmed", "provider error after receipt"} {
		t.Run(scenario, func(t *testing.T) {
			config, workspace := t.TempDir(), t.TempDir()
			writeCoreRule(t, config, "AGENTS.md", "root rules")
			var requests atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				http.Error(w, "fixture provider error", http.StatusBadRequest)
			}))
			t.Cleanup(provider.Close)
			writeCoreConfig(t, config, provider.URL)
			log, l := session.NewMemoryTreeLog(), newTestListener()
			var coreLog treeLog = log
			confirmed := make(chan struct{})
			if scenario == "receipt unconfirmed" {
				hook := logHook{TreeLog: log}
				hook.append = func(ctx context.Context, id string, seq int64, typ string, payload json.RawMessage) (session.TreeEvent, error) {
					if typ != rulesApplied {
						return log.AppendEvent(ctx, id, seq, typ, payload)
					}
					return session.TreeEvent{Seq: seq + 1, Type: typ, Payload: payload}, session.ErrTreeCommitUnknown
				}
				hook.confirm = func(ctx context.Context, id string, candidate session.TreeEvent) (session.TreeEvent, error) {
					if candidate.Type != rulesApplied {
						return log.ConfirmEvent(ctx, id, candidate)
					}
					close(confirmed)
					return session.TreeEvent{}, errors.New("fixture could not confirm receipt")
				}
				coreLog = hook
			}
			factory := openNative
			entered := make(chan struct{})
			if scenario == "cancel before first request" {
				factory = func(ctx context.Context, config, dir string, opts agent.OpenOptions) (workspaceEngine, error) {
					e, err := openNative(ctx, config, dir, opts)
					return rulesGatedEngine{e, entered}, err
				}
			}
			c := startTestCore(t, config, l, coreLog, factory)
			start, err := c.StartTurn(localipc.StartTurnParams{Workspace: workspace, Input: "one"})
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "cancel before first request":
				waitRuleSignal(t, entered)
				if err := c.CancelRun(localipc.RunParams{TreeID: start.TreeID, RunID: start.RunID}); err != nil {
					t.Fatal(err)
				}
				awaitTurn(t, l, start, cancelled)
				if rows := queryRules(t, c, start, 0); len(rows) != 1 || rows[0].State != driver.RulesPrepared || requests.Load() != 0 {
					t.Fatalf("cancelled run rules = %+v, requests = %d", rows, requests.Load())
				}
			case "receipt unconfirmed":
				waitRuleSignal(t, confirmed)
				_, err := c.TurnRules(localipc.TurnRulesParams{TreeID: start.TreeID, RunID: start.RunID})
				requireCode(t, err, errStorage)
				if rows := readTree(t, log, start.TreeID); len(rows) != 2 || requests.Load() != 0 {
					t.Fatalf("unconfirmed run committed %d rows and made %d requests", len(rows), requests.Load())
				}
			case "provider error after receipt":
				awaitTurn(t, l, start, failed)
				if rows := queryRules(t, c, start, 0); len(rows) != 1 || rows[0].State != driver.RulesApplied || requests.Load() != 1 {
					t.Fatalf("failed Provider run rules = %+v, requests = %d", rows, requests.Load())
				}
			}
		})
	}
}

func waitRuleSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for rules test signal")
	}
}

type rulesProviderRequest struct {
	selectionWireRequest
	reply chan providerapi.ToolCall
}

func nextRulesRequest(t *testing.T, requests <-chan rulesProviderRequest) rulesProviderRequest {
	t.Helper()
	select {
	case request := <-requests:
		return request
	case <-time.After(5 * time.Second):
		t.Fatal("missing fake Provider request")
		return rulesProviderRequest{}
	}
}

func checkDeliveredRules(t *testing.T, request rulesProviderRequest, row localipc.TurnRuleRecord, model, role, want string) {
	t.Helper()
	if request.Model != model || len(request.Messages) < 2 || !strings.Contains(request.Messages[1].Content, "Role: "+role+".") {
		t.Fatalf("selection on wire = %+v, want %s/%s", request, model, role)
	}
	_, tail, found := strings.Cut(request.Messages[0].Content, providerconfig.AgentsPreamble)
	text := providerconfig.AgentsPreamble + tail
	if !found || text != providerconfig.AgentsPreamble+want || row.State != driver.RulesApplied {
		t.Fatalf("rules on wire = %q, query = %+v, want %q", text, row, want)
	}
	var summary rulesRecord
	if err := json.Unmarshal(row.Rules, &summary); err != nil || summary.Bytes != len(text) || summary.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(text))) {
		t.Fatalf("recorded summary = %+v, %v", summary, err)
	}
}

func TestCoreNativeRulesFollowEachNodeAcrossConcurrentTreesAndResume(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	requests := make(chan rulesProviderRequest)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := rulesProviderRequest{reply: make(chan providerapi.ToolCall, 1)}
		if err := json.NewDecoder(r.Body).Decode(&request.selectionWireRequest); err != nil {
			t.Error(err)
			return
		}
		select {
		case requests <- request:
		case <-r.Context().Done():
			return
		}
		select {
		case call := <-request.reply:
			if call.Name != "" {
				writeSelectionReply(w, "", call)
			} else {
				writeSelectionReply(w, "done")
			}
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(provider.Close)
	writeSelectionConfig(t, config, fmt.Sprintf(`{
		"model":"router/vendor/chat","roles":["reviewer"],
		"provider":{"router":{"options":{"baseURL":%q},"models":{
			"vendor/chat":{"id":"wire-a"},"other":{"id":"wire-b"},"vendor/child":{"id":"wire-child"}
		}}},"chat":{"task":{"enabled":true},"skills":{"enabled":false},"compaction":{"enabled":false}},"mcp":{"enabled":false}}`, provider.URL))
	writeCoreRule(t, config, "AGENTS.md", "shared rules")
	project := filepath.Join(workspace, ".starscode")
	writeCoreRule(t, project, "agents/index.json", `{"model":{"router/vendor/chat":"rule-a","router/other":"rule-b","router/vendor/child":"rule-child"},
		"role":{"reviewer":"rule-review","general":"rule-general","explore":"rule-explore"}}`)
	for alias, text := range map[string]string{"a": "root A original", "b": "root B", "child": "leaf original", "review": "review rules", "general": "general rules", "explore": "explore rules"} {
		writeCoreRule(t, project, "agents/rule-"+alias+"/AGENTS.md", text)
	}
	const shared = "\n\n### global\nshared rules\n\n### project/model\n"
	const review = "\n\n### project/role\nreview rules"
	const explore = "\n\n### project/role\nexplore rules"
	log, l := session.NewMemoryTreeLog(), newTestListener()
	var engines atomic.Int32
	c := startTestCore(t, config, l, log, func(ctx context.Context, config, dir string, opts agent.OpenOptions) (workspaceEngine, error) {
		engines.Add(1)
		return openNative(ctx, config, dir, opts)
	})
	peer := versionedPeer(t, l, 2, localipc.TurnRules, localipc.TurnSelection)
	start := func(id string, p localipc.StartTurnParams) localipc.StartTurnResult {
		return resultWire[localipc.StartTurnResult](t, callWire(t, peer, id, "start_turn", p), id)
	}
	params := localipc.StartTurnParams{Workspace: workspace, Input: "start A", Role: new("reviewer")}
	a := start("root-a", params)
	firstA := nextRulesRequest(t, requests)
	rowA := queryRules(t, c, a, 0)[0]
	checkDeliveredRules(t, firstA, rowA, "wire-a", "reviewer", shared+"root A original"+review)
	writeCoreRule(t, project, "agents/rule-a/AGENTS.md", "root A edited")
	if again := start("root-a", params); again != a {
		t.Fatalf("same request ID returned a different run: %+v", again)
	}
	b := start("root-b", localipc.StartTurnParams{Workspace: workspace, Input: "start B", Model: new("router/other")})
	firstB := nextRulesRequest(t, requests)
	checkDeliveredRules(t, firstB, queryRules(t, c, b, 0)[0], "wire-b", "general", shared+"root B\n\n### project/role\ngeneral rules")
	firstB.reply <- providerapi.ToolCall{}
	firstA.reply <- providerapi.ToolCall{ID: "leaf-one", Name: "task", Arguments: `{"prompt":"first leaf call","model":"router/vendor/child","kind":"explore"}`}
	firstLeaf := nextRulesRequest(t, requests)
	firstLeafRow := queryRules(t, c, a, rowA.StartSeq)[0]
	checkDeliveredRules(t, firstLeaf, firstLeafRow, "wire-child", "explore", shared+"leaf original"+explore)
	firstLeaf.reply <- providerapi.ToolCall{}
	secondA := nextRulesRequest(t, requests)
	checkDeliveredRules(t, secondA, queryRules(t, c, a, 0)[0], "wire-a", "reviewer", shared+"root A original"+review)
	last := secondA.Messages[len(secondA.Messages)-1]
	var task struct {
		TaskID string `json:"task_id"`
	}
	if last.Role != providerapi.RoleTool || json.Unmarshal([]byte(last.Content), &task) != nil || task.TaskID != firstLeafRow.TaskID {
		t.Fatalf("task call did not return its bound leaf: %+v", last)
	}
	writeCoreRule(t, project, "agents/rule-child/AGENTS.md", "leaf edited")
	secondA.reply <- providerapi.ToolCall{ID: "leaf-two", Name: "task", Arguments: fmt.Sprintf(`{"prompt":"continue leaf","task_id":%q}`, task.TaskID)}
	secondLeaf := nextRulesRequest(t, requests)
	secondLeafRow := queryRules(t, c, a, firstLeafRow.StartSeq)[0]
	if secondLeafRow.TaskID != firstLeafRow.TaskID || secondLeafRow.StartSeq <= firstLeafRow.StartSeq {
		t.Fatalf("resumed leaf occurrences = %+v and %+v", firstLeafRow, secondLeafRow)
	}
	checkDeliveredRules(t, secondLeaf, secondLeafRow, "wire-child", "explore", shared+"leaf edited"+explore)
	secondLeaf.reply <- providerapi.ToolCall{}
	thirdA := nextRulesRequest(t, requests)
	checkDeliveredRules(t, thirdA, queryRules(t, c, a, 0)[0], "wire-a", "reviewer", shared+"root A original"+review)
	thirdA.reply <- providerapi.ToolCall{}
	awaitTurn(t, l, a, completed)
	awaitTurn(t, l, b, completed)
	advanced := start("root-a-continue", localipc.StartTurnParams{Workspace: workspace, SessionID: &a.TreeID, Input: "continue A"})
	nextA := nextRulesRequest(t, requests)
	checkDeliveredRules(t, nextA, queryRules(t, c, advanced, 0)[0], "wire-a", "reviewer", shared+"root A edited"+review)
	nextA.reply <- providerapi.ToolCall{}
	awaitTurn(t, l, advanced, completed)
	var receipts int
	for _, event := range readTree(t, log, a.TreeID) {
		if event.Type == rulesApplied {
			receipts++
		}
	}
	if receipts != 4 || engines.Load() != 1 || len(queryRules(t, c, a, secondLeafRow.StartSeq)) != 0 {
		t.Fatalf("tree A has %d receipts across its two rounds and children, Engine count %d", receipts, engines.Load())
	}
}
