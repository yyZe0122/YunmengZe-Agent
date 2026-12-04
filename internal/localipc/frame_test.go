package localipc

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	testInstance = "0123456789abcdef0123456789abcdef"
	testTree     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	otherTree    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testAt       = "2026-12-04T01:02:03.123456789Z"
)

var malformedInstanceIDs = map[string]string{
	"empty": "", "31 bytes": testInstance[:31], "33 bytes": testInstance + "a",
	"uppercase": strings.ToUpper(testInstance), "non-hex": testInstance[:31] + "g",
}

func testHello() Hello { return Hello{Major: ProtocolMajor, Capabilities: []string{}} }

func mustEncode(t *testing.T, frame Frame) []byte {
	t.Helper()
	b, err := EncodeFrame(frame)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustRead(t *testing.T, r io.Reader) Frame {
	t.Helper()
	frame, err := ReadFrame(r)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func TestFrameLengthAndTransportBoundaries(t *testing.T) {
	for _, n := range []uint32{0, MaxPayloadBytes + 1, math.MaxUint32} {
		var header [frameHeaderSize]byte
		binary.BigEndian.PutUint32(header[:], n)
		frame, err := ReadFrame(bytes.NewReader(header[:]))
		if frame != nil || !errors.Is(err, ErrFrameSize) {
			t.Fatalf("length %d: got %v, %v", n, frame, err)
		}
	}

	event := Event{SubscriptionID: "sub",
		Event: TreeEvent{TreeID: testTree, Seq: 1, At: testAt, Type: "future.delta", Payload: json.RawMessage(`""`)}}
	base := mustEncode(t, event)
	content := strings.Repeat("x", MaxPayloadBytes+frameHeaderSize-len(base))
	event.Event.Payload = json.RawMessage(strconv.Quote(content))
	exact := mustEncode(t, event)
	if n := binary.BigEndian.Uint32(exact[:frameHeaderSize]); n != MaxPayloadBytes {
		t.Fatalf("encoded length = %d", n)
	}
	got := mustRead(t, bytes.NewReader(exact)).(Event)
	if !bytes.Equal(got.Event.Payload, event.Event.Payload) {
		t.Fatal("exact limit did not round trip")
	}
	event.Event.Payload = json.RawMessage(strconv.Quote(content + "x"))
	output := new(bytes.Buffer)
	if err := WriteFrame(output, event); !errors.Is(err, ErrFrameSize) || output.Len() != 0 {
		t.Fatalf("oversized write: %v, output bytes = %d", err, output.Len())
	}

	hello := mustEncode(t, testHello())
	b := new(bytes.Buffer)
	b.Write(hello)
	b.Write(hello)
	r := &chunkReader{r: b, n: 1}
	for i := 0; i < 2; i++ {
		if _, ok := mustRead(t, r).(Hello); !ok {
			t.Fatal("split and concatenated frames lost alignment")
		}
	}
	if frame, err := ReadFrame(r); frame != nil || err != io.EOF {
		t.Fatalf("expected end of stream, got %v, %v", frame, err)
	}
	for n := 1; n < len(hello); n++ {
		if frame, err := ReadFrame(bytes.NewReader(hello[:n])); frame != nil || err != io.ErrUnexpectedEOF {
			t.Fatalf("cut at %d: got %v, %v", n, frame, err)
		}
	}

	w := new(shortFrameWriter)
	if err := WriteFrame(w, testHello()); !errors.Is(err, io.ErrShortWrite) || w.calls != 1 {
		t.Fatalf("short write: %v, %d writes", err, w.calls)
	}
}

type chunkReader struct {
	r io.Reader
	n int
}

func (r *chunkReader) Read(p []byte) (int, error) { return r.r.Read(p[:min(r.n, len(p))]) }

type shortFrameWriter struct{ calls int }

func (w *shortFrameWriter) Write(p []byte) (int, error) {
	w.calls++
	return len(p) - 1, nil
}

func TestFrameStrictJSON(t *testing.T) {
	hello := `{"kind":"hello","major":1,"minor":0,"capabilities":[]}`
	request := `{"kind":"request","instance_id":"` + testInstance + `","request_id":"req","method":"start_turn","params":`
	event := `{"kind":"event","subscription_id":"sub","tree_id":"` + testTree + `","event":{"seq":"1","at":"` + testAt + `","type":"delta"`
	snapshot := `{"kind":"snapshot","subscription_id":"sub","tree_id":"` + testTree + `","snapshot_seq":"0","tree_state":[],"partial_text":[],"pending":`
	cases := map[string]string{
		"bad UTF-8":            strings.Replace(hello, "hello", "hello\xff", 1),
		"trailing JSON":        hello + ` {}`,
		"trailing garbage":     hello + "x",
		"array envelope":       "[" + hello + "]",
		"case variant":         strings.Replace(hello, "major", "Major", 1),
		"duplicate":            strings.Replace(hello, `"minor":0`, `"minor":0,"minor":0`, 1),
		"escaped duplicate":    strings.Replace(hello, `"kind":"hello"`, `"kind":"hello","\u006bind":"hello"`, 1),
		"missing field":        `{"kind":"hello","major":1,"minor":0}`,
		"wrong type":           strings.Replace(hello, `"major":1`, `"major":"1"`, 1),
		"null required field":  strings.Replace(hello, "[]", "null", 1),
		"null capability":      strings.Replace(hello, "[]", "[null]", 1),
		"nested unknown":       request + `{"workspace":"w","input":"i","padding":0}}`,
		"nested case variant":  request + `{"Workspace":"w","input":"i"}}`,
		"nested escaped key":   request + `{"workspace":"w","input":"i","\u0069nput":"j"}}`,
		"nested null":          request + `{"workspace":"w","input":null}}`,
		"optional null":        request + `{"workspace":"w","input":"i","session_id":null}}`,
		"event unknown key":    event + `,"payload":null,"extra":{}}}`,
		"event payload absent": event + "}}",
		"unknown pending key":  snapshot + `[{"kind":"approval","id":"a","task_id":"1","extra":0}]}`,
		"null pending row":     snapshot + "[null]}",
		"null result state":    `{"kind":"result","request_id":"req","value":{"state":null}}`,
		"missing error ID":     `{"kind":"error","code":"instance_changed"}`,
		"unexpected major":     `{"kind":"error","request_id":"req","code":"command_failed","supported_major":1}`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			if frame, err := ReadFrame(bytes.NewReader(framedPayload([]byte(payload)))); err == nil || frame != nil {
				t.Fatalf("accepted invalid frame: %v, %v", frame, err)
			}
		})
	}

	for _, payload := range []json.RawMessage{
		json.RawMessage("null"), json.RawMessage(`{"unknown": [ "<", 12345678901234567890 ], "unknown": true}`),
	} {
		in := Event{SubscriptionID: "sub",
			Event: TreeEvent{TreeID: testTree, Seq: 1, At: testAt, Type: "future.kind/v2", Payload: payload}}
		out := mustRead(t, bytes.NewReader(mustEncode(t, in))).(Event)
		if out.Event.Type != in.Event.Type || !bytes.Equal(out.Event.Payload, payload) {
			t.Fatalf("opaque value changed on the wire: %q", out.Event.Payload)
		}
	}
}

