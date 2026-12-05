package localipc

import (
	"sync"
	"testing"
)

func TestTurnSelectionNegotiationIsPerConnection(t *testing.T) {
	host := &fakeHost{}
	server := testServer(t, host, TurnSelection)
	negotiatedPeer, _ := startPeer(t, server, nil)
	selected, err := NewClient(negotiatedPeer, Hello{Major: 1, Minor: 1, Capabilities: []string{TurnSelection}})
	if err != nil || !selected.Negotiated().supportsTurnSelection() {
		t.Fatalf("selected peer = %v, %v", selected, err)
	}
	p := StartTurnParams{Workspace: "w", Input: "i", Driver: new("native")}
	for _, hello := range []Hello{
		{Major: 1, Minor: 0, Capabilities: []string{TurnSelection}},
		{Major: 1, Minor: 1},
	} {
		peer, _ := startPeer(t, server, nil)
		client, err := NewClient(peer, hello)
		if err != nil || client.Negotiated().supportsTurnSelection() {
			t.Fatalf("unnegotiated peer = %v, %v", client, err)
		}
		want := Error{RequestID: "choice", Code: "unsupported_command"}
		if err := client.Send("choice", methodStartTurn, &p); err != want {
			t.Fatalf("unsupported send = %v", err)
		}
		// Bypass the Client gate and exercise server admission on the same peer.
		writePeer(t, peer, mustEncode(t, Request{InstanceID: testInstance, RequestID: "choice", Method: methodStartTurn, Params: p}))
		mustError(t, readPeer(t, peer), "choice", "unsupported_command")
	}
	peer, _ := startPeer(t, testServer(t, host), nil)
	client, err := NewClient(peer, Hello{Major: 1, Minor: 1, Capabilities: []string{TurnSelection}})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Send("choice", methodStartTurn, p); err != (Error{RequestID: "choice", Code: "unsupported_command"}) {
		t.Fatalf("client-only capability = %v", err)
	}
	if got := host.calls.Load(); got != 0 {
		t.Fatalf("unnegotiated fields reached the host %d times", got)
	}
	// A rejected frame did not consume the receipt ID.
	p.Role = new("reviewer")
	sendClient(t, selected, "choice", methodStartTurn, p)
	if frame := mustClientRead(t, selected); frame != (Result{RequestID: "choice", Value: StartTurnResult{TreeID: testTree, RunID: "run"}}) || host.calls.Load() != 1 {
		t.Fatalf("negotiated receipt = %#v, host calls = %d", frame, host.calls.Load())
	}
}

func TestTurnSelectionWireFields(t *testing.T) {
	const prefix = `{"kind":"request","instance_id":"` + testInstance + `","request_id":"start","method":"start_turn","params":{"workspace":"w","input":"i"`
	decode := func(fields string) (Frame, error) { return decodeFrame([]byte(prefix + fields + `}}`)) }
	for _, name := range []string{"driver", "provider", "model", "mode", "role"} {
		t.Run(name, func(t *testing.T) {
			key := `,"` + name + `":`
			for _, bad := range []string{key + `null`, key + `12`, key + `"x"` + key + `"x"`} {
				if got, err := decode(bad); err == nil {
					t.Fatalf("decoded invalid fields %s as %#v", bad, got)
				}
			}
			frame, err := decode(key + `""`)
			if err != nil || !frame.(Request).Params.(StartTurnParams).hasSelection() {
				t.Fatalf("explicit empty %s was lost: %#v, %v", name, frame, err)
			}
		})
	}
	for _, illegal := range []string{"ancestor_permission", "effective_permission", "backend_ref", "unknown"} {
		if got, err := decode(`,"` + illegal + `":"x"`); err == nil {
			t.Fatalf("decoded unrecognized field %q as %#v", illegal, got)
		}
	}
}

func TestConcurrentSelectionReceiptIncludesEveryField(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	host := &fakeHost{start: func(StartTurnParams) (StartTurnResult, error) {
		entered <- struct{}{}
		<-release
		return StartTurnResult{TreeID: testTree, RunID: "selection-run"}, nil
	}}
	s := testServer(t, host, TurnSelection)
	connect := func() *Client {
		peer, _ := startPeer(t, s, nil)
		client, err := NewClient(peer, Hello{Major: 1, Minor: 1, Capabilities: []string{TurnSelection}})
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	a, b := connect(), connect()
	p := StartTurnParams{Workspace: "w", Input: "i", Driver: new("native"), Provider: new("proxy"), Model: new("proxy/vendor/chat"), Mode: new("agent"), Role: new("general")}
	sendClient(t, a, "shared", methodStartTurn, p)
	awaitValue(t, entered)
	sendClient(t, b, "shared", methodStartTurn, p)
	for _, change := range []func(*StartTurnParams){
		func(p *StartTurnParams) { p.Driver = new("other") },
		func(p *StartTurnParams) { p.Provider = new("other") },
		func(p *StartTurnParams) { p.Model = new("proxy/other") },
		func(p *StartTurnParams) { p.Mode = new("plan") },
		func(p *StartTurnParams) { p.Role = nil },
	} {
		modified := p
		change(&modified)
		sendClient(t, b, "shared", methodStartTurn, modified)
		mustError(t, mustClientRead(t, b), "shared", "request_id_conflict")
	}
	finish()
	want := Result{RequestID: "shared", Value: StartTurnResult{TreeID: testTree, RunID: "selection-run"}}
	if x, y := mustClientRead(t, a), mustClientRead(t, b); x != want || y != want || host.calls.Load() != 1 {
		t.Fatalf("receipts = %#v, %#v, host calls = %d", x, y, host.calls.Load())
	}
}
