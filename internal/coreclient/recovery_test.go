package coreclient_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

type rejectedWrite struct{}

func (rejectedWrite) Error() string         { return "rejected write" }
func (rejectedWrite) Unwrap() error         { return localipc.CommandError("command_rejected") }
func (rejectedWrite) CommandDetail() string { return "fixture rejected the write" }

type receiptHost struct {
	localipc.Host
	executions atomic.Int32
	reject     bool
}

func (h *receiptHost) execute() error {
	h.executions.Add(1)
	if h.reject {
		return rejectedWrite{}
	}
	return nil
}

func (h *receiptHost) StartTurn(localipc.StartTurnParams) (localipc.StartTurnResult, error) {
	return localipc.StartTurnResult{TreeID: treeA, RunID: runID}, h.execute()
}
func (h *receiptHost) CancelRun(localipc.RunParams) error           { return h.execute() }
func (h *receiptHost) AnswerApproval(localipc.ApprovalParams) error { return h.execute() }
func (h *receiptHost) AnswerQuestion(localipc.QuestionParams) error { return h.execute() }
func (h *receiptHost) TurnRules(localipc.TurnRulesParams) (localipc.TurnRulesResult, error) {
	return nil, nil
}
func (h *receiptHost) GetInteraction(localipc.InteractionParams) (localipc.InteractionResult, error) {
	return localipc.InteractionResult{}, localipc.CommandError("interaction_not_pending")
}

