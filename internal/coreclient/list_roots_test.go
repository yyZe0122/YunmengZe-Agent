package coreclient_test

import (
	"reflect"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

func TestListRootsUsesTypedReadOnlyQuery(t *testing.T) {
	ctx := testContext(t)
	conn, peer := pipePair(t, ctx)
	caps := []string{localipc.ListRoots}
	opened := async(func() (*coreclient.Client, error) {
		return coreclient.Open(ctx, conn, coreclient.Handshake{MinMinor: 7, MaxMinor: 7, Capabilities: caps}, nil)
	})
	if got := readFrame(t, peer); !reflect.DeepEqual(got, localipc.Hello{Major: 1, Minor: 7, Capabilities: caps}) {
		t.Fatalf("hello = %+v", got)
	}
	sendFrame(t, peer, localipc.HelloAck{Major: 1, Minor: 7, Capabilities: caps, InstanceID: instance})
	ready := wait(t, ctx, opened)
	if ready.err != nil {
		t.Fatal(ready.err)
	}
	defer ready.value.Close()
	p := localipc.ListRootsParams{Workspace: "/workspace"}
	want := localipc.ListRootsResult{Roots: []localipc.RootSummary{{RootID: treeA, UpdatedAt: "2026-01-01T00:00:00Z"}}, Partial: true}
	for _, reply := range []any{want, localipc.LatestRootResult{RootID: treeA}} {
		done := async(func() (localipc.ListRootsResult, error) { return ready.value.ListRoots(ctx, p) })
		req := readRequest(t, peer, localipc.ListRoots)
		if req.Params != p {
			t.Fatalf("list_roots params = %+v, want %+v", req.Params, p)
		}
		sendFrame(t, peer, localipc.Result{RequestID: req.RequestID, Value: reply})
		got := wait(t, ctx, done)
		if _, valid := reply.(localipc.ListRootsResult); valid {
			if got.err != nil || !reflect.DeepEqual(got.value, want) {
				t.Fatalf("ListRoots = %+v, %v", got.value, got.err)
			}
		} else {
			checkCode(t, got.err, "protocol_error")
		}
	}
}
