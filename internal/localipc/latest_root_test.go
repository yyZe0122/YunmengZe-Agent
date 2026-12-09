package localipc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
)

type latestRootTestHost struct {
	fakeHost
	query func(LatestRootParams) (LatestRootResult, error)
}

func (h *latestRootTestHost) LatestRootID(_ context.Context, p LatestRootParams) (LatestRootResult, error) {
	h.calls.Add(1)
	return h.query(p)
}

func writeLatestRootRequest(t *testing.T, peer net.Conn, instance, params string) {
	t.Helper()
	raw := fmt.Sprintf(`{"kind":"request","instance_id":%q,"request_id":"query","method":"latest_root","params":%s}`, instance, params)
	writePeer(t, peer, framedPayload([]byte(raw)))
}

func TestLatestRootRequiresVersionAndBilateralCapability(t *testing.T) {
	if server, err := NewServer(testInstance, []string{LatestRoot}, &fakeHost{}); server != nil || err == nil {
		t.Fatalf("NewServer without the latest_root host = %v, %v", server, err)
	}
	for _, tc := range []struct {
		name       string
		minor      uint32
		serverCaps []string
		clientCaps []string
	}{
		{"1.5 with both offers", 5, []string{LatestRoot}, []string{LatestRoot}},
		{"1.6 with only the server offer", 6, []string{LatestRoot}, nil},
		{"1.6 with only the client offer", 6, nil, []string{LatestRoot}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &latestRootTestHost{query: func(LatestRootParams) (LatestRootResult, error) { return LatestRootResult{}, nil }}
			s := testServer(t, host, tc.serverCaps...)
			peer, _ := startPeer(t, s, nil)
			wire := &byteCountingConn{Conn: peer}
			client, err := NewClient(wire, Hello{Major: 1, Minor: tc.minor, Capabilities: tc.clientCaps})
			if err != nil {
				t.Fatal(err)
			}
			ack := client.Negotiated()
			if ack.Minor != tc.minor || slices.Contains(ack.Capabilities, LatestRoot) {
				t.Fatalf("negotiated unoffered capability: %+v", ack)
			}
			before := wire.written
			if err := client.LatestRoot("query", LatestRootParams{Workspace: "/work"}); err != (Error{RequestID: "query", Code: "unsupported_command"}) || wire.written != before {
				t.Fatalf("gated client command wrote %d bytes or returned %v", wire.written-before, err)
			}
			for _, params := range []string{`{"workspace":"/work"}`, `{"workspace":0,"workspace":false}`, `[]`} {
				writeLatestRootRequest(t, peer, testInstance, params)
				mustError(t, readPeer(t, peer), "query", "unsupported_command")
			}
			if host.calls.Load() != 0 || len(s.writes) != 0 {
				t.Fatal("unsupported query reached the host or registered a write receipt")
			}
		})
	}
	_, client, err := handshakeWithTestPeer(t, Hello{Major: 1, Minor: 5, Capabilities: []string{LatestRoot}},
		mustEncode(t, HelloAck{Major: 1, Minor: 5, InstanceID: testInstance, Capabilities: []string{LatestRoot}}))
	if err != nil {
		t.Fatal(err)
	}
	wire := &byteCountingConn{Conn: client.wire.Conn}
	client.wire.Conn = wire
	if err := client.LatestRoot("query", LatestRootParams{Workspace: "/work"}); err != (Error{RequestID: "query", Code: "unsupported_command"}) || wire.written != 0 {
		t.Fatalf("1.5 peer with the capability wrote %d bytes or returned %v", wire.written, err)
	}
}

