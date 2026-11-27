// Package openairesponses implements the OpenAI Responses protocol.
package openairesponses

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/yyZe0122/yunmengze-agent/internal/providers/internal/providerhttp"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

type Config struct {
	Name          string
	BaseURL       string
	APIKey        string
	HTTPClient    *http.Client
	MaxBodyBytes  int64
	ResponsesPath string
	Headers       map[string]string
}

type Provider struct {
	name          string
	baseURL       *url.URL
	apiKey        string
	client        *http.Client
	maxBodyBytes  int64
	responsesPath string
	headers       http.Header
}

func New(config Config) (*Provider, error) {
	name := strings.TrimSpace(config.Name)
	if name == "" {
		name = "openai"
	}
	baseURL, err := providerhttp.ParseBaseURL("openai-responses", config.BaseURL)
	if err != nil {
		return nil, err
	}
	client := config.HTTPClient
	if client == nil {
		client = providerhttp.NewClient()
	}
	maxBody := config.MaxBodyBytes
	if maxBody == 0 {
		maxBody = providerhttp.DefaultMaxResponseBytes
	}
	if maxBody < 1 {
		return nil, errors.New("maximum response body size must be positive")
	}
	responsesPath := strings.TrimSpace(config.ResponsesPath)
	if responsesPath == "" {
		responsesPath = "/v1/responses"
	}
	if _, err := providerhttp.Endpoint(baseURL, responsesPath); err != nil {
		return nil, err
	}
	headers, err := providerhttp.Headers(config.Headers)
	if err != nil {
		return nil, err
	}
	return &Provider{
		name: name, baseURL: baseURL, apiKey: config.APIKey,
		client: client, maxBodyBytes: maxBody, responsesPath: responsesPath, headers: headers,
	}, nil
}

func (p *Provider) Complete(ctx context.Context, request providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
	body, err := p.requestBody(request)
	if err != nil {
		return providerapi.CompletionResponse{}, providerhttp.Invalid(p.name, err)
	}
	response, err := p.do(ctx, http.MethodPost, p.responsesPath, body)
	if err != nil {
		return providerapi.CompletionResponse{}, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return providerapi.CompletionResponse{}, providerhttp.StatusError(p.name, response)
	}
	raw, err := providerhttp.ReadLimited(response.Body, p.maxBodyBytes)
	if err != nil {
		return providerapi.CompletionResponse{}, providerhttp.Protocol(p.name, err)
	}
	return p.decode(raw, request.Model, "", nil)
}

func (p *Provider) decode(raw []byte, model, eventStatus string, streamed *streamedResponse) (providerapi.CompletionResponse, error) {
	var decoded responsesResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return providerapi.CompletionResponse{}, providerhttp.Protocol(p.name, err)
	}
	if eventStatus != "" {
		if decoded.Status != "" && decoded.Status != eventStatus {
			return providerapi.CompletionResponse{}, providerhttp.Protocol(p.name, fmt.Errorf("response status %q differs from event status %q", decoded.Status, eventStatus))
		}
		decoded.Status = eventStatus
	}
	if decoded.Status == "failed" {
		return providerapi.CompletionResponse{}, providerhttp.StreamError(p.name, decoded.Error)
	}
	result := providerapi.CompletionResponse{FinishReason: decoded.Status, Usage: usageFromResponses(decoded.Usage)}
	switch decoded.Status {
	case "completed":
		result.Outcome = providerapi.CompletionComplete
	case "incomplete":
		if reason := decoded.IncompleteDetails.Reason; reason != "" {
			result.FinishReason = reason
		}
		if result.FinishReason == "max_output_tokens" {
			result.Outcome = providerapi.CompletionTruncated
		}
	}
	var refused, invalidCall bool
	var incompleteItemReason, remainingRefusal string
	if streamed != nil {
		refused = len(streamed.refusals) > 0
		incompleteItemReason = streamed.incompleteItemReason
	}
	for outputIndex, rawItem := range decoded.Output {
		var item struct {
			Type      string                `json:"type"`
			CallID    string                `json:"call_id"`
			Name      string                `json:"name"`
			Arguments string                `json:"arguments"`
			Status    string                `json:"status"`
			Content   []responseContentPart `json:"content"`
			Summary   []struct {
				Text string `json:"text"`
			} `json:"summary"`
		}
		if err := json.Unmarshal(rawItem, &item); err != nil {
			return result, providerhttp.Protocol(p.name, err)
		}
		incomplete := item.Status != "" && item.Status != "completed"
		if incomplete && incompleteItemReason == "" && (item.Type == "message" || item.Type == "function_call") {
			incompleteItemReason = item.Type + " status " + item.Status
		}
		switch item.Type {
		case "message":
			for contentIndex, part := range item.Content {
				result.Content += part.Text
				refused = refused || part.Type == "refusal" || part.Refusal != ""
				if streamed == nil {
					result.Content += part.Refusal
				} else {
					seen := streamed.refusals[responsePartPosition{outputIndex, contentIndex}]
					remainingRefusal += refusalSuffix(seen, part.Refusal)
				}
			}
		case "reasoning":
			for _, part := range item.Summary {
				result.Thinking += part.Text
			}
		case "function_call":
			if incomplete {
				continue
			}
			if strings.TrimSpace(item.CallID) == "" || strings.TrimSpace(item.Name) == "" || !json.Valid([]byte(item.Arguments)) {
				invalidCall = true
				continue
			}
			result.ToolCalls = append(result.ToolCalls, providerapi.ToolCall{ID: item.CallID, Name: item.Name, Arguments: item.Arguments})
		}
	}
	if streamed != nil {
		if !strings.HasPrefix(result.Content, streamed.text) {
			if !refused {
				return result, providerhttp.Protocol(p.name, errors.New("stream text differs from final response"))
			}
			result.Content = ""
		}
		result.Content = strings.TrimPrefix(result.Content, streamed.text) + remainingRefusal
		if strings.HasPrefix(result.Thinking, streamed.thinking) {
			result.Thinking = strings.TrimPrefix(result.Thinking, streamed.thinking)
		} else {
			result.Thinking = ""
		}
	}
	if refused {
		result.FinishReason, result.Outcome, result.ToolCalls = "refusal", providerapi.CompletionUnknown, nil
		return result, nil
	}
	if incompleteItemReason != "" {
		if result.Outcome == providerapi.CompletionComplete {
			result.FinishReason, result.Outcome = incompleteItemReason, providerapi.CompletionUnknown
		}
		result.ToolCalls = nil
		return result, nil
	}
	if invalidCall && result.Outcome == providerapi.CompletionComplete {
		return result, providerhttp.Protocol(p.name, errors.New("invalid function_call"))
	}
	data, _ := json.Marshal(decoded.Output)
	result.Replay = &providerapi.Replay{Provider: p.name + "/openai-responses", Model: model, Data: data}
	return result, nil
}

