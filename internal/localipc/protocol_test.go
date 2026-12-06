package localipc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testTimeout = 5 * time.Second

type fakeHost struct {
	calls   atomic.Int64
	cancels atomic.Int64
	start   func(StartTurnParams) (StartTurnResult, error)
}

func (h *fakeHost) Status(RunParams) (StatusResult, error) {
	h.calls.Add(1)
	return StatusResult{State: "running"}, nil
}

func (h *fakeHost) StartTurn(p StartTurnParams) (StartTurnResult, error) {
	h.calls.Add(1)
	if h.start != nil {
		return h.start(p)
	}
	return StartTurnResult{TreeID: testTree, RunID: "run"}, nil
}

func (h *fakeHost) CancelRun(RunParams) error {
	h.calls.Add(1)
	h.cancels.Add(1)
	return nil
}

func (h *fakeHost) AnswerApproval(ApprovalParams) error {
	h.calls.Add(1)
	return nil
}

func (h *fakeHost) AnswerQuestion(QuestionParams) error {
	h.calls.Add(1)
	return nil
}

func (h *fakeHost) GetInteraction(p InteractionParams) (InteractionResult, error) {
	h.calls.Add(1)
	return InteractionResult{Interaction: InteractionDetail{
		InteractionParams: p, RunID: testInstance,
		Lineage:  []LineageEntry{{TaskID: p.TreeID, AdmissionSeq: 1}},
		Question: strings.Repeat("题<\t", 350), Multiple: new(false),
	}}, nil
}

func testServer(t *testing.T, host Host, caps ...string) *Server {
	t.Helper()
	s, err := NewServer(testInstance, caps, host)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func startPeer(t *testing.T, server *Server, wrap func(net.Conn) net.Conn) (net.Conn, <-chan error) {
	t.Helper()
	accepted, peer := net.Pipe()
	t.Cleanup(func() {
		_ = peer.Close()
		_ = accepted.Close()
	})
	if wrap != nil {
		accepted = wrap(accepted)
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(accepted) }()
	return peer, done
}

func awaitValue[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for connection or host")
		var zero T
		return zero
	}
}

func writePeer(t *testing.T, peer net.Conn, data []byte) {
	t.Helper()
	if err := peer.SetWriteDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatal(err)
	}
	if err := writeBytes(peer, data); err != nil {
		t.Fatal(err)
	}
}

func readPeer(t *testing.T, peer net.Conn) Frame {
	t.Helper()
	if err := peer.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatal(err)
	}
	return mustRead(t, peer)
}

func handshakePeer(t *testing.T, peer net.Conn) HelloAck {
	t.Helper()
	writePeer(t, peer, mustEncode(t, testHello()))
	frame := readPeer(t, peer)
	if ack, ok := frame.(HelloAck); ok {
		return ack
	}
	t.Fatalf("expected hello_ack, got %#v", frame)
	return HelloAck{}
}

func connectClient(t *testing.T, peer net.Conn) *Client {
	t.Helper()
	client, err := NewClient(peer, testHello())
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func clientRead(t *testing.T, client *Client) (Frame, error) {
	t.Helper()
	type response struct {
		frame Frame
		err   error
	}
	done := make(chan response, 1)
	go func() {
		frame, err := client.Read()
		done <- response{frame, err}
	}()
	r := awaitValue(t, done)
	return r.frame, r.err
}

func mustClientRead(t *testing.T, client *Client) Frame {
	t.Helper()
	frame, err := clientRead(t, client)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func mustError(t *testing.T, frame Frame, id, code string) Error {
	t.Helper()
	got, ok := frame.(Error)
	if !ok || got.RequestID != id || got.Code != code {
		t.Fatalf("expected error %q for %q, got %#v", code, id, frame)
	}
	return got
}

func sendClient(t *testing.T, c *Client, id, method string, params any) {
	t.Helper()
	if err := c.Send(id, method, params); err != nil {
		t.Fatal(err)
	}
}

func mustPeerClosed(t *testing.T, peer net.Conn) {
	t.Helper()
	if err := peer.SetReadDeadline(time.Now().Add(testTimeout)); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	if frame, err := ReadFrame(peer); frame != nil || !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF after connection close, got %#v, %v", frame, err)
	}
}

func handshakeWithTestPeer(t *testing.T, hello Hello, ack []byte) (net.Conn, *Client, error) {
	t.Helper()
	clientConn, peer := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = peer.Close()
	})
	type result struct {
		client *Client
		err    error
	}
	done := make(chan result, 1)
	go func() {
		client, err := NewClient(clientConn, hello)
		done <- result{client, err}
	}()
	if _, ok := readPeer(t, peer).(Hello); !ok {
		t.Fatal("client did not send hello")
	}
	writePeer(t, peer, ack)
	got := awaitValue(t, done)
	return peer, got.client, got.err
}

