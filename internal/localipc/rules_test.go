package localipc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

const emptyRulesRequest = `{"kind":"request","instance_id":"` + testInstance + `","request_id":"empty-query","method":"turn_rules","params":{}}`

type rulesTestHost struct {
	fakeHost
	queries atomic.Int32
}

func (h *rulesTestHost) TurnRules(p TurnRulesParams) (TurnRulesResult, error) {
	h.queries.Add(1)
	if p.AfterSeq != 0 {
		return TurnRulesResult{}, nil
	}
	return TurnRulesResult{{TaskID: p.TreeID, StartSeq: 12, State: "applied", Rules: json.RawMessage(`{"test":"summary"}`)}}, nil
}

func TestTurnRulesNegotiatesPerConnection(t *testing.T) {
	host := &rulesTestHost{}
	server := testServer(t, host, TurnRules, TurnSelection)
	negotiatedPeer, _ := startPeer(t, server, nil)
	negotiated, err := NewClient(negotiatedPeer, Hello{Major: 1, Minor: 2, Capabilities: []string{TurnRules}})
	if err != nil || !negotiated.Negotiated().supportsTurnRules() {
		t.Fatalf("negotiated client = %v, %v", negotiated, err)
	}
	p := TurnRulesParams{TreeID: testTree, RunID: testInstance}
	for _, test := range []struct {
		name   string
		server *Server
		hello  Hello
	}{
		{"1.0", server, Hello{Major: 1, Minor: 0, Capabilities: []string{TurnRules}}},
		{"1.1", server, Hello{Major: 1, Minor: 1, Capabilities: []string{TurnRules, TurnSelection}}},
		{"server offer only", server, Hello{Major: 1, Minor: 2}},
		{"client offer only", testServer(t, host), Hello{Major: 1, Minor: 2, Capabilities: []string{TurnRules}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, _ := startPeer(t, test.server, nil)
			client, err := NewClient(peer, test.hello)
			if err != nil || client.Negotiated().supportsTurnRules() {
				t.Fatalf("unnegotiated client = %v, %v", client, err)
			}
			if err := client.Send("query", TurnRules, p); err != (Error{RequestID: "query", Code: "unsupported_command"}) {
				t.Fatalf("send = %v", err)
			}
			writePeer(t, peer, mustEncode(t, Request{InstanceID: testInstance, RequestID: "query", Method: TurnRules, Params: p}))
			mustError(t, readPeer(t, peer), "query", "unsupported_command")
			writePeer(t, peer, framedPayload([]byte(emptyRulesRequest)))
			mustError(t, readPeer(t, peer), "empty-query", "unsupported_command")
			sendClient(t, client, "status", methodStatus, RunParams{TreeID: p.TreeID, RunID: p.RunID})
			if got := mustClientRead(t, client); got != (Result{RequestID: "status", Value: StatusResult{State: "running"}}) {
				t.Fatalf("status = %#v", got)
			}
		})
	}
	if host.queries.Load() != 0 {
		t.Fatal("unnegotiated query reached the host")
	}
	sendClient(t, negotiated, "query", TurnRules, p)
	result := mustClientRead(t, negotiated).(Result).Value.(TurnRulesResult)
	if len(result) != 1 || result[0].StartSeq != 12 || result[0].TaskID != p.TreeID || result[0].State != "applied" {
		t.Fatalf("query result = %#v", result)
	}
	p.AfterSeq = result[0].StartSeq
	sendClient(t, negotiated, "query", TurnRules, p)
	result = mustClientRead(t, negotiated).(Result).Value.(TurnRulesResult)
	if result == nil || len(result) != 0 || host.queries.Load() != 2 {
		t.Fatalf("end of rules = %#v, host queries %d", result, host.queries.Load())
	}
}

func TestTurnRulesRejectsMissingParamsAfterNegotiation(t *testing.T) {
	host := &rulesTestHost{}
	server := testServer(t, host, TurnRules)
	peer, done := startPeer(t, server, nil)
	client, err := NewClient(peer, Hello{Major: 1, Minor: 2, Capabilities: []string{TurnRules}})
	if err != nil || !client.Negotiated().supportsTurnRules() {
		t.Fatalf("negotiated client = %v, %v", client, err)
	}
	writePeer(t, peer, framedPayload([]byte(emptyRulesRequest)))
	mustError(t, readPeer(t, peer), "", "protocol_error")
	mustPeerClosed(t, peer)
	if err := awaitValue(t, done); err != (Error{Code: "protocol_error"}) || host.queries.Load() != 0 {
		t.Fatalf("serve error = %v, host queries = %d", err, host.queries.Load())
	}
}

