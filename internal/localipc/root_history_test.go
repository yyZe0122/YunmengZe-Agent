package localipc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type rootHistoryTestHost struct {
	fakeHost
	reads atomic.Int32
	query func(context.Context, RootHistoryParams) (RootHistoryResult, error)
}

func (h *rootHistoryTestHost) RootHistory(ctx context.Context, p RootHistoryParams) (RootHistoryResult, error) {
	h.reads.Add(1)
	return h.query(ctx, p)
}

func (*rootHistoryTestHost) RootView(RootViewParams) (RootViewResult, error) {
	return testRootView(), nil
}

func writeHistoryRequest(t *testing.T, peer net.Conn, instance, params string) {
	t.Helper()
	field := ""
	if params != "" {
		field = `,"params":` + params
	}
	raw := fmt.Appendf(nil, `{"kind":"request","instance_id":%q,"request_id":"history","method":"root_history"%s}`, instance, field)
	writePeer(t, peer, framedPayload(raw))
}

func TestRootHistoryRequiresVersionAndBilateralCapability(t *testing.T) {
	if server, err := NewServer(testInstance, []string{RootHistory}, &fakeHost{}); server != nil || err == nil {
		t.Fatalf("advertised root_history with no query host: %v, %v", server, err)
	}
	for _, tc := range []struct {
		name           string
		minor          uint32
		offer, request []string
		want           []string
	}{
		{"1.6 both offers", 6, []string{RootHistory}, []string{RootHistory}, nil},
		{"server only", 7, []string{RootHistory}, nil, nil},
		{"client only", 7, nil, []string{RootHistory}, nil},
		{"old 1.7 TUI", 7, []string{RootHistory, RootView}, []string{RootView}, []string{RootView}},
		{"new TUI against old 1.7 Core", 7, []string{RootView}, []string{RootView, RootHistory}, []string{RootView}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &rootHistoryTestHost{}
			s := testServer(t, host, tc.offer...)
			peer, _ := startPeer(t, s, nil)
			wire := &byteCountingConn{Conn: peer}
			client, err := NewClient(wire, Hello{Major: 1, Minor: tc.minor, Capabilities: tc.request})
			if err != nil {
				t.Fatal(err)
			}
			if ack := client.Negotiated(); ack.Minor != tc.minor || !slices.Equal(ack.Capabilities, tc.want) {
				t.Fatalf("negotiated %+v, want minor %d and capabilities %v", ack, tc.minor, tc.want)
			}
			initial := wire.written
			if err := client.RootHistory("history", RootHistoryParams{Workspace: "\xff"}); err != (Error{RequestID: "history", Code: "unsupported_command"}) || wire.written != initial {
				t.Fatalf("unnegotiated request = %v, wrote %d bytes", err, wire.written-initial)
			}
			for _, raw := range []string{"", `null`, `[]`, `{"head_seq":"0","head_seq":"1"}`} {
				writeHistoryRequest(t, peer, testInstance, raw)
				mustError(t, readPeer(t, peer), "history", "unsupported_command")
				writeHistoryRequest(t, peer, otherTree, raw)
				mustError(t, readPeer(t, peer), "history", "instance_changed")
			}
			if host.reads.Load() != 0 || len(s.writes) != 0 {
				t.Fatal("unnegotiated request reached the host or added a write receipt")
			}
			if slices.Contains(tc.want, RootView) {
				sendClient(t, client, "view", RootView, RootViewParams{Workspace: "/work", TreeID: testTree})
				if got := mustClientRead(t, client); !reflect.DeepEqual(got, Result{RequestID: "view", Value: testRootView()}) {
					t.Fatalf("1.7 root_view without root_history = %#v", got)
				}
			}
		})
	}
}

