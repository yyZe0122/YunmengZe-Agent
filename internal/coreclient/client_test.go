package coreclient_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

const (
	instance     = "11111111111111111111111111111111"
	nextInstance = "22222222222222222222222222222222"
	treeA        = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	treeB        = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	runID        = "cccccccccccccccccccccccccccccccc"
)

var target = localipc.RunParams{TreeID: treeA, RunID: runID}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func pipePair(t *testing.T, ctx context.Context) (net.Conn, net.Conn) {
	t.Helper()
	conn, peer := net.Pipe()
	deadline, _ := ctx.Deadline()
	if err := peer.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		_ = peer.Close()
	})
	return conn, peer
}

type outcome[T any] struct {
	value T
	err   error
}

func async[T any](run func() (T, error)) <-chan outcome[T] {
	done := make(chan outcome[T], 1)
	go func() {
		value, err := run()
		done <- outcome[T]{value, err}
	}()
	return done
}

func wait[T any](t *testing.T, ctx context.Context, done <-chan outcome[T]) outcome[T] {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-ctx.Done():
		t.Fatalf("request or subscription did not wake: %v", ctx.Err())
		return outcome[T]{}
	}
}

func readFrame(t *testing.T, peer net.Conn) localipc.Frame {
	t.Helper()
	frame, err := localipc.ReadFrame(peer)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func sendFrame(t *testing.T, peer net.Conn, frame localipc.Frame) {
	t.Helper()
	if err := localipc.WriteFrame(peer, frame); err != nil {
		t.Fatal(err)
	}
}

func readRequest(t *testing.T, peer net.Conn, method string) localipc.Request {
	t.Helper()
	frame := readFrame(t, peer)
	request, ok := frame.(localipc.Request)
	if !ok || request.Method != method || request.InstanceID != instance {
		t.Fatalf("frame = %#v, want %s request", frame, method)
	}
	return request
}

func expectPipeClosed(t *testing.T, peer net.Conn) {
	t.Helper()
	if f, err := localipc.ReadFrame(peer); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("remaining frame = %+v, error = %v, want closed pipe", f, err)
	}
}

func checkCode(t *testing.T, err error, code string) localipc.Error {
	t.Helper()
	var problem localipc.Error
	if !errors.As(err, &problem) || problem.Code != code {
		t.Fatalf("error = %v, want %s", err, code)
	}
	return problem
}

func openPeer(t *testing.T, ctx context.Context) (*coreclient.Client, net.Conn) {
	t.Helper()
	conn, peer := pipePair(t, ctx)
	caps := []string{localipc.HumanInteractions, "tree", localipc.TurnHandoff, localipc.TurnRules, localipc.TurnSelection}
	h := coreclient.Handshake{MaxMinor: 6, MinMinor: 5, Capabilities: caps}
	done := async(func() (*coreclient.Client, error) { return coreclient.Open(ctx, conn, h, nil) })
	if hello := readFrame(t, peer); !reflect.DeepEqual(hello, localipc.Hello{Major: 1, Minor: 6, Capabilities: caps}) {
		t.Fatalf("hello = %+v", hello)
	}
	sendFrame(t, peer, localipc.HelloAck{Major: 1, Minor: 5, Capabilities: caps, InstanceID: instance})
	result := wait(t, ctx, done)
	if result.err != nil {
		t.Fatal(result.err)
	}
	t.Cleanup(func() { _ = result.value.Close() })
	return result.value, peer
}

func TestHandshakeUsesCallerRangeAndPreservesVersionMismatch(t *testing.T) {
	for _, test := range []struct {
		name string
		ack  localipc.Frame
		code string
	}{
		{name: "caller minimum", ack: localipc.HelloAck{Major: 1, Minor: 2, Capabilities: []string{"tree"}, InstanceID: instance}},
		{name: "incompatible ack", ack: localipc.HelloAck{Major: 2, Minor: 4, Capabilities: []string{"tree"}, InstanceID: instance}, code: "version_mismatch"},
		{name: "explicit rejection", ack: localipc.Error{Code: "version_mismatch", SupportedMajor: new(uint32(2))}, code: "version_mismatch"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := testContext(t)
			conn, peer := pipePair(t, ctx)
			h := coreclient.Handshake{MaxMinor: 4, MinMinor: 2, Capabilities: []string{"tree"}}
			done := async(func() (*coreclient.Client, error) { return coreclient.Open(ctx, conn, h, nil) })
			if got := readFrame(t, peer); !reflect.DeepEqual(got, localipc.Hello{Major: 1, Minor: 4, Capabilities: []string{"tree"}}) {
				t.Fatalf("hello = %+v", got)
			}
			sendFrame(t, peer, test.ack)
			result := wait(t, ctx, done)
			if test.code == "" {
				if result.err != nil || result.value.Negotiated().Minor != 2 {
					t.Fatalf("client = %v, error = %v", result.value, result.err)
				}
				_ = result.value.Close()
			} else {
				problem := checkCode(t, result.err, test.code)
				if problem.SupportedMajor == nil || *problem.SupportedMajor != 2 || result.value != nil {
					t.Fatalf("version mismatch = %+v, client = %v", problem, result.value)
				}
			}
			expectPipeClosed(t, peer)
		})
	}
}

