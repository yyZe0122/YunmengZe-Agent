package localipc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestWaitWritesAcrossPeerDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan string, 2)
		first, second := make(chan struct{}), make(chan struct{})
		server := testServer(t, &fakeHost{start: func(p StartTurnParams) (StartTurnResult, error) {
			entered <- p.Input
			if p.Input == "first" {
				<-first
			} else {
				<-second
			}
			return StartTurnResult{TreeID: testTree, RunID: p.Input}, nil
		}})
		peer, serveDone := startPeer(t, server, nil)
		client := connectClient(t, peer)
		for _, id := range []string{"first", "second"} {
			sendClient(t, client, id, methodStartTurn, StartTurnParams{Workspace: "w", Input: id})
		}
		<-entered
		<-entered
		_ = client.Close()
		<-serveDone
		done := make(chan error, 1)
		go func() { done <- server.WaitWrites(t.Context()) }()
		synctest.Wait()
		close(first)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("returned before the second write completed: %v", err)
		default:
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if err := server.WaitWrites(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WaitWrites deadline = %v", err)
		}
		close(second)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := server.WaitWrites(ctx); err != nil {
			t.Fatalf("finished receipts required waiting: %v", err)
		}
	})
}

func TestConcurrentWriteRetriesShareCanonicalReceipt(t *testing.T) {
	started := make(chan StartTurnParams, 2)
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	host := &fakeHost{start: func(p StartTurnParams) (StartTurnResult, error) {
		started <- p
		<-release
		return StartTurnResult{TreeID: testTree, RunID: "selected-run"}, nil
	}}
	server := testServer(t, host)
	first, _ := startPeer(t, server, nil)
	second, _ := startPeer(t, server, nil)
	handshakePeer(t, first)
	handshakePeer(t, second)

	envelope := `{"kind":"request","instance_id":"` + testInstance + `","request_id":"write","method":"start_turn","params":`
	writePeer(t, first, framedPayload([]byte(envelope+`{"workspace":"w","input":"i","session_id":"s"}}`)))
	p := awaitValue(t, started)
	if p.Workspace != "w" || p.Input != "i" || p.SessionID == nil || *p.SessionID != "s" {
		t.Fatalf("typed start_turn parameters = %#v", p)
	}
	writePeer(t, second, framedPayload([]byte(envelope+`{"session_id":"s","input":"i","workspace":"w"}}`)))
	writePeer(t, second, framedPayload([]byte(envelope+`{"workspace":"other","input":"i","session_id":"s"}}`)))
	mustError(t, readPeer(t, second), "write", "request_id_conflict")
	writePeer(t, second, mustEncode(t, Request{InstanceID: testInstance, RequestID: "write", Method: methodCancelRun,
		Params: RunParams{TreeID: testTree, RunID: "selected-run"}}))
	mustError(t, readPeer(t, second), "write", "request_id_conflict")
	if host.calls.Load() != 1 {
		t.Fatalf("pending retries called the host %d times", host.calls.Load())
	}
	releaseOnce()
	var receipts [][]byte
	for _, peer := range []net.Conn{first, second} {
		if err := peer.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
			t.Fatal(err)
		}
		var raw bytes.Buffer
		response := mustRead(t, io.TeeReader(peer, &raw))
		want := Result{RequestID: "write", Value: StartTurnResult{TreeID: testTree, RunID: "selected-run"}}
		if response != want {
			t.Fatalf("write receipt = %#v", response)
		}
		receipts = append(receipts, raw.Bytes())
	}
	if !bytes.Equal(receipts[0], receipts[1]) || host.calls.Load() != 1 || host.cancels.Load() != 0 {
		t.Fatal("equivalent retries did not share the single retained receipt")
	}
}

