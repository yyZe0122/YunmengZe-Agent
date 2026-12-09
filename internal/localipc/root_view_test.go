package localipc

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

type rootViewTestHost struct {
	fakeHost
	query func(RootViewParams) RootViewResult
}

func (h *rootViewTestHost) RootView(p RootViewParams) (RootViewResult, error) {
	h.calls.Add(1)
	return h.query(p), nil
}

func writeRootViewRequest(t *testing.T, peer net.Conn, instance, params string) {
	t.Helper()
	field := ""
	if params != "" {
		field = `,"params":` + params
	}
	raw := fmt.Sprintf(`{"kind":"request","instance_id":%q,"request_id":"query","method":"root_view"%s}`, instance, field)
	writePeer(t, peer, framedPayload([]byte(raw)))
}

func testRootView() RootViewResult {
	return RootViewResult{RootView: RootViewSnapshot{
		TreeID: testTree, RunID: otherTree, StartSeq: 1, HeadSeq: 2, State: "running",
		Selection: HandoffSelection{
			Driver: "acp", Provider: "fixture", Model: "fixture/model", Role: "general",
			RequestedMode: "agent", Mode: "agent", Permission: 7, BackendRef: " 线程 <>&🙂 ",
		},
		TreeState: []TreeNode{{TaskID: testTree, State: "waiting"}},
		Pending:   []Pending{{Kind: QuestionKind, ID: "2", TaskID: testTree}},
	}}
}

func TestRootViewRequiresVersionAndBilateralCapability(t *testing.T) {
	if server, err := NewServer(testInstance, []string{RootView}, &fakeHost{}); server != nil || err == nil {
		t.Fatalf("NewServer without the root_view host = %v, %v", server, err)
	}
	for _, tc := range []struct {
		name           string
		minor          uint32
		server, client []string
	}{
		{"1.6 with both offers", 6, []string{RootView}, []string{RootView}},
		{"1.7 with only the server offer", 7, []string{RootView}, nil},
		{"1.7 with only the client offer", 7, nil, []string{RootView}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &rootViewTestHost{query: func(RootViewParams) RootViewResult { return testRootView() }}
			s := testServer(t, host, tc.server...)
			peer, _ := startPeer(t, s, nil)
			wire := &byteCountingConn{Conn: peer}
			client, err := NewClient(wire, Hello{Major: 1, Minor: tc.minor, Capabilities: tc.client})
			if err != nil {
				t.Fatal(err)
			}
			if ack := client.Negotiated(); ack.Minor != tc.minor || slices.Contains(ack.Capabilities, RootView) {
				t.Fatalf("negotiated unsupported root_view: %+v", ack)
			}
			initial := wire.written
			if err := client.RootView("query", RootViewParams{}); err != (Error{RequestID: "query", Code: "unsupported_command"}) ||
				wire.written != initial {
				t.Fatalf("unsupported client query returned %v and wrote %d bytes", err, wire.written-initial)
			}
			for _, params := range []string{`{"workspace":"/work","tree_id":"` + testTree + `"}`, `{"tree_id":2,"tree_id":true}`, `[]`, `null`, ""} {
				writeRootViewRequest(t, peer, testInstance, params)
				mustError(t, readPeer(t, peer), "query", "unsupported_command")
				writeRootViewRequest(t, peer, otherTree, params)
				mustError(t, readPeer(t, peer), "query", "instance_changed")
			}
			if host.calls.Load() != 0 || len(s.writes) != 0 {
				t.Fatal("unsupported query reached the host or registered a write receipt")
			}
			sendClient(t, client, "ping", methodPing, Empty{})
			if got := mustClientRead(t, client); got != (Result{RequestID: "ping", Value: Empty{}}) {
				t.Fatalf("ping after root_view gate = %#v", got)
			}
		})
	}
	// An old or faulty peer might advertise the name at the wrong minor.
	_, client, err := handshakeWithTestPeer(t, Hello{Major: 1, Minor: 7, Capabilities: []string{RootView}},
		mustEncode(t, HelloAck{Major: 1, Minor: 6, InstanceID: testInstance, Capabilities: []string{RootView}}))
	if err != nil {
		t.Fatal(err)
	}
	wire := &byteCountingConn{Conn: client.wire.Conn}
	client.wire.Conn = wire
	if err := client.RootView("query", RootViewParams{"/work", testTree}); err != (Error{RequestID: "query", Code: "unsupported_command"}) ||
		wire.written != 0 {
		t.Fatalf("minor 6 acknowledgement allowed root_view: err=%v, bytes=%d", err, wire.written)
	}
}