func newReceiptServer(t *testing.T, id string, host *receiptHost, caps []string) *localipc.Server {
	t.Helper()
	server, err := localipc.NewServer(id, caps, host)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

type droppedReceipt struct {
	net.Conn
	writes int
}

func (c *droppedReceipt) Write(p []byte) (int, error) {
	c.writes++
	if c.writes == 2 {
		_ = c.Conn.Close()
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(p)
}

type capturedWrites struct {
	hellos   [][]byte
	requests [][]byte
}

type recordingConn struct {
	net.Conn
	capture *capturedWrites
}

func (c recordingConn) Write(p []byte) (int, error) {
	if frame, err := localipc.ReadFrame(bytes.NewReader(p)); err == nil {
		switch frame.(type) {
		case localipc.Hello:
			c.capture.hellos = append(c.capture.hellos, bytes.Clone(p))
		case localipc.Request:
			c.capture.requests = append(c.capture.requests, bytes.Clone(p))
		}
	}
	return c.Conn.Write(p)
}

func receiptPipe(t *testing.T, ctx context.Context, server *localipc.Server, capture *capturedWrites, drop bool) net.Conn {
	t.Helper()
	conn, peer := pipePair(t, ctx)
	var wire net.Conn = peer
	if drop {
		wire = &droppedReceipt{Conn: peer}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(wire)
	}()
	t.Cleanup(func() {
		_ = conn.Close()
		<-done
	})
	return recordingConn{Conn: conn, capture: capture}
}

func TestWritesRecoverIdenticalReceiptsAtMostOnce(t *testing.T) {
	for _, method := range []string{"start_turn", "cancel_run", "answer_approval", "answer_question"} {
		for _, tc := range []struct {
			name                 string
			dials, hellos, sends int
		}{
			{name: "same generation", dials: 1, hellos: 2, sends: 2},
			{name: "changed generation", dials: 1, hellos: 2, sends: 1},
			{name: "missing Core", dials: 1, hellos: 1, sends: 1},
			{name: "second receipt lost", dials: 1, hellos: 2, sends: 2},
			{name: "business rejection", dials: 0, hellos: 1, sends: 1},
		} {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				ctx := testContext(t)
				start := localipc.StartTurnParams{Workspace: t.TempDir(), Input: "objective", SessionID: new(treeA), Driver: new("native"), Provider: new(""), TimeoutMS: new(1234)}
				approval := localipc.ApprovalParams{TreeID: treeA, TaskID: treeA, ApprovalID: "a-1", Decision: "approve"}
				question := localipc.QuestionParams{TreeID: treeA, TaskID: treeA, QuestionID: "q-1", Answer: "选项 A"}
				capabilities := []string{"tree", localipc.TurnRules, localipc.TurnSelection, localipc.TurnDeadline, localipc.HumanInteractions}
				h := coreclient.Handshake{MaxMinor: 6, MinMinor: 6, Capabilities: append([]string{}, capabilities...)}
				host := &receiptHost{reject: tc.name == "business rejection"}
				server := newReceiptServer(t, instance, host, capabilities)
				capture := &capturedWrites{}
				dials := 0
				client, err := coreclient.Open(ctx, receiptPipe(t, ctx, server, capture, !host.reject), h, func(ctx context.Context) (net.Conn, error) {
					dials++
					*start.Provider = "changed after first send"
					h.Capabilities[0] = "changed_after_hello"
					switch tc.name {
					case "changed generation":
						return receiptPipe(t, ctx, newReceiptServer(t, nextInstance, host, capabilities), capture, false), nil
					case "missing Core":
						return nil, errors.New("fixture Core disappeared")
					default:
						return receiptPipe(t, ctx, server, capture, tc.name == "second receipt lost"), nil
					}
				})
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				var next *coreclient.Client
				var started localipc.StartTurnResult
				var params any
				switch method {
				case "start_turn":
					original := start
					original.Provider = new("")
					params = original
					started, next, err = client.StartTurn(ctx, start)
				case "cancel_run":
					params = target
					next, err = client.CancelRun(ctx, target)
				case "answer_approval":
					params = approval
					next, err = client.AnswerApproval(ctx, approval)
				case "answer_question":
					params = question
					next, err = client.AnswerQuestion(ctx, question)
				}
				if next != nil {
					defer next.Close()
				}
				if dials != tc.dials || len(capture.hellos) != tc.hellos || len(capture.requests) != tc.sends || host.executions.Load() != 1 {
					t.Fatalf("dials=%d hellos=%d sends=%d host executions=%d: %v", dials, len(capture.hellos), len(capture.requests), host.executions.Load(), err)
				}
				frame, decodeErr := localipc.ReadFrame(bytes.NewReader(capture.requests[0]))
				req, ok := frame.(localipc.Request)
				if decodeErr != nil || !ok || req.Method != method || len(req.RequestID) != 32 || !reflect.DeepEqual(req.Params, params) {
					t.Fatalf("first request = %+v, decode error = %v, expected method %s and params %+v", frame, decodeErr, method, params)
				}
				if tc.hellos == 2 && !bytes.Equal(capture.hellos[0], capture.hellos[1]) {
					t.Fatal("recovery changed the Hello")
				}
				if tc.sends == 2 && !bytes.Equal(capture.requests[0], capture.requests[1]) {
					t.Fatal("recovery changed the complete request frame")
				}
				switch tc.name {
				case "same generation":
					if err != nil || next == nil || next == client || next.Negotiated().InstanceID != instance ||
						method == "start_turn" && started != (localipc.StartTurnResult{TreeID: treeA, RunID: runID}) {
						t.Fatalf("recovered result = %+v, client = %v, error = %v", started, next, err)
					}
				case "business rejection":
					want := localipc.Error{RequestID: req.RequestID, Code: "command_rejected", Detail: "fixture rejected the write"}
					if err != want || next != nil {
						t.Fatalf("business rejection = %+v, client = %v", err, next)
					}
				default:
					if problem := checkCode(t, err, "run_unresolved"); problem.RequestID != req.RequestID || !strings.Contains(problem.Detail, method) || next != nil {
						t.Fatalf("unresolved result = %+v, client = %v", problem, next)
					}
				}
			})
		}
	}
}

