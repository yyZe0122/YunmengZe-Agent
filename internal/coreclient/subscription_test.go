package coreclient_test

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

func TestStatusReceiptFencesSubscriptionFramesEvenOnEOF(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
	}{{name: "terminal result"}, {name: "command error", code: "storage_error"}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testContext(t)
			client, peer := openPeer(t, ctx)
			sub, id := subscribe(t, ctx, client, peer, treeA)
			sendFrame(t, peer, boundary(id, "replay", 0))
			done := async(func() (coreclient.Receipt, error) {
				_, receipt, err := client.Status(ctx, target)
				return receipt, err
			})
			req := readRequest(t, peer, "status")
			sendFrame(t, peer, event(id, treeA, 1))
			if tc.code == "" {
				sendFrame(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.StatusResult{State: "completed"}})
			} else {
				sendFrame(t, peer, localipc.Error{RequestID: req.RequestID, Code: tc.code, Detail: "committed state unavailable"})
			}
			sendFrame(t, peer, event(id, treeA, 2))
			_ = peer.Close()
			result := wait(t, ctx, done)
			if tc.code == "" {
				if result.err != nil {
					t.Fatal(result.err)
				}
			} else if problem := checkCode(t, result.err, tc.code); problem.Detail != "committed state unavailable" {
				t.Fatalf("status detail = %+v", problem)
			}
			if applied, err := sub.ApplyBefore(ctx, result.value, noOp); !applied || err != nil || sub.LastApplied() != 1 {
				t.Fatalf("prefix = %v, %v at %d", applied, err, sub.LastApplied())
			}
			if applied, err := sub.ApplyBefore(ctx, result.value, noOp); applied || err != nil || sub.LastApplied() != 1 {
				t.Fatalf("prefix crossed receipt: %v, %v at %d", applied, err, sub.LastApplied())
			}
			if applied, err := sub.Next(ctx, nil, noOp); !applied || err != nil || sub.LastApplied() != 2 {
				t.Fatalf("post-receipt frame = %v, %v at %d", applied, err, sub.LastApplied())
			}
			if _, err := sub.Next(ctx, nil, noOp); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("read after last frame = %v", err)
			}
		})
	}
}

func statusReceipt(t *testing.T, ctx context.Context, client *coreclient.Client, peer net.Conn) coreclient.Receipt {
	t.Helper()
	done := async(func() (coreclient.Receipt, error) {
		_, receipt, err := client.Status(ctx, target)
		return receipt, err
	})
	req := readRequest(t, peer, "status")
	sendFrame(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.StatusResult{State: "running"}})
	got := wait(t, ctx, done)
	if got.err != nil {
		t.Fatal(got.err)
	}
	return got.value
}

func TestIdleNextAllowsApplyBefore(t *testing.T) {
	ctx := testContext(t)
	client, peer := openPeer(t, ctx)
	sub, id := subscribe(t, ctx, client, peer, treeA)
	sendFrame(t, peer, boundary(id, "replay", 0))
	receipt := statusReceipt(t, ctx, client, peer)
	nextCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	observed := &waitContext{Context: nextCtx, waiting: make(chan struct{}, 1)}
	next := async(func() (bool, error) { return sub.Next(observed, nil, noOp) })
	waitForSignal(t, ctx, observed.waiting)
	prefix := async(func() (bool, error) { return sub.ApplyBefore(ctx, receipt, noOp) })
	if got := wait(t, ctx, prefix); got.value || got.err != nil {
		t.Fatalf("empty prefix with idle Next = %+v", got)
	}
	select {
	case got := <-next:
		t.Fatalf("idle Next returned before cancellation: %+v", got)
	default:
	}
	cancel()
	if got := wait(t, ctx, next); got.value || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("idle Next after cancellation = %+v", got)
	}
}