func requireRejectedFrame(t *testing.T, frame Frame, matches func(error) bool) {
	t.Helper()
	if raw, err := EncodeFrame(frame); !matches(err) || len(raw) != 0 {
		t.Fatalf("EncodeFrame: err = %v, returned %d bytes", err, len(raw))
	}
	var output bytes.Buffer
	if err := WriteFrame(&output, frame); !matches(err) || output.Len() != 0 {
		t.Fatalf("WriteFrame: err = %v, wrote %d bytes", err, output.Len())
	}
}

func requireInvalidFrameUTF8(t *testing.T, frame Frame) {
	t.Helper()
	requireRejectedFrame(t, frame, func(err error) bool { return errors.Is(err, errFrameUTF8) })
}

func TestWriteFrameRejectsInvalidUTF8BeforeWriting(t *testing.T) {
	bad := "invalid\xff"
	badTree, badAt, badType, badPayload := eventAt(1), eventAt(1), eventAt(1), eventAt(1)
	badTree.TreeID, badAt.At, badType.Type = bad, bad, bad
	badPayload.Payload = json.RawMessage(`{"text":"` + bad + `"}`)
	snapshot := func(view TreeView) Frame {
		view.TreeID = testTree
		return Snapshot{SubscriptionID: "sub", View: view}
	}
	for name, frame := range map[string]Frame{
		"hello capability":      Hello{Major: 1, Capabilities: []string{"known", bad}},
		"hello_ack capability":  HelloAck{Major: 1, InstanceID: testInstance, Capabilities: []string{"known", bad}},
		"hello_ack instance_id": HelloAck{Major: 1, InstanceID: bad},
		"request instance_id":   Request{InstanceID: bad, RequestID: "req", Method: methodPing, Params: Empty{}},
		"request request_id":    Request{InstanceID: testInstance, RequestID: bad, Method: methodPing, Params: Empty{}},
		"request method":        Request{InstanceID: testInstance, RequestID: "req", Method: bad, Params: Empty{}},
		"result request_id":     Result{RequestID: bad, Value: Empty{}},
		"error code":            Error{RequestID: "req", Code: bad},
		"error request_id":      Error{RequestID: bad, Code: "command_failed"},
		"snapshot subscription": Snapshot{SubscriptionID: bad, View: viewAt(1)},
		"snapshot tree_id":      Snapshot{SubscriptionID: "sub", View: TreeView{TreeID: bad}},
		"tree state task_id":    snapshot(TreeView{TreeState: []TreeNode{{TaskID: bad, State: "running"}}}),
		"tree state parent_id":  snapshot(TreeView{TreeState: []TreeNode{{TaskID: "task", ParentTaskID: bad, State: "running"}}}),
		"tree state state":      snapshot(TreeView{TreeState: []TreeNode{{TaskID: "task", State: bad}}}),
		"partial text task_id":  snapshot(TreeView{PartialText: []PartialText{{TaskID: bad, Text: "text"}}}),
		"partial text text":     snapshot(TreeView{PartialText: []PartialText{{TaskID: "task", Text: bad}}}),
		"pending kind":          snapshot(TreeView{Pending: []Pending{{Kind: bad, ID: "q", TaskID: "task"}}}),
		"pending id":            snapshot(TreeView{Pending: []Pending{{Kind: "question", ID: bad, TaskID: "task"}}}),
		"pending task_id":       snapshot(TreeView{Pending: []Pending{{Kind: "question", ID: "q", TaskID: bad}}}),
		"event subscription_id": Event{SubscriptionID: bad, Event: eventAt(1)},
		"event tree_id":         Event{SubscriptionID: "sub", Event: badTree},
		"event at":              Event{SubscriptionID: "sub", Event: badAt},
		"event type":            Event{SubscriptionID: "sub", Event: badType},
		"event payload":         Event{SubscriptionID: "sub", Event: badPayload},
	} {
		t.Run(name, func(t *testing.T) { requireInvalidFrameUTF8(t, frame) })
	}
}

