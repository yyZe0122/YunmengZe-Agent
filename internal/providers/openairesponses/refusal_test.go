package openairesponses

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

const completedTool = `{"type":"function_call","status":"completed","call_id":"call_1","name":"lookup","arguments":"{}"}`

func TestStreamRetainsRefusalFromAddedFrames(t *testing.T) {
	tests := []struct {
		name string
		part string
		text string
	}{
		{
			name: "content part with text",
			part: `{"type":"response.content_part.added","output_index":1,"content_index":0,"part":{"type":"refusal","refusal":"I cannot comply."}}`,
			text: "I cannot comply.",
		},
		{
			name: "content part with empty text",
			part: `{"type":"response.content_part.added","output_index":1,"content_index":0,"part":{"type":"refusal","refusal":""}}`,
		},
		{
			name: "output item with refusal part",
			part: `{"type":"response.output_item.added","output_index":1,"item":{"type":"message","status":"in_progress","content":[{"type":"refusal","refusal":"I cannot comply."}]}}`,
			text: "I cannot comply.",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := collectResponseFrames(t, test.part, `{"type":"response.completed","response":{"output":[`+completedTool+`]}}`)
			assertRefusal(t, result, test.text)
		})
	}
}

func TestStreamMergesRefusalTextAcrossFrames(t *testing.T) {
	const addedText = "I cannot comply."
	tests := []struct {
		name   string
		deltas []string
		text   string
	}{
		{name: "delta repeats added text", deltas: []string{addedText}, text: addedText},
		{name: "deltas replay and extend added text", deltas: []string{"I cannot", " comply. No.", " No."}, text: addedText + " No. No."},
		{name: "deltas continue added text", deltas: []string{" No.", " No."}, text: addedText + " No. No."},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			addedPart := fmt.Sprintf(`{"type":"refusal","refusal":%q}`, addedText)
			addedItem := `{"type":"message","status":"in_progress","content":[` + addedPart + `]}`
			frames := []string{
				`{"type":"response.output_item.added","output_index":0,"item":` + addedItem + `}`,
				`{"type":"response.content_part.added","output_index":0,"content_index":0,"part":` + addedPart + `}`,
			}
			for _, delta := range test.deltas {
				frames = append(frames, fmt.Sprintf(`{"type":"response.refusal.delta","output_index":0,"content_index":0,"delta":%q}`, delta))
			}
			donePart := fmt.Sprintf(`{"type":"refusal","refusal":%q}`, test.text)
			doneItem := `{"type":"message","status":"completed","content":[` + donePart + `]}`
			frames = append(frames,
				fmt.Sprintf(`{"type":"response.refusal.done","output_index":0,"content_index":0,"refusal":%q}`, test.text),
				`{"type":"response.content_part.done","output_index":0,"content_index":0,"part":`+donePart+`}`,
				`{"type":"response.output_item.done","output_index":0,"item":`+doneItem+`}`,
				`{"type":"response.completed","response":{"output":[`+doneItem+`,`+completedTool+`]}}`,
			)
			assertRefusal(t, collectResponseFrames(t, frames...), test.text)
		})
	}
}

func TestStreamResolvesAmbiguousRefusalPrefix(t *testing.T) {
	tests := []struct {
		name string
		full string
	}{
		{name: "done confirms continuation", full: "**我不能帮忙。**"},
		{name: "done confirms replay", full: "*我不能帮忙。**"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := collectResponseFrames(t,
				`{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"refusal","refusal":"*"}}`,
				`{"type":"response.refusal.delta","output_index":0,"content_index":0,"delta":"*我不能帮忙。**"}`,
				fmt.Sprintf(`{"type":"response.refusal.done","output_index":0,"content_index":0,"refusal":%q}`, test.full),
				fmt.Sprintf(`{"type":"response.completed","response":{"output":[{"type":"message","status":"completed","content":[{"type":"refusal","refusal":%q}]},%s]}}`, test.full, completedTool),
			)
			assertRefusal(t, result, test.full)
		})
	}
}