func TestRootHistoryStrictRequests(t *testing.T) {
	host := &rootHistoryTestHost{}
	s := testServer(t, host, RootHistory)
	fields := fmt.Sprintf(`"workspace":"/目录","tree_id":%q`, testTree)
	for _, raw := range []string{
		"", `null`, `[]`, `{}`, `{` + fields + `}`,
		`{` + fields + `,"head_seq":"01"}`,
		`{` + fields + `,"head_seq":1}`,
		`{` + fields + `,"head_seq":"1","head_seq":"2"}`,
		`{` + fields + `,"head_seq":"1","workspace":"/another"}`,
		`{` + fields + `,"head_seq":"1","before_seq":"0","after_seq":"0"}`,
		`{` + fields + `,"head_seq":"1","before_seq":"00"}`,
		`{` + fields + `,"head_seq":"1","after_seq":null}`,
		`{` + fields + `,"head_seq":"1","run_id":""}`,
		`{` + fields + `,"head_seq":"1","run_id":"ABCDEFGHIJKLMNOPQRSTUVWXYZ123456"}`,
		`{` + fields + `,"head_seq":"1","records":[]}`,
	} {
		peer, _ := startPeer(t, s, nil)
		if _, err := NewClient(peer, Hello{Major: 1, Minor: 7, Capabilities: []string{RootHistory}}); err != nil {
			t.Fatal(err)
		}
		writeHistoryRequest(t, peer, otherTree, raw)
		mustError(t, readPeer(t, peer), "history", "instance_changed")
		writeHistoryRequest(t, peer, testInstance, raw)
		mustError(t, readPeer(t, peer), "", "protocol_error")
	}
	if host.reads.Load() != 0 {
		t.Fatal("malformed query reached host")
	}
	params := RootHistoryParams{Workspace: "/目录", TreeID: testTree, HeadSeq: 1, AfterSeq: new(int64(0)), RunID: otherTree}
	req := Request{InstanceID: testInstance, RequestID: "history", Method: RootHistory, Params: &params}
	raw := mustEncode(t, req)
	decoded := mustRead(t, bytes.NewReader(raw)).(Request)
	if !reflect.DeepEqual(decoded.Params, params) || !bytes.Contains(raw, []byte(`"after_seq":"0"`)) {
		t.Fatalf("optional zero cursor was lost: %+v, %s", decoded.Params, raw)
	}
	params.BeforeSeq = new(int64(1))
	requireRejectedFrame(t, req, func(err error) bool { return err != nil })
}

func TestRootHistoryWireShapeAndCompleteFrameLimit(t *testing.T) {
	p := RootHistoryPage{TreeID: testTree, HeadSeq: 64}
	id := strings.Repeat("q", maxRequestID)
	empty := mustEncode(t, Result{RequestID: id, Value: RootHistoryResult{RootHistory: p}})
	if !bytes.Contains(empty, []byte(`"records":[],"has_more":false`)) ||
		bytes.Contains(empty, []byte("next_")) || bytes.Contains(empty, []byte("run_id")) {
		t.Fatalf("empty history frame = %s", empty[frameHeaderSize:])
	}
	p.RunID, p.NextBeforeSeq, p.NextAfterSeq = otherTree, 1, 64
	p.Records = []RootHistoryRecord{{Seq: 1, At: "2026-01-01T00:00:00Z", RunID: otherTree, Type: "delta", Text: "界<\x01"}}
	result := Result{RequestID: id, Value: RootHistoryResult{RootHistory: p}}
	short := mustEncode(t, result)
	p.Records[0].Text += strings.Repeat("x", RootHistoryFrameBytes-len(short))
	limit := mustEncode(t, result)
	if len(limit) != RootHistoryFrameBytes || !reflect.DeepEqual(mustRead(t, bytes.NewReader(limit)), result) {
		t.Fatalf("frame at complete size boundary has %d bytes or changed on round trip", len(limit))
	}
	// This payload still fits the 1 MiB generic payload ceiling.
	p.Records[0].Text += "x"
	requireRejectedFrame(t, result, func(err error) bool { return errors.Is(err, ErrFrameSize) })
	body, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	tooLong := framedPayload(append([]byte(`{"kind":"result",`), body[1:]...))
	if _, err := ReadFrame(bytes.NewReader(tooLong)); !errors.Is(err, ErrFrameSize) || len(tooLong) != RootHistoryFrameBytes+1 {
		t.Fatalf("decoded overlong frame of %d bytes: %v", len(tooLong), err)
	}

	for _, raw := range []string{
		`"records":null,"has_more":false`,
		`"records":[],"has_more":true`,
		`"records":[],"has_more":false,"next_before_seq":"1"`,
		`"records":[],"has_more":false,"next_before_seq":"0","next_after_seq":"0"`,
		`"records":[],"has_more":false,"head_seq":"2"`,
		`"records":[{"seq":"1","at":"2026-01-01T00:00:00Z","run_id":"` + otherTree +
			`","type":"tool_end","tool":"ask_user","text":"private"}],"has_more":false,"next_before_seq":"1","next_after_seq":"1"`,
	} {
		nested := fmt.Sprintf(`{"kind":"result","request_id":%q,"value":{"root_history":{"tree_id":%q,"head_seq":"1",%s}}}`, id, testTree, raw)
		if _, err := decodeFrame([]byte(nested)); err == nil {
			t.Fatalf("decoded invalid history result: %s", nested)
		}
	}
	extra := fmt.Appendf(nil, `{"kind":"result","request_id":%q,"value":{"root_history":{"tree_id":%q,"head_seq":"1","records":[],"has_more":false},"extra":{}}}`, id, testTree)
	if _, err := decodeFrame(extra); err == nil {
		t.Fatal("root_history was accepted alongside another value field")
	}
}