func outboundForms[T any](value T) [2]any { return [2]any{value, &value} }

func TestParamsAndValuesRejectInvalidUTF8(t *testing.T) {
	bad := "invalid\xff"
	for name, tc := range map[string]struct {
		method string
		forms  [2]any
	}{
		"run tree_id":          {methodStatus, outboundForms(RunParams{TreeID: bad, RunID: "run"})},
		"run run_id":           {methodStatus, outboundForms(RunParams{TreeID: testTree, RunID: bad})},
		"start workspace":      {methodStartTurn, outboundForms(StartTurnParams{Workspace: bad, Input: "input"})},
		"start input":          {methodStartTurn, outboundForms(StartTurnParams{Workspace: "w", Input: bad})},
		"start session_id":     {methodStartTurn, outboundForms(StartTurnParams{Workspace: "w", Input: "input", SessionID: &bad})},
		"approval tree_id":     {methodApproval, outboundForms(ApprovalParams{TreeID: bad, TaskID: "task", ApprovalID: "a", Decision: "yes"})},
		"approval task_id":     {methodApproval, outboundForms(ApprovalParams{TreeID: testTree, TaskID: bad, ApprovalID: "a", Decision: "yes"})},
		"approval approval_id": {methodApproval, outboundForms(ApprovalParams{TreeID: testTree, TaskID: "task", ApprovalID: bad, Decision: "yes"})},
		"approval decision":    {methodApproval, outboundForms(ApprovalParams{TreeID: testTree, TaskID: "task", ApprovalID: "a", Decision: bad})},
		"question tree_id":     {methodQuestion, outboundForms(QuestionParams{TreeID: bad, TaskID: "task", QuestionID: "q", Answer: "answer"})},
		"question task_id":     {methodQuestion, outboundForms(QuestionParams{TreeID: testTree, TaskID: bad, QuestionID: "q", Answer: "answer"})},
		"question question_id": {methodQuestion, outboundForms(QuestionParams{TreeID: testTree, TaskID: "task", QuestionID: bad, Answer: "answer"})},
		"question answer":      {methodQuestion, outboundForms(QuestionParams{TreeID: testTree, TaskID: "task", QuestionID: "q", Answer: bad})},
		"subscribe tree_id":    {methodSubscribe, outboundForms(SubscribeParams{TreeID: bad})},
		"unsubscribe id":       {methodUnsubscribe, outboundForms(UnsubscribeParams{SubscriptionID: bad})},
		"raw params":           {"future_method", outboundForms(json.RawMessage(`{"text":"` + bad + `"}`))},
	} {
		t.Run(name, func(t *testing.T) {
			for _, params := range tc.forms {
				requireInvalidFrameUTF8(t, Request{InstanceID: testInstance, RequestID: "req", Method: tc.method, Params: params})
			}
		})
	}
	for name, forms := range map[string][2]any{
		"result state":   outboundForms(StatusResult{State: bad}),
		"result tree_id": outboundForms(StartTurnResult{TreeID: bad, RunID: "run"}),
		"result run_id":  outboundForms(StartTurnResult{TreeID: testTree, RunID: bad}),
		"result mode":    outboundForms(SubscribeResult{Mode: bad}),
	} {
		t.Run(name, func(t *testing.T) {
			for _, value := range forms {
				requireInvalidFrameUTF8(t, Result{RequestID: "req", Value: value})
			}
		})
	}
}

