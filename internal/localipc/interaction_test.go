package localipc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestHumanInteractionsNegotiationGatesReadsAndWriteReceipts(t *testing.T) {
	host := &fakeHost{}
	server := testServer(t, host, HumanInteractions)
	scope := InteractionParams{TreeID: testTree, TaskID: testTree, Kind: QuestionKind, ID: "3"}
	commands := []struct {
		name string
		args any
	}{
		{GetInteraction, scope},
		{methodApproval, ApprovalParams{TreeID: testTree, TaskID: testTree, ApprovalID: "3", Decision: "deny"}},
		{methodQuestion, QuestionParams{TreeID: testTree, TaskID: testTree, QuestionID: "3", Answer: "answer"}},
	}
	view := TreeView{
		TreeID: testTree, Seq: 3,
		TreeState: []TreeNode{{TaskID: testTree, State: "waiting"}},
		Pending:   []Pending{{Kind: QuestionKind, ID: "3", TaskID: testTree}},
	}
	if err := server.Seed(testTree, view.Seq, view); err != nil {
		t.Fatal(err)
	}
	type peerState struct {
		minor  uint32
		wire   *byteCountingConn
		client *Client
	}
	var peers []peerState
	checkUnsupported := func(t *testing.T, p peerState, prefix string) {
		t.Helper()
		baseline := p.wire.written
		for _, cmd := range commands {
			id := prefix + cmd.name
			want := Error{RequestID: id, Code: "unsupported_command"}
			if err := p.client.Send(id, cmd.name, cmd.args); err != want || p.wire.written != baseline {
				t.Fatalf("%s with minor %d wrote bytes or returned %v", cmd.name, p.minor, err)
			}
			writePeer(t, p.wire.Conn, mustEncode(t, Request{InstanceID: testInstance, RequestID: id, Method: cmd.name, Params: cmd.args}))
			mustError(t, readPeer(t, p.wire.Conn), id, want.Code)
			// The server makes the same decision before decoding method parameters.
			raw := fmt.Sprintf(`{"kind":"request","instance_id":%q,"request_id":%q,"method":%q,"params":{}}`, testInstance, id, cmd.name)
			writePeer(t, p.wire.Conn, framedPayload([]byte(raw)))
			mustError(t, readPeer(t, p.wire.Conn), id, want.Code)
		}
	}
	countWrites := func() int {
		server.writeMu.Lock()
		defer server.writeMu.Unlock()
		return len(server.writes)
	}
	snapshotID := strings.Repeat("s", maxRequestID)
	for minor := uint32(0); minor <= ProtocolMinor; minor++ {
		t.Run(fmt.Sprint(minor), func(caseT *testing.T) {
			peer, _ := startPeer(t, server, nil)
			wire := &byteCountingConn{Conn: peer}
			offer := []string{HumanInteractions}
			if minor == ProtocolMinor {
				offer = nil
			}
			client, err := NewClient(wire, Hello{Major: 1, Minor: minor, Capabilities: offer})
			if err != nil || client.Negotiated().supportsHumanInteractions() {
				caseT.Fatalf("unnegotiated handshake %v, %v", client, err)
			}
			p := peerState{minor, wire, client}
			peers = append(peers, p)
			checkUnsupported(caseT, p, "")
			if _, err := client.Subscribe(snapshotID, testTree, 0); err != nil {
				caseT.Fatal(err)
			}
			if got := mustClientRead(caseT, client).(Result).Value.(SubscribeResult); got.Mode != "snapshot" || got.HeadSeq != 3 {
				caseT.Fatalf("legacy subscription boundary = %+v", got)
			}
			if snapshot := mustClientRead(caseT, client).(Snapshot); snapshot.SubscriptionID != snapshotID ||
				len(snapshot.View.Pending) != 1 || snapshot.View.Pending[0] != view.Pending[0] {
				caseT.Fatalf("legacy snapshot = %+v", snapshot)
			}
		})
	}
	if calls, writes := host.calls.Load(), countWrites(); calls != 0 || writes != 0 {
		t.Fatalf("unnegotiated access reached host %d times with %d receipts", calls, writes)
	}
	peer, _ := startPeer(t, server, nil)
	client, err := NewClient(peer, Hello{Major: 1, Minor: 4, Capabilities: []string{HumanInteractions}})
	if err != nil || !client.Negotiated().supportsHumanInteractions() {
		t.Fatalf("negotiated handshake %v, %v", client, err)
	}
	for _, cmd := range commands {
		sendClient(t, client, cmd.name, cmd.name, cmd.args)
		got := mustClientRead(t, client).(Result)
		if cmd.name == GetInteraction {
			encoded := mustEncode(t, got)
			if len(encoded) <= maxReceiptBytes || !strings.Contains(got.Value.(InteractionResult).Interaction.Question, "题<") {
				t.Fatalf("detail did not exceed the write-receipt boundary: %d bytes", len(encoded))
			}
		} else if got.Value != (Empty{}) {
			t.Fatalf("write result = %#v", got)
		}
	}
	calls, writes := host.calls.Load(), countWrites()
	if calls != 3 || writes != 2 {
		t.Fatalf("reads were registered as writes: host calls=%d, receipts=%d", calls, writes)
	}
	for _, p := range peers {
		checkUnsupported(t, p, "") // also try the negotiated client's receipt IDs
		checkUnsupported(t, p, "after-")
	}
	if gotCalls, gotWrites := host.calls.Load(), countWrites(); gotCalls != calls || gotWrites != writes {
		t.Fatalf("unnegotiated peers added %d host calls and %d receipts", gotCalls-calls, gotWrites-writes)
	}
	view.Seq++
	event := TreeEvent{TreeID: testTree, Seq: view.Seq, At: "2026-01-01T00:00:00Z", Type: "driver.event", Payload: []byte(`{"text":"progress"}`)}
	if err := server.Publish(testTree, event, view); err != nil {
		t.Fatal(err)
	}
	for _, p := range peers {
		if live := mustClientRead(t, p.client).(Event); live.SubscriptionID != snapshotID || live.Event.Seq != view.Seq {
			t.Fatalf("minor %d lost its live subscription: %+v", p.minor, live)
		}
		if _, err := p.client.Subscribe("replay", testTree, view.Seq-1); err != nil {
			t.Fatal(err)
		}
		if got := mustClientRead(t, p.client).(Result).Value.(SubscribeResult); got.Mode != "replay" || got.HeadSeq != view.Seq {
			t.Fatalf("minor %d replay boundary = %+v", p.minor, got)
		}
		if replay := mustClientRead(t, p.client).(Event); replay.SubscriptionID != "replay" || replay.Event.Seq != view.Seq {
			t.Fatalf("minor %d replay = %+v", p.minor, replay)
		}
	}
}