func TestLatestRootRoundTripDoesNotRegisterWriteReceipts(t *testing.T) {
	params := LatestRootParams{Workspace: "/work"}
	values := []LatestRootResult{{}, {RootID: testTree}, {RootID: testTree, Partial: true}, {RootID: "bad"}, {Partial: true}}
	index := 0
	host := &latestRootTestHost{query: func(p LatestRootParams) (LatestRootResult, error) {
		if p != params {
			return LatestRootResult{}, CommandError("wrong_workspace")
		}
		if index == len(values) {
			return LatestRootResult{}, CommandError("core_closing")
		}
		value := values[index]
		index++
		return value, nil
	}}
	s := testServer(t, host, LatestRoot)
	peer, _ := startPeer(t, s, nil)
	client, err := NewClient(peer, Hello{Major: 1, Minor: 6, Capabilities: []string{LatestRoot}})
	if err != nil {
		t.Fatal(err)
	}
	writeLatestRootRequest(t, peer, testTree, `{"workspace":0}`)
	mustError(t, readPeer(t, peer), "query", "instance_changed")
	writeLatestRootRequest(t, peer, testInstance, `{"workspace":""}`)
	mustError(t, readPeer(t, peer), "query", "invalid_workspace")
	if host.calls.Load() != 0 {
		t.Fatal("old instance or empty workspace reached the host")
	}

	sendClient(t, client, "query", methodCancelRun, RunParams{TreeID: testTree, RunID: "run"})
	if got := mustClientRead(t, client); got != (Result{RequestID: "query", Value: Empty{}}) {
		t.Fatalf("write setup reply = %#v", got)
	}
	for _, want := range values[:3] {
		if err := client.LatestRoot("query", params); err != nil {
			t.Fatal(err)
		}
		if got := mustClientRead(t, client); got != (Result{RequestID: "query", Value: want}) {
			t.Fatalf("query reply = %#v, want %+v", got, want)
		}
	}
	for _, code := range []string{"invalid_result", "invalid_result", "core_closing"} {
		if err := client.LatestRoot("query", params); err != nil {
			t.Fatal(err)
		}
		mustError(t, mustClientRead(t, client), "query", code)
	}
	if host.calls.Load() != 7 || len(s.writes) != 1 {
		t.Fatalf("host calls = %d, write receipts = %d", host.calls.Load(), len(s.writes))
	}
}

func TestLatestRootStrictParamsAndResult(t *testing.T) {
	host := &latestRootTestHost{query: func(LatestRootParams) (LatestRootResult, error) { return LatestRootResult{}, nil }}
	s := testServer(t, host, LatestRoot)
	for _, raw := range []string{
		`{}`, `{"Workspace":"/work"}`, `{"workspace":null}`, `{"workspace":42}`, `{"workspace":"\ud800"}`,
		`{"workspace":"/work","workspace":"/again"}`, `{"workspace":"/work","tree_id":"extra"}`,
	} {
		peer, _ := startPeer(t, s, nil)
		if _, err := NewClient(peer, Hello{Major: 1, Minor: 6, Capabilities: []string{LatestRoot}}); err != nil {
			t.Fatal(err)
		}
		writeLatestRootRequest(t, peer, testInstance, raw)
		mustError(t, readPeer(t, peer), "", "protocol_error")
	}
	if host.calls.Load() != 0 {
		t.Fatal("invalid parameters reached the host")
	}
	for _, params := range []any{LatestRootParams{}, LatestRootParams{Workspace: "\xff"}, json.RawMessage(`{"workspace":"/work"}`)} {
		requireRejectedFrame(t, Request{InstanceID: testInstance, RequestID: "query", Method: LatestRoot, Params: params}, func(err error) bool {
			return err != nil
		})
	}
	for _, raw := range []string{
		`{"partial":true}`, `{"root_id":"","partial":true}`, `{"root_id":"ABCDEF0123456789ABCDEF0123456789"}`,
		`{"root_id":null}`, `{"root_id":"short"}`, `{"root_id":"","partial":"true"}`,
		`{"root_id":"","partial":null}`, `{"root_id":"","root_id":""}`, `{"root_id":"","tree_id":"extra"}`,
	} {
		if _, err := decodeFrame([]byte(`{"kind":"result","request_id":"query","value":` + raw + `}`)); err == nil {
			t.Fatalf("accepted malformed latest_root result %s", raw)
		}
	}
	request := Request{InstanceID: testInstance, RequestID: "query", Method: LatestRoot, Params: LatestRootParams{Workspace: "/work"}}
	requireFrameRoundTrip(t, request, request)
	result := Result{RequestID: "query", Value: LatestRootResult{}}
	if frame := string(mustEncode(t, result)[frameHeaderSize:]); !strings.Contains(frame, `"value":{"root_id":""}`) {
		t.Fatalf("empty latest_root on the wire = %s", frame)
	}
}