func TestRootViewStrictRequests(t *testing.T) {
	host := &rootViewTestHost{query: func(RootViewParams) RootViewResult { return testRootView() }}
	s := testServer(t, host, RootView)
	valid := `"workspace":"/work","tree_id":"` + testTree + `"`
	for _, raw := range []string{
		"", `null`, `[]`, `{}`, `{"workspace":"/work"}`, `{"tree_id":"` + testTree + `"}`,
		`{"workspace":"/work","tree_id":"` + strings.ToUpper(testTree) + `"}`,
		`{"workspace":"/work","tree_id":"short"}`,
		`{"workspace":"\ud800","tree_id":"` + testTree + `"}`,
		`{"workspace":null,"tree_id":"` + testTree + `"}`,
		`{` + valid + `,"workspace":"/again"}`, `{` + valid + `,"tree_id":"` + testTree + `"}`,
		`{` + valid + `,"run_id":"extra"}`,
	} {
		peer, _ := startPeer(t, s, nil)
		if _, err := NewClient(peer, Hello{Major: 1, Minor: 7, Capabilities: []string{RootView}}); err != nil {
			t.Fatal(err)
		}
		writeRootViewRequest(t, peer, otherTree, raw)
		mustError(t, readPeer(t, peer), "query", "instance_changed")
		writeRootViewRequest(t, peer, testInstance, raw)
		mustError(t, readPeer(t, peer), "", "protocol_error")
	}
	if host.calls.Load() != 0 {
		t.Fatal("malformed query reached the host")
	}
	req := Request{InstanceID: testInstance, RequestID: "query", Method: RootView, Params: RootViewParams{"/目录", testTree}}
	requireFrameRoundTrip(t, req, req)
	for _, params := range []any{RootViewParams{"/work", "bad"}, RootViewParams{"\xff", testTree}, json.RawMessage("{" + valid + "}")} {
		req.Params = params
		requireRejectedFrame(t, req, func(err error) bool { return err != nil })
	}
}

