// Package openai implements an OpenAI-compatible Chat Completions provider.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/yyZe0122/yunmengze-agent/internal/providers/internal/providerhttp"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

const (
	defaultMaxResponseBytes int64 = 4 << 20
	maxProviderErrorBytes   int64 = 32 << 10
)

const (
	ResponseFormatAuto       = "auto"
	ResponseFormatJSONSchema = "json_schema"
	ResponseFormatJSONObject = "json_object"
)

type Config struct {
	Name           string
	BaseURL        string
	APIKey         string
	HTTPClient     *http.Client
	MaxBodyBytes   int64
	CompletionPath string
	ResponseFormat string
	Headers        map[string]string
}

type Provider struct {
	name            string
	baseURL         *url.URL
	apiKey          string
	client          *http.Client
	maxBodyBytes    int64
	completionPath  string
	responseFormat  string
	responseFormats sync.Map
	headers         http.Header
}

func New(config Config) (*Provider, error) {
	name := strings.TrimSpace(config.Name)
	if name == "" {
		name = "openai-compatible"
	}
	parsed, err := url.Parse(strings.TrimSpace(config.BaseURL))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, errors.New("openai-compatible base URL must be an absolute HTTP(S) URL")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("openai-compatible base URL must not contain userinfo, query, or fragment")
	}
	client := config.HTTPClient
	if client == nil {
		client = providerhttp.NewClient()
	}
	maxBody := config.MaxBodyBytes
	if maxBody == 0 {
		maxBody = defaultMaxResponseBytes
	}
	if maxBody < 1 {
		return nil, errors.New("maximum response body size must be positive")
	}
	completionPath := strings.TrimSpace(config.CompletionPath)
	if completionPath == "" {
		completionPath = "/v1/chat/completions"
	}
	if _, err := providerhttp.Endpoint(parsed, completionPath); err != nil {
		return nil, err
	}
	responseFormat := strings.TrimSpace(config.ResponseFormat)
	if responseFormat == "" {
		responseFormat = ResponseFormatAuto
	}
	if responseFormat != ResponseFormatAuto && responseFormat != ResponseFormatJSONSchema && responseFormat != ResponseFormatJSONObject {
		return nil, fmt.Errorf("unsupported response format %q", responseFormat)
	}
	headers, err := providerhttp.Headers(config.Headers)
	if err != nil {
		return nil, err
	}
	return &Provider{
		name: name, baseURL: parsed, apiKey: config.APIKey,
		client: client, maxBodyBytes: maxBody,
		completionPath: completionPath, responseFormat: responseFormat, headers: headers,
	}, nil
}

func (p *Provider) Complete(ctx context.Context, request providerapi.CompletionRequest) (providerapi.CompletionResponse, error) {
	response, err := p.doCompletion(ctx, request, false)
	if err != nil {
		return providerapi.CompletionResponse{}, err
	}
	defer response.Body.Close()
	payload, err := providerhttp.ReadLimited(response.Body, p.maxBodyBytes)
	if err != nil {
		return providerapi.CompletionResponse{}, p.responseError(ctx, err)
	}
	var decoded chatResponse
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return providerapi.CompletionResponse{}, p.protocol(errors.New("invalid JSON response"))
	}
	if len(decoded.Error) > 0 && string(decoded.Error) != "null" {
		return providerapi.CompletionResponse{}, providerhttp.StreamError(p.name, decoded.Error)
	}
	if len(decoded.Choices) == 0 {
		return providerapi.CompletionResponse{}, p.protocol(errors.New("response has no choices"))
	}
	choice, err := decoded.primaryChoice()
	if err != nil {
		return providerapi.CompletionResponse{}, p.protocol(err)
	}
	result := providerapi.CompletionResponse{Usage: usageFrom(decoded.Usage)}
	if choice != nil {
		result.Content, result.Thinking = choice.Message.Content, choice.Message.ReasoningContent
		result.FinishReason = choice.FinishReason
	}
	var blockedFallback, refused bool
	var incompleteReason string
	for _, candidate := range decoded.Choices {
		blockedFallback = blockedFallback || len(candidate.Message.ToolCalls) > 0 || candidate.Message.FunctionCall != nil
		if incompleteReason == "" {
			incompleteReason = candidate.incompleteFinishReason()
		}
		refused = refused || candidate.FinishReason == "refusal"
		if candidate.Message.Refusal != nil {
			refused = true
			result.Content += *candidate.Message.Refusal
		}
	}
	if refused {
		result.FinishReason = "refusal"
		return result, nil
	}
	if choice == nil {
		return result, p.protocol(errors.New("response has no choice with index 0"))
	}
	result.Outcome = completionOutcome(choice.FinishReason, strings.TrimSpace(result.Content) != "" && !blockedFallback && incompleteReason == "")
	if result.Outcome == providerapi.CompletionComplete && incompleteReason != "" {
		result.FinishReason = incompleteReason
		result.Outcome = completionOutcome(incompleteReason, false)
		return result, nil
	}
	if choice.Message.FunctionCall != nil && result.Outcome == providerapi.CompletionComplete {
		return result, p.protocol(errors.New("legacy function_call is unsupported"))
	}
	result.Replay = p.replay(request.Model, result.Thinking)
	for _, call := range choice.Message.ToolCalls {
		toolCall := providerapi.ToolCall{
			ID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments,
		}
		if !validToolCall(toolCall) {
			if result.Outcome == providerapi.CompletionComplete {
				return result, p.protocol(errors.New("invalid completed tool call"))
			}
			continue
		}
		result.ToolCalls = append(result.ToolCalls, toolCall)
	}
	return result, nil
}

