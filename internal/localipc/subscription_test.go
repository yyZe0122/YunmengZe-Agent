package localipc

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func viewAt(seq int64) TreeView {
	return TreeView{
		TreeID: testTree, Seq: seq,
		TreeState:   []TreeNode{{TaskID: "root", State: "running"}},
		PartialText: []PartialText{{TaskID: "root", Text: fmt.Sprintf("projection-%d", seq)}},
	}
}

func eventAt(seq int64) TreeEvent {
	return TreeEvent{TreeID: testTree, Seq: seq, At: testAt, Type: "delta", Payload: json.RawMessage("null")}
}

func seedAt(t *testing.T, server *Server, seq int64) {
	t.Helper()
	if err := server.Seed(testTree, seq, viewAt(seq)); err != nil {
		t.Fatal(err)
	}
}

func publishAt(t *testing.T, server *Server, seq int64) {
	t.Helper()
	if err := server.Publish(testTree, eventAt(seq), viewAt(seq)); err != nil {
		t.Fatal(err)
	}
}

func subscribeClient(t *testing.T, c *Client, id, treeID string, after int64) *Cursor {
	t.Helper()
	cursor, err := c.Subscribe(id, treeID, after)
	if err != nil {
		t.Fatal(err)
	}
	return cursor
}

func applyFrame(t *testing.T, c *Cursor, frame Frame) {
	t.Helper()
	if err := c.Apply(frame, func(Frame) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func mustSubscribeResult(t *testing.T, client *Client, cursor *Cursor, mode string, head int64) {
	t.Helper()
	reply := mustClientRead(t, client)
	if reply != (Result{RequestID: cursor.id, Value: SubscribeResult{Mode: mode, HeadSeq: head}}) {
		t.Fatalf("subscribe receipt = %#v", reply)
	}
	applyFrame(t, cursor, reply)
}

func mustEvent(t *testing.T, client *Client, cursor *Cursor, seq int64) {
	t.Helper()
	frame := mustClientRead(t, client)
	if event, ok := frame.(Event); !ok || event.Event.Seq != seq {
		t.Fatalf("expected event %d, got %#v", seq, frame)
	}
	applyFrame(t, cursor, frame)
	if cursor.LastApplied() != seq {
		t.Fatalf("applied cursor = %d, want %d", cursor.LastApplied(), seq)
	}
}

func mustPing(t *testing.T, client *Client) {
	t.Helper()
	sendClient(t, client, "barrier", methodPing, Empty{})
	if got := mustClientRead(t, client); got != (Result{RequestID: "barrier", Value: Empty{}}) {
		t.Fatalf("unexpected frame before ping receipt: %#v", got)
	}
}

type gatedConn struct {
	net.Conn
	gateWrite int
	writes    int
	entered   chan struct{}
	release   chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

func gatePeer(t *testing.T, server *Server, writeNumber int) (net.Conn, *gatedConn, <-chan error) {
	t.Helper()
	gate := &gatedConn{gateWrite: writeNumber, entered: make(chan struct{}),
		release: make(chan struct{}), closed: make(chan struct{})}
	c, done := startPeer(t, server, func(conn net.Conn) net.Conn {
		gate.Conn = conn
		return gate
	})
	return c, gate, done
}

func (c *gatedConn) Write(b []byte) (int, error) {
	c.writes++
	if c.writes == c.gateWrite {
		close(c.entered)
		select {
		case <-c.release:
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	return c.Conn.Write(b)
}

func (c *gatedConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// Publish has finished enqueueing and the gated writer cannot drain the
// queue. Observe its state while holding the same locks as publication.
func mustHaveLiveQueue(t *testing.T, server *Server, id string, frames, bytes int) {
	t.Helper()
	value, _ := server.trees.Load(testTree)
	tree := value.(*tree)
	tree.mu.Lock()
	defer tree.mu.Unlock()
	for sub := range tree.subscribers {
		if sub.id != id {
			continue
		}
		conn := sub.conn
		conn.mu.Lock()
		defer conn.mu.Unlock()
		if conn.endErr != nil || conn.liveFrames != frames || conn.liveBytes != bytes {
			t.Fatalf("live queue = %d frames, %d bytes, closing error %v, want %d frames, %d bytes",
				conn.liveFrames, conn.liveBytes, conn.endErr, frames, bytes)
		}
		return
	}
	t.Fatalf("subscription %q was detached before overflow", id)
}

func TestSubscribeBoundaryIsAtomicWithPublish(t *testing.T) {
	cases := []struct {
		after int64
		mode  string
		live  []int64
	}{
		{6, "snapshot", []int64{11}},
		{7, "replay", []int64{8, 9, 10, 11}},
		{10, "replay", []int64{11}},
		{11, "", nil},
	}
	for _, tc := range cases {
		t.Run(strconv.FormatInt(tc.after, 10), func(t *testing.T) {
			host := &fakeHost{}
			server := testServer(t, host)
			seedAt(t, server, 7)
			for seq := int64(8); seq <= 9; seq++ {
				publishAt(t, server, seq)
			}
			view := viewAt(10)
			if err := server.Publish(testTree, eventAt(10), view); err != nil {
				t.Fatal(err)
			}
			view.PartialText[0].Text = "mutated after publication"

			peer, gate, _ := gatePeer(t, server, 2)
			c := connectClient(t, peer)
			cursor := subscribeClient(t, c, "boundary", testTree, tc.after)
			awaitValue(t, gate.entered)
			published := make(chan error, 1)
			go func() { published <- server.Publish(testTree, eventAt(11), viewAt(11)) }()
			if err := awaitValue(t, published); err != nil {
				t.Fatal(err)
			}
			close(gate.release)

			if tc.after == 11 {
				mustError(t, mustClientRead(t, c), "boundary", "cursor_ahead")
				// Failed subscription receipts remain stable on this connection.
				sendClient(t, c, "boundary", methodSubscribe, SubscribeParams{TreeID: testTree, AfterSeq: 11})
				mustError(t, mustClientRead(t, c), "boundary", "cursor_ahead")
				mustPing(t, c)
				return
			}
			mustSubscribeResult(t, c, cursor, tc.mode, 10)
			if tc.mode == "snapshot" {
				frame := mustClientRead(t, c)
				s, ok := frame.(Snapshot)
				if !ok || s.View.Seq != 10 || len(s.View.PartialText) != 1 || s.View.PartialText[0].Text != "projection-10" {
					t.Fatalf("snapshot boundary drifted: %#v", frame)
				}
				applyFrame(t, cursor, frame)
			}
			var seqs []int64
			for _, seq := range tc.live {
				mustEvent(t, c, cursor, seq)
				seqs = append(seqs, cursor.LastApplied())
			}
			if !slices.Equal(seqs, tc.live) {
				t.Fatalf("applied %v, want %v", seqs, tc.live)
			}
			mustPing(t, c)
			if host.calls.Load() != 0 {
				t.Fatalf("IPC subscription called the host %d times", host.calls.Load())
			}
		})
	}
}

func TestPublicationRejectsInvalidViewsWithoutAdvancing(t *testing.T) {
	server := testServer(t, &fakeHost{})
	tooBig := viewAt(8)
	tooBig.PartialText[0].Text = strings.Repeat("x", MaxPayloadBytes)
	wrongTree := viewAt(8)
	wrongTree.TreeID = otherTree
	for _, bad := range []struct {
		id   string
		head int64
		view TreeView
	}{
		{"bad", 8, TreeView{TreeID: "bad", Seq: 8}},
		{testTree, -1, viewAt(-1)},
		{testTree, 8, viewAt(7)},
		{testTree, 8, wrongTree},
		{testTree, 8, tooBig},
	} {
		if err := server.Seed(bad.id, bad.head, bad.view); err == nil {
			t.Fatalf("accepted invalid seed tree %q at %d", bad.id, bad.head)
		}
	}
	seedAt(t, server, 7)
	if err := server.Seed(testTree, 8, viewAt(8)); err == nil {
		t.Fatal("second seed replaced the known tree")
	}

	badTime := eventAt(8)
	badTime.At = "2026-12-04T01:02:03+00:00"
	badValue := eventAt(8)
	badValue.Payload = json.RawMessage("true false")
	wrongEventTree := eventAt(8)
	wrongEventTree.TreeID = otherTree
	oversized := eventAt(8)
	oversized.Payload = json.RawMessage(strconv.Quote(strings.Repeat("e", MaxPayloadBytes-10)))
	for _, bad := range []struct {
		event TreeEvent
		view  TreeView
	}{
		{eventAt(0), viewAt(0)},
		{eventAt(6), viewAt(6)},
		{eventAt(9), viewAt(9)},
		{wrongEventTree, viewAt(8)},
		{eventAt(8), wrongTree},
		{eventAt(8), viewAt(9)},
		{eventAt(8), tooBig},
		{badTime, viewAt(8)},
		{badValue, viewAt(8)},
		{oversized, viewAt(8)},
	} {
		if err := server.Publish(testTree, bad.event, bad.view); err == nil {
			t.Fatalf("accepted invalid publication at %d", bad.event.Seq)
		}
	}
	if err := server.Publish(otherTree, wrongEventTree, wrongTree); err == nil {
		t.Fatal("publication created an unknown tree")
	}
	peer, _ := startPeer(t, server, nil)
	c := connectClient(t, peer)
	missing := subscribeClient(t, c, "missing", otherTree, 0)
	mustError(t, mustClientRead(t, c), missing.id, "tree_not_found")
	cursor := subscribeClient(t, c, "unchanged", testTree, 7)
	mustSubscribeResult(t, c, cursor, "replay", 7)
	publishAt(t, server, 8)
	mustEvent(t, c, cursor, 8)

	negative := `{"kind":"request","instance_id":"` + testInstance +
		`","request_id":"negative","method":"subscribe","params":{"tree_id":"` + testTree + `","after_seq":"-1"}}`
	badPeer, done := startPeer(t, server, nil)
	handshakePeer(t, badPeer)
	writePeer(t, badPeer, framedPayload([]byte(negative)))
	if err := awaitValue(t, done); err == nil {
		t.Fatal("negative cursor was accepted")
	}
	mustPing(t, c)

	maxView := viewAt(math.MaxInt64)
	maxView.TreeID = otherTree
	if err := server.Seed(otherTree, math.MaxInt64, maxView); err != nil {
		t.Fatal(err)
	}
	maxEvent := eventAt(math.MaxInt64)
	maxEvent.TreeID = otherTree
	if err := server.Publish(otherTree, maxEvent, maxView); err == nil {
		t.Fatal("publication at MaxInt64 advanced or reused the sequence")
	}
	maxCursor := subscribeClient(t, c, "max", otherTree, math.MaxInt64)
	mustSubscribeResult(t, c, maxCursor, "replay", math.MaxInt64)
}

func TestHistoryUsesIndependentFrameAndWireByteLimits(t *testing.T) {
	t.Run("64-frame prefix", func(t *testing.T) {
		s := testServer(t, &fakeHost{})
		seedAt(t, s, 0)
		for seq := int64(1); seq <= 70; seq++ {
			publishAt(t, s, seq)
		}
		peer, _ := startPeer(t, s, nil)
		c := connectClient(t, peer)
		old := subscribeClient(t, c, "old", testTree, 5)
		mustSubscribeResult(t, c, old, "snapshot", 70)
		applyFrame(t, old, mustClientRead(t, c))
		prefix := subscribeClient(t, c, "prefix", testTree, 6)
		mustSubscribeResult(t, c, prefix, "replay", 70)
		for seq := int64(7); seq <= 70; seq++ {
			mustEvent(t, c, prefix, seq)
		}
		mustPing(t, c)
	})
	t.Run("4 MiB", func(t *testing.T) {
		s := testServer(t, &fakeHost{})
		seedAt(t, s, 0)
		payload := json.RawMessage(strconv.Quote(strings.Repeat("b", 850<<10)))
		for seq := int64(1); seq <= 5; seq++ {
			event := eventAt(seq)
			event.Payload = payload
			if err := s.Publish(testTree, event, viewAt(seq)); err != nil {
				t.Fatal(err)
			}
		}
		peer, _ := startPeer(t, s, nil)
		c := connectClient(t, peer)
		old := subscribeClient(t, c, "old", testTree, 0)
		mustSubscribeResult(t, c, old, "snapshot", 5)
		applyFrame(t, old, mustClientRead(t, c))
		replay := subscribeClient(t, c, "replay", testTree, 1)
		mustSubscribeResult(t, c, replay, "replay", 5)
		for seq := int64(2); seq <= 5; seq++ {
			mustEvent(t, c, replay, seq)
		}
		mustPing(t, c)
	})
}

func TestSlowConnectionIsIsolatedAndResumesFromLastApplied(t *testing.T) {
	host := &fakeHost{}
	server := testServer(t, host)
	seedAt(t, server, 0)
	fastPeer, _ := startPeer(t, server, nil)
	fast := connectClient(t, fastPeer)
	fastCursor := subscribeClient(t, fast, "fast", testTree, 0)
	mustSubscribeResult(t, fast, fastCursor, "replay", 0)
	slowPeer, gate, slowDone := gatePeer(t, server, 4)
	slow := connectClient(t, slowPeer)
	slowCursor := subscribeClient(t, slow, "slow", testTree, 0)
	mustSubscribeResult(t, slow, slowCursor, "replay", 0)
	publishAt(t, server, 1)
	mustEvent(t, fast, fastCursor, 1)
	mustEvent(t, slow, slowCursor, 1)
	publishAt(t, server, 2)
	awaitValue(t, gate.entered)
	mustEvent(t, fast, fastCursor, 2)
	queuedBytes := 0
	for seq := int64(3); seq <= 34; seq++ {
		publishAt(t, server, seq)
		mustEvent(t, fast, fastCursor, seq)
		queuedBytes += len(mustEncode(t, Event{SubscriptionID: slowCursor.id, Event: eventAt(seq)}))
	}
	mustHaveLiveQueue(t, server, slowCursor.id, 32, queuedBytes)
	publishAt(t, server, 35)
	mustEvent(t, fast, fastCursor, 35)
	if err := awaitValue(t, slowDone); !errors.Is(err, errSlowClient) {
		t.Fatalf("slow connection remained open: %v", err)
	}
	if frame, err := clientRead(t, slow); frame != nil || err == nil || slowCursor.LastApplied() != 1 {
		t.Fatalf("slow cursor advanced through an undelivered frame: %v, %v, seq %d", frame, err, slowCursor.LastApplied())
	}
	resumePeer, _ := startPeer(t, server, nil)
	resume := connectClient(t, resumePeer)
	resumeCursor := subscribeClient(t, resume, "resumed", testTree, slowCursor.LastApplied())
	mustSubscribeResult(t, resume, resumeCursor, "replay", 35)
	for seq := int64(2); seq <= 35; seq++ {
		mustEvent(t, resume, resumeCursor, seq)
	}
	publishAt(t, server, 36)
	mustEvent(t, fast, fastCursor, 36)
	mustEvent(t, resume, resumeCursor, 36)
	if host.calls.Load() != 0 || host.cancels.Load() != 0 {
		t.Fatal("connection teardown affected host commands")
	}
}

func TestLiveQueueAlsoDisconnectsOnWireBytes(t *testing.T) {
	server := testServer(t, &fakeHost{})
	seedAt(t, server, 0)
	peer, gate, done := gatePeer(t, server, 3)
	c := connectClient(t, peer)
	cursor := subscribeClient(t, c, "slow", testTree, 0)
	mustSubscribeResult(t, c, cursor, "replay", 0)
	publish := func(seq int64, size int) {
		ev := eventAt(seq)
		ev.Payload = json.RawMessage(`""`)
		base := len(mustEncode(t, Event{SubscriptionID: cursor.id, Event: ev}))
		ev.Payload = json.RawMessage(strconv.Quote(strings.Repeat("b", size-base)))
		if err := server.Publish(testTree, ev, viewAt(seq)); err != nil {
			t.Fatal(err)
		}
	}
	publishAt(t, server, 1) // in flight
	awaitValue(t, gate.entered)
	const chunk = 750 << 10
	const limit = 2 << 20
	publish(2, chunk)
	publish(3, chunk)
	mustHaveLiveQueue(t, server, cursor.id, 2, 2*chunk)
	publish(4, limit-2*chunk)
	mustHaveLiveQueue(t, server, cursor.id, 3, limit)
	publishAt(t, server, 5)
	if err := awaitValue(t, done); !errors.Is(err, errSlowClient) {
		t.Fatalf("queued bytes did not close the slow peer: %v", err)
	}
}

func TestUnsubscribeReceiptEndsTheStream(t *testing.T) {
	host := &fakeHost{}
	server := testServer(t, host)
	seedAt(t, server, 0)
	peer, gate, done := gatePeer(t, server, 3)
	c := connectClient(t, peer)
	cursor := subscribeClient(t, c, "sub", testTree, 0)
	mustSubscribeResult(t, c, cursor, "replay", 0)
	publishAt(t, server, 1)
	awaitValue(t, gate.entered)
	publishAt(t, server, 2)

	unsub := UnsubscribeParams{SubscriptionID: "sub"}
	sendClient(t, c, "unsub", methodUnsubscribe, unsub)
	// Reading the next request proves the server processed unsubscribe,
	// while the first event is still blocked in the writer.
	sendClient(t, c, "barrier", methodPing, Empty{})
	publishAt(t, server, 3)
	close(gate.release)
	mustEvent(t, c, cursor, 1)
	mustEvent(t, c, cursor, 2)
	if got := mustClientRead(t, c); got != (Result{RequestID: "unsub", Value: Empty{}}) {
		t.Fatalf("unsubscribe receipt = %#v", got)
	}
	if got := mustClientRead(t, c); got != (Result{RequestID: "barrier", Value: Empty{}}) {
		t.Fatalf("tail after unsubscribe: %#v", got)
	}
	sendClient(t, c, "unsub", methodUnsubscribe, unsub)
	if got := mustClientRead(t, c); got != (Result{RequestID: "unsub", Value: Empty{}}) {
		t.Fatalf("unsubscribe retry = %#v", got)
	}
	sendClient(t, c, "unsub", methodUnsubscribe, UnsubscribeParams{SubscriptionID: "different"})
	mustError(t, mustClientRead(t, c), "unsub", "request_id_conflict")
	sendClient(t, c, "sub", methodSubscribe, SubscribeParams{TreeID: testTree, AfterSeq: 1})
	mustError(t, mustClientRead(t, c), "sub", "request_id_conflict")
	sendClient(t, c, "sub", methodUnsubscribe, unsub)
	mustError(t, mustClientRead(t, c), "sub", "request_id_conflict")
	sendClient(t, c, "sub", methodSubscribe, SubscribeParams{TreeID: testTree, AfterSeq: 0})
	mustSubscribeResult(t, c, cursor, "replay", 0)
	publishAt(t, server, 4)
	mustPing(t, c)
	_ = c.Close()
	_ = awaitValue(t, done)
	if host.calls.Load() != 0 || host.cancels.Load() != 0 {
		t.Fatal("unsubscription called the host")
	}
}

type cutSnapshotConn struct {
	net.Conn
	writes int
}

func (c *cutSnapshotConn) Write(p []byte) (int, error) {
	c.writes++
	if c.writes == 3 {
		p = p[:len(p)/2]
	}
	return c.Conn.Write(p)
}

func TestPartialSnapshotNeverAdvancesCursor(t *testing.T) {
	server := testServer(t, &fakeHost{})
	seedAt(t, server, 10)
	peer, done := startPeer(t, server, func(conn net.Conn) net.Conn {
		return &cutSnapshotConn{Conn: conn}
	})
	c := connectClient(t, peer)
	cursor := subscribeClient(t, c, "sub", testTree, 4)
	mustSubscribeResult(t, c, cursor, "snapshot", 10)
	if frame, err := clientRead(t, c); frame != nil || !errors.Is(err, io.ErrUnexpectedEOF) || cursor.LastApplied() != 4 {
		t.Fatalf("partial snapshot delivered: %#v, %v, seq %d", frame, err, cursor.LastApplied())
	}
	if err := awaitValue(t, done); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("server did not report partial write: %v", err)
	}
	retryPeer, _ := startPeer(t, server, nil)
	retry := connectClient(t, retryPeer)
	cursor = subscribeClient(t, retry, "retry", testTree, cursor.LastApplied())
	mustSubscribeResult(t, retry, cursor, "snapshot", 10)
	applyFrame(t, cursor, mustClientRead(t, retry))
	publishAt(t, server, 11)
	mustEvent(t, retry, cursor, 11)
}

func TestCursorRejectsMismatchesAndTracksApplication(t *testing.T) {
	if _, err := NewCursor("sub", testTree, -1); err == nil {
		t.Fatal("negative cursor accepted")
	}
	c, err := NewCursor("sub", testTree, 6)
	if err != nil {
		t.Fatal(err)
	}
	snap := Snapshot{SubscriptionID: "sub", View: viewAt(10)}
	next := Event{SubscriptionID: "sub", Event: eventAt(11)}
	unexpected := func(Frame) error {
		t.Error("mismatched frame reached the application")
		return nil
	}
	if err := c.Apply(snap, unexpected); err == nil || c.LastApplied() != 6 {
		t.Fatal("snapshot applied before subscribe result")
	}
	boundary := Result{RequestID: "sub", Value: SubscribeResult{Mode: "snapshot", HeadSeq: 10}}
	applyFrame(t, c, boundary)
	badTree := viewAt(10)
	badTree.TreeID = otherTree
	for _, wrong := range []Frame{
		next,
		Snapshot{SubscriptionID: "sub", View: badTree},
		Snapshot{SubscriptionID: "other", View: viewAt(10)},
		Snapshot{SubscriptionID: "sub", View: viewAt(9)},
	} {
		if err := c.Apply(wrong, unexpected); err == nil || c.LastApplied() != 6 {
			t.Fatalf("cursor accepted %#v", wrong)
		}
	}
	applyErr := errors.New("projection application failed")
	reject := func(Frame) error { return applyErr }
	if err := c.Apply(snap, reject); err != applyErr || c.LastApplied() != 6 {
		t.Fatalf("failed snapshot moved cursor: %v", err)
	}
	applyFrame(t, c, snap)
	applyFrame(t, c, boundary)
	wrongTreeEvent := eventAt(11)
	wrongTreeEvent.TreeID = otherTree
	for _, wrong := range []Frame{
		snap,
		Event{SubscriptionID: "sub", Event: wrongTreeEvent},
		Event{SubscriptionID: "other", Event: eventAt(11)},
		Event{SubscriptionID: "sub", Event: eventAt(12)},
		Event{SubscriptionID: "sub", Event: eventAt(10)},
	} {
		if err := c.Apply(wrong, unexpected); err == nil || c.LastApplied() != 10 {
			t.Fatalf("cursor accepted %#v", wrong)
		}
	}
	if err := c.Apply(next, reject); err != applyErr || c.LastApplied() != 10 {
		t.Fatalf("failed event moved cursor: %v", err)
	}
	applyFrame(t, c, next)
	if c.LastApplied() != 11 {
		t.Fatalf("applied sequence = %d", c.LastApplied())
	}
}