func TestCancelledWriteDoesNotRedial(t *testing.T) {
	ctx := testContext(t)
	conn, peer := pipePair(t, ctx)
	var dials atomic.Int32
	opening := async(func() (*coreclient.Client, error) {
		return coreclient.Open(ctx, conn, coreclient.Handshake{MaxMinor: 6, MinMinor: 6}, func(context.Context) (net.Conn, error) {
			dials.Add(1)
			return nil, errors.New("unexpected redial")
		})
	})
	readFrame(t, peer)
	sendFrame(t, peer, localipc.HelloAck{Major: 1, Minor: 6, InstanceID: instance})
	opened := wait(t, ctx, opening)
	if opened.err != nil {
		t.Fatal(opened.err)
	}
	client := opened.value
	defer client.Close()
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	done := async(func() (*coreclient.Client, error) { return client.CancelRun(call, target) })
	req := readRequest(t, peer, "cancel_run")
	cancel()
	checkCode(t, wait(t, ctx, done).err, "run_unresolved")
	if _, err := client.CancelRun(call, target); !errors.Is(err, context.Canceled) || dials.Load() != 0 {
		t.Fatalf("already cancelled write = %v, dials = %d", err, dials.Load())
	}
	sendFrame(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.Empty{}})
	statusDone := status(ctx, client)
	statusReq := readRequest(t, peer, "status")
	sendFrame(t, peer, localipc.Result{RequestID: statusReq.RequestID, Value: localipc.StatusResult{State: "running"}})
	if got := wait(t, ctx, statusDone); got.err != nil || got.value.State != "running" {
		t.Fatalf("status after cancelled call = %+v", got)
	}
}

func TestWriteRecoveryKeepsOptionalHandshakePolicy(t *testing.T) {
	ctx := testContext(t)
	conn, peer := pipePair(t, ctx)
	retryConn, retryPeer := pipePair(t, ctx)
	h := coreclient.Handshake{
		MinMinor: 7, MaxMinor: 7,
		Capabilities:         []string{localipc.RootView, "tree", "tree"},
		OptionalCapabilities: []string{localipc.LatestRoot, localipc.ListRoots, localipc.RootView, localipc.LatestRoot},
	}
	var dials int
	opening := async(func() (*coreclient.Client, error) {
		return coreclient.Open(ctx, conn, h, func(context.Context) (net.Conn, error) {
			dials++
			return retryConn, nil
		})
	})
	offer := localipc.Hello{Major: 1, Minor: 7, Capabilities: []string{localipc.LatestRoot, localipc.ListRoots, localipc.RootView, "tree"}}
	if got := readFrame(t, peer); !reflect.DeepEqual(got, offer) {
		t.Fatalf("hello = %+v, want %+v", got, offer)
	}
	firstAck := localipc.HelloAck{Major: 1, Minor: 7, InstanceID: instance, Capabilities: []string{localipc.LatestRoot, localipc.RootView, "tree"}}
	sendFrame(t, peer, firstAck)
	ready := wait(t, ctx, opening)
	if ready.err != nil {
		t.Fatal(ready.err)
	}
	client := ready.value
	defer client.Close()
	if got := client.Negotiated(); !reflect.DeepEqual(got, firstAck) {
		t.Fatalf("first negotiated = %+v, want %+v", got, firstAck)
	}
	h.Capabilities[0], h.OptionalCapabilities[0] = "changed_required", "changed_optional"

	writing := async(func() (*coreclient.Client, error) { return client.CancelRun(ctx, target) })
	original := readRequest(t, peer, "cancel_run")
	_ = peer.Close()
	if got := readFrame(t, retryPeer); !reflect.DeepEqual(got, offer) {
		t.Fatalf("recovery hello = %+v, want %+v", got, offer)
	}
	secondAck := localipc.HelloAck{Major: 1, Minor: 7, InstanceID: instance, Capabilities: []string{localipc.ListRoots, localipc.RootView, "tree"}}
	sendFrame(t, retryPeer, secondAck)
	if retried := readRequest(t, retryPeer, "cancel_run"); !reflect.DeepEqual(retried, original) {
		t.Fatalf("recovery request = %+v, want %+v", retried, original)
	}
	sendFrame(t, retryPeer, localipc.Result{RequestID: original.RequestID, Value: localipc.Empty{}})
	recovered := wait(t, ctx, writing)
	if recovered.err != nil || recovered.value == client || dials != 1 {
		t.Fatalf("recovery = %+v, redials = %d", recovered, dials)
	}
	next := recovered.value
	defer next.Close()
	if got := next.Negotiated(); !reflect.DeepEqual(got, secondAck) {
		t.Fatalf("recovery negotiated = %+v, want %+v", got, secondAck)
	}
	workspace := t.TempDir()
	check := async(func() (localipc.ListRootsResult, error) {
		if _, err := next.LatestRoot(ctx, localipc.LatestRootParams{Workspace: workspace}); err != nil {
			var ipcErr localipc.Error
			if !errors.As(err, &ipcErr) || ipcErr.Code != "unsupported_command" {
				return localipc.ListRootsResult{}, err
			}
		} else {
			return localipc.ListRootsResult{}, errors.New("latest_root still available after removal")
		}
		return next.ListRoots(ctx, localipc.ListRootsParams{Workspace: workspace})
	})
	list := readRequest(t, retryPeer, localipc.ListRoots)
	sendFrame(t, retryPeer, localipc.Result{RequestID: list.RequestID, Value: localipc.ListRootsResult{}})
	if got := wait(t, ctx, check); got.err != nil {
		t.Fatal(got.err)
	}
}