func TestStreamResolvesPartialRefusalReplay(t *testing.T) {
	const addedText = "我不能帮忙。"
	tests := []struct {
		name          string
		deltas        []string
		snapshot      string
		completedOnly bool
		want          string
	}{
		{
			name:     "continuation shares one prefix delta",
			deltas:   []string{"我", "可以解释原因。"},
			snapshot: addedText + "我可以解释原因。",
			want:     addedText + "我可以解释原因。",
		},
		{
			name:          "completed confirms continuation",
			deltas:        []string{"我", "可以解释原因。"},
			snapshot:      addedText + "我可以解释原因。",
			completedOnly: true,
			want:          addedText + "我可以解释原因。",
		},
		{
			name:     "continuation shares multiple prefix deltas",
			deltas:   []string{"我", "不能", "可以"},
			snapshot: addedText + "我不能可以",
			want:     addedText + "我不能可以",
		},
		{
			name:     "done confirms continuation",
			deltas:   []string{"我"},
			snapshot: addedText + "我",
			want:     addedText + "我",
		},
		{
			name:     "done confirms replay",
			deltas:   []string{"我"},
			snapshot: addedText,
			want:     addedText,
		},
		{
			name:   "completed omits refusal",
			deltas: []string{"我"},
			want:   addedText + "我",
		},
		{
			name:     "continuation shares prefix after full replay",
			deltas:   []string{"我", "不能", "帮忙。", "我可以解释。"},
			snapshot: addedText + "我可以解释。",
			want:     addedText + "我可以解释。",
		},
		{
			name:     "done replaces provisional refusal text",
			deltas:   []string{"我"},
			snapshot: "当前无法处理。",
			want:     "当前无法处理。",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			frames := []string{
				fmt.Sprintf(`{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"refusal","refusal":%q}}`, addedText),
			}
			for _, delta := range test.deltas {
				frames = append(frames, fmt.Sprintf(`{"type":"response.refusal.delta","output_index":0,"content_index":0,"delta":%q}`, delta))
			}
			output := completedTool
			if test.snapshot != "" {
				if !test.completedOnly {
					frames = append(frames, fmt.Sprintf(`{"type":"response.refusal.done","output_index":0,"content_index":0,"refusal":%q}`, test.snapshot))
				}
				output = fmt.Sprintf(`{"type":"message","status":"completed","content":[{"type":"refusal","refusal":%q}]},%s`, test.snapshot, completedTool)
			}
			frames = append(frames, `{"type":"response.completed","response":{"output":[`+output+`]}}`)
			assertRefusal(t, collectResponseFrames(t, frames...), test.want)
		})
	}
}

func TestStreamSnapshotAfterDeltaDoesNotRestartRefusalReplay(t *testing.T) {
	result := collectResponseFrames(t,
		`{"type":"response.refusal.delta","output_index":0,"content_index":0,"delta":"我不能"}`,
		`{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"refusal","refusal":"我不能帮忙。"}}`,
		`{"type":"response.refusal.delta","output_index":0,"content_index":0,"delta":"帮忙。"}`,
		`{"type":"response.completed","response":{"output":[`+completedTool+`]}}`,
	)
	assertRefusal(t, result, "我不能帮忙。")
}

func TestStreamPreservesPendingRefusalThroughEmptySnapshots(t *testing.T) {
	result := collectResponseFrames(t,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","status":"in_progress","content":[{"type":"refusal","refusal":"I cannot"}]}}`,
		`{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"refusal","refusal":""}}`,
		`{"type":"response.refusal.delta","output_index":0,"content_index":0,"delta":" comply."}`,
		`{"type":"response.refusal.done","output_index":0,"content_index":0,"refusal":""}`,
		`{"type":"response.completed","response":{"output":[{"type":"message","status":"completed","content":[{"type":"refusal","refusal":""}]},`+completedTool+`]}}`,
	)
	assertRefusal(t, result, "I cannot comply.")
}

func TestStreamFlushesPendingRefusalsInPositionOrder(t *testing.T) {
	result := collectResponseFrames(t,
		`{"type":"response.content_part.added","output_index":1,"content_index":0,"part":{"type":"refusal","refusal":"Third."}}`,
		`{"type":"response.content_part.added","output_index":0,"content_index":2,"part":{"type":"refusal","refusal":"Second."}}`,
		`{"type":"response.refusal.delta","output_index":0,"content_index":2,"delta":"Sec"}`,
		`{"type":"response.refusal.delta","output_index":0,"content_index":2,"delta":"ond."}`,
		`{"type":"response.content_part.added","output_index":0,"content_index":1,"part":{"type":"refusal","refusal":"First"}}`,
		`{"type":"response.refusal.delta","output_index":0,"content_index":1,"delta":"."}`,
		`{"type":"response.completed","response":{"output":[`+completedTool+`]}}`,
	)
	assertRefusal(t, result, "First.Second.Third.")
}

