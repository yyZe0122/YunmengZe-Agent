package coreclient_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

func TestGetTurnHandoffTypedQuery(t *testing.T) {
	ctx := testContext(t)
	conn, peer := pipePair(t, ctx)
	caps := []string{localipc.TurnHandoff}
	opened := async(func() (*coreclient.Client, error) {
		return coreclient.Open(ctx, conn, coreclient.Handshake{MaxMinor: 5, MinMinor: 5, Capabilities: caps}, nil)
	})
	if got := readFrame(t, peer); !reflect.DeepEqual(got, localipc.Hello{Major: 1, Minor: 5, Capabilities: caps}) {
		t.Fatalf("hello = %+v", got)
	}
	sendFrame(t, peer, localipc.HelloAck{Major: 1, Minor: 5, Capabilities: caps, InstanceID: instance})
	ready := wait(t, ctx, opened)
	if ready.err != nil {
		t.Fatal(ready.err)
	}
	defer ready.value.Close()

	source := localipc.HandoffBinding{Seq: 1, Selection: localipc.HandoffSelection{
		Driver: "native", Provider: "fixture", Model: "fixture/src", Role: "general",
		RequestedMode: "agent", Mode: "agent", BackendRef: treeA,
	}}
	selected := localipc.HandoffSelection{
		Driver: "codex", Provider: "official", Model: "official/model", Role: "general",
		RequestedMode: "agent", Mode: "agent", BackendRef: "fixture-thread",
	}
	record := localipc.TurnHandoffRecord{
		HandoffMetadata: localipc.HandoffMetadata{
			Source: source, Target: selected, BaseSeq: 3, Bytes: 19,
			SHA256: strings.Repeat("a", 64), ConfirmationSHA256: strings.Repeat("b", 64),
		},
		State: localipc.HandoffApplied, Effective: localipc.HandoffBinding{Seq: 5, Selection: selected},
	}
	for _, want := range []localipc.TurnHandoffResult{{Handoff: &record}, {}} {
		got := async(func() (localipc.TurnHandoffResult, error) { return ready.value.GetTurnHandoff(ctx, target) })
		req := readRequest(t, peer, localipc.GetTurnHandoff)
		if req.Params != target {
			t.Fatalf("get_turn_handoff params = %+v, want %+v", req.Params, target)
		}
		sendFrame(t, peer, localipc.Result{RequestID: req.RequestID, Value: want})
		if result := wait(t, ctx, got); result.err != nil || !reflect.DeepEqual(result.value, want) {
			t.Fatalf("get_turn_handoff = %+v, %v, want %+v", result.value, result.err, want)
		}
	}
}

func TestGetTurnHandoffRequiresCapabilityBeforeBusinessFrames(t *testing.T) {
	for _, minor := range []uint32{4, 5} {
		ctx := testContext(t)
		conn, peer := pipePair(t, ctx)
		capture := &capturedWrites{}
		caps := []string{localipc.TurnSelection}
		if minor == 4 {
			caps = append(caps, localipc.TurnHandoff)
		}
		opened := async(func() (*coreclient.Client, error) {
			return coreclient.Open(ctx, recordingConn{Conn: conn, capture: capture},
				coreclient.Handshake{MaxMinor: minor, Capabilities: caps}, nil)
		})
		readFrame(t, peer)
		sendFrame(t, peer, localipc.HelloAck{Major: 1, Minor: minor, Capabilities: caps, InstanceID: instance})
		ready := wait(t, ctx, opened)
		if ready.err != nil {
			t.Fatal(ready.err)
		}
		_, err := ready.value.GetTurnHandoff(ctx, target)
		_ = ready.value.Close()
		checkCode(t, err, "unsupported_command")
		if len(capture.requests) != 0 {
			t.Fatalf("minor %d sent %d business frames", minor, len(capture.requests))
		}
	}
}