func validToolCall(call providerapi.ToolCall) bool {
	return strings.TrimSpace(call.ID) != "" && strings.TrimSpace(call.Name) != "" && json.Valid([]byte(call.Arguments))
}

func completionOutcome(reason string, textOnly bool) providerapi.CompletionOutcome {
	switch reason {
	case "stop", "tool_calls", "function_call":
		return providerapi.CompletionComplete
	case "length":
		return providerapi.CompletionTruncated
	case "":
		if textOnly {
			return providerapi.CompletionComplete
		}
	}
	return providerapi.CompletionUnknown
}

func (p *Provider) Stream(ctx context.Context, request providerapi.CompletionRequest, handler providerapi.StreamHandler) error {
	if handler == nil {
		return p.invalid(errors.New("stream handler is required"))
	}
	response, err := p.doCompletion(ctx, request, true)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	var toolCalls []providerapi.ToolCall
	var finishReason, incompleteReason, thinking string
	var hasText, blockedFallback, legacyCall, refused bool
	var usage providerapi.Usage
	handleFrame := func(eventName string, raw []byte) (bool, error) {
		eventName = strings.TrimSpace(eventName)
		if bytes.Equal(bytes.TrimSpace(raw), []byte("[DONE]")) && eventName != "error" {
			if refused {
				return true, handler(providerapi.StreamEvent{Type: providerapi.StreamComplete, FinishReason: "refusal", Usage: &usage})
			}
			outcome := completionOutcome(finishReason, hasText && !blockedFallback && incompleteReason == "")
			if outcome == providerapi.CompletionComplete && incompleteReason != "" {
				return true, handler(providerapi.StreamEvent{
					Type: providerapi.StreamComplete, FinishReason: incompleteReason,
					Outcome: completionOutcome(incompleteReason, false), Usage: &usage,
				})
			}
			if finishReason == "" && outcome != providerapi.CompletionComplete {
				return false, p.protocol(errors.New("stream completed without finish reason"))
			}
			if legacyCall && outcome == providerapi.CompletionComplete {
				return false, p.protocol(errors.New("legacy function_call is unsupported"))
			}
			var completedCalls []providerapi.ToolCall
			for _, toolCall := range toolCalls {
				if !validToolCall(toolCall) {
					if outcome == providerapi.CompletionComplete {
						return false, p.protocol(errors.New("invalid completed streaming tool call"))
					}
					continue
				}
				completedCalls = append(completedCalls, toolCall)
			}
			return true, providerapi.EmitResponse(providerapi.CompletionResponse{
				FinishReason: finishReason, Outcome: outcome, ToolCalls: completedCalls, Usage: usage, Replay: p.replay(request.Model, thinking),
			}, handler)
		}
		var chunk chatResponse
		decodeErr := json.Unmarshal(raw, &chunk)
		if decodeErr != nil && eventName != "error" {
			return false, p.protocol(errors.New("invalid streaming JSON response"))
		}
		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			return false, providerhttp.StreamError(p.name, chunk.Error)
		}
		if eventName == "error" {
			return false, providerhttp.StreamError(p.name, raw)
		}
		if next := usageFrom(chunk.Usage); next != (providerapi.Usage{}) {
			usage = next
		}
		var delta choiceMessage
		choice, err := chunk.primaryChoice()
		if err != nil {
			return false, p.protocol(err)
		}
		if choice != nil {
			if finishReason != "" {
				return false, p.protocol(errors.New("stream event after finish reason"))
			}
			delta = choice.Delta
			finishReason = choice.FinishReason
		}
		var refusal string
		for _, candidate := range chunk.Choices {
			blockedFallback = blockedFallback || len(candidate.Delta.ToolCalls) > 0 || candidate.Delta.FunctionCall != nil
			if incompleteReason == "" {
				incompleteReason = candidate.incompleteFinishReason()
			}
			refused = refused || candidate.FinishReason == "refusal"
			if candidate.Delta.Refusal != nil {
				refused = true
				refusal += *candidate.Delta.Refusal
			}
		}
		legacyCall = legacyCall || delta.FunctionCall != nil
		if delta.ReasoningContent != "" {
			thinking += delta.ReasoningContent
			if err := handler(providerapi.StreamEvent{
				Type: providerapi.StreamThinking, ThinkingDelta: delta.ReasoningContent,
			}); err != nil {
				return false, err
			}
		}
		hasText = hasText || strings.TrimSpace(delta.Content) != ""
		if text := delta.Content + refusal; text != "" {
			if err := handler(providerapi.StreamEvent{Type: providerapi.StreamDelta, ContentDelta: text}); err != nil {
				return false, err
			}
		}
		for _, call := range delta.ToolCalls {
			if call.Index < 0 || call.Index > 1024 {
				return false, p.protocol(errors.New("invalid streaming tool call index"))
			}
			for len(toolCalls) <= call.Index {
				toolCalls = append(toolCalls, providerapi.ToolCall{})
			}
			current := &toolCalls[call.Index]
			if call.ID != "" {
				if current.ID != "" && current.ID != call.ID {
					return false, p.protocol(errors.New("conflicting streaming tool call ID"))
				}
				current.ID = call.ID
			}
			if call.Function.Name != "" {
				if current.Name != "" && current.Name != call.Function.Name {
					return false, p.protocol(errors.New("conflicting streaming tool call name"))
				}
				current.Name = call.Function.Name
			}
			current.Arguments += call.Function.Arguments
		}
		return false, nil
	}
	var frameErr error
	err = providerhttp.SSE(io.LimitReader(response.Body, p.maxBodyBytes+1), p.maxBodyBytes, func(name string, raw []byte) (bool, error) {
		var done bool
		done, frameErr = handleFrame(name, raw)
		return done, frameErr
	})
	if frameErr != nil {
		return frameErr
	}
	if errors.Is(err, providerhttp.ErrStreamEOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return p.protocol(fmt.Errorf("stream ended before [DONE]: %w", err))
	}
	if err != nil {
		return p.responseError(ctx, err)
	}
	return nil
}
func (p *Provider) doCompletion(ctx context.Context, request providerapi.CompletionRequest, stream bool) (*http.Response, error) {
	format := p.responseFormatFor(request.Model)
	fellBack := false
	for {
		body, err := p.requestBodyWithFormat(request, stream, format)
		if err != nil {
			return nil, p.invalid(err)
		}
		response, err := p.do(ctx, http.MethodPost, p.completionPath, body)
		if err != nil {
			return nil, err
		}
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			if fellBack {
				p.responseFormats.Store(strings.TrimSpace(request.Model), format)
			}
			return response, nil
		}
		statusErr := p.statusError(response)
		_ = response.Body.Close()
		if request.ResponseSchema == nil || format != ResponseFormatJSONSchema || !p.shouldFallbackToJSONObject(response.StatusCode, statusErr) {
			return nil, statusErr
		}
		format = ResponseFormatJSONObject
		fellBack = true
	}
}