func TestInteractionWirePreservesUnicodeAndEnforcesFinalFrameSize(t *testing.T) {
	makeFrame := func(answer string) []byte {
		return []byte(`{"kind":"request","instance_id":"` + testInstance + `","request_id":"u","method":"answer_question","params":{"tree_id":"` +
			testTree + `","task_id":"task","question_id":"3","answer":"` + answer + `"}}`)
	}
	for raw, want := range map[string]string{`\ud83d\ude00`: "😀", `\ud83d\ude00\ufffd`: "😀�", `\\ud800`: `\ud800`, `\uFFFD`: "�"} {
		frame, err := decodeFrame(makeFrame(raw))
		if err != nil || frame.(Request).Params.(QuestionParams).Answer != want {
			t.Errorf("JSON %q decoded as %v, %v", raw, frame, err)
		}
	}
	for _, invalid := range []string{`\ud800`, `\udc00`, `\ufffd\ud800`, `\ud800\u0020`, `\ud800text\udc00`, "\xff"} {
		if _, err := decodeFrame(makeFrame(invalid)); err == nil {
			t.Errorf("accepted invalid Unicode %q", invalid)
		}
	}
	s := Snapshot{SubscriptionID: strings.Repeat("s", maxRequestID), View: TreeView{
		TreeID: testTree, Seq: 3, Pending: []Pending{{Kind: QuestionKind, ID: "3", TaskID: testTree}},
		TreeState: []TreeNode{{TaskID: testTree, State: "waiting"}}, PartialText: []PartialText{{TaskID: testTree, Text: "题<"}},
	}}
	room := MaxPayloadBytes - int(binary.BigEndian.Uint32(mustEncode(t, s)))
	s.View.PartialText[0].Text += strings.Repeat("x", room)
	encoded := mustEncode(t, s)
	if got := int(binary.BigEndian.Uint32(encoded)); got != MaxPayloadBytes || len(encoded) != MaxPayloadBytes+frameHeaderSize {
		t.Fatalf("exact boundary = %d payload bytes, %d total", got, len(encoded))
	}
	if _, err := ReadFrame(bytes.NewReader(encoded)); err != nil {
		t.Fatal(err)
	}
	s.View.PartialText[0].Text += "x"
	if _, err := EncodeFrame(s); !errors.Is(err, ErrFrameSize) {
		t.Fatalf("one byte beyond wire capacity: %v", err)
	}
}
