package localipc

import (
	"fmt"
	"strings"
	"testing"
)

type handoffTestHost struct{ fakeHost }

func (h *handoffTestHost) PrepareHandoff(p PrepareHandoffParams) (PrepareHandoffResult, error) {
	h.calls.Add(1)
	return PrepareHandoffResult{
		HandoffMetadata: HandoffMetadata{BaseSeq: 1, Bytes: len(*p.Body)},
		Body:            *p.Body,
	}, nil
}

func (h *handoffTestHost) GetTurnHandoff(RunParams) (TurnHandoffResult, error) {
	h.calls.Add(1)
	return TurnHandoffResult{}, nil
}

func TestHandoffNegotiationGatesCommandsBeforeFramesAndReceipts(t *testing.T) {
	host := &handoffTestHost{}
	s := testServer(t, host, TurnSelection, TurnHandoff)
	body := "<>&\x01中文版\u2028"
	p := StartTurnParams{Workspace: "work", Input: "query", SessionID: new(testTree), Driver: new("codex"), Model: new("work/model"),
		Handoff: &HandoffConfirmation{Confirmed: true, BaseSeq: 1, Body: body, ConfirmationSHA256: strings.Repeat("b", 64)}}
	prep := PrepareHandoffParams{Workspace: p.Workspace, TreeID: testTree, Driver: *p.Driver, Model: *p.Model, Body: &body}
	query := RunParams{TreeID: testTree, RunID: testInstance}
	for _, tc := range []struct {
		name  string
		minor uint32
		caps  []string
		get   bool
	}{
		{"1.4 offered both", 4, []string{TurnSelection, TurnHandoff}, false},
		{"1.5 lacking handoff", 5, []string{TurnSelection}, false},
		{"1.5 lacking selection", 5, []string{TurnHandoff}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, _ := startPeer(t, s, nil)
			wire := &byteCountingConn{Conn: peer}
			client, err := NewClient(wire, Hello{Major: 1, Minor: tc.minor, Capabilities: tc.caps})
			if err != nil {
				t.Fatal(err)
			}
			baseline := wire.written
			for _, cmd := range []struct {
				name string
				arg  any
			}{{PrepareHandoff, prep}, {GetTurnHandoff, query}, {methodStartTurn, p}} {
				if cmd.name == GetTurnHandoff && tc.get {
					continue
				}
				id := "same-" + cmd.name
				if err := client.Send(id, cmd.name, cmd.arg); err != (Error{RequestID: id, Code: "unsupported_command"}) || wire.written != baseline {
					t.Fatalf("%s gated after writing %d bytes or gave %v", cmd.name, wire.written-baseline, err)
				}
				frame := Request{InstanceID: testInstance, RequestID: id, Method: cmd.name, Params: cmd.arg}
				writePeer(t, peer, mustEncode(t, frame))
				mustError(t, readPeer(t, peer), id, "unsupported_command")
				if tc.get {
					continue // The useful type check here is the missing selection capability.
				}
				rawParams := "{}"
				if cmd.name == methodStartTurn {
					rawParams = `{"handoff":null}`
				}
				raw := fmt.Sprintf(`{"kind":"request","instance_id":%q,"request_id":%q,"method":%q,"params":%s}`, testInstance, id, cmd.name, rawParams)
				writePeer(t, peer, framedPayload([]byte(raw)))
				mustError(t, readPeer(t, peer), id, "unsupported_command")
			}
		})
	}
	if host.calls.Load() != 0 || len(s.writes) != 0 {
		t.Fatal("unsupported commands reached the host or registered receipts")
	}
	peer, _ := startPeer(t, s, nil)
	client, err := NewClient(peer, Hello{Major: 1, Minor: 5, Capabilities: []string{TurnSelection, TurnHandoff}})
	if err != nil {
		t.Fatal(err)
	}
	sendClient(t, client, "same-prepare_handoff", PrepareHandoff, prep)
	if got := mustClientRead(t, client).(Result).Value.(PrepareHandoffResult); got.Body != body || got.Bytes != len(body) {
		t.Fatalf("editable body changed on the wire: %+v", got)
	}
	sendClient(t, client, "same-get_turn_handoff", GetTurnHandoff, query)
	if got := mustClientRead(t, client).(Result).Value.(TurnHandoffResult); got.Handoff != nil {
		t.Fatalf("ordinary run = %+v", got)
	}
	sendClient(t, client, "same-start_turn", methodStartTurn, p)
	if _, ok := mustClientRead(t, client).(Result); !ok || host.calls.Load() != 3 || len(s.writes) != 1 {
		t.Fatal("negotiated queries or accepted write reached the wrong host or receipt path")
	}
}

func TestHandoffWireRejectsBackendReferenceAndInvalidSummaryUnicode(t *testing.T) {
	for _, body := range []string{
		`"body":"summary","backend_ref":"client-selected"`,
		`"body":"\ud800"`,
	} {
		raw := fmt.Sprintf(`{"kind":"request","request_id":"id","instance_id":%q,"method":"start_turn","params":{
			"workspace":"/work","input":"next","handoff":{"confirmed":true,"base_seq":"1","confirmation_sha256":"hash",%s}}}`, testInstance, body)
		if _, err := decodeFrame([]byte(raw)); err == nil {
			t.Fatal("invalid handoff decoded")
		}
	}
}