func subscribe(t *testing.T, ctx context.Context, client *coreclient.Client, peer net.Conn, tree string) (*coreclient.Subscription, string) {
	t.Helper()
	params := localipc.SubscribeParams{TreeID: tree}
	done := async(func() (*coreclient.Subscription, error) { return client.Subscribe(ctx, params) })
	req := readRequest(t, peer, "subscribe")
	if req.Params != params {
		t.Fatalf("subscribe params = %+v, want %+v", req.Params, params)
	}
	result := wait(t, ctx, done)
	if result.err != nil {
		t.Fatal(result.err)
	}
	return result.value, req.RequestID
}

func boundary(id, mode string, seq int64) localipc.Result {
	return localipc.Result{RequestID: id, Value: localipc.SubscribeResult{Mode: mode, HeadSeq: seq}}
}

func event(id, tree string, seq int64) localipc.Event {
	return localipc.Event{SubscriptionID: id, Event: localipc.TreeEvent{TreeID: tree, Seq: seq, At: "2026-12-09T00:00:00Z", Type: "fixture.event", Payload: []byte("null")}}
}

func status(ctx context.Context, client *coreclient.Client) <-chan outcome[localipc.StatusResult] {
	return async(func() (localipc.StatusResult, error) {
		value, _, err := client.Status(ctx, target)
		return value, err
	})
}

func noOp(localipc.Frame) error { return nil }

func TestConcurrentRepliesAndSubscriptionsPreserveWireOrder(t *testing.T) {
	ctx := testContext(t)
	client, peer := openPeer(t, ctx)
	a, aID := subscribe(t, ctx, client, peer, treeA)
	b, bID := subscribe(t, ctx, client, peer, treeB)
	statusDone := status(ctx, client)
	statusReq := readRequest(t, peer, "status")
	rulesDone := async(func() (localipc.TurnRulesResult, error) {
		return client.TurnRules(ctx, localipc.TurnRulesParams{TreeID: treeA, RunID: runID})
	})
	rulesReq := readRequest(t, peer, localipc.TurnRules)
	wantRules := localipc.TurnRulesResult{{TaskID: treeA, StartSeq: 1, State: localipc.RulesUnrecorded}}
	snapshot := localipc.Snapshot{SubscriptionID: bID, View: localipc.TreeView{TreeID: treeB, Seq: 8}}
	for _, frame := range []localipc.Frame{
		boundary(bID, "snapshot", 8), boundary(aID, "replay", 2), snapshot,
		localipc.Result{RequestID: rulesReq.RequestID, Value: wantRules}, event(aID, treeA, 1), event(bID, treeB, 9),
		localipc.Result{RequestID: statusReq.RequestID, Value: localipc.StatusResult{State: "running"}}, event(aID, treeA, 2),
	} {
		sendFrame(t, peer, frame)
	}
	if got := wait(t, ctx, rulesDone); got.err != nil || !reflect.DeepEqual(got.value, wantRules) {
		t.Fatalf("rules reply = %+v, %v", got.value, got.err)
	}
	if got := wait(t, ctx, statusDone); got.err != nil || got.value.State != "running" {
		t.Fatalf("status reply = %+v, %v", got.value, got.err)
	}
	params := localipc.InteractionParams{TreeID: treeB, TaskID: treeB, Kind: localipc.ApprovalKind, ID: "approval"}
	detailDone := async(func() (bool, error) {
		return b.Next(ctx, nil, func(frame localipc.Frame) error {
			if snapshot, ok := frame.(localipc.Snapshot); !ok || snapshot.View.TreeID != treeB || snapshot.View.Seq != 8 || b.LastApplied() != 0 {
				return fmt.Errorf("snapshot callback got %+v at cursor %d", frame, b.LastApplied())
			}
			detail, err := client.GetInteraction(ctx, params)
			if err == nil && (detail.Interaction.InteractionParams != params || detail.Interaction.Summary != "fixture approval") {
				return fmt.Errorf("interaction reply = %+v", detail)
			}
			return err
		})
	})
	detailReq := readRequest(t, peer, localipc.GetInteraction)
	sendFrame(t, peer, event(aID, treeA, 3))
	sendFrame(t, peer, event(bID, treeB, 10))
	sendFrame(t, peer, localipc.Result{RequestID: detailReq.RequestID, Value: localipc.InteractionResult{Interaction: localipc.InteractionDetail{
		InteractionParams: params, RunID: runID, Lineage: []localipc.LineageEntry{{TaskID: treeB, AdmissionSeq: 1}},
		Effects: new(uint8(1)), Summary: "fixture approval",
	}}})
	if got := wait(t, ctx, detailDone); got.err != nil || !got.value || b.LastApplied() != 8 {
		t.Fatalf("applying snapshot = %+v, cursor = %d", got, b.LastApplied())
	}
	for _, stream := range []struct {
		sub        *coreclient.Subscription
		tree       string
		from, thru int64
	}{{a, treeA, 1, 3}, {b, treeB, 9, 10}} {
		for seq := stream.from; seq <= stream.thru; seq++ {
			applied, err := stream.sub.Next(ctx, nil, func(frame localipc.Frame) error {
				e, ok := frame.(localipc.Event)
				if !ok || e.Event.TreeID != stream.tree || e.Event.Seq != seq || stream.sub.LastApplied() != seq-1 {
					return fmt.Errorf("event callback got %+v at cursor %d", frame, stream.sub.LastApplied())
				}
				return nil
			})
			if err != nil || !applied || stream.sub.LastApplied() != seq {
				t.Fatalf("applying sequence %d = %v, %v, cursor %d", seq, applied, err, stream.sub.LastApplied())
			}
		}
	}
}

