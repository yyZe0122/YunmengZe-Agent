package localipc

import (
	"fmt"
	"testing"
)

func TestTurnDeadlineNegotiatesPerConnectionAndSignsOriginalValue(t *testing.T) {
	host := &fakeHost{start: func(p StartTurnParams) (StartTurnResult, error) {
		if p.TimeoutMS == nil || *p.TimeoutMS != 1234 {
			t.Errorf("host received an unexpected timeout: %+v", p)
		}
		return StartTurnResult{TreeID: testTree, RunID: "original"}, nil
	}}
	server := testServer(t, host, TurnDeadline)
	p := StartTurnParams{Workspace: "w", Input: "i", TimeoutMS: new(1234)}
	for _, minor := range []uint32{0, 1, 2, 3} {
		t.Run(fmt.Sprint(minor), func(t *testing.T) {
			peer, _ := startPeer(t, server, nil)
			hello := Hello{Major: 1, Minor: minor}
			if minor < 3 {
				hello.Capabilities = []string{TurnDeadline}
			}
			client, err := NewClient(peer, hello)
			if err != nil || client.Negotiated().supportsTurnDeadline() {
				t.Fatalf("unsupported negotiation = %v, %v", client, err)
			}
			want := Error{RequestID: "timeout", Code: "unsupported_command"}
			if err := client.Send("timeout", methodStartTurn, &p); err != want {
				t.Fatalf("client admission = %v, want %v", err, want)
			}
			writePeer(t, peer, mustEncode(t, Request{InstanceID: testInstance, RequestID: "timeout", Method: methodStartTurn, Params: p}))
			mustError(t, mustClientRead(t, client), "timeout", "unsupported_command")
		})
	}
	if host.calls.Load() != 0 {
		t.Fatal("unnegotiated request reached the host")
	}
	for range 2 {
		peer, _ := startPeer(t, server, nil)
		client, err := NewClient(peer, Hello{Major: 1, Minor: 3, Capabilities: []string{TurnDeadline}})
		if err != nil || !client.Negotiated().supportsTurnDeadline() {
			t.Fatalf("failed deadline negotiation: %v, %v", client, err)
		}
		sendClient(t, client, "timeout", methodStartTurn, p)
		if got := mustClientRead(t, client); got != (Result{RequestID: "timeout", Value: StartTurnResult{TreeID: testTree, RunID: "original"}}) {
			t.Fatalf("receipt = %+v", got)
		}
	}
	for _, change := range []*int{new(1235), nil} {
		peer, _ := startPeer(t, server, nil)
		client, err := NewClient(peer, Hello{Major: 1, Minor: 3, Capabilities: []string{TurnDeadline}})
		if err != nil {
			t.Fatal(err)
		}
		p.TimeoutMS = change
		sendClient(t, client, "timeout", methodStartTurn, p)
		mustError(t, mustClientRead(t, client), "timeout", "request_id_conflict")
	}
	if host.calls.Load() != 1 {
		t.Fatalf("retries made %d host calls", host.calls.Load())
	}
}

func TestTurnDeadlineWireValidation(t *testing.T) {
	const prefix = `{"kind":"request","instance_id":"` + testInstance + `","request_id":"start","method":"start_turn","params":{"workspace":"w","input":"i","timeout_ms":`
	for _, value := range []string{`null`, `0`, `86400001`, `-1`, `1.5`, `"1"`, `true`, `1,"timeout_ms":2`} {
		if got, err := decodeFrame([]byte(prefix + value + `}}`)); err == nil {
			t.Errorf("accepted %s as %+v", value, got)
		}
	}
	for _, value := range []int{1, 86400000} {
		raw := mustEncode(t, Request{InstanceID: testInstance, RequestID: "valid", Method: methodStartTurn,
			Params: StartTurnParams{Workspace: "w", Input: "i", TimeoutMS: &value}})
		frame, err := decodeFrame(raw[frameHeaderSize:])
		if err != nil || *frame.(Request).Params.(StartTurnParams).TimeoutMS != value {
			t.Fatalf("did not round-trip %d: %+v, %v", value, frame, err)
		}
	}
	for _, value := range []int{0, 86400001} {
		if _, err := EncodeFrame(Request{InstanceID: testInstance, RequestID: "invalid", Method: methodStartTurn,
			Params: StartTurnParams{Workspace: "w", Input: "i", TimeoutMS: &value}}); err == nil {
			t.Fatalf("encoded invalid timeout %d", value)
		}
	}
}