func (p *Provider) shouldFallbackToJSONObject(statusCode int, err error) bool {
	if p.responseFormat != ResponseFormatAuto || (statusCode != http.StatusBadRequest && statusCode != http.StatusNotFound && statusCode != http.StatusUnprocessableEntity) {
		return false
	}
	message := strings.ToLower(err.Error())
	mentionsFormat := strings.Contains(message, "response_format") || strings.Contains(message, "json_schema")
	unsupported := strings.Contains(message, "unavailable") || strings.Contains(message, "unsupported") ||
		strings.Contains(message, "not support") || strings.Contains(message, "unknown") || strings.Contains(message, "invalid")
	return mentionsFormat && unsupported
}

func (p *Provider) responseFormatFor(model string) string {
	if p.responseFormat != ResponseFormatAuto {
		return p.responseFormat
	}
	if value, ok := p.responseFormats.Load(strings.TrimSpace(model)); ok {
		return value.(string)
	}
	return ResponseFormatJSONSchema
}

func (p *Provider) requestBody(request providerapi.CompletionRequest, stream bool) ([]byte, error) {
	return p.requestBodyWithFormat(request, stream, p.responseFormatFor(request.Model))
}

func (p *Provider) requestBodyWithFormat(request providerapi.CompletionRequest, stream bool, format string) ([]byte, error) {
	if strings.TrimSpace(request.Model) == "" || len(request.Messages) == 0 {
		return nil, errors.New("model and at least one message are required")
	}
	lastUser := -1
	for i, message := range request.Messages {
		if message.Role == providerapi.RoleUser {
			lastUser = i
		}
	}
	messages := make([]chatMessage, 0, len(request.Messages))
	var pendingImages []providerapi.ImagePart
	for i, message := range request.Messages {
		if message.Role != providerapi.RoleSystem && message.Role != providerapi.RoleUser &&
			message.Role != providerapi.RoleAssistant && message.Role != providerapi.RoleTool {
			return nil, fmt.Errorf("message %d has invalid role", i)
		}
		if message.Role == providerapi.RoleTool {
			if strings.TrimSpace(message.ToolCallID) == "" || len(message.ToolCalls) > 0 {
				return nil, fmt.Errorf("tool message %d requires a tool call ID and cannot contain tool calls", i)
			}
		} else if strings.TrimSpace(message.ToolCallID) != "" {
			return nil, fmt.Errorf("non-tool message %d cannot contain a tool call ID", i)
		}
		if len(message.ToolCalls) > 0 && message.Role != providerapi.RoleAssistant {
			return nil, fmt.Errorf("non-assistant message %d cannot contain tool calls", i)
		}
		converted := chatMessage{Role: string(message.Role), Content: message.Content, ToolCallID: message.ToolCallID}
		images := append([]providerapi.ImagePart(nil), message.Images...)
		if i == lastUser {
			images = append(images, request.Images...)
		}
		if message.Role == providerapi.RoleTool {
			pendingImages = append(pendingImages, images...)
			images = nil
		}
		if replay := message.ReplayFor(p.name+"/openai-chat", request.Model); len(replay) > 0 {
			_ = json.Unmarshal(replay, &converted.ReasoningContent)
		}
		if len(images) > 0 && message.Role == providerapi.RoleUser {
			parts := []chatContentPart{{Type: "text", Text: message.Content}}
			for _, img := range images {
				parts = append(parts, chatContentPart{
					Type:     "image_url",
					ImageURL: &chatImageURL{URL: "data:" + strings.TrimSpace(img.MIME) + ";base64," + img.Base64},
				})
			}
			converted.Content = parts
		}
		for _, call := range message.ToolCalls {
			if !validToolCall(call) {
				return nil, fmt.Errorf("assistant message %d has an invalid tool call", i)
			}
			converted.ToolCalls = append(converted.ToolCalls, chatToolCall{
				ID:       call.ID,
				Type:     "function",
				Function: chatFunction{Name: call.Name, Arguments: call.Arguments},
			})
		}
		messages = append(messages, converted)
		if len(pendingImages) > 0 && (i+1 == len(request.Messages) || request.Messages[i+1].Role != providerapi.RoleTool) {
			parts := []chatContentPart{{Type: "text", Text: "Images returned by the preceding tool results:"}}
			for _, img := range pendingImages {
				parts = append(parts, chatContentPart{Type: "image_url", ImageURL: &chatImageURL{URL: "data:" + img.MIME + ";base64," + img.Base64}})
			}
			messages = append(messages, chatMessage{Role: "user", Content: parts})
			pendingImages = nil
		}
	}
	payload := chatRequest{
		Model: request.Model, Messages: messages, Stream: stream,
		MaxTokens: request.MaxOutputTokens, Temperature: request.Temperature,
		ReasoningEffort: strings.TrimSpace(request.ReasoningEffort),
	}
	toolNames := make(map[string]struct{}, len(request.Tools))
	for i, definition := range request.Tools {
		name := strings.TrimSpace(definition.Name)
		if name == "" || !json.Valid(definition.InputSchema) {
			return nil, fmt.Errorf("tool %d requires a name and valid input schema", i)
		}
		if _, exists := toolNames[name]; exists {
			return nil, fmt.Errorf("duplicate tool name %q", name)
		}
		toolNames[name] = struct{}{}
		payload.Tools = append(payload.Tools, chatTool{
			Type:     "function",
			Function: chatToolDefinition{Name: name, Description: definition.Description, Parameters: definition.InputSchema},
		})
	}
	if request.ResponseSchema != nil {
		if strings.TrimSpace(request.ResponseSchema.Name) == "" || !json.Valid(request.ResponseSchema.Schema) {
			return nil, errors.New("response JSON schema name and valid schema are required")
		}
		payload.ResponseFormat = &responseFormat{Type: format}
		if format == ResponseFormatJSONSchema {
			payload.ResponseFormat.JSONSchema = &responseJSONSchema{
				Name: request.ResponseSchema.Name, Description: request.ResponseSchema.Description,
				Strict: request.ResponseSchema.Strict, Schema: request.ResponseSchema.Schema,
			}
		}
	}
	return json.Marshal(payload)
}