func TestWriteRetryAfterReceiptLoss(t *testing.T) {
	for _, disconnectPending := range []bool{true, false} {
		t.Run(fmt.Sprintf("pending=%t", disconnectPending), func(t *testing.T) {
			started := make(chan struct{}, 2)
			release := make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			t.Cleanup(releaseOnce)
			host := &fakeHost{start: func(StartTurnParams) (StartTurnResult, error) {
				started <- struct{}{}
				<-release
				return StartTurnResult{TreeID: testTree, RunID: "persisted-reply"}, nil
			}}
			server := testServer(t, host)
			first, firstDone := startPeer(t, server, nil)
			c := connectClient(t, first)
			p := StartTurnParams{Workspace: "w", Input: "i"}
			sendClient(t, c, "same", methodStartTurn, p)
			awaitValue(t, started)
			if !disconnectPending {
				releaseOnce()
				server.writeMu.Lock()
				r := server.writes["same"]
				server.writeMu.Unlock()
				awaitValue(t, r.done)
			}
			// The original peer disconnects without reading any receipt.
			_ = c.Close()
			_ = awaitValue(t, firstDone)
			second, _ := startPeer(t, server, nil)
			retry := connectClient(t, second)
			sendClient(t, retry, "same", methodStartTurn, p)
			if disconnectPending {
				sendClient(t, retry, "barrier", methodPing, Empty{})
				if got := mustClientRead(t, retry); got != (Result{RequestID: "barrier", Value: Empty{}}) {
					t.Fatalf("pending retry responded before host completed: %#v", got)
				}
				releaseOnce()
			}
			want := Result{RequestID: "same", Value: StartTurnResult{TreeID: testTree, RunID: "persisted-reply"}}
			if got := mustClientRead(t, retry); got != want || host.calls.Load() != 1 || host.cancels.Load() != 0 {
				t.Fatalf("retry got %#v, host calls = %d, cancels = %d", got, host.calls.Load(), host.cancels.Load())
			}
		})
	}
}

func TestFailedAndOversizedWriteReceiptsAreRetained(t *testing.T) {
	const exactID, oversizedID = "exactly-at-limit", "oversized"
	resultAtSize := func(id string, size int) StartTurnResult {
		result := StartTurnResult{TreeID: testTree}
		base := mustEncode(t, Result{RequestID: id, Value: result})
		result.RunID = strings.Repeat("r", size-len(base))
		if raw := mustEncode(t, Result{RequestID: id, Value: result}); len(raw) != size {
			t.Fatalf("receipt fixture length = %d, want %d", len(raw), size)
		}
		return result
	}
	exact := resultAtSize(exactID, 1024)
	oversized := resultAtSize(oversizedID, 1025)
	host := &fakeHost{start: func(p StartTurnParams) (StartTurnResult, error) {
		switch p.Input {
		case "fail":
			return StartTurnResult{}, CommandError("workflow_failure")
		case "exact":
			return exact, nil
		default:
			return oversized, nil
		}
	}}
	server := testServer(t, host)
	want := Result{RequestID: exactID, Value: exact}
	for step := 0; step < 2; step++ {
		peer, done := startPeer(t, server, nil)
		c := connectClient(t, peer)
		sendClient(t, c, "failed", methodStartTurn, StartTurnParams{Input: "fail"})
		mustError(t, mustClientRead(t, c), "failed", "workflow_failure")
		sendClient(t, c, oversizedID, methodStartTurn, StartTurnParams{Input: "over"})
		mustError(t, mustClientRead(t, c), oversizedID, "receipt_too_large")
		sendClient(t, c, exactID, methodStartTurn, StartTurnParams{Input: "exact"})
		if got := mustClientRead(t, c); got != want {
			t.Fatalf("1024-byte receipt failed: %#v", got)
		}
		_ = c.Close()
		_ = awaitValue(t, done)
	}
	if host.calls.Load() != 3 {
		t.Fatalf("expected success and failures to be retained, host calls = %d", host.calls.Load())
	}
	for id, frame := range map[string]Frame{
		exactID: want, oversizedID: Error{RequestID: oversizedID, Code: "receipt_too_large"},
	} {
		server.writeMu.Lock()
		saved := server.writes[id]
		server.writeMu.Unlock()
		if saved == nil {
			t.Fatalf("no retained receipt for %s", id)
		}
		awaitValue(t, saved.done)
		if !bytes.Equal(saved.bytes, mustEncode(t, frame)) {
			t.Fatalf("retained frame for %s: %d bytes", id, len(saved.bytes))
		}
	}
}

