package localipc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

type listRootsTestHost struct {
	fakeHost
	lists atomic.Int32
	query func(ListRootsParams) ListRootsResult
}

func (h *listRootsTestHost) ListRoots(_ context.Context, p ListRootsParams) (ListRootsResult, error) {
	h.lists.Add(1)
	return h.query(p), nil
}

func (*listRootsTestHost) RootView(RootViewParams) (RootViewResult, error) {
	return testRootView(), nil
}

func writeListRootsRequest(t *testing.T, peer net.Conn, instance, params string) {
	t.Helper()
	field := ""
	if params != "" {
		field = `,"params":` + params
	}
	raw := fmt.Sprintf(`{"kind":"request","instance_id":%q,"request_id":"query","method":"list_roots"%s}`, instance, field)
	writePeer(t, peer, framedPayload([]byte(raw)))
}

func TestListRootsRequiresVersionAndBilateralCapability(t *testing.T) {
	if server, err := NewServer(testInstance, []string{ListRoots}, &rootViewTestHost{}); server != nil || err == nil {
		t.Fatalf("NewServer without list_roots host = %v, %v", server, err)
	}
	for _, tc := range []struct {
		name           string
		minor          uint32
		server, client []string
		want           []string
	}{
		{"1.6", 6, []string{ListRoots, RootView}, []string{ListRoots, RootView}, nil},
		{"server offer only", 7, []string{ListRoots}, nil, nil},
		{"client offer only", 7, nil, []string{ListRoots}, nil},
		{"root_view only", 7, []string{ListRoots, RootView}, []string{RootView}, []string{RootView}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &listRootsTestHost{}
			s := testServer(t, host, tc.server...)
			peer, _ := startPeer(t, s, nil)
			wire := &byteCountingConn{Conn: peer}
			client, err := NewClient(wire, Hello{Major: 1, Minor: tc.minor, Capabilities: tc.client})
			if err != nil {
				t.Fatal(err)
			}
			if ack := client.Negotiated(); ack.Minor != tc.minor || !slices.Equal(ack.Capabilities, tc.want) {
				t.Fatalf("negotiated %+v, want minor %d and capabilities %v", ack, tc.minor, tc.want)
			}
			initial := wire.written
			if err := client.ListRoots("query", ListRootsParams{Workspace: "\xff"}); err != (Error{RequestID: "query", Code: "unsupported_command"}) || wire.written != initial {
				t.Fatalf("unsupported list_roots = %v, wrote %d bytes", err, wire.written-initial)
			}
			for _, params := range []string{`{"workspace":"/work"}`, `{"workspace":2,"workspace":true}`, `[]`, `null`, ""} {
				writeListRootsRequest(t, peer, testInstance, params)
				mustError(t, readPeer(t, peer), "query", "unsupported_command")
				writeListRootsRequest(t, peer, otherTree, params)
				mustError(t, readPeer(t, peer), "query", "instance_changed")
			}
			if host.lists.Load() != 0 || len(s.writes) != 0 {
				t.Fatal("unsupported query reached the host or registered a write receipt")
			}
			if slices.Contains(tc.want, RootView) {
				sendClient(t, client, "view", RootView, RootViewParams{Workspace: "/work", TreeID: testTree})
				if got := mustClientRead(t, client); !reflect.DeepEqual(got, Result{RequestID: "view", Value: testRootView()}) {
					t.Fatalf("root_view without list_roots = %#v", got)
				}
			}
		})
	}
	_, client, err := handshakeWithTestPeer(t, Hello{Major: 1, Minor: 7, Capabilities: []string{ListRoots}},
		mustEncode(t, HelloAck{Major: 1, Minor: 6, InstanceID: testInstance, Capabilities: []string{ListRoots}}))
	if err != nil {
		t.Fatal(err)
	}
	wire := &byteCountingConn{Conn: client.wire.Conn}
	client.wire.Conn = wire
	if err := client.ListRoots("query", ListRootsParams{Workspace: "/work"}); err != (Error{RequestID: "query", Code: "unsupported_command"}) || wire.written != 0 {
		t.Fatalf("minor 6 acknowledgement allowed list_roots: %v, wrote %d bytes", err, wire.written)
	}
}

