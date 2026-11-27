package providers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yyZe0122/yunmengze-agent/internal/providers/openai"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

type captureProvider struct {
	last providerapi.CompletionRequest
}

func (c *captureProvider) Complete(_ context.Context, req providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
	c.last = req
	return providerapi.CompletionResponse{Content: "seen", Outcome: providerapi.CompletionComplete}, nil
}
func (c *captureProvider) Stream(context.Context, providerapi.CompletionRequest, providerapi.StreamHandler) error {
	return nil
}
func TestVisionBackendComplete(t *testing.T) {
	cap := &captureProvider{}
	text, err := (VisionBackend{Provider: cap, Model: "gpt-4o-mini"}).Complete(context.Background(), "look", []providerapi.ImagePart{{MIME: "image/png", Base64: "AA"}})
	if err != nil || text.Text != "seen" {
		t.Fatalf("text=%q err=%v", text.Text, err)
	}
	if len(cap.last.Images) != 1 || cap.last.Model != "gpt-4o-mini" {
		t.Fatalf("req = %+v", cap.last)
	}
}

func TestVisionBackendRejectsChatRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"refusal":"cannot analyze this image"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	p, err := openai.New(openai.Config{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	result, err := (VisionBackend{Provider: p, Model: "vision"}).Complete(t.Context(), "look", []providerapi.ImagePart{{MIME: "image/png", Base64: "AA"}})
	if err == nil || !strings.Contains(err.Error(), `finish reason "refusal"`) || result != (VisionResult{}) {
		t.Fatalf("vision result = %+v, error = %v", result, err)
	}
}
