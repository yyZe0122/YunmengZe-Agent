package endpoint

import (
	"encoding/json"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

const (
	protocolInstance = "0123456789abcdef0123456789abcdef"
	protocolTree     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	protocolRun      = "run"
)

type protocolHost struct {
	started atomic.Bool
	cancels atomic.Int32
}

func (h *protocolHost) Status(p localipc.RunParams) (localipc.StatusResult, error) {
	if p.TreeID != protocolTree || p.RunID != protocolRun || !h.started.Load() {
		return localipc.StatusResult{}, errors.New("unexpected run")
	}
	if h.cancels.Load() != 0 {
		return localipc.StatusResult{State: "canceled"}, nil
	}
	return localipc.StatusResult{State: "running"}, nil
}

func (h *protocolHost) StartTurn(localipc.StartTurnParams) (localipc.StartTurnResult, error) {
	h.started.Store(true)
	return localipc.StartTurnResult{TreeID: protocolTree, RunID: protocolRun}, nil
}

func (h *protocolHost) CancelRun(p localipc.RunParams) error {
	if p.TreeID != protocolTree || p.RunID != protocolRun || !h.started.Load() {
		return errors.New("unexpected cancellation")
	}
	h.cancels.Add(1)
	return nil
}

func (*protocolHost) AnswerApproval(localipc.ApprovalParams) error {
	return errors.New("unexpected approval")
}

func (*protocolHost) AnswerQuestion(localipc.QuestionParams) error {
	return errors.New("unexpected question")
}

func serveProtocol(t *testing.T, l *pipeListener, ep Endpoint, server *localipc.Server) (*pipeConn, <-chan error) {
	t.Helper()
	client, accepted := connectPair(t, l, ep)
	done := make(chan error, 1)
	go func() { done <- server.Serve(accepted) }()
	return client, done
}

func handshakeProtocol(t *testing.T, raw *pipeConn) *localipc.Client {
	t.Helper()
	c, err := localipc.NewClient(raw, localipc.Hello{
		Major: localipc.ProtocolMajor, Minor: localipc.ProtocolMinor, Capabilities: []string{"tree", "extra"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ack := c.Negotiated()
	if ack.InstanceID != protocolInstance || ack.Major != localipc.ProtocolMajor || ack.Minor != localipc.ProtocolMinor ||
		!slices.Equal(ack.Capabilities, []string{"tree"}) {
		t.Fatalf("handshake ACK = %+v", ack)
	}
	return c
}

type protocolReadResult struct {
	frame localipc.Frame
	err   error
}

func readProtocol(c *localipc.Client) <-chan protocolReadResult {
	done := make(chan protocolReadResult, 1)
	go func() {
		frame, err := c.Read()
		done <- protocolReadResult{frame, err}
	}()
	return done
}

func readProtocolFrame(t *testing.T, c *localipc.Client) localipc.Frame {
	t.Helper()
	got := receive(t, readProtocol(c))
	if got.err != nil {
		t.Fatal(got.err)
	}
	return got.frame
}

func protocolCommand(t *testing.T, c *localipc.Client, id, method string, params any) localipc.Result {
	t.Helper()
	if err := c.Send(id, method, params); err != nil {
		t.Fatal(err)
	}
	frame := readProtocolFrame(t, c)
	if reply, ok := frame.(localipc.Result); ok && reply.RequestID == id {
		return reply
	}
	t.Fatalf("%s reply = %+v", method, frame)
	return localipc.Result{}
}

func TestWindowsPipeCarriesLocalIPCProtocol(t *testing.T) {
	ep := mustResolve(t, t.TempDir())
	l := mustListen(t, ep)
	host := &protocolHost{}
	server, err := localipc.NewServer(protocolInstance, []string{"tree"}, host)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Seed(protocolTree, 0, localipc.TreeView{TreeID: protocolTree}); err != nil {
		t.Fatal(err)
	}
	raw, done := serveProtocol(t, l, ep, server)
	client := handshakeProtocol(t, raw)
	otherRaw, otherDone := serveProtocol(t, l, ep, server)
	other := handshakeProtocol(t, otherRaw)
	protocolCommand(t, client, "ping-1", "ping", localipc.Empty{})
	started := protocolCommand(t, client, "start", "start_turn", localipc.StartTurnParams{Workspace: ".", Input: "test"})
	if got := started.Value; got != (localipc.StartTurnResult{TreeID: protocolTree, RunID: protocolRun}) {
		t.Fatalf("start_turn result = %+v", got)
	}
	cursor, err := client.Subscribe("sub", protocolTree, 0)
	if err != nil {
		t.Fatal(err)
	}
	apply := func(frame localipc.Frame) {
		t.Helper()
		if err := cursor.Apply(frame, func(localipc.Frame) error { return nil }); err != nil {
			t.Fatalf("apply subscription frame %+v: %v", frame, err)
		}
	}
	apply(readProtocolFrame(t, client))
	publish := func(seq int64) {
		t.Helper()
		event := localipc.TreeEvent{TreeID: protocolTree, Seq: seq, At: "2026-01-02T03:04:05Z", Type: "delta", Payload: json.RawMessage(`{"text":"test"}`)}
		if err := server.Publish(protocolTree, event, localipc.TreeView{TreeID: protocolTree, Seq: seq}); err != nil {
			t.Fatal(err)
		}
	}
	for seq := int64(1); seq <= 2; seq++ {
		publish(seq)
		apply(readProtocolFrame(t, client))
	}
	submitted := pendingOperations(raw)
	idle := readProtocol(client)
	receive(t, submitted)
	idleFrom := time.Now()

	_, badHandshake := serveProtocol(t, l, ep, server)
	half, badFrame := serveProtocol(t, l, ep, server)
	_ = handshakeProtocol(t, half)
	if n, err := half.Write([]byte{0}); err != nil || n != 1 {
		t.Fatalf("write the first byte of a frame: %d, %v", n, err)
	}
	assertTimeout(t, receive(t, badHandshake))
	assertTimeout(t, receive(t, badFrame))
	<-time.After(time.Until(idleFrom.Add(5100 * time.Millisecond)))
	select {
	case got := <-idle:
		t.Fatalf("idle read returned before the next event: %+v", got)
	default:
	}
	publish(3)
	got := receive(t, idle)
	if got.err != nil {
		t.Fatal(got.err)
	}
	apply(got.frame)
	if cursor.LastApplied() != 3 {
		t.Fatalf("subscription cursor = %d, want 3", cursor.LastApplied())
	}

	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, done); !errors.Is(err, io.EOF) {
		t.Fatalf("Serve after client disconnect = %v", err)
	}
	run := localipc.RunParams{TreeID: protocolTree, RunID: protocolRun}
	if result := protocolCommand(t, other, "active", "status", run); result.Value != (localipc.StatusResult{State: "running"}) || host.cancels.Load() != 0 {
		t.Fatalf("disconnect affected the active run: %+v, cancellations %d", result, host.cancels.Load())
	}
	protocolCommand(t, other, "cancel", "cancel_run", run)
	protocolCommand(t, other, "cancel", "cancel_run", run)
	protocolCommand(t, other, "ping-2", "ping", localipc.Empty{})
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, otherDone); !errors.Is(err, io.EOF) || host.cancels.Load() != 1 {
		t.Fatalf("final Serve result = %v, explicit cancellation count = %d", err, host.cancels.Load())
	}
}