func TestWriteCapacityRejectsNewIDsAndRetainsOldIDs(t *testing.T) {
	host := &fakeHost{}
	server := testServer(t, host)
	peer, _ := startPeer(t, server, nil)
	handshakePeer(t, peer)
	p := RunParams{TreeID: testTree, RunID: "run"}
	exec := func(id string) Frame {
		writePeer(t, peer, mustEncode(t, Request{InstanceID: testInstance, RequestID: id, Method: methodCancelRun, Params: p}))
		return readPeer(t, peer)
	}
	for i := 0; i < 4096; i++ {
		id := fmt.Sprintf("write-%d", i)
		if got := exec(id); got != (Result{RequestID: id, Value: Empty{}}) {
			t.Fatalf("at %d: %#v", i, got)
		}
	}
	mustError(t, exec("write-overflow"), "write-overflow", "idempotency_full")
	for _, id := range []string{"write-0", "write-4095"} {
		if got := exec(id); got != (Result{RequestID: id, Value: Empty{}}) {
			t.Fatalf("retained ID %s: %#v", id, got)
		}
	}
	if host.calls.Load() != 4096 || host.cancels.Load() != 4096 {
		t.Fatalf("capacity changed executions, calls = %d, cancels = %d", host.calls.Load(), host.cancels.Load())
	}
}

func TestRequestIdentifiersAndReservedMethods(t *testing.T) {
	for _, id := range []string{"", strings.Repeat("a", 65), "white space", "line\n", "é", "\x7f"} {
		req := Request{InstanceID: testInstance, RequestID: id, Method: methodPing, Params: Empty{}}
		if _, err := EncodeFrame(req); err == nil {
			t.Fatalf("accepted invalid request ID %q", id)
		}
		b, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		payload := append([]byte(`{"kind":"request",`), b[1:]...)
		if _, err := ReadFrame(bytes.NewReader(framedPayload(payload))); err == nil {
			t.Fatalf("decoded invalid request ID %q", id)
		}
	}
	host := &fakeHost{}
	server := testServer(t, host, "spawn_task", HumanInteractions)
	peer, _ := startPeer(t, server, nil)
	client, err := NewClient(peer, Hello{Major: 1, Minor: 4, Capabilities: []string{"spawn_task", HumanInteractions}})
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"spawn_task", "future_command"} {
		sendClient(t, client, method, method, json.RawMessage(`{"new_params":true}`))
		mustError(t, mustClientRead(t, client), method, "unsupported_command")
	}
	if host.calls.Load() != 0 {
		t.Fatalf("unsupported methods called the host %d times", host.calls.Load())
	}
	id := strings.Repeat("a", 60) + "_.:-"
	sendClient(t, client, id, methodApproval, ApprovalParams{
		TreeID: testTree, TaskID: "task", ApprovalID: "approval", Decision: "approve-once",
	})
	if got := mustClientRead(t, client); got != (Result{RequestID: id, Value: Empty{}}) {
		t.Fatalf("approval response = %#v", got)
	}
	sendClient(t, client, "question", methodQuestion, QuestionParams{
		TreeID: testTree, TaskID: "task", QuestionID: "question", Answer: "answer text",
	})
	if got := mustClientRead(t, client); got != (Result{RequestID: "question", Value: Empty{}}) || host.calls.Load() != 2 {
		t.Fatalf("question response = %#v, host calls = %d", got, host.calls.Load())
	}
}