func TestClientNegotiatesUnorderedCapabilityIntersection(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps string
		ok   bool
	}{
		{"unordered intersection", `["z","alpha"]`, true},
		{"duplicate capability", `["z","alpha","z"]`, false},
		{"invalid capability", `["alpha","bad capability"]`, false},
		{"unoffered capability", `["alpha","server-only","z"]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wireAck := `{"kind":"hello_ack","major":1,"minor":0,"instance_id":"` + testInstance + `","capabilities":` + tc.caps + `}`
			hello := Hello{Major: 1, Capabilities: []string{"z", "client-only", "alpha", "alpha"}}
			peer, client, err := handshakeWithTestPeer(t, hello, framedPayload([]byte(wireAck)))
			if !tc.ok {
				if err == nil || client != nil {
					t.Fatal("accepted an invalid capability set")
				}
				mustPeerClosed(t, peer)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := client.Negotiated().Capabilities; !slices.Equal(got, []string{"alpha", "z"}) {
				t.Fatalf("negotiated capabilities = %v", got)
			}
		})
	}
}

func TestClientRejectsMalformedHelloAckInstanceID(t *testing.T) {
	hello := testHello()
	ack := mustEncode(t, HelloAck{Major: hello.Major, InstanceID: testInstance})[frameHeaderSize:]
	for name, id := range malformedInstanceIDs {
		t.Run(name, func(t *testing.T) {
			raw := framedPayload(bytes.Replace(ack, []byte(testInstance), []byte(id), 1))
			peer, client, err := handshakeWithTestPeer(t, hello, raw)
			if client != nil || err == nil || !strings.Contains(err.Error(), "invalid instance_id") {
				t.Fatalf("handshake with instance_id %q = %#v, %v", id, client, err)
			}
			mustPeerClosed(t, peer)
		})
	}
}

func TestClientValidatesHandshakeError(t *testing.T) {
	hello := testHello()
	zero, other := uint32(0), hello.Major+1
	protocolErr := Error{Code: "protocol_error"}
	mismatch := Error{Code: "version_mismatch", SupportedMajor: &other}
	for _, tc := range []struct {
		name  string
		reply Error
		want  Error
	}{
		{"command error", Error{RequestID: "req", Code: "command_failed"}, protocolErr},
		{"scoped protocol error", Error{RequestID: "req", Code: "protocol_error"}, protocolErr},
		{"same major", Error{Code: "version_mismatch", SupportedMajor: &hello.Major}, protocolErr},
		{"zero major", Error{Code: "version_mismatch", SupportedMajor: &zero}, protocolErr},
		{"handshake protocol error", protocolErr, protocolErr},
		{"different major", mismatch, mismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, client, err := handshakeWithTestPeer(t, hello, mustEncode(t, tc.reply))
			got, ok := err.(Error)
			if client != nil || !ok || got.Code != tc.want.Code || got.RequestID != tc.want.RequestID {
				t.Fatalf("handshake = %#v, %#v, want nil, %#v", client, err, tc.want)
			}
			if (got.SupportedMajor == nil) != (tc.want.SupportedMajor == nil) {
				t.Fatalf("handshake error = %#v, want %#v", got, tc.want)
			}
			if got.SupportedMajor != nil && *got.SupportedMajor != *tc.want.SupportedMajor {
				t.Fatalf("supported_major = %d, want %d", *got.SupportedMajor, *tc.want.SupportedMajor)
			}
			mustPeerClosed(t, peer)
		})
	}
}

func TestServerTreatsHelloCapabilitiesAsASet(t *testing.T) {
	server := testServer(t, &fakeHost{}, "alpha", "server-only", "z")
	const hello = `{"kind":"hello","major":1,"minor":0,"capabilities":`
	peer, _ := startPeer(t, server, nil)
	writePeer(t, peer, framedPayload([]byte(hello+`["z","client-only","alpha"]}`)))
	if ack, ok := readPeer(t, peer).(HelloAck); !ok || !slices.Equal(ack.Capabilities, []string{"alpha", "z"}) {
		t.Fatalf("unexpected reply to unordered capabilities: %#v", ack)
	}
	for _, caps := range []string{`["alpha","z","alpha"]`, `["alpha","bad capability"]`} {
		peer, done := startPeer(t, server, nil)
		writePeer(t, peer, framedPayload([]byte(hello+caps+`}`)))
		if err := awaitValue(t, done); err == nil {
			t.Fatalf("accepted invalid capabilities %s", caps)
		}
		mustPeerClosed(t, peer)
	}
}

type byteCountingConn struct {
	net.Conn
	written int
}

func (c *byteCountingConn) Write(data []byte) (int, error) {
	n, err := c.Conn.Write(data)
	c.written += n
	return n, err
}

func TestClientSendRejectsInvalidUTF8WithoutReachingHost(t *testing.T) {
	host := &fakeHost{}
	peer, _ := startPeer(t, testServer(t, host, HumanInteractions), nil)
	wire := &byteCountingConn{Conn: peer}
	client, err := NewClient(wire, Hello{Major: 1, Minor: 4, Capabilities: []string{HumanInteractions}})
	if err != nil {
		t.Fatal(err)
	}
	baseline := wire.written
	for _, tc := range []struct {
		method string
		params any
	}{
		{methodStartTurn, StartTurnParams{Workspace: "w\xff", Input: "input"}},
		{methodStartTurn, &StartTurnParams{Workspace: "w", Input: "input\xff"}},
		{"future_method", json.RawMessage("{\"input\":\"input\xff\"}")},
		{methodQuestion, QuestionParams{TreeID: testTree, TaskID: "task", QuestionID: "q", Answer: "answer\xff"}},
	} {
		err := client.Send("invalid-text", tc.method, tc.params)
		if !errors.Is(err, errFrameUTF8) || wire.written != baseline {
			t.Fatalf("%s: err = %v, wrote %d bytes", tc.method, err, wire.written-baseline)
		}
	}
	mustPing(t, client)
	if calls := host.calls.Load(); calls != 0 {
		t.Fatalf("invalid requests called the host %d times", calls)
	}
}

func TestClientSendRejectsUnlistedParamsWithoutReachingHost(t *testing.T) {
	host := &fakeHost{}
	peer, _ := startPeer(t, testServer(t, host), nil)
	wire := &byteCountingConn{Conn: peer}
	client := connectClient(t, wire)
	baseline := wire.written
	dual := &testDualMarshaler{}
	raw := json.RawMessage(`{"workspace":"w","input":"input"}`)
	for name, params := range map[string]any{
		"map":                 map[string]any{"workspace": "w", "input": "input"},
		"text marshaler":      testTextStruct{},
		"declared text field": testTextMarshalerParams{Workspace: "w", Input: dual},
		"valid raw JSON":      raw,
		"valid raw pointer":   &raw,
		"wrong params struct": Empty{},
	} {
		t.Run(name, func(t *testing.T) {
			err := client.Send("invalid-type", methodStartTurn, params)
			if err == nil || !strings.Contains(err.Error(), "unsupported request params type") || wire.written != baseline {
				t.Fatalf("Send: err = %v, wrote %d bytes", err, wire.written-baseline)
			}
		})
	}
	mustPing(t, client)
	if calls := host.calls.Load(); calls != 0 {
		t.Fatalf("invalid requests called the host %d times", calls)
	}
	if dual.calls != 0 {
		t.Fatalf("called the dual marshaler %d times", dual.calls)
	}
}

func TestReadyClientClosesOnHandshakeOrWrongDirectionFrame(t *testing.T) {
	major := uint32(ProtocolMajor)
	ack := HelloAck{Major: major, InstanceID: testInstance}
	for name, frame := range map[string]Frame{
		"version mismatch": Error{Code: "version_mismatch", SupportedMajor: &major},
		"unscoped error":   Error{Code: "protocol_error"},
		"hello_ack":        ack,
		"hello":            testHello(),
		"request":          Request{InstanceID: testInstance, RequestID: "ping", Method: methodPing, Params: Empty{}},
	} {
		t.Run(name, func(t *testing.T) {
			peer, client, err := handshakeWithTestPeer(t, testHello(), mustEncode(t, ack))
			if err != nil {
				t.Fatal(err)
			}
			raw := mustEncode(t, frame)
			written := make(chan error, 1)
			go func() { written <- writeBytes(peer, raw) }()
			if got, err := clientRead(t, client); got != nil || err != (Error{Code: "protocol_error"}) {
				t.Fatalf("ready read = %#v, %v", got, err)
			}
			if err := awaitValue(t, written); err != nil {
				t.Fatal(err)
			}
			mustPeerClosed(t, peer)
			if got, err := clientRead(t, client); got != nil || err == nil {
				t.Fatalf("read after protocol close = %#v, %v", got, err)
			}
			if err := client.Send("ping", methodPing, Empty{}); err == nil {
				t.Fatal("send succeeded after protocol close")
			}
		})
	}
}

func TestHandshakeAndDirectionsIsolateConnections(t *testing.T) {
	host := &fakeHost{}
	server := testServer(t, host, "server-only", "z", "alpha", "z")
	normalPeer, _ := startPeer(t, server, nil)
	client, err := NewClient(normalPeer, Hello{Major: 1, Minor: 9, Capabilities: []string{"z", "client-only", "alpha", "alpha"}})
	if err != nil {
		t.Fatal(err)
	}
	ack := client.Negotiated()
	if ack.Major != 1 || ack.Minor != ProtocolMinor || ack.InstanceID != testInstance ||
		!slices.Equal(ack.Capabilities, []string{"alpha", "z"}) {
		t.Fatalf("bad negotiation: %#v", ack)
	}
	if _, err := NewServer("0123456789abcdef0123456789abcdeF", nil, host); err == nil {
		t.Fatal("invalid instance ID accepted")
	}
	if _, err := NewServer(testInstance, []string{"bad capability"}, host); err == nil {
		t.Fatal("invalid configured capability accepted")
	}

	if err := server.Seed(testTree, 0, viewAt(0)); err != nil {
		t.Fatal(err)
	}
	cursor, err := client.Subscribe("healthy", testTree, 0)
	if err != nil {
		t.Fatal(err)
	}
	apply := func(Frame) error { return nil }
	if err := cursor.Apply(mustClientRead(t, client), apply); err != nil {
		t.Fatal(err)
	}
	start := Request{InstanceID: testInstance, RequestID: "start", Method: methodStartTurn,
		Params: StartTurnParams{Workspace: ".", Input: "task"}}
	t.Run("first frame is a command", func(t *testing.T) {
		peer, done := startPeer(t, server, nil)
		writePeer(t, peer, mustEncode(t, start))
		mustError(t, readPeer(t, peer), "", "protocol_error")
		if err := awaitValue(t, done); err != (Error{Code: "protocol_error"}) {
			t.Fatalf("serve error = %v", err)
		}
	})
	t.Run("incompatible major", func(t *testing.T) {
		peer, done := startPeer(t, server, nil)
		_, err := NewClient(peer, Hello{Major: 42})
		var reply Error
		if !errors.As(err, &reply) || reply.Code != "version_mismatch" ||
			reply.RequestID != "" || reply.SupportedMajor == nil || *reply.SupportedMajor != 1 {
			t.Fatalf("version error: %#v, %v", reply, err)
		}
		_ = awaitValue(t, done)
	})
	for _, wrong := range []Frame{
		testHello(),
		HelloAck{Major: 1, InstanceID: testInstance, Capabilities: []string{}},
		Result{RequestID: "start", Value: Empty{}},
		Snapshot{SubscriptionID: "start", View: viewAt(0)},
		Event{SubscriptionID: "start", Event: eventAt(1)},
		Error{Code: "command_failed", RequestID: "start"},
	} {
		t.Run("ready receives "+wrong.frameKind(), func(t *testing.T) {
			peer, done := startPeer(t, server, nil)
			handshakePeer(t, peer)
			writePeer(t, peer, mustEncode(t, wrong))
			mustError(t, readPeer(t, peer), "", "protocol_error")
			if err := awaitValue(t, done); err != (Error{Code: "protocol_error"}) {
				t.Fatalf("serve error = %v", err)
			}
		})
	}
	startPayload := mustEncode(t, start)[frameHeaderSize:]
	for name, id := range malformedInstanceIDs {
		t.Run("malformed instance_id/"+name, func(t *testing.T) {
			peer, done := startPeer(t, server, nil)
			handshakePeer(t, peer)
			writePeer(t, peer, framedPayload(bytes.Replace(startPayload, []byte(testInstance), []byte(id), 1)))
			if err := awaitValue(t, done); err == nil || !strings.Contains(err.Error(), "invalid instance_id") {
				t.Fatalf("serve with instance_id %q: %v", id, err)
			}
			mustPeerClosed(t, peer)
		})
	}
	stale := start
	stale.InstanceID = testTree
	writePeer(t, normalPeer, mustEncode(t, stale))
	mustError(t, mustClientRead(t, client), "start", "instance_changed")
	if host.calls.Load() != 0 {
		t.Fatalf("invalid messages called the host %d times", host.calls.Load())
	}
	publishAt(t, server, 1)
	if err := cursor.Apply(mustClientRead(t, client), apply); err != nil || cursor.LastApplied() != 1 {
		t.Fatalf("healthy subscription stopped: %v, seq %d", err, cursor.LastApplied())
	}
	sendClient(t, client, "status", methodStatus, RunParams{TreeID: testTree, RunID: "run"})
	if got := mustClientRead(t, client); got != (Result{RequestID: "status", Value: StatusResult{State: "running"}}) {
		t.Fatalf("healthy host result = %#v", got)
	}
	if host.calls.Load() != 1 || host.cancels.Load() != 0 {
		t.Fatal("connection errors affected the host")
	}
}

type timedConn struct {
	net.Conn
	stream                  *bytes.Reader
	t                       time.Time
	handshakeDelay, idle    time.Duration
	readyStep               time.Duration
	readDeadline            time.Time
	readBounds, writeBounds []time.Time
	readyBytes, writes      int
	started, closed         bool
}

func (c *timedConn) Read(p []byte) (int, error) {
	switch {
	case !c.started:
		c.started = true
		c.t = c.t.Add(c.handshakeDelay)
	case c.writes == 0:
		// The whole hello frame arrives at the same clock time.
	case c.readyBytes == 0:
		c.t = c.t.Add(c.idle)
	default:
		c.t = c.t.Add(c.readyStep)
	}
	if !c.readDeadline.IsZero() && !c.t.Before(c.readDeadline) {
		return 0, os.ErrDeadlineExceeded
	}
	n, err := c.stream.Read(p[:1])
	if c.writes != 0 {
		c.readyBytes += n
	}
	return n, err
}

func (c *timedConn) Write(p []byte) (int, error) {
	c.writes++
	return len(p), nil
}

func (c *timedConn) SetReadDeadline(deadline time.Time) error {
	c.readBounds = append(c.readBounds, deadline)
	c.readDeadline = deadline
	return nil
}

func (c *timedConn) SetWriteDeadline(deadline time.Time) error {
	c.writeBounds = append(c.writeBounds, deadline)
	return nil
}

func (c *timedConn) Close() error {
	c.closed = true
	return nil
}

func TestConnectionReadDeadlinesAreAbsolute(t *testing.T) {
	host := &fakeHost{}
	s := testServer(t, host)
	hello := mustEncode(t, testHello())
	cmd := mustEncode(t, Request{InstanceID: testInstance, RequestID: "start",
		Method: methodStartTurn, Params: StartTurnParams{Workspace: ".", Input: "go"}})
	origin := time.Unix(100, 0)
	c := &timedConn{stream: bytes.NewReader(append(hello, cmd...)), t: origin,
		handshakeDelay: 2 * time.Second, idle: time.Hour, readyStep: time.Second}
	s.now = func() time.Time { return c.t }
	if err := s.Serve(c); !errors.Is(err, os.ErrDeadlineExceeded) || !c.closed {
		t.Fatalf("slow frame did not close the connection: %v", err)
	}
	helloDeadline := origin.Add(5 * time.Second)
	readyDeadline := origin.Add(2*time.Second + time.Hour + 5*time.Second)
	if !slices.Equal(c.readBounds, []time.Time{helloDeadline, {}, readyDeadline}) ||
		!slices.Equal(c.writeBounds, []time.Time{helloDeadline}) || c.readyBytes != 5 {
		t.Fatalf("incorrect deadlines, read = %v, write = %v, ready bytes = %d", c.readBounds, c.writeBounds, c.readyBytes)
	}
	if host.calls.Load() != 0 {
		t.Fatalf("slow frame invoked the host %d times", host.calls.Load())
	}

	late := &timedConn{stream: bytes.NewReader(hello), t: origin, handshakeDelay: 5 * time.Second}
	s.now = func() time.Time { return late.t }
	if err := s.Serve(late); !errors.Is(err, os.ErrDeadlineExceeded) || !late.closed || late.writes != 0 {
		t.Fatalf("expired handshake was accepted: %v", err)
	}
}

func TestReadyWritesEachGetFiveSeconds(t *testing.T) {
	start := time.Unix(100, 0)
	c := &timedConn{t: start}
	w := frameConn{Conn: c, now: func() time.Time { return c.t }}
	r := mustEncode(t, Result{RequestID: "ping", Value: Empty{}})
	for _, elapsed := range []time.Duration{0, 8 * time.Second} {
		c.t = start.Add(elapsed)
		if err := w.write(r, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	if want := []time.Time{start.Add(5 * time.Second), start.Add(13 * time.Second)}; !slices.Equal(c.writeBounds, want) {
		t.Fatalf("write deadlines = %v, want %v", c.writeBounds, want)
	}
}

type partialWriteConn struct {
	net.Conn
	prefix int
}

func (c partialWriteConn) Write(p []byte) (int, error) {
	return c.Conn.Write(p[:c.prefix])
}

func TestConnectionsCloseOnShortWriteAndPartialRead(t *testing.T) {
	host := &fakeHost{}
	server := testServer(t, host)
	peer, done := startPeer(t, server, func(c net.Conn) net.Conn {
		return partialWriteConn{Conn: c, prefix: 7}
	})
	writePeer(t, peer, mustEncode(t, testHello()))
	if frame, err := ReadFrame(peer); frame != nil || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("partial hello_ack was delivered: %v, %v", frame, err)
	}
	if err := awaitValue(t, done); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("expected short write, got %v", err)
	}
	req := mustEncode(t, Request{InstanceID: testInstance, RequestID: "start", Method: methodStartTurn,
		Params: StartTurnParams{Workspace: ".", Input: "go"}})
	for _, count := range []int{1, 4, len(req) - 1} {
		peer, done := startPeer(t, server, nil)
		handshakePeer(t, peer)
		writePeer(t, peer, req[:count])
		_ = peer.Close()
		if err := awaitValue(t, done); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("cut at %d: expected partial-frame EOF, got %v", count, err)
		}
	}
	if host.calls.Load() != 0 {
		t.Fatalf("partial messages invoked the host %d times", host.calls.Load())
	}
}