func (p *Provider) do(ctx context.Context, method, endpoint string, body []byte) (*http.Response, error) {
	if ctx == nil {
		return nil, p.invalid(errors.New("context is required"))
	}
	requestURL, err := providerhttp.Endpoint(p.baseURL, endpoint)
	if err != nil {
		return nil, p.invalid(err)
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, requestURL.String(), reader)
	if err != nil {
		return nil, p.invalid(errors.New("cannot create HTTP request"))
	}
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if p.apiKey != "" {
		request.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	providerhttp.ApplyHeaders(request, p.headers)
	response, err := p.client.Do(request)
	if err != nil {
		return nil, providerhttp.NetworkError(p.name, ctx, err)
	}
	return response, nil
}

func (p *Provider) responseError(ctx context.Context, err error) error {
	classified := providerhttp.NetworkError(p.name, ctx, err)
	var providerError *providerapi.ProviderError
	if errors.As(classified, &providerError) &&
		(providerError.Kind == providerapi.ErrorTimeout || errors.Is(classified, context.Canceled)) {
		return classified
	}
	return p.protocol(err)
}

func (p *Provider) invalid(err error) error {
	return &providerapi.ProviderError{Provider: p.name, Kind: providerapi.ErrorInvalidRequest, Err: err}
}

func (p *Provider) protocol(err error) error {
	return &providerapi.ProviderError{Provider: p.name, Kind: providerapi.ErrorProtocol, Retryable: true, Err: err}
}

func (p *Provider) statusError(response *http.Response) error {
	kind := providerapi.ErrorProtocol
	retryable := false
	switch response.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		kind = providerapi.ErrorInvalidRequest
	case http.StatusUnauthorized, http.StatusForbidden:
		kind = providerapi.ErrorAuthentication
	case http.StatusTooManyRequests:
		kind, retryable = providerapi.ErrorRateLimited, true
	default:
		if response.StatusCode >= 500 {
			kind, retryable = providerapi.ErrorUnavailable, true
		}
	}
	return &providerapi.ProviderError{
		Provider: p.name, Kind: kind, StatusCode: response.StatusCode,
		Retryable: retryable, RetryAfter: providerhttp.ParseRetryAfter(response.Header.Get("Retry-After")),
		Err: providerStatusMessage(response.Body),
	}
}

