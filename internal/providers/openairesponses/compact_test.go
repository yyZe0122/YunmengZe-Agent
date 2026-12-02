package openairesponses

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

func TestCompactRejectsMalformedOutput(t *testing.T) {
	for _, test := range []struct{ name, response string }{
		{"missing", `{}`},
		{"wrong output key", `{"Output":[{"type":"message"}]}`},
		{"null", `{"output":null}`},
		{"not an array", `{"output":{"type":"message"}}`},
		{"empty array", `{"output":[]}`},
		{"invalid UTF-8", "{\"output\":[{\"type\":\"message\",\"extension\":\"\xff\"}]}"},
		{"null item", `{"output":[null]}`},
		{"scalar item", `{"output":["message"]}`},
		{"nested array", `{"output":[[{"type":"message"}]]}`},
		{"empty object", `{"output":[{}]}`},
		{"missing type", `{"output":[{"content":"visible"}]}`},
		{"wrong type key", `{"output":[{"Type":"message"}]}`},
		{"non-string type", `{"output":[{"type":5}]}`},
		{"null type", `{"output":[{"type":null}]}`},
		{"empty type", `{"output":[{"type":""}]}`},
		{"blank type", `{"output":[{"type":" \t\u3000"}]}`},
		{"bad item after good", `{"output":[{"type":"compaction","encrypted_content":"opaque"},{}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, test.response)
			}))
			defer server.Close()
			p, err := New(Config{Name: "origin", BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			request := providerapi.CompletionRequest{Model: "actual-model", Messages: []providerapi.Message{{Role: providerapi.RoleUser, Content: "hello"}}}
			replay, _, err := p.Compact(t.Context(), request, "")
			var providerErr *providerapi.ProviderError
			if replay != nil || !errors.As(err, &providerErr) || providerErr.Kind != providerapi.ErrorProtocol || providerErr.Provider != "origin" {
				t.Fatalf("Compact = %+v, %v", replay, err)
			}
		})
	}
}

func TestCompactReplaysWholeWindowInOrder(t *testing.T) {
	const output = `[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"keep me"}]},
		{"type":"compaction","encrypted_content":"window-token+/="},
		{"type":"future.item","extension":{"nested":[true,7,"value"]},"encrypted_content":"future-token+/="}
	]`
	nextInput := make(chan json.RawMessage, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/responses/compact":
			_, _ = io.WriteString(w, `{"output":`+output+`,"usage":{"input_tokens":11,"output_tokens":3}}`)
		case "/v1/responses":
			var request struct{ Input json.RawMessage }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			nextInput <- request.Input
			_, _ = io.WriteString(w, `{"status":"completed","output":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	p, err := New(Config{Name: "origin", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	request := providerapi.CompletionRequest{Model: "actual-model", Messages: []providerapi.Message{{Role: providerapi.RoleUser, Content: "hello"}}}
	replay, usage, err := p.Compact(t.Context(), request, "")
	if err != nil || replay == nil || replay.Provider != "origin/openai-responses" || replay.Model != request.Model || !replay.Canonical || string(replay.Data) != output || usage.InputTokens != 11 || usage.OutputTokens != 3 {
		t.Fatalf("Compact = %+v, %+v, %v", replay, usage, err)
	}
	request.Messages = []providerapi.Message{{Role: providerapi.RoleAssistant, Replay: replay}, {Role: providerapi.RoleUser, Content: "next"}}
	if _, err := p.Complete(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	if err := json.Compact(&want, []byte(output[:len(output)-1]+`,{"role":"user","content":"next"}]`)); err != nil {
		t.Fatal(err)
	}
	select {
	case input := <-nextInput:
		if !bytes.Equal(input, want.Bytes()) {
			t.Fatalf("replayed input = %s, want %s", input, want.Bytes())
		}
	default:
		t.Fatal("next request did not reach the Responses endpoint")
	}
}