func TestStreamEmptyAddedRefusalEmitsDeltasBeforeDone(t *testing.T) {
	delivered := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		writeResponseFrames(writer,
			`{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"refusal","refusal":""}}`,
			`{"type":"response.refusal.delta","output_index":0,"content_index":0,"delta":"我不能"}`,
			`{"type":"response.refusal.delta","output_index":0,"content_index":0,"delta":"帮忙。"}`,
		)
		writer.(http.Flusher).Flush()
		select {
		case <-delivered:
		case <-request.Context().Done():
			return
		}
		writeResponseFrames(writer,
			`{"type":"response.refusal.done","output_index":0,"content_index":0,"refusal":"我不能帮忙。"}`,
			`{"type":"response.completed","response":{"output":[{"type":"message","status":"completed","content":[{"type":"refusal","refusal":"我不能帮忙。"}]},`+completedTool+`]}}`,
		)
	}))
	t.Cleanup(server.Close)
	provider, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request := providerapi.CompletionRequest{
		Model: "test-model", Messages: []providerapi.Message{{Role: providerapi.RoleUser, Content: "hello"}},
	}
	wantDeltas := []string{"我不能", "帮忙。"}
	var deltas []string
	var accumulator providerapi.StreamAccumulator
	if err := provider.Stream(ctx, request, func(event providerapi.StreamEvent) error {
		if event.Type == providerapi.StreamDelta {
			deltas = append(deltas, event.ContentDelta)
			if len(deltas) == len(wantDeltas) {
				close(delivered)
			}
		}
		return accumulator.Add(event)
	}); err != nil {
		t.Fatalf("waiting for the refusal deltas before done: %v", err)
	}
	if !slices.Equal(deltas, wantDeltas) {
		t.Fatalf("deltas = %q, want %q", deltas, wantDeltas)
	}
	result, err := accumulator.Response()
	if err != nil {
		t.Fatal(err)
	}
	assertRefusal(t, result, "我不能帮忙。")
}

func TestStreamCompletesInProgressItems(t *testing.T) {
	result := collectResponseFrames(t,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","status":"in_progress","content":[]}}`,
		`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"checking"}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","status":"in_progress","call_id":"call_1","name":"lookup","arguments":""}}`,
		`{"type":"response.completed","response":{"output":[{"type":"message","status":"completed","content":[{"type":"output_text","text":"checking"}]},`+completedTool+`]}}`,
	)
	wantCall := providerapi.ToolCall{ID: "call_1", Name: "lookup", Arguments: "{}"}
	if result.Outcome != providerapi.CompletionComplete || result.FinishReason != "completed" || result.Content != "checking" ||
		len(result.ToolCalls) != 1 || result.ToolCalls[0] != wantCall {
		t.Fatalf("unexpected completion: %+v", result)
	}
}

func assertRefusal(t *testing.T, result providerapi.CompletionResponse, text string) {
	t.Helper()
	if result.Outcome != providerapi.CompletionUnknown || result.FinishReason != "refusal" || result.Content != text || len(result.ToolCalls) != 0 {
		t.Fatalf("result = %+v, want refusal with content %q and no tool calls", result, text)
	}
}

func collectResponseFrames(t *testing.T, frames ...string) providerapi.CompletionResponse {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		writeResponseFrames(writer, frames...)
	}))
	t.Cleanup(server.Close)
	provider, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	result, err := providerapi.CollectStream(t.Context(), provider, providerapi.CompletionRequest{
		Model: "test-model", Messages: []providerapi.Message{{Role: providerapi.RoleUser, Content: "hello"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func writeResponseFrames(writer io.Writer, frames ...string) {
	_, _ = io.WriteString(writer, "data: "+strings.Join(frames, "\n\ndata: ")+"\n\n")
}