func requireFrameRoundTrip(t *testing.T, frame, want Frame) {
	t.Helper()
	var output bytes.Buffer
	if err := WriteFrame(&output, frame); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, &output); got != want {
		t.Fatalf("round trip = %#v, want %#v", got, want)
	}
}

func TestWhitelistedParamsAndValuesRoundTrip(t *testing.T) {
	const text = "原文\uFFFD"
	for method, forms := range map[string][2]any{
		methodPing:        outboundForms(Empty{}),
		methodStatus:      outboundForms(RunParams{TreeID: testTree, RunID: text}),
		methodStartTurn:   outboundForms(StartTurnParams{Workspace: text, Input: text}),
		methodCancelRun:   outboundForms(RunParams{TreeID: testTree, RunID: text}),
		methodApproval:    outboundForms(ApprovalParams{TreeID: testTree, TaskID: "task", ApprovalID: "a", Decision: text}),
		methodQuestion:    outboundForms(QuestionParams{TreeID: testTree, TaskID: "task", QuestionID: "q", Answer: text}),
		methodSubscribe:   outboundForms(SubscribeParams{TreeID: testTree, AfterSeq: 1}),
		methodUnsubscribe: outboundForms(UnsubscribeParams{SubscriptionID: "sub"}),
	} {
		t.Run(method, func(t *testing.T) {
			want := Request{InstanceID: testInstance, RequestID: "req", Method: method, Params: forms[0]}
			for _, params := range forms {
				frame := want
				frame.Params = params
				requireFrameRoundTrip(t, frame, want)
			}
		})
	}
	for name, forms := range map[string][2]any{
		"empty result":      outboundForms(Empty{}),
		"status result":     outboundForms(StatusResult{State: text}),
		"start turn result": outboundForms(StartTurnResult{TreeID: testTree, RunID: text}),
		"subscribe result":  outboundForms(SubscribeResult{Mode: "replay", HeadSeq: 1}),
	} {
		t.Run(name, func(t *testing.T) {
			for _, value := range forms {
				requireFrameRoundTrip(t, Result{RequestID: "req", Value: value}, Result{RequestID: "req", Value: forms[0]})
			}
		})
	}
}

