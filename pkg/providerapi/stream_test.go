package providerapi

import (
	"context"
	"testing"
)

type fakeStreamProvider struct {
	events []StreamEvent
}

func (f fakeStreamProvider) Stream(_ context.Context, _ CompletionRequest, h StreamHandler) error {
	for _, e := range f.events {
		if err := h(e); err != nil {
			return err
		}
	}
	return nil
}

func TestCollectStreamWithThinking(t *testing.T) {
	usage := Usage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3}
	p := fakeStreamProvider{events: []StreamEvent{
		{Type: StreamThinking, ThinkingDelta: "plan "},
		{Type: StreamThinking, ThinkingDelta: "step"},
		{Type: StreamDelta, ContentDelta: "hello "},
		{Type: StreamDelta, ContentDelta: "world"},
		{Type: StreamComplete, Usage: &usage, FinishReason: "stop", Outcome: CompletionComplete},
	}}
	resp, err := CollectStream(context.Background(), p, CompletionRequest{Model: "m", Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Thinking != "plan step" || resp.Content != "hello world" ||
		resp.FinishReason != "stop" || resp.Outcome != CompletionComplete || resp.Usage != usage {
		t.Fatalf("resp = %#v", resp)
	}
}

func TestEmitResponseIncludesThinking(t *testing.T) {
	var types []StreamEventType
	var completion StreamEvent
	err := EmitResponse(CompletionResponse{
		Thinking: "t", Content: "c", Usage: Usage{}, FinishReason: "max_output_tokens", Outcome: CompletionTruncated,
	}, func(e StreamEvent) error {
		types = append(types, e.Type)
		if e.Type == StreamComplete {
			completion = e
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(types) != 3 || types[0] != StreamThinking || types[1] != StreamDelta || types[2] != StreamComplete {
		t.Fatalf("types = %#v", types)
	}
	if completion.FinishReason != "max_output_tokens" || completion.Outcome != CompletionTruncated {
		t.Fatalf("completion = %#v", completion)
	}
}
