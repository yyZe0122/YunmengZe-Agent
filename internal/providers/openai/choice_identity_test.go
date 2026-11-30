package openai

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func TestStreamValidatesChoiceIndexesAcrossFrames(t *testing.T) {
	tests := []struct {
		name         string
		frames       []string
		wantProtocol bool
	}{
		{
			name: "missing index after multiple choices",
			frames: []string{
				`{"choices":[{"index":0,"delta":{}},{"index":1,"delta":{}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"lookup","arguments":"{}"}}]}}]}`,
				`{"choices":[{"index":0,"finish_reason":"tool_calls"},{"index":1,"finish_reason":"stop"}]}`,
			},
			wantProtocol: true,
		},
		{
			name: "secondary choice after missing index",
			frames: []string{
				`{"choices":[{"delta":{"content":"hello"}}]}`,
				`{"choices":[{"index":1,"finish_reason":"stop"}]}`,
				`{"choices":[{"index":0,"finish_reason":"stop"}]}`,
			},
			wantProtocol: true,
		},
		{
			name: "null index after secondary choice",
			frames: []string{
				`{"choices":[{"index":1,"delta":{}}]}`,
				`{"choices":[{"index":null,"delta":{"content":"hello"},"finish_reason":"stop"}]}`,
			},
			wantProtocol: true,
		},
		{
			name: "single choice without index and usage tail",
			frames: []string{
				`{"choices":[{"delta":{"content":"hello"}}]}`,
				`{"choices":[{"finish_reason":"stop"}]}`,
				`{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`,
			},
		},
	}
	request := providerapi.CompletionRequest{
		Model: "test-model", Messages: []providerapi.Message{{Role: providerapi.RoleUser, Content: "hello"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body := "data: " + strings.Join(test.frames, "\n\ndata: ") + "\n\ndata: [DONE]\n\n"
			provider := choiceTestProvider(t, "text/event-stream", body)
			var accumulator providerapi.StreamAccumulator
			var toolCalls, completions int
			err := provider.Stream(t.Context(), request, func(event providerapi.StreamEvent) error {
				switch event.Type {
				case providerapi.StreamToolCall:
					toolCalls++
				case providerapi.StreamComplete:
					completions++
				}
				return accumulator.Add(event)
			})
			if test.wantProtocol {
				var providerErr *providerapi.ProviderError
				if !errors.As(err, &providerErr) || providerErr.Kind != providerapi.ErrorProtocol {
					t.Fatalf("stream error = %v, want protocol error", err)
				}
				if toolCalls != 0 || completions != 0 {
					t.Fatalf("rejected stream emitted %d tool calls and %d completions", toolCalls, completions)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			result, err := accumulator.Response()
			if err != nil {
				t.Fatal(err)
			}
			if result.Outcome != providerapi.CompletionComplete || result.Content != "hello" || result.Usage.TotalTokens != 3 || toolCalls != 0 {
				t.Fatalf("unexpected completion: %+v", result)
			}
		})
	}
}

func TestCompleteValidatesChoiceIndexes(t *testing.T) {
	request := providerapi.CompletionRequest{
		Model: "test-model", Messages: []providerapi.Message{{Role: providerapi.RoleUser, Content: "hello"}},
	}
	provider := choiceTestProvider(t, "application/json", `{"choices":[
		{"index":0,"finish_reason":"tool_calls","message":{"tool_calls":[{"id":"call_1","function":{"name":"lookup","arguments":"{}"}}]}},
		{"finish_reason":"stop","message":{"content":"secondary"}}
	]}`)
	result, err := provider.Complete(t.Context(), request)
	var providerErr *providerapi.ProviderError
	if !errors.As(err, &providerErr) || providerErr.Kind != providerapi.ErrorProtocol || len(result.ToolCalls) != 0 {
		t.Fatalf("result = %+v, error = %v, want protocol error without tool calls", result, err)
	}
}

func choiceTestProvider(t *testing.T, contentType, body string) *Provider {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(writer, body)
	}))
	t.Cleanup(server.Close)
	provider, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return provider
}