func (p *Provider) Stream(ctx context.Context, request providerapi.CompletionRequest, handler providerapi.StreamHandler) error {
	body, err := p.requestBody(request)
	if err != nil {
		return providerhttp.Invalid(p.name, err)
	}
	body, err = providerhttp.SetStream(body)
	if err != nil {
		return err
	}
	response, err := p.do(ctx, http.MethodPost, p.responsesPath, body)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return providerhttp.StatusError(p.name, response)
	}
	streamed := streamedResponse{refusals: make(map[responsePartPosition]string)}
	err = providerhttp.SSE(response.Body, p.maxBodyBytes, func(_ string, raw []byte) (bool, error) {
		var event struct {
			Type         string              `json:"type"`
			Delta        string              `json:"delta"`
			Refusal      string              `json:"refusal"`
			OutputIndex  int                 `json:"output_index"`
			ContentIndex int                 `json:"content_index"`
			Part         responseContentPart `json:"part"`
			Item         struct {
				Type    string                `json:"type"`
				Status  string                `json:"status"`
				Content []responseContentPart `json:"content"`
			} `json:"item"`
			Response json.RawMessage `json:"response"`
			Error    json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(raw, &event); err != nil {
			return false, providerhttp.Protocol(p.name, err)
		}
		position := responsePartPosition{event.OutputIndex, event.ContentIndex}
		switch event.Type {
		case "response.output_text.delta":
			if event.Delta != "" {
				streamed.text += event.Delta
				return false, handler(providerapi.StreamEvent{Type: providerapi.StreamDelta, ContentDelta: event.Delta})
			}
		case "response.refusal.delta":
			return false, streamed.emitRefusal(position, event.Delta, handler)
		case "response.refusal.done":
			return false, streamed.emitRefusal(position, refusalSuffix(streamed.refusals[position], event.Refusal), handler)
		case "response.content_part.done":
			if event.Part.Type == "refusal" {
				return false, streamed.emitRefusal(position, refusalSuffix(streamed.refusals[position], event.Part.Refusal), handler)
			}
		case "response.output_item.added", "response.output_item.done":
			item := event.Item
			done := event.Type == "response.output_item.done"
			// A newly added call can still be in progress.
			if status := item.Status; streamed.incompleteItemReason == "" &&
				(item.Type == "function_call" || (done && item.Type == "message")) &&
				status != "" && status != "completed" && (done || status != "in_progress") {
				streamed.incompleteItemReason = item.Type + " status " + status
			}
			if done && item.Type == "message" {
				for index, part := range item.Content {
					if part.Type == "refusal" {
						position := responsePartPosition{event.OutputIndex, index}
						if err := streamed.emitRefusal(position, refusalSuffix(streamed.refusals[position], part.Refusal), handler); err != nil {
							return false, err
						}
					}
				}
			}
		case "response.reasoning_summary_text.delta":
			if event.Delta != "" {
				streamed.thinking += event.Delta
				return false, handler(providerapi.StreamEvent{Type: providerapi.StreamThinking, ThinkingDelta: event.Delta})
			}
		case "response.completed", "response.incomplete":
			result, err := p.decode(event.Response, request.Model, strings.TrimPrefix(event.Type, "response."), &streamed)
			if err != nil {
				return false, err
			}
			return true, providerapi.EmitResponse(result, handler)
		case "response.failed":
			_, err := p.decode(event.Response, request.Model, "failed", nil)
			return false, err
		case "error":
			if len(event.Error) == 0 {
				event.Error = raw
			}
			return false, providerhttp.StreamError(p.name, event.Error)
		}
		return false, nil
	})
	if errors.Is(err, providerhttp.ErrStreamEOF) {
		return providerhttp.Protocol(p.name, err)
	}
	return err
}