func TestFutureMethodRawParams(t *testing.T) {
	const method = "future_method"
	want := json.RawMessage("{\"text\":\"原文\uFFFD\"}")
	for _, params := range outboundForms(want) {
		frame := Request{InstanceID: testInstance, RequestID: "req", Method: method, Params: params}
		got := mustRead(t, bytes.NewReader(mustEncode(t, frame))).(Request)
		raw, ok := got.Params.(json.RawMessage)
		if got.InstanceID != frame.InstanceID || got.RequestID != frame.RequestID || got.Method != method || !ok || !bytes.Equal(raw, want) {
			t.Fatalf("round trip of %T = %#v, want raw params %q", params, got, want)
		}
	}
	for _, bad := range []json.RawMessage{nil, {}, json.RawMessage("null"), json.RawMessage("[]"), json.RawMessage("{")} {
		for _, params := range outboundForms(bad) {
			frame := Request{InstanceID: testInstance, RequestID: "req", Method: method, Params: params}
			requireRejectedFrame(t, frame, func(err error) bool { return err != nil })
		}
	}
}

func TestRequestsRejectParamsForWrongMethod(t *testing.T) {
	unsupported := func(err error) bool {
		return err != nil && strings.Contains(err.Error(), "unsupported request params type")
	}
	const run = `{"tree_id":"` + testTree + `","run_id":"run"}`
	for method, raw := range map[string]string{
		methodPing:        `{}`,
		methodStatus:      run,
		methodStartTurn:   `{"workspace":"w","input":"i"}`,
		methodCancelRun:   run,
		methodApproval:    `{"tree_id":"` + testTree + `","task_id":"task","approval_id":"a","decision":"yes"}`,
		methodQuestion:    `{"tree_id":"` + testTree + `","task_id":"task","question_id":"q","answer":"yes"}`,
		methodSubscribe:   `{"tree_id":"` + testTree + `","after_seq":"0"}`,
		methodUnsubscribe: `{"subscription_id":"sub"}`,
	} {
		t.Run(method, func(t *testing.T) {
			for _, params := range outboundForms(json.RawMessage(raw)) {
				frame := Request{InstanceID: testInstance, RequestID: "req", Method: method, Params: params}
				requireRejectedFrame(t, frame, unsupported)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		method string
		forms  [2]any
	}{
		{"start_turn with ping params", methodStartTurn, outboundForms(Empty{})},
		{"ping with status params", methodPing, outboundForms(RunParams{TreeID: testTree, RunID: "run"})},
		{"future method with ping params", "future_method", outboundForms(Empty{})},
		{"future method with start_turn params", "future_method", outboundForms(StartTurnParams{Workspace: "w", Input: "i"})},
		{"reserved method with ping params", "spawn_task", outboundForms(Empty{})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, params := range tc.forms {
				frame := Request{InstanceID: testInstance, RequestID: "req", Method: tc.method, Params: params}
				requireRejectedFrame(t, frame, unsupported)
			}
		})
	}
}

type testTextBytes []byte

func (testTextBytes) MarshalText() ([]byte, error) { panic("unexpected custom MarshalText") }

type testTextStruct struct{}

func (testTextStruct) MarshalText() ([]byte, error) { panic("unexpected custom MarshalText") }

type testJSONBytes []byte

func (testJSONBytes) MarshalJSON() ([]byte, error) { panic("unexpected custom MarshalJSON") }

type testDualMarshaler struct{ calls int }

func (m *testDualMarshaler) MarshalText() ([]byte, error) {
	m.calls++
	return []byte{0xff}, nil
}

func (m *testDualMarshaler) MarshalJSON() ([]byte, error) {
	m.calls++
	return []byte(`"valid text"`), nil
}

type testTextMarshaler interface {
	MarshalText() ([]byte, error)
}

type testTextMarshalerParams struct {
	Workspace string            `json:"workspace"`
	Input     testTextMarshaler `json:"input"`
}

func TestFramesRejectUnlistedTypesBeforeEncoding(t *testing.T) {
	dual := &testDualMarshaler{}
	for name, value := range map[string]any{
		"nil":                 nil,
		"map":                 map[string]any{"state": "running"},
		"typed nil text key":  map[testTextMarshaler]string{(*time.Time)(nil): "v"},
		"custom struct":       struct{ State string }{"running"},
		"text byte slice":     testTextBytes{0xff},
		"text struct":         testTextStruct{},
		"JSON marshaler":      testJSONBytes(`{"state":"running"}`),
		"declared text field": testTextMarshalerParams{Workspace: "w", Input: dual},
	} {
		t.Run(name, func(t *testing.T) {
			requireRejectedFrame(t, Request{InstanceID: testInstance, RequestID: "req", Method: "future_method", Params: value},
				func(err error) bool {
					return err != nil && strings.Contains(err.Error(), "unsupported request params type")
				})
			requireRejectedFrame(t, Result{RequestID: "req", Value: value},
				func(err error) bool {
					return err != nil && strings.Contains(err.Error(), "unsupported result value type")
				})
		})
	}
	if dual.calls != 0 {
		t.Fatalf("called the dual marshaler %d times", dual.calls)
	}
	for _, value := range []any{StatusResult{}, StartTurnResult{}, SubscribeResult{}} {
		frame := Request{InstanceID: testInstance, RequestID: "req", Method: "future_method", Params: value}
		requireRejectedFrame(t, frame, func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "unsupported request params type")
		})
	}
	for _, value := range []any{
		RunParams{}, StartTurnParams{}, ApprovalParams{}, QuestionParams{},
		SubscribeParams{}, UnsubscribeParams{}, json.RawMessage(`{"state":"running"}`),
	} {
		requireRejectedFrame(t, Result{RequestID: "req", Value: value}, func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "unsupported result value type")
		})
	}
}