func TestBusyConsumerWaitRespectsContextAndIdle(t *testing.T) {
	ctx := testContext(t)
	client, peer := openPeer(t, ctx)
	sub, id := subscribe(t, ctx, client, peer, treeA)
	sendFrame(t, peer, boundary(id, "replay", 0))
	sendFrame(t, peer, event(id, treeA, 1))
	sendFrame(t, peer, event(id, treeA, 2))
	receipt := statusReceipt(t, ctx, client, peer)
	entered, release := make(chan struct{}), make(chan struct{})
	first := async(func() (bool, error) {
		return sub.Next(ctx, nil, func(localipc.Frame) error {
			close(entered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	})
	waitForSignal(t, ctx, entered)
	prefixCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	prefix := async(func() (bool, error) { return sub.ApplyBefore(prefixCtx, receipt, noOp) })
	if got := wait(t, ctx, prefix); got.value || !errors.Is(got.err, context.DeadlineExceeded) {
		t.Fatalf("ApplyBefore blocked by callback = %+v", got)
	}
	idle := time.NewTimer(20 * time.Millisecond)
	defer idle.Stop()
	next := async(func() (bool, error) { return sub.Next(ctx, idle.C, noOp) })
	if got := wait(t, ctx, next); got.value || got.err != nil || sub.LastApplied() != 0 {
		t.Fatalf("idle tick during callback = %+v, cursor = %d", got, sub.LastApplied())
	}
	close(release)
	if got := wait(t, ctx, first); !got.value || got.err != nil || sub.LastApplied() != 1 {
		t.Fatalf("first callback = %+v, cursor = %d", got, sub.LastApplied())
	}
	if applied, err := sub.ApplyBefore(ctx, receipt, noOp); !applied || err != nil || sub.LastApplied() != 2 {
		t.Fatalf("remaining prefix = %v, %v, cursor = %d", applied, err, sub.LastApplied())
	}
}

func TestConnectionFrameBudgetIsSharedAndStopsAt96(t *testing.T) {
	ctx := testContext(t)
	client, peer := openPeer(t, ctx)
	a, aID := subscribe(t, ctx, client, peer, treeA)
	b, bID := subscribe(t, ctx, client, peer, treeB)
	waiting, waitingID := subscribe(t, ctx, client, peer, treeA)
	other, otherPeer := openPeer(t, ctx)
	otherDone := status(ctx, other)
	otherReq := readRequest(t, otherPeer, "status")
	sendFrame(t, peer, boundary(aID, "replay", 0))
	sendFrame(t, peer, boundary(bID, "snapshot", 8))
	sendFrame(t, peer, event(aID, treeA, 1))
	if got, err := a.Next(ctx, nil, noOp); !got || err != nil || a.LastApplied() != 1 {
		t.Fatalf("initial frame = %v, %v at %d", got, err, a.LastApplied())
	}
	sendFrame(t, peer, localipc.Snapshot{SubscriptionID: bID, View: localipc.TreeView{TreeID: treeB, Seq: 8}})
	for i := int64(0); i < 48; i++ {
		sendFrame(t, peer, event(aID, treeA, 2+i))
		if i < 47 {
			sendFrame(t, peer, event(bID, treeB, 9+i))
		}
	}
	// There are now 48 frames on each stream. The separate reply slots still fit.
	sendFrame(t, peer, boundary(waitingID, "replay", 0))
	full := status(ctx, client)
	fullReq := readRequest(t, peer, "status")
	sendFrame(t, peer, localipc.Result{RequestID: fullReq.RequestID, Value: localipc.StatusResult{State: "running"}})
	if got := wait(t, ctx, full); got.err != nil || got.value.State != "running" {
		t.Fatalf("status at 96 frames = %+v", got)
	}
	queryDone := status(ctx, client)
	readRequest(t, peer, "status")
	streamDone := async(func() (bool, error) { return waiting.Next(ctx, nil, noOp) })
	sendFrame(t, peer, event(aID, treeA, 50))
	if err := wait(t, ctx, queryDone).err; !errors.Is(err, coreclient.ErrSlowConsumer) {
		t.Fatalf("pending command at overflow = %v", err)
	}
	if err := wait(t, ctx, streamDone).err; !errors.Is(err, coreclient.ErrSlowConsumer) {
		t.Fatalf("pending subscription at overflow = %v", err)
	}
	if applied, err := a.Next(ctx, nil, noOp); applied || !errors.Is(err, coreclient.ErrSlowConsumer) || a.LastApplied() != 1 || b.LastApplied() != 0 {
		t.Fatalf("stream after overflow = %v, %v, cursors = %d, %d", applied, err, a.LastApplied(), b.LastApplied())
	}
	expectPipeClosed(t, peer)

	sendFrame(t, otherPeer, localipc.Result{RequestID: otherReq.RequestID, Value: localipc.StatusResult{State: "running"}})
	if got := wait(t, ctx, otherDone); got.err != nil || got.value.State != "running" {
		t.Fatalf("unrelated connection = %+v", got)
	}
}

func TestUnsubscribeRetiresOnlyItsID(t *testing.T) {
	ctx := testContext(t)
	client, peer := openPeer(t, ctx)
	old, oldID := subscribe(t, ctx, client, peer, treeA)
	sendFrame(t, peer, boundary(oldID, "replay", 0))
	sendFrame(t, peer, event(oldID, treeA, 1))
	done := async(func() (struct{}, error) { return struct{}{}, old.Unsubscribe(ctx) })
	req := readRequest(t, peer, "unsubscribe")
	if req.RequestID == oldID || req.Params != (localipc.UnsubscribeParams{SubscriptionID: oldID}) {
		t.Fatalf("unsubscribe = %+v, old ID = %s", req, oldID)
	}
	sendFrame(t, peer, event(oldID, treeA, 2))
	sendFrame(t, peer, localipc.Result{RequestID: req.RequestID, Value: localipc.Empty{}})
	if got := wait(t, ctx, done); got.err != nil {
		t.Fatal(got.err)
	}
	fresh, freshID := subscribe(t, ctx, client, peer, treeB)
	if freshID == oldID || freshID == req.RequestID {
		t.Fatalf("new subscription reused a request ID: %s", freshID)
	}
	sendFrame(t, peer, boundary(freshID, "replay", 1))
	sendFrame(t, peer, event(oldID, treeA, 3))
	sendFrame(t, peer, event(freshID, treeB, 1))
	if applied, err := fresh.Next(ctx, nil, noOp); !applied || err != nil || fresh.LastApplied() != 1 || old.LastApplied() != 0 {
		t.Fatalf("new stream = %v, %v, cursors old=%d new=%d", applied, err, old.LastApplied(), fresh.LastApplied())
	}
	if _, err := old.Next(ctx, nil, func(localipc.Frame) error { t.Error("retired subscription applied a frame"); return nil }); err == nil {
		t.Fatal("retired subscription remained active")
	}
	_ = client.Close()
	expectPipeClosed(t, peer)
}

func TestCloseCancellationAndReadFailureWakeAllWaiters(t *testing.T) {
	for _, test := range []struct {
		name string
		want error
	}{
		{name: "close", want: net.ErrClosed},
		{name: "context cancellation", want: context.Canceled},
		{name: "peer EOF", want: io.EOF},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := testContext(t)
			life, cancel := context.WithCancel(ctx)
			defer cancel()
			client, peer := openPeer(t, life)
			sub, _ := subscribe(t, ctx, client, peer, treeA)
			streamDone := async(func() (bool, error) { return sub.Next(ctx, nil, noOp) })
			first, second := status(ctx, client), status(ctx, client)
			readRequest(t, peer, "status")
			readRequest(t, peer, "status")
			switch test.want {
			case net.ErrClosed:
				if err := client.Close(); err != nil {
					t.Fatal(err)
				}
			case context.Canceled:
				cancel()
			case io.EOF:
				_ = peer.Close()
			}
			for _, err := range []error{wait(t, ctx, first).err, wait(t, ctx, second).err, wait(t, ctx, streamDone).err} {
				if !errors.Is(err, test.want) {
					t.Fatalf("waiter error = %v, want %v", err, test.want)
				}
			}
			if err := client.Close(); err != nil {
				t.Fatalf("repeated close = %v", err)
			}
			expectPipeClosed(t, peer)
		})
	}
}