type responseContentPart struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Refusal string `json:"refusal"`
}

type responsePartPosition struct {
	output, content int
}

type streamedResponse struct {
	text, thinking       string
	refusals             map[responsePartPosition]string
	incompleteItemReason string
}

func (s *streamedResponse) emitRefusal(position responsePartPosition, delta string, handler providerapi.StreamHandler) error {
	s.refusals[position] += delta
	if delta == "" {
		return nil
	}
	return handler(providerapi.StreamEvent{Type: providerapi.StreamDelta, ContentDelta: delta})
}

func refusalSuffix(seen, full string) string {
	if strings.HasPrefix(seen, full) {
		return ""
	}
	return strings.TrimPrefix(full, seen)
}

func (p *Provider) requestBody(request providerapi.CompletionRequest) ([]byte, error) {
	if strings.TrimSpace(request.Model) == "" || len(request.Messages) == 0 {
		return nil, errors.New("model and at least one message are required")
	}

	payload := responsesRequest{
		Model: request.Model, MaxOutputTokens: request.MaxOutputTokens, Temperature: request.Temperature, Include: []string{"reasoning.encrypted_content"},
	}
	if effort := strings.TrimSpace(request.ReasoningEffort); effort != "" {
		payload.Reasoning = &reasoningConfig{Effort: effort}
	}
	lastUser := -1
	for i, m := range request.Messages {
		if m.Role == providerapi.RoleUser {
			lastUser = i
		}
	}
	for index, message := range request.Messages {
		switch message.Role {
		case providerapi.RoleSystem, providerapi.RoleUser:
			if message.ToolCallID != "" || len(message.ToolCalls) > 0 {
				return nil, fmt.Errorf("message %d cannot contain tool calls", index)
			}
			images := message.Images
			if index == lastUser {
				images = append(append([]providerapi.ImagePart(nil), images...), request.Images...)
			}
			var content any = message.Content
			if len(images) > 0 {
				content = imageContent(message.Content, images)
			}
			payload.Input = append(payload.Input, inputItem{Role: string(message.Role), Content: content})
		case providerapi.RoleAssistant:
			if raw := message.ReplayFor(p.name+"/openai-responses", request.Model); raw != nil {
				var items []json.RawMessage
				if err := json.Unmarshal(raw, &items); err != nil {
					return nil, err
				}
				for _, item := range items {
					payload.Input = append(payload.Input, item)
				}
				continue
			}
			if message.ToolCallID != "" {
				return nil, fmt.Errorf("assistant message %d cannot contain a tool call ID", index)
			}
			if message.Content != "" {
				payload.Input = append(payload.Input, inputItem{Role: "assistant", Content: message.Content})
			}
			for _, call := range message.ToolCalls {
				if strings.TrimSpace(call.ID) == "" || strings.TrimSpace(call.Name) == "" || !json.Valid([]byte(call.Arguments)) {
					return nil, fmt.Errorf("assistant message %d has an invalid tool call", index)
				}
				payload.Input = append(payload.Input, inputItem{Type: "function_call", CallID: call.ID, Name: call.Name, Arguments: call.Arguments})
			}
			if message.Content == "" && len(message.ToolCalls) == 0 {
				return nil, fmt.Errorf("assistant message %d is empty", index)
			}
		case providerapi.RoleTool:
			if strings.TrimSpace(message.ToolCallID) == "" || len(message.ToolCalls) > 0 {
				return nil, fmt.Errorf("tool message %d requires a tool call ID and cannot contain tool calls", index)
			}
			var output any = message.Content
			if len(message.Images) > 0 {
				output = imageContent(message.Content, message.Images)
			}
			payload.Input = append(payload.Input, inputItem{Type: "function_call_output", CallID: message.ToolCallID, Output: output})
		default:
			return nil, fmt.Errorf("message %d has invalid role", index)
		}
	}
	for index, tool := range request.Tools {
		if strings.TrimSpace(tool.Name) == "" || !json.Valid(tool.InputSchema) {
			return nil, fmt.Errorf("tool %d requires a name and valid input schema", index)
		}
		payload.Tools = append(payload.Tools, responseTool{
			Type: "function", Name: tool.Name, Description: tool.Description, Parameters: tool.InputSchema, Strict: false,
		})
	}
	if request.ResponseSchema != nil {
		if strings.TrimSpace(request.ResponseSchema.Name) == "" || !json.Valid(request.ResponseSchema.Schema) {
			return nil, errors.New("response JSON schema name and valid schema are required")
		}
		payload.Text = &responseText{Format: responseFormat{
			Type: "json_schema", Name: request.ResponseSchema.Name, Description: request.ResponseSchema.Description,
			Strict: request.ResponseSchema.Strict, Schema: request.ResponseSchema.Schema,
		}}
	}
	return json.Marshal(payload)
}