func TestRootViewStrictResult(t *testing.T) {
	view := testRootView()
	frame := Result{RequestID: "view", Value: view}
	encoded := mustEncode(t, frame)
	if got := mustRead(t, bytes.NewReader(encoded)); !reflect.DeepEqual(got, frame) {
		t.Fatalf("root view round trip = %#v, want %#v", got, frame)
	}
	payload := string(encoded[frameHeaderSize:])
	for _, field := range []string{"tree_id", "root_id", "state", "interaction", "handoff", "source", "root_view"} {
		raw := strings.Replace(payload, `"value":{`, `"value":{"`+field+`":{},`, 1)
		if _, err := decodeFrame([]byte(raw)); err == nil {
			t.Fatalf("root view accepted second result field %q", field)
		}
	}
	for _, change := range [][2]string{
		{`"run_id":"` + otherTree + `"`, `"run_id":"bad"`},
		{`"start_seq":"1"`, `"start_seq":"0"`},
		{`"start_seq":"1"`, `"start_seq":"01"`},
		{`"start_seq":"1"`, `"start_seq":1`},
		{`"head_seq":"2"`, `"head_seq":"0"`},
		{`"state":"running"`, `"state":"waiting"`},
		{`"state":"running"`, `"state":"completed"`},
		{`"state":"running"`, `"state":"failed"`},
		{`"state":"running"`, `"state":"cancelled"`},
		{`"state":"running"`, `"state":"running","handoff_state":""`},
		{`"state":"running"`, `"state":"running","handoff_state":"broken"`},
		{`"state":"running"`, `"state":"running","handoff_state":"unconfirmed"`},
		{`"effective_permission":7`, `"effective_permission":16`},
		{`"effective_permission":7,"backend_ref":`, `"effective_permission":7,"attempted_ref":`},
		{`"driver":"acp"`, `"driver":"acp","driver":"acp"`},
		{`"parent_task_id":""`, `"parent_task_id":"` + testTree + `"`},
		{`"kind":"question"`, `"kind":"message"`},
		{`"tree_state":[`, `"tree_state":[null,`},
		{`"pending":[`, `"pending":[null,`},
		{`"text":""`, `"text":"\ud800"`},
		{`"text":"","truncated":false`, `"text":""`},
		{`"text":"","truncated":false`, `"text":"","truncated":false,"task_id":"extra"`},
		{`"text":""`, `"text":"` + strings.Repeat("x", maxRootReplyBytes+1) + `"`},
	} {
		raw := strings.Replace(payload, change[0], change[1], 1)
		if raw == payload {
			t.Fatalf("fixture has no %s", change[0])
		}
		if _, err := decodeFrame([]byte(raw)); err == nil {
			t.Fatalf("accepted malformed root view field %s", change[0])
		}
	}
	view.RootView.TreeState, view.RootView.Pending = nil, nil
	raw := string(mustEncode(t, Result{RequestID: "view", Value: &view})[frameHeaderSize:])
	if !strings.Contains(raw, `"tree_state":[],"pending":[],"root_reply":{"text":"","truncated":false}`) ||
		strings.Contains(raw, "handoff_state") {
		t.Fatalf("empty root view = %s", raw)
	}
	for _, valid := range []struct {
		state, handoff string
	}{
		{"running", HandoffPending},
		{"completed", HandoffApplied},
		{"failed", HandoffUnconfirmed},
		{"cancelled", HandoffUnconfirmed},
	} {
		terminal := testRootView()
		terminal.RootView.State = valid.state
		terminal.RootView.HandoffState = valid.handoff
		if valid.state != "running" {
			terminal.RootView.TreeState = []TreeNode{{TaskID: testTree, State: valid.state}}
			terminal.RootView.Pending = []Pending{}
		}
		f := Result{RequestID: "view", Value: terminal}
		if got := mustRead(t, bytes.NewReader(mustEncode(t, f))); !reflect.DeepEqual(got, f) {
			t.Fatalf("valid %s/%s root view round trip = %#v", valid.state, valid.handoff, got)
		}
	}
	terminal := testRootView()
	terminal.RootView.State = "completed"
	terminal.RootView.TreeState = []TreeNode{{TaskID: testTree, State: "completed"}}
	terminal.RootView.Pending = nil
	terminalPayload := string(mustEncode(t, Result{RequestID: "view", Value: terminal})[frameHeaderSize:])
	for _, change := range [][2]string{
		{`"state":"completed"`, `"state":"completed","handoff_state":"pending"`},
		{`"state":"completed"`, `"state":"completed","handoff_state":"unconfirmed"`},
		{`"state":"completed"`, `"state":"failed","handoff_state":"pending"`},
		{`"state":"completed"`, `"state":"cancelled","handoff_state":"pending"`},
	} {
		raw := strings.Replace(terminalPayload, change[0], change[1], 1)
		if _, err := decodeFrame([]byte(raw)); err == nil {
			t.Fatalf("accepted contradictory root view handoff state %s", change[1])
		}
	}
}