type waitContext struct {
	context.Context
	checked atomic.Bool
	waiting chan struct{}
}

func (c *waitContext) Err() error {
	c.checked.Store(true)
	return c.Context.Err()
}

// Report the blocking select after the call has checked its context.
func (c *waitContext) Done() <-chan struct{} {
	if c.checked.Load() {
		select {
		case c.waiting <- struct{}{}:
		default:
		}
	}
	return c.Context.Done()
}

func waitForSignal(t *testing.T, ctx context.Context, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatalf("call did not reach its wait: %v", ctx.Err())
	}
}

func TestQueuedWritesCancelBeforeSending(t *testing.T) {
	ctx := testContext(t)
	client, peer := openPeer(t, ctx)
	first := status(ctx, client)
	// Reading only the header leaves the first Send blocked on the pipe body.
	var header [4]byte
	if _, err := io.ReadFull(peer, header[:]); err != nil {
		t.Fatal(err)
	}
	queued, cancel := context.WithCancel(ctx)
	defer cancel()
	approvalCtx := &waitContext{Context: queued, waiting: make(chan struct{}, 1)}
	subCtx := &waitContext{Context: queued, waiting: make(chan struct{}, 1)}
	approval := async(func() (*coreclient.Client, error) {
		return client.AnswerApproval(approvalCtx, localipc.ApprovalParams{TreeID: treeA, TaskID: treeA, ApprovalID: "a-1", Decision: "approve"})
	})
	subscription := async(func() (*coreclient.Subscription, error) {
		return client.Subscribe(subCtx, localipc.SubscribeParams{TreeID: treeA})
	})
	for _, waiting := range []<-chan struct{}{approvalCtx.waiting, subCtx.waiting} {
		waitForSignal(t, ctx, waiting)
	}
	cancel()
	if got := wait(t, ctx, approval); got.value != nil || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("queued approval = %+v", got)
	}
	if got := wait(t, ctx, subscription); got.value != nil || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("queued subscription = %+v", got)
	}
	frame, err := localipc.ReadFrame(io.MultiReader(bytes.NewReader(header[:]), peer))
	req, ok := frame.(localipc.Request)
	if err != nil || !ok || req.Method != "status" {
		t.Fatalf("first request = %+v, error = %v", frame, err)
	}
	sendFrame(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.StatusResult{State: "running"}})
	if got := wait(t, ctx, first); got.err != nil || got.value.State != "running" {
		t.Fatalf("first status = %+v", got)
	}
	// The next request on the same wire must be the probe.
	probe := status(ctx, client)
	req = readRequest(t, peer, "status")
	sendFrame(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.StatusResult{State: "running"}})
	if got := wait(t, ctx, probe); got.err != nil {
		t.Fatal(got.err)
	}
	_ = client.Close()
	expectPipeClosed(t, peer)
}