func TestListRootsStrictRequests(t *testing.T) {
	host := &listRootsTestHost{}
	s := testServer(t, host, ListRoots)
	for _, raw := range []string{
		"", `null`, `[]`, `{}`, `{"workspace":null}`, `{"workspace":42}`, `{"workspace":"\ud800"}`,
		`{"workspace":"/work","workspace":"/other"}`, `{"workspace":"/work","tree_id":"extra"}`,
	} {
		peer, _ := startPeer(t, s, nil)
		if _, err := NewClient(peer, Hello{Major: 1, Minor: 7, Capabilities: []string{ListRoots}}); err != nil {
			t.Fatal(err)
		}
		writeListRootsRequest(t, peer, otherTree, raw)
		mustError(t, readPeer(t, peer), "query", "instance_changed")
		writeListRootsRequest(t, peer, testInstance, raw)
		mustError(t, readPeer(t, peer), "", "protocol_error")
	}
	if host.lists.Load() != 0 {
		t.Fatal("malformed query reached the host")
	}
	req := Request{InstanceID: testInstance, RequestID: "query", Method: ListRoots, Params: ListRootsParams{Workspace: "/目录"}}
	requireFrameRoundTrip(t, req, req)
	for _, p := range []any{ListRootsParams{Workspace: "\xff"}, json.RawMessage(`{"workspace":"/work"}`), Empty{}} {
		req.Params = p
		requireRejectedFrame(t, req, func(err error) bool { return err != nil })
	}
}

func TestListRootsStrictResults(t *testing.T) {
	const at = "2026-01-01T00:00:00.1Z"
	first := RootSummary{RootID: testTree, UpdatedAt: at}
	second := RootSummary{RootID: otherTree, UpdatedAt: "2026-01-01T00:00:00.100Z"}
	valid := Result{RequestID: "query", Value: ListRootsResult{Roots: []RootSummary{first, second}, Partial: true}}
	encodedValid := mustEncode(t, valid)
	if got, err := decodeFrame(encodedValid[frameHeaderSize:]); err != nil || !reflect.DeepEqual(got, valid) {
		t.Fatalf("list_roots round trip = %+v, %v, want %+v", got, err, valid)
	}
	encoded := mustEncode(t, Result{RequestID: "query", Value: &ListRootsResult{}})
	if !strings.Contains(string(encoded[frameHeaderSize:]), `"value":{"roots":[],"truncated":false,"partial":false}`) {
		t.Fatalf("clean empty result = %s", encoded[frameHeaderSize:])
	}
	older := RootSummary{RootID: testTree, UpdatedAt: "2026-01-01T00:00:00Z"}
	for _, invalid := range []ListRootsResult{
		{Partial: true}, {Truncated: true}, {Roots: []RootSummary{first}, Truncated: true},
		{Roots: []RootSummary{second, first}}, {Roots: []RootSummary{older, second}},
		{Roots: []RootSummary{first, older}}, {Roots: []RootSummary{{RootID: strings.ToUpper(testTree), UpdatedAt: at}}},
		{Roots: []RootSummary{{RootID: testTree, UpdatedAt: "2026-01-01T00:00:00+00:00"}}},
		{Roots: []RootSummary{{RootID: testTree, UpdatedAt: "2026-02-30T00:00:00Z"}}},
		{Roots: maximumListRoots(maxListedRoots + 1)},
	} {
		requireRejectedFrame(t, Result{RequestID: "query", Value: invalid}, func(err error) bool { return err != nil })
		body, err := json.Marshal(invalid)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeFrame(fmt.Appendf(nil, `{"kind":"result","request_id":"query","value":%s}`, body)); err == nil {
			t.Fatalf("decoded malformed list_roots result %s", body)
		}
	}
	for _, raw := range []string{
		`{"roots":[],"partial":false}`, `{"roots":[],"truncated":false}`, `{"partial":false,"truncated":false}`,
		`{"roots":null,"truncated":false,"partial":false}`, `{"roots":[null],"truncated":false,"partial":false}`,
		`{"roots":[],"truncated":"false","partial":false}`, `{"roots":[],"truncated":false,"partial":null}`,
		`{"roots":[],"roots":[],"truncated":false,"partial":false}`,
		`{"roots":[],"truncated":false,"partial":false,"root_id":""}`,
		`{"roots":[{"root_id":"` + testTree + `"}],"truncated":false,"partial":false}`,
		`{"roots":[{"root_id":"` + testTree + `","updated_at":"` + at + `","updated_at":"` + at + `"}],"truncated":false,"partial":false}`,
		`{"roots":[{"root_id":"` + testTree + `","updated_at":"` + at + `","run_id":"extra"}],"truncated":false,"partial":false}`,
	} {
		if _, err := decodeFrame(fmt.Appendf(nil, `{"kind":"result","request_id":"query","value":%s}`, raw)); err == nil {
			t.Fatalf("decoded malformed list_roots value %s", raw)
		}
	}
}