func TestRootViewBoundedFrameAndRepeatedQueryID(t *testing.T) {
	want := testRootView()
	v := &want.RootView
	v.HeadSeq = math.MaxInt64 - 1
	v.RootReply = RootReply{Text: strings.Repeat("\x01", maxRootReplyBytes-3) + "界", Truncated: true}
	for i := 1; i < maxRootViewNodes; i++ {
		id := fmt.Sprintf("%032x", i)
		v.TreeState = append(v.TreeState, TreeNode{TaskID: id, ParentTaskID: testTree, State: "waiting"})
		v.Pending = append(v.Pending, Pending{Kind: ApprovalKind, ID: fmt.Sprint(math.MaxInt64 - int64(i) - 2), TaskID: id})
	}
	id := strings.Repeat("q", maxRequestID)
	base := len(mustEncode(t, Result{RequestID: id, Value: want})) - frameHeaderSize
	room := MaxPayloadBytes - base
	v.Selection.Model += strings.Repeat("<", room/6) + strings.Repeat("x", room%6)
	exact := mustEncode(t, Result{RequestID: id, Value: want})
	if len(exact)-frameHeaderSize != MaxPayloadBytes {
		t.Fatalf("actual frame size = %d", len(exact)-frameHeaderSize)
	}
	second := want
	second.RootView.HeadSeq++
	oversize := second
	oversize.RootView.Selection.Model += "<"
	badID := testRootView()
	badID.RootView.TreeID = otherTree
	badID.RootView.State = "completed"
	badID.RootView.TreeState = []TreeNode{{TaskID: otherTree, State: "completed"}}
	badID.RootView.Pending = nil
	mustEncode(t, Result{RequestID: id, Value: badID})
	badReply := want
	badReply.RootView.RootReply.Text = "\xff"
	tooMany := want
	tooMany.RootView.TreeState = append(slices.Clone(v.TreeState), TreeNode{TaskID: otherTree, ParentTaskID: testTree, State: "waiting"})
	duplicate := want
	duplicate.RootView.Pending = slices.Clone(v.Pending)
	duplicate.RootView.Pending[1].TaskID = testTree
	terminalPending := testRootView()
	terminalPending.RootView.State = "completed"
	runningUnconfirmed := testRootView()
	runningUnconfirmed.RootView.HandoffState = HandoffUnconfirmed
	completedPendingHandoff := testRootView()
	completedPendingHandoff.RootView.State = "completed"
	completedPendingHandoff.RootView.HandoffState = HandoffPending
	completedPendingHandoff.RootView.TreeState = []TreeNode{{TaskID: testTree, State: "completed"}}
	completedPendingHandoff.RootView.Pending = nil
	completedUnconfirmed := completedPendingHandoff
	completedUnconfirmed.RootView.HandoffState = HandoffUnconfirmed
	for _, invalid := range []RootViewResult{badReply, tooMany, duplicate, terminalPending, runningUnconfirmed, completedPendingHandoff, completedUnconfirmed} {
		requireRejectedFrame(t, Result{RequestID: id, Value: invalid}, func(err error) bool {
			return err != nil && !errors.Is(err, ErrFrameSize)
		})
	}

	params := RootViewParams{Workspace: "/work", TreeID: testTree}
	responses := make(chan RootViewResult, 8)
	for _, r := range []RootViewResult{want, second, oversize, badID, duplicate, terminalPending, runningUnconfirmed, completedUnconfirmed} {
		responses <- r
	}
	host := &rootViewTestHost{query: func(p RootViewParams) RootViewResult {
		if p != params {
			t.Errorf("query params = %+v, want %+v", p, params)
		}
		return <-responses
	}}
	s := testServer(t, host, RootView)
	peer, _ := startPeer(t, s, nil)
	client, err := NewClient(peer, Hello{Major: 1, Minor: 7, Capabilities: []string{RootView}})
	if err != nil {
		t.Fatal(err)
	}
	sendClient(t, client, id, methodCancelRun, RunParams{TreeID: testTree, RunID: otherTree})
	if got := mustClientRead(t, client); got != (Result{RequestID: id, Value: Empty{}}) {
		t.Fatalf("write fixture receipt = %#v", got)
	}
	for _, expected := range []RootViewResult{want, second} {
		sendClient(t, client, id, RootView, params)
		if err := peer.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
			t.Fatal(err)
		}
		var header [frameHeaderSize]byte
		if _, err := io.ReadFull(peer, header[:]); err != nil {
			t.Fatal(err)
		}
		if n := binary.BigEndian.Uint32(header[:]); n != MaxPayloadBytes {
			t.Fatalf("root_view payload size = %d", n)
		}
		frame, err := readBody(peer, header, decodeFrame)
		result, ok := frame.(Result)
		if err != nil || !ok || result.RequestID != id {
			t.Fatalf("bounded reply = %T, %v", frame, err)
		}
		got := result.Value.(RootViewResult).RootView
		if got.HeadSeq != expected.RootView.HeadSeq || got.Selection != v.Selection ||
			got.RootReply != v.RootReply || !slices.Equal(got.Pending, v.Pending) || !slices.Equal(got.TreeState, v.TreeState) {
			t.Fatal("root_view changed, truncated or cached the committed result")
		}
	}
	for _, code := range []string{"receipt_too_large", "invalid_result", "invalid_result", "invalid_result", "invalid_result", "invalid_result"} {
		sendClient(t, client, id, RootView, params)
		mustError(t, mustClientRead(t, client), id, code)
	}
	if len(s.writes) != 1 || host.calls.Load() != 9 {
		t.Fatalf("write receipts = %d, host calls = %d", len(s.writes), host.calls.Load())
	}
}