func TestRootHistoryReadCommandsLeaveWriteReceiptsAlone(t *testing.T) {
	p := RootHistoryParams{Workspace: "/work", TreeID: testTree, HeadSeq: 12, RunID: otherTree}
	host := &rootHistoryTestHost{}
	host.query = func(_ context.Context, got RootHistoryParams) (RootHistoryResult, error) {
		if !reflect.DeepEqual(p, got) {
			t.Errorf("root_history params = %+v, want %+v", got, p)
		}
		seq := p.HeadSeq + 1 - int64(host.reads.Load())
		return RootHistoryResult{RootHistory: RootHistoryPage{
			TreeID: p.TreeID, HeadSeq: p.HeadSeq, RunID: p.RunID, NextBeforeSeq: seq, NextAfterSeq: seq,
		}}, nil
	}
	s := testServer(t, host, RootHistory)
	peer, _ := startPeer(t, s, nil)
	client, err := NewClient(peer, Hello{Major: 1, Minor: 7, Capabilities: []string{RootHistory}})
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("q", maxRequestID)
	sendClient(t, client, id, methodCancelRun, RunParams{TreeID: testTree, RunID: otherTree})
	if got := mustClientRead(t, client); got != (Result{RequestID: id, Value: Empty{}}) {
		t.Fatalf("write receipt = %#v", got)
	}
	for _, seq := range []int64{12, 11} {
		if err := client.RootHistory(id, p); err != nil {
			t.Fatal(err)
		}
		got, ok := mustClientRead(t, client).(Result)
		want := RootHistoryPage{TreeID: p.TreeID, HeadSeq: p.HeadSeq, RunID: p.RunID,
			NextBeforeSeq: seq, NextAfterSeq: seq, Records: []RootHistoryRecord{}}
		if !ok || got.RequestID != id || !reflect.DeepEqual(got.Value, RootHistoryResult{RootHistory: want}) {
			t.Fatalf("read with write request ID = %#v", got)
		}
	}
	if len(s.writes) != 1 || host.reads.Load() != 2 {
		t.Fatalf("writes = %d, reads = %d", len(s.writes), host.reads.Load())
	}
}

func TestRootHistoryCancelsHostOnDisconnect(t *testing.T) {
	arrived := make(chan struct{})
	dropped := make(chan error, 1)
	host := &rootHistoryTestHost{query: func(ctx context.Context, _ RootHistoryParams) (RootHistoryResult, error) {
		close(arrived)
		<-ctx.Done()
		dropped <- ctx.Err()
		return RootHistoryResult{}, ctx.Err()
	}}
	s := testServer(t, host, RootHistory)
	peer, _ := startPeer(t, s, nil)
	client, err := NewClient(peer, Hello{Major: 1, Minor: 7, Capabilities: []string{RootHistory}})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.RootHistory("cancelled", RootHistoryParams{Workspace: "/work", TreeID: testTree, HeadSeq: 1}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-arrived:
	case <-time.After(testTimeout):
		t.Fatal("host did not receive query")
	}
	_ = client.Close()
	select {
	case err := <-dropped:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(testTimeout):
		t.Fatal("host query survived client disconnect")
	}
}