func maximumListRoots(count int) []RootSummary {
	roots := make([]RootSummary, count)
	for i := range roots {
		roots[i] = RootSummary{RootID: fmt.Sprintf("%032x", i), UpdatedAt: "9999-12-31T23:59:59.999999999Z"}
	}
	return roots
}

func TestListRootsFitsFrameAndRequeriesAcrossWriteReceipt(t *testing.T) {
	maximal := ListRootsResult{Roots: maximumListRoots(maxListedRoots)}
	id := strings.Repeat("q", maxRequestID)
	if frame := mustEncode(t, Result{RequestID: id, Value: maximal}); len(frame) > MaxPayloadBytes {
		t.Fatalf("largest legal list_roots frame is %d bytes, exceeds %d", len(frame), MaxPayloadBytes)
	}
	newer := ListRootsResult{Roots: slices.Clone(maximal.Roots), Truncated: true, Partial: true}
	newer.Roots[len(newer.Roots)-1].UpdatedAt = "9999-12-31T23:59:59.999999998Z"
	params := ListRootsParams{Workspace: "/work"}
	responses := make(chan ListRootsResult, 3)
	responses <- maximal
	responses <- newer
	responses <- ListRootsResult{Partial: true}
	host := &listRootsTestHost{query: func(p ListRootsParams) ListRootsResult {
		if p != params {
			t.Errorf("list_roots params = %+v, want %+v", p, params)
		}
		return <-responses
	}}
	s := testServer(t, host, ListRoots)
	peer, _ := startPeer(t, s, nil)
	client, err := NewClient(peer, Hello{Major: 1, Minor: 7, Capabilities: []string{ListRoots, RootView}})
	if err != nil {
		t.Fatal(err)
	}
	if ack := client.Negotiated(); !slices.Equal(ack.Capabilities, []string{ListRoots}) {
		t.Fatalf("negotiated %+v, want only list_roots", ack)
	}
	sendClient(t, client, id, methodCancelRun, RunParams{TreeID: testTree, RunID: otherTree})
	if got := mustClientRead(t, client); got != (Result{RequestID: id, Value: Empty{}}) {
		t.Fatalf("write fixture receipt = %#v", got)
	}
	for _, want := range []ListRootsResult{maximal, newer} {
		if err := client.ListRoots(id, params); err != nil {
			t.Fatal(err)
		}
		if got := mustClientRead(t, client); !reflect.DeepEqual(got, Result{RequestID: id, Value: want}) {
			t.Fatalf("same-ID query changed or cached the host result: %#v", got)
		}
	}
	sendClient(t, client, id, ListRoots, params)
	mustError(t, mustClientRead(t, client), id, "invalid_result")
	if len(s.writes) != 1 || host.lists.Load() != 3 {
		t.Fatalf("write receipts = %d, list calls = %d", len(s.writes), host.lists.Load())
	}
}