func TestWrongResultTypeDoesNotReachAnotherWaiter(t *testing.T) {
	ctx := testContext(t)
	client, peer := openPeer(t, ctx)
	first := status(ctx, client)
	firstReq := readRequest(t, peer, "status")
	second := status(ctx, client)
	secondReq := readRequest(t, peer, "status")
	sendFrame(t, peer, localipc.Result{RequestID: firstReq.RequestID, Value: localipc.Empty{}})
	sendFrame(t, peer, localipc.Result{RequestID: secondReq.RequestID, Value: localipc.StatusResult{State: "completed"}})
	problem := checkCode(t, wait(t, ctx, first).err, "protocol_error")
	if problem.RequestID != firstReq.RequestID || !strings.Contains(problem.Detail, "status receipt") {
		t.Fatalf("wrong-result error = %+v", problem)
	}
	if got := wait(t, ctx, second); got.err != nil || got.value.State != "completed" {
		t.Fatalf("second status = %+v", got)
	}
}

func TestSubscriptionCursorStopsOnWrongTreeGapOrCallbackError(t *testing.T) {
	callbackErr := errors.New("callback failed")
	for _, test := range []struct {
		name, tree string
		seq        int64
		callback   bool
	}{
		{name: "wrong tree", tree: treeB, seq: 2},
		{name: "sequence gap", tree: treeA, seq: 3},
		{name: "callback failed", tree: treeA, seq: 2, callback: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := testContext(t)
			client, peer := openPeer(t, ctx)
			sub, id := subscribe(t, ctx, client, peer, treeA)
			sendFrame(t, peer, boundary(id, "replay", 1))
			sendFrame(t, peer, event(id, treeA, 1))
			if got, err := sub.Next(ctx, nil, noOp); !got || err != nil || sub.LastApplied() != 1 {
				t.Fatalf("initial frame = %v, %v at %d", got, err, sub.LastApplied())
			}
			sendFrame(t, peer, event(id, test.tree, test.seq))
			called := false
			got, err := sub.Next(ctx, nil, func(localipc.Frame) error {
				called = true
				return callbackErr
			})
			if got || err == nil || called != test.callback || sub.LastApplied() != 1 ||
				test.callback && err != callbackErr || !test.callback && !strings.Contains(err.Error(), "next subscription sequence") {
				t.Fatalf("invalid frame = %v, %v, callback = %t, cursor = %d", got, err, called, sub.LastApplied())
			}
		})
	}
}