func (p *Provider) do(ctx context.Context, method, endpoint string, body []byte) (*http.Response, error) {
	request, err := p.newRequest(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	response, err := p.client.Do(request)
	if err != nil {
		return nil, providerhttp.NetworkError(p.name, ctx, err)
	}
	return response, nil
}

func (p *Provider) newRequest(ctx context.Context, method, endpoint string, body []byte) (*http.Request, error) {
	if ctx == nil {
		return nil, providerhttp.Invalid(p.name, errors.New("context is required"))
	}
	requestURL, err := providerhttp.Endpoint(p.baseURL, endpoint)
	if err != nil {
		return nil, providerhttp.Invalid(p.name, err)
	}
	request, err := http.NewRequestWithContext(ctx, method, requestURL.String(), bytes.NewReader(body))
	if err != nil {
		return nil, providerhttp.Invalid(p.name, errors.New("cannot create HTTP request"))
	}
	request.Header.Set("Accept", "application/json, text/event-stream")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if p.apiKey != "" {
		request.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	providerhttp.ApplyHeaders(request, p.headers)
	return request, nil
}

type responsesRequest struct {
	Store           bool             `json:"store"`
	Include         []string         `json:"include,omitempty"`
	Model           string           `json:"model"`
	Input           []any            `json:"input"`
	Tools           []responseTool   `json:"tools,omitempty"`
	Text            *responseText    `json:"text,omitempty"`
	MaxOutputTokens int64            `json:"max_output_tokens,omitempty"`
	Temperature     *float64         `json:"temperature,omitempty"`
	Reasoning       *reasoningConfig `json:"reasoning,omitempty"`
}

type reasoningConfig struct {
	Effort string `json:"effort"`
}

type inputItem struct {
	Type      string `json:"type,omitempty"`
	Role      string `json:"role,omitempty"`
	Content   any    `json:"content,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Output    any    `json:"output,omitempty"`
}

type responseTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      bool            `json:"strict"`
}

type responseText struct {
	Format responseFormat `json:"format"`
}

type responseFormat struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Strict      bool            `json:"strict"`
	Schema      json.RawMessage `json:"schema"`
}

type responsesResponse struct {
	Status            string            `json:"status"`
	Output            []json.RawMessage `json:"output"`
	Usage             responsesUsage    `json:"usage"`
	Error             json.RawMessage   `json:"error"`
	IncompleteDetails struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
}

func imageContent(text string, images []providerapi.ImagePart) []any {
	out := []any{map[string]string{"type": "input_text", "text": text}}
	for _, img := range images {
		out = append(out, map[string]string{"type": "input_image", "image_url": "data:" + img.MIME + ";base64," + img.Base64})
	}
	return out
}

type responsesUsage struct {
	InputTokens        int64 `json:"input_tokens"`
	OutputTokens       int64 `json:"output_tokens"`
	TotalTokens        int64 `json:"total_tokens"`
	InputTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details,omitempty"`
}

func usageFromResponses(u responsesUsage) providerapi.Usage {
	var cacheRead int64
	if u.InputTokensDetails != nil {
		cacheRead = u.InputTokensDetails.CachedTokens
	}
	uncached := u.InputTokens
	if cacheRead > 0 && cacheRead <= u.InputTokens {
		uncached = u.InputTokens - cacheRead
	}
	return providerapi.Usage{
		InputTokens:     providerapi.TokenCount(uncached),
		OutputTokens:    providerapi.TokenCount(u.OutputTokens),
		TotalTokens:     providerapi.TokenCount(u.TotalTokens),
		CacheReadTokens: providerapi.TokenCount(cacheRead),
	}
}