func TestFramesRejectNilProtocolPointersBeforeEncoding(t *testing.T) {
	for method, params := range map[string]any{
		methodPing:        (*Empty)(nil),
		methodStatus:      (*RunParams)(nil),
		methodStartTurn:   (*StartTurnParams)(nil),
		methodCancelRun:   (*RunParams)(nil),
		methodApproval:    (*ApprovalParams)(nil),
		methodQuestion:    (*QuestionParams)(nil),
		methodSubscribe:   (*SubscribeParams)(nil),
		methodUnsubscribe: (*UnsubscribeParams)(nil),
		"future_method":   (*json.RawMessage)(nil),
	} {
		t.Run(method+" params", func(t *testing.T) {
			frame := Request{InstanceID: testInstance, RequestID: "req", Method: method, Params: params}
			requireRejectedFrame(t, frame, func(err error) bool {
				return err != nil && strings.Contains(err.Error(), "nil request params pointer")
			})
		})
	}
	for _, value := range []any{(*Empty)(nil), (*StatusResult)(nil), (*StartTurnResult)(nil), (*SubscribeResult)(nil)} {
		t.Run(fmt.Sprintf("%T result", value), func(t *testing.T) {
			requireRejectedFrame(t, Result{RequestID: "req", Value: value}, func(err error) bool {
				return err != nil && strings.Contains(err.Error(), "nil result value pointer")
			})
		})
	}
}

func TestFramesRejectMalformedInstanceIDs(t *testing.T) {
	for kind, makeFrame := range map[string]func(string) Frame{
		"request": func(id string) Frame {
			return Request{InstanceID: id, RequestID: "req", Method: methodPing, Params: Empty{}}
		},
		"hello_ack": func(id string) Frame { return HelloAck{Major: ProtocolMajor, InstanceID: id} },
	} {
		payload := mustEncode(t, makeFrame(testInstance))[frameHeaderSize:]
		for name, id := range malformedInstanceIDs {
			t.Run(kind+"/"+name, func(t *testing.T) {
				var output bytes.Buffer
				if err := WriteFrame(&output, makeFrame(id)); err == nil || !strings.Contains(err.Error(), "invalid instance_id") || output.Len() != 0 {
					t.Fatalf("outbound instance_id %q: err = %v, wrote %d bytes", id, err, output.Len())
				}
				raw := framedPayload(bytes.Replace(payload, []byte(testInstance), []byte(id), 1))
				if frame, err := ReadFrame(bytes.NewReader(raw)); frame != nil || err == nil || !strings.Contains(err.Error(), "invalid instance_id") {
					t.Fatalf("inbound instance_id %q: frame = %#v, err = %v", id, frame, err)
				}
			})
		}
	}
}