func TestTurnRulesStrictDecimalCursorAndResults(t *testing.T) {
	const prefix = `{"kind":"request","instance_id":"` + testInstance + `","request_id":"query","method":"turn_rules","params":{"tree_id":"` + testTree + `","run_id":"` + testInstance + `"`
	for _, invalid := range []string{``, `,"after_seq":0`, `,"after_seq":null`, `,"after_seq":"00"`, `,"after_seq":"-1"`,
		`,"after_seq":"9223372036854775808"`, `,"after_seq":"0","after_seq":"1"`, `,"after_seq":"0","extra":0`} {
		frame, err := decodeFrame([]byte(prefix + invalid + `}}`))
		if err == nil {
			_, err = decodeTurnRulesParams(frame.(Request).Params.(object))
		}
		if err == nil {
			t.Errorf("accepted invalid rules request %s", invalid)
		}
	}
	for _, invalid := range []TurnRulesParams{
		{TreeID: testTree, RunID: testInstance, AfterSeq: -1}, {TreeID: testTree}, {RunID: testInstance},
	} {
		req := Request{InstanceID: testInstance, RequestID: "query", Method: TurnRules, Params: invalid}
		if _, err := EncodeFrame(req); err == nil {
			t.Errorf("encoded invalid rules params %+v", invalid)
		}
	}
	for _, invalid := range []string{
		`[{"task_id":"task","start_seq":1,"state":"unrecorded"}]`,
		`[{"task_id":"task","start_seq":"0","state":"unrecorded"}]`,
		`[{"task_id":"task","start_seq":"1","state":"unrecorded","rules":{}}]`,
		`[{"task_id":"task","start_seq":"1","state":"prepared","rules":null}]`,
		`[{"task_id":"task","start_seq":"1","state":"prepared"}]`,
		`[{"task_id":"task","start_seq":"1","state":"unrecorded"},{"task_id":"task","start_seq":"2","state":"unrecorded"}]`,
		`[null]`,
	} {
		if _, err := decodeFrame([]byte(`{"kind":"result","request_id":"query","value":` + invalid + `}`)); err == nil {
			t.Errorf("accepted invalid rules result %s", invalid)
		}
	}
	encoded := mustEncode(t, Result{RequestID: "query", Value: TurnRulesResult{{TaskID: testTree, State: RulesUnrecorded, StartSeq: 9007199254740993}}})
	if !strings.Contains(string(encoded[frameHeaderSize:]), `"start_seq":"9007199254740993"`) {
		t.Fatalf("wire result lost its decimal string cursor: %s", encoded[frameHeaderSize:])
	}
}

type testRulesDetail struct {
	CommandError
	detail string
}

func (e testRulesDetail) Unwrap() error         { return e.CommandError }
func (e testRulesDetail) CommandDetail() string { return e.detail }

func TestRulesErrorReceiptBoundsAndCapability(t *testing.T) {
	const id = "bad-rules"
	const private = "private host diagnostic"
	detail := "project AGENTS.md: line 1: " + strings.Repeat("界🙂<\n", maxReceiptBytes)
	host := &rulesTestHost{fakeHost: fakeHost{start: func(p StartTurnParams) (StartTurnResult, error) {
		if p.Input == "other" {
			return StartTurnResult{}, fmt.Errorf("%w: %s", CommandError("engine_error"), private)
		}
		return StartTurnResult{}, testRulesDetail{CommandError("rules_error"), detail}
	}}}
	server := testServer(t, host, TurnRules)
	oldPeer, _ := startPeer(t, server, nil)
	old, err := NewClient(oldPeer, Hello{Major: 1, Minor: 1, Capabilities: []string{TurnRules}})
	if err != nil {
		t.Fatal(err)
	}
	params := StartTurnParams{Workspace: "w", Input: "bad"}
	sendClient(t, old, id, methodStartTurn, params)
	if got := mustClientRead(t, old); got != (Error{RequestID: id, Code: "rules_error"}) {
		t.Fatalf("legacy receipt = %#v", got)
	}
	_ = old.Close()

	peer, _ := startPeer(t, server, nil)
	client, err := NewClient(peer, Hello{Major: 1, Minor: 2, Capabilities: []string{TurnRules}})
	if err != nil {
		t.Fatal(err)
	}
	sendClient(t, client, id, methodStartTurn, params)
	if err := peer.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatal(err)
	}
	var received bytes.Buffer
	reply := mustError(t, mustRead(t, io.TeeReader(peer, &received)), id, "rules_error")
	if received.Len() > maxReceiptBytes || host.calls.Load() != 1 || len(reply.Detail) <= len("project AGENTS.md: line 1: ") ||
		len(reply.Detail) >= len(detail) || !utf8.ValidString(reply.Detail) || !strings.HasPrefix(detail, reply.Detail) {
		t.Fatalf("detailed receipt = %#v (%d bytes, %d host calls)", reply, received.Len(), host.calls.Load())
	}
	_, extra := utf8.DecodeRuneInString(detail[len(reply.Detail):])
	reply.Detail = detail[:len(reply.Detail)+extra]
	if len(mustEncode(t, reply)) <= maxReceiptBytes {
		t.Fatal("the receipt could have kept another code point")
	}

	sendClient(t, client, "other", methodStartTurn, StartTurnParams{Input: "other"})
	if got := mustClientRead(t, client); got != (Error{RequestID: "other", Code: "engine_error"}) {
		t.Fatalf("internal error receipt = %#v", got)
	}
}

func TestCommandErrorDetailWireShape(t *testing.T) {
	for _, invalid := range []string{
		`"request_id":"write","code":"rules_error","detail":""`,
		`"request_id":"write","code":"rules_error","detail":null`,
		`"request_id":"write","code":"rules_error","detail":1`,
		`"code":"protocol_error","detail":"unexpected"`,
		`"code":"version_mismatch","supported_major":1,"detail":"unexpected"`,
		`"request_id":"write","code":"rules_error","detail":"` + "\xff" + `"`,
	} {
		if _, err := decodeFrame([]byte(`{"kind":"error",` + invalid + `}`)); err == nil {
			t.Errorf("accepted invalid error %q", invalid)
		}
	}
	if _, err := EncodeFrame(Error{RequestID: "write", Code: "rules_error", Detail: "\xff"}); err != errFrameUTF8 {
		t.Fatalf("encoding invalid UTF-8 detail: %v", err)
	}
}
