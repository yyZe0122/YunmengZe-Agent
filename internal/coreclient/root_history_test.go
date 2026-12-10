package coreclient_test

import (
	"reflect"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

func TestRootHistoryUsesTypedOptionalQuery(t *testing.T) {
	for _, negotiated := range []bool{true, false} {
		ctx := testContext(t)
		conn, peer := pipePair(t, ctx)
		caps := []string{"tree", localipc.RootHistory}
		offered := coreclient.Handshake{MinMinor: 7, MaxMinor: 7,
			Capabilities: []string{"tree"}, OptionalCapabilities: []string{localipc.RootHistory}}
		opened := async(func() (*coreclient.Client, error) { return coreclient.Open(ctx, conn, offered, nil) })
		if got := readFrame(t, peer); !reflect.DeepEqual(got, localipc.Hello{Major: 1, Minor: 7, Capabilities: []string{localipc.RootHistory, "tree"}}) {
			t.Fatalf("hello = %+v", got)
		}
		if !negotiated {
			caps = caps[:1]
		}
		sendFrame(t, peer, localipc.HelloAck{Major: 1, Minor: 7, Capabilities: caps, InstanceID: instance})
		ready := wait(t, ctx, opened)
		if ready.err != nil {
			t.Fatal(ready.err)
		}
		t.Cleanup(func() { _ = ready.value.Close() })
		params := localipc.RootHistoryParams{Workspace: "/work", TreeID: treeA, HeadSeq: 4, BeforeSeq: new(int64(3))}
		if !negotiated {
			_, err := ready.value.RootHistory(ctx, params)
			checkCode(t, err, "unsupported_command")
			continue
		}
		want := localipc.RootHistoryResult{RootHistory: localipc.RootHistoryPage{
			TreeID: treeA, HeadSeq: 4, NextBeforeSeq: 1, NextAfterSeq: 2,
			Records: []localipc.RootHistoryRecord{{Seq: 2, At: "2026-01-01T00:00:00Z", RunID: treeA, Type: "thinking", Text: "思考"}},
		}}
		for _, value := range []any{want, localipc.Empty{}} {
			done := async(func() (localipc.RootHistoryResult, error) { return ready.value.RootHistory(ctx, params) })
			req := readRequest(t, peer, localipc.RootHistory)
			if !reflect.DeepEqual(req.Params, params) {
				t.Fatalf("request = %+v, want %+v", req.Params, params)
			}
			sendFrame(t, peer, localipc.Result{RequestID: req.RequestID, Value: value})
			got := wait(t, ctx, done)
			if _, ok := value.(localipc.RootHistoryResult); ok {
				if got.err != nil || !reflect.DeepEqual(got.value, want) {
					t.Fatalf("RootHistory = %+v, %v", got.value, got.err)
				}
			} else {
				checkCode(t, got.err, "protocol_error")
			}
		}
	}
}