func TestCloseLeavesSentWriteUnresolved(t *testing.T) {
	for _, stage := range []string{"awaiting receipt", "redial", "handshake"} {
		t.Run(stage, func(t *testing.T) {
			ctx := testContext(t)
			conn, peer := pipePair(t, ctx)
			retryConn, retryPeer := pipePair(t, ctx)
			dialStarted := make(chan struct{}, 1)
			var dials atomic.Int32
			opening := async(func() (*coreclient.Client, error) {
				return coreclient.Open(ctx, conn, coreclient.Handshake{MaxMinor: 6, MinMinor: 6}, func(dialCtx context.Context) (net.Conn, error) {
					dials.Add(1)
					dialStarted <- struct{}{}
					if stage == "redial" {
						<-dialCtx.Done()
					}
					// A connection may become available as the dial is cancelled.
					return retryConn, nil
				})
			})
			readFrame(t, peer)
			sendFrame(t, peer, localipc.HelloAck{Major: 1, Minor: 6, InstanceID: instance})
			opened := wait(t, ctx, opening)
			if opened.err != nil {
				t.Fatal(opened.err)
			}
			client := opened.value
			defer client.Close()
			params := localipc.StartTurnParams{Workspace: t.TempDir(), Input: "objective"}
			done := async(func() (*coreclient.Client, error) {
				_, next, err := client.StartTurn(ctx, params)
				return next, err
			})
			req := readRequest(t, peer, "start_turn")
			var wantDials int32
			if stage != "awaiting receipt" {
				wantDials = 1
				_ = peer.Close()
				waitForSignal(t, ctx, dialStarted)
				if stage == "handshake" {
					frame := readFrame(t, retryPeer)
					if _, ok := frame.(localipc.Hello); !ok {
						t.Fatalf("recovery handshake frame = %+v", frame)
					}
				}
			}
			if err := client.Close(); err != nil {
				t.Fatal(err)
			}
			wake, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			got := wait(t, wake, done)
			problem := checkCode(t, got.err, "run_unresolved")
			if got.value != nil || problem.RequestID != req.RequestID || dials.Load() != wantDials {
				t.Fatalf("close = %+v, client = %v, dials = %d", problem, got.value, dials.Load())
			}
			if wantDials != 0 {
				expectPipeClosed(t, retryPeer)
			}
		})
	}
}

func TestHandoffAndWritesWhileSubscriptionIsActive(t *testing.T) {
	ctx := testContext(t)
	client, peer := openPeer(t, ctx)
	sub, id := subscribe(t, ctx, client, peer, treeA)
	sendFrame(t, peer, boundary(id, "replay", 0))
	handoff := async(func() (localipc.PrepareHandoffResult, error) {
		return client.PrepareHandoff(ctx, localipc.PrepareHandoffParams{TreeID: treeA, Workspace: t.TempDir(), Driver: "native", Model: "test/model"})
	})
	handoffReq := readRequest(t, peer, localipc.PrepareHandoff)
	approval := async(func() (*coreclient.Client, error) {
		return client.AnswerApproval(ctx, localipc.ApprovalParams{TreeID: treeA, TaskID: treeA, ApprovalID: "a-1", Decision: "approve"})
	})
	approvalReq := readRequest(t, peer, "answer_approval")
	question := async(func() (*coreclient.Client, error) {
		return client.AnswerQuestion(ctx, localipc.QuestionParams{TreeID: treeA, TaskID: treeA, QuestionID: "q-1", Answer: "answer"})
	})
	questionReq := readRequest(t, peer, "answer_question")
	cancel := async(func() (*coreclient.Client, error) { return client.CancelRun(ctx, target) })
	cancelReq := readRequest(t, peer, "cancel_run")
	sendFrame(t, peer, localipc.Result{RequestID: cancelReq.RequestID, Value: localipc.Empty{}})
	sendFrame(t, peer, event(id, treeA, 1))
	sendFrame(t, peer, localipc.Result{RequestID: questionReq.RequestID, Value: localipc.Empty{}})
	sendFrame(t, peer, localipc.Result{RequestID: approvalReq.RequestID, Value: localipc.Empty{}})
	sendFrame(t, peer, localipc.Result{RequestID: handoffReq.RequestID, Value: localipc.PrepareHandoffResult{Body: "draft"}})
	for _, done := range []<-chan outcome[*coreclient.Client]{approval, question, cancel} {
		if got := wait(t, ctx, done); got.err != nil || got.value != client {
			t.Fatalf("write while streaming = %+v", got)
		}
	}
	if got := wait(t, ctx, handoff); got.err != nil || got.value.Body != "draft" {
		t.Fatalf("handoff while streaming = %+v", got)
	}
	if applied, err := sub.Next(ctx, nil, noOp); !applied || err != nil || sub.LastApplied() != 1 {
		t.Fatalf("event between receipts = %v, %v at %d", applied, err, sub.LastApplied())
	}
}