func providerStatusMessage(body io.Reader) error {
	fallback := errors.New("provider rejected the request")
	if body == nil {
		return fallback
	}
	payload, err := providerhttp.ReadLimited(body, maxProviderErrorBytes)
	if err != nil {
		return fallback
	}
	var envelope struct {
		Error struct {
			Message string          `json:"message"`
			Type    string          `json:"type"`
			Code    json.RawMessage `json:"code"`
			Param   json.RawMessage `json:"param"`
		} `json:"error"`
	}
	if json.Unmarshal(payload, &envelope) != nil {
		return fallback
	}
	message := boundedStatusText(envelope.Error.Message, 512)
	if message == "" {
		return fallback
	}
	details := make([]string, 0, 3)
	if value := boundedStatusText(envelope.Error.Type, 96); value != "" {
		details = append(details, "type="+value)
	}
	if value := statusScalar(envelope.Error.Code); value != "" {
		details = append(details, "code="+value)
	}
	if value := statusScalar(envelope.Error.Param); value != "" {
		details = append(details, "param="+value)
	}
	if len(details) != 0 {
		message += " (" + strings.Join(details, ", ") + ")"
	}
	return errors.New(message)
}

func statusScalar(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return boundedStatusText(typed, 96)
	case float64, bool:
		return fmt.Sprint(typed)
	default:
		return ""
	}
}

