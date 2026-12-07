package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

type wireMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type contentBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	ToolUseID string `json:"tool_use_id"`
}

type turnProjection struct {
	publish  func(driver.Event)
	text     strings.Builder
	streamed map[int][]byte // emitted text prefixes by content block index
	tools    map[string]string
}

var toolNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func (p *turnProjection) emit(event driver.Event) {
	if p.publish != nil {
		p.publish(event)
	}
}

func (p *turnProjection) delta(text string) {
	if text != "" {
		p.text.WriteString(text)
		p.emit(driver.Event{Type: "delta", Text: text})
	}
}

func (p *turnProjection) partial(raw json.RawMessage) error {
	var event struct {
		Type         string       `json:"type"`
		Index        int          `json:"index"`
		ContentBlock contentBlock `json:"content_block"`
		Delta        struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"delta"`
	}
	if json.Unmarshal(raw, &event) != nil || event.Type == "" {
		return errors.New("invalid Claude Code streaming event")
	}
	var text string
	switch event.Type {
	case "message_start":
		clear(p.streamed)
	case "content_block_start":
		if event.ContentBlock.Type == "text" {
			text = event.ContentBlock.Text
		}
	case "content_block_delta":
		if event.Delta.Type == "text_delta" {
			text = event.Delta.Text
		}
	}
	if text != "" {
		p.streamed[event.Index] = append(p.streamed[event.Index], text...)
		p.delta(text)
	}
	return nil
}

func (p *turnProjection) assistant(raw json.RawMessage) error {
	var message struct {
		Content []contentBlock `json:"content"`
	}
	if json.Unmarshal(raw, &message) != nil || message.Content == nil {
		return errors.New("invalid Claude Code assistant message")
	}
	for index, block := range message.Content {
		switch block.Type {
		case "text":
			prefix := p.streamed[index]
			if !strings.HasPrefix(block.Text, string(prefix)) {
				return errors.New("Claude Code assistant text disagrees with streamed text")
			}
			delete(p.streamed, index)
			p.delta(block.Text[len(prefix):])
		case "tool_use":
			if block.ID == "" || !toolNamePattern.MatchString(block.Name) {
				return errors.New("invalid Claude Code tool identity")
			}
			if _, active := p.tools[block.ID]; !active {
				p.tools[block.ID] = block.Name
				p.emit(driver.Event{Type: "tool_start", Tool: block.Name})
			}
		}
	}
	if len(p.streamed) != 0 {
		return errors.New("Claude Code assistant message omitted a streamed text block")
	}
	return nil
}

func (p *turnProjection) toolResults(raw json.RawMessage) error {
	var message wireMessage
	if json.Unmarshal(raw, &message) != nil {
		return errors.New("invalid Claude Code user message")
	}
	if !bytes.HasPrefix(bytes.TrimSpace(message.Content), []byte("[")) {
		return nil
	}
	var blocks []contentBlock
	if json.Unmarshal(message.Content, &blocks) != nil {
		return errors.New("invalid Claude Code user content blocks")
	}
	for _, block := range blocks {
		if block.Type == "tool_result" {
			if tool, active := p.tools[block.ToolUseID]; active {
				delete(p.tools, block.ToolUseID)
				p.emit(driver.Event{Type: "tool_end", Tool: tool})
			}
		}
	}
	return nil
}

type resultUsage struct {
	Input      providerapi.TokenCount `json:"input_tokens"`
	Output     providerapi.TokenCount `json:"output_tokens"`
	CacheWrite providerapi.TokenCount `json:"cache_creation_input_tokens"`
	CacheRead  providerapi.TokenCount `json:"cache_read_input_tokens"`
}

func (p *turnProjection) finish(frame streamFrame) error {
	if frame.IsError == nil {
		return errors.New("Claude Code result lacks an explicit is_error flag")
	}
	if len(frame.Usage) > 0 {
		var usage *resultUsage
		if json.Unmarshal(frame.Usage, &usage) != nil {
			return errors.New("invalid Claude Code result usage")
		}
		if usage != nil {
			var total providerapi.TokenCount
			for _, count := range []providerapi.TokenCount{usage.Input, usage.Output, usage.CacheWrite, usage.CacheRead} {
				if count < 0 || count > math.MaxInt64-total {
					return errors.New("invalid Claude Code result token counts")
				}
				total += count
			}
			p.emit(driver.Event{Type: "usage", Usage: &providerapi.Usage{
				InputTokens: usage.Input, OutputTokens: usage.Output, TotalTokens: total,
				CacheWriteTokens: usage.CacheWrite, CacheReadTokens: usage.CacheRead,
			}})
		}
	}
	switch frame.TerminalReason {
	case "interrupt", "interrupted", "canceled", "cancelled":
		return fmt.Errorf("Claude Code turn interrupted: %w", context.Canceled)
	case "", "completed", "end_turn":
		if frame.Subtype == "success" && !*frame.IsError {
			return nil
		}
	}
	return errors.New("Claude Code reported an unsuccessful turn result")
}