func TestHandshakeFramesEncodeCanonicalCapabilitySets(t *testing.T) {
	names := []string{"z", "alpha", "z"}
	for _, frame := range []Frame{Hello{Major: 1, Capabilities: names},
		HelloAck{Major: 1, InstanceID: testInstance, Capabilities: names}} {
		if raw := mustEncode(t, frame); !bytes.Contains(raw[frameHeaderSize:], []byte(`"capabilities":["alpha","z"]`)) {
			t.Fatalf("capabilities were not canonical on the wire: %s", raw[frameHeaderSize:])
		}
	}
	if strings.Join(names, ",") != "z,alpha,z" {
		t.Fatalf("encoding changed the offered capabilities: %v", names)
	}
}

func TestEventPayloadEncodesAsOneValueWithinFrameDepth(t *testing.T) {
	p := Event{SubscriptionID: "sub", Event: TreeEvent{TreeID: testTree, Seq: 1, At: testAt, Type: "delta"}}
	for _, bad := range []string{"", "true false", `null,"injected":42`, "\"\xff\""} {
		p.Event.Payload = json.RawMessage(bad)
		if _, err := EncodeFrame(p); err == nil {
			t.Fatalf("accepted invalid raw value %q", bad)
		}
	}
	for _, depth := range []int{9998, 9999} {
		p.Event.Payload = json.RawMessage(strings.Repeat("[", depth) + "null" + strings.Repeat("]", depth))
		if !json.Valid(p.Event.Payload) {
			t.Fatal("standalone value should fit the standard JSON depth limit")
		}
		b, err := EncodeFrame(p)
		if depth == 9998 {
			if err != nil {
				t.Fatal(err)
			}
			got := mustRead(t, bytes.NewReader(b)).(Event)
			if !bytes.Equal(got.Event.Payload, p.Event.Payload) {
				t.Fatal("deep value changed")
			}
		} else if err == nil {
			t.Fatal("frame nesting exceeded the Go JSON depth limit")
		}
	}
}

func TestWireSequenceIsAnExactCanonicalString(t *testing.T) {
	for _, seq := range []int64{0, 1<<53 + 1, math.MaxInt64} {
		sub := Request{InstanceID: testInstance, RequestID: "sub", Method: methodSubscribe,
			Params: SubscribeParams{TreeID: testTree, AfterSeq: seq}}
		reply := Result{RequestID: "sub", Value: SubscribeResult{Mode: "replay", HeadSeq: seq}}
		snap := Snapshot{SubscriptionID: "sub", View: TreeView{TreeID: testTree, Seq: seq}}
		frames := map[string]Frame{"after_seq": sub, "head_seq": reply, "snapshot_seq": snap}
		if seq > 0 {
			frames["seq"] = Event{SubscriptionID: "sub",
				Event: TreeEvent{TreeID: testTree, Seq: seq, At: testAt, Type: "delta", Payload: json.RawMessage("null")}}
		}
		for key, frame := range frames {
			b := mustEncode(t, frame)
			want := strconv.Quote(key) + ":" + strconv.Quote(strconv.FormatInt(seq, 10))
			if !bytes.Contains(b[frameHeaderSize:], []byte(want)) {
				t.Fatalf("expected %s on the wire", want)
			}
			got := mustRead(t, bytes.NewReader(b))
			if roundTrip := mustEncode(t, got); !bytes.Equal(b, roundTrip) {
				t.Fatalf("%s changed on round trip", want)
			}
			for _, bad := range []string{"1", "null", `""`, `"-1"`, `"+1"`, `"01"`, `" 1"`, `"1 "`, `"9223372036854775808"`} {
				modified := bytes.Replace(b[frameHeaderSize:], []byte(want), []byte(strconv.Quote(key)+":"+bad), 1)
				if _, err := ReadFrame(bytes.NewReader(framedPayload(modified))); err == nil {
					t.Fatalf("accepted %s = %s", key, bad)
				}
			}
		}
	}
	zero := Event{SubscriptionID: "sub",
		Event: TreeEvent{TreeID: testTree, At: testAt, Type: "delta", Payload: json.RawMessage("null")}}
	if _, err := EncodeFrame(zero); err == nil {
		t.Fatal("event sequence zero accepted")
	}
}