func boundedStatusText(value string, maximum int) string {
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) > maximum {
		return string(runes[:maximum]) + "..."
	}
	return value
}

type chatRequest struct {
	Model           string          `json:"model"`
	Messages        []chatMessage   `json:"messages"`
	Tools           []chatTool      `json:"tools,omitempty"`
	Stream          bool            `json:"stream,omitempty"`
	MaxTokens       int64           `json:"max_tokens,omitempty"`
	Temperature     *float64        `json:"temperature,omitempty"`
	ReasoningEffort string          `json:"reasoning_effort,omitempty"`
	ResponseFormat  *responseFormat `json:"response_format,omitempty"`
}

type chatMessage struct {
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	Role             string         `json:"role"`
	Content          any            `json:"content"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
	ToolCalls        []chatToolCall `json:"tool_calls,omitempty"`
}

type chatContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *chatImageURL `json:"image_url,omitempty"`
}

type chatImageURL struct {
	URL string `json:"url"`
}

type chatTool struct {
	Type     string             `json:"type"`
	Function chatToolDefinition `json:"function"`
}

type chatToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type chatToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type,omitempty"`
	Function chatFunction `json:"function"`
}

type chatFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type responseFormat struct {
	Type       string              `json:"type"`
	JSONSchema *responseJSONSchema `json:"json_schema,omitempty"`
}

type responseJSONSchema struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Strict      bool            `json:"strict"`
	Schema      json.RawMessage `json:"schema"`
}

type chatResponse struct {
	Error   json.RawMessage `json:"error"`
	Choices []chatChoice    `json:"choices"`
	Usage   tokenUsage      `json:"usage"`
}

func (r chatResponse) primaryChoice() (*chatChoice, error) {
	var primary *chatChoice
	for i := range r.Choices {
		choice := &r.Choices[i]
		if choice.Index == nil {
			if len(r.Choices) == 1 {
				return choice, nil
			}
			return nil, errors.New("response with multiple choices has a missing index")
		}
		if *choice.Index == 0 {
			if primary != nil {
				return nil, errors.New("response has multiple choices with index 0")
			}
			primary = choice
		}
	}
	if primary == nil && len(r.Choices) > 1 {
		return nil, errors.New("response has no choice with index 0")
	}
	return primary, nil
}

type chatChoice struct {
	Index        *int          `json:"index"`
	Message      choiceMessage `json:"message"`
	Delta        choiceMessage `json:"delta"`
	FinishReason string        `json:"finish_reason"`
}

func (c chatChoice) incompleteFinishReason() string {
	if c.FinishReason != "" && completionOutcome(c.FinishReason, false) != providerapi.CompletionComplete {
		return c.FinishReason
	}
	return ""
}

type choiceMessage struct {
	ReasoningContent string           `json:"reasoning_content"`
	Content          string           `json:"content"`
	Refusal          *string          `json:"refusal"`
	FunctionCall     *json.RawMessage `json:"function_call"`
	ToolCalls        []struct {
		Index    int          `json:"index"`
		ID       string       `json:"id"`
		Function chatFunction `json:"function"`
	} `json:"tool_calls"`
}

type tokenUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
	// PromptTokensDetails carries optional cache metrics (OpenAI-compatible).
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
}

func usageFrom(value tokenUsage) providerapi.Usage {
	var cacheRead int64
	if value.PromptTokensDetails != nil {
		cacheRead = value.PromptTokensDetails.CachedTokens
	}
	// InputTokens = uncached prompt tokens when cache is reported as part of prompt_tokens.
	uncached := value.PromptTokens
	if cacheRead > 0 && cacheRead <= value.PromptTokens {
		uncached = value.PromptTokens - cacheRead
	}
	return providerapi.Usage{
		InputTokens:     providerapi.TokenCount(uncached),
		OutputTokens:    providerapi.TokenCount(value.CompletionTokens),
		TotalTokens:     providerapi.TokenCount(value.TotalTokens),
		CacheReadTokens: providerapi.TokenCount(cacheRead),
	}
}

func (p *Provider) replay(model, thinking string) *providerapi.Replay {
	if thinking == "" {
		return nil
	}
	raw, _ := json.Marshal(thinking)
	return &providerapi.Replay{Provider: p.name + "/openai-chat", Model: model, Data: raw}
}
