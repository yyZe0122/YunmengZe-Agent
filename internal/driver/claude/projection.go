package claude

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

type wireMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
}

type turnProjection struct {
	publish        func(driver.Event)
	text           strings.Builder
	streamed       map[int][]byte // emitted text prefixes by content block index
	tools          map[string]*toolCall
	partialTools   map[int]*toolCall
	lastStop       int
	stoppedBlock   bool
	taskRegistered bool
}

type toolCall struct {
	name            string
	index           int
	initialInput    json.RawMessage
	inputDeltas     []byte
	fingerprint     [sha256.Size]byte
	complete, ended bool
	taskCalled      bool
}

func (p *turnProjection) emit(event driver.Event) {
	if p.publish != nil {
		p.publish(event)
	}
}

func (p *turnProjection) delta(text string) {
	if text != "" {
		p.emit(driver.Event{Type: "delta", Text: text})
	}
}

func (p *turnProjection) partial(raw json.RawMessage) error {
	var event struct {
		Type         string       `json:"type"`
		Index        int          `json:"index"`
		ContentBlock contentBlock `json:"content_block"`
		Delta        struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
		} `json:"delta"`
	}
	if json.Unmarshal(raw, &event) != nil || event.Type == "" {
		return errors.New("invalid Claude Code streaming event")
	}
	var text string
	switch event.Type {
	case "message_start":
		if len(p.partialTools) != 0 {
			return errToolOwnership
		}
		clear(p.streamed)
		p.stoppedBlock = false
	case "content_block_start":
		if event.ContentBlock.Type == "text" {
			text = event.ContentBlock.Text
		}
		if block := event.ContentBlock; block.Type == "tool_use" {
			if !controlID.MatchString(block.ID) || !allowedTool(block.Name, p.taskRegistered) ||
				p.tools[block.ID] != nil || p.partialTools[event.Index] != nil {
				return errToolOwnership
			}
			tool := &toolCall{name: block.Name, index: event.Index, initialInput: block.Input}
			p.tools[block.ID], p.partialTools[event.Index] = tool, tool
		}
	case "content_block_delta":
		if event.Delta.Type == "text_delta" {
			text = event.Delta.Text
		}
		if tool := p.partialTools[event.Index]; tool != nil && event.Delta.Type == "input_json_delta" {
			if len(event.Delta.PartialJSON) > maxProtocolLine-len(tool.inputDeltas) {
				return errors.New("Claude Code streamed tool input exceeds 1 MiB")
			}
			tool.inputDeltas = append(tool.inputDeltas, event.Delta.PartialJSON...)
		}
	case "content_block_stop":
		p.lastStop, p.stoppedBlock = event.Index, true
	}
	if text != "" {
		p.streamed[event.Index] = append(p.streamed[event.Index], text...)
		p.delta(text)
	}
	return nil
}

func (p *turnProjection) assistant(raw json.RawMessage) error {
	var message struct {
		Role    string         `json:"role"`
		Content []contentBlock `json:"content"`
	}
	if json.Unmarshal(raw, &message) != nil || message.Role != "assistant" || message.Content == nil {
		return errors.New("invalid Claude Code assistant message")
	}
	firstIndex := 0
	fragment := len(message.Content) == 1 && p.stoppedBlock
	if fragment {
		// Claude can emit an assistant message with just the block that stopped.
		firstIndex = p.lastStop
	}
	p.stoppedBlock = false
	for i, block := range message.Content {
		index := firstIndex + i
		if block.Type != "tool_use" {
			if p.partialTools[index] != nil {
				return errToolOwnership
			}
			continue
		}
		if err := p.completeTool(index, block); err != nil {
			return err
		}
	}
	for i, block := range message.Content {
		index := firstIndex + i
		switch block.Type {
		case "text":
			prefix := p.streamed[index]
			if !strings.HasPrefix(block.Text, string(prefix)) {
				return errors.New("Claude Code assistant text disagrees with streamed text")
			}
			delete(p.streamed, index)
			p.delta(block.Text[len(prefix):])
		case "tool_use":
			p.emit(driver.Event{Type: "tool_start", Tool: block.Name})
		}
	}
	if !fragment && len(p.streamed) != 0 {
		return errors.New("Claude Code assistant message omitted a streamed text block")
	}
	return nil
}

func (p *turnProjection) completeTool(index int, block contentBlock) error {
	fingerprint, ok := inputFingerprint(block.Input)
	if !ok || !controlID.MatchString(block.ID) || !allowedTool(block.Name, p.taskRegistered) {
		return errToolOwnership
	}
	tool := p.tools[block.ID]
	if partial := p.partialTools[index]; partial != nil && partial != tool {
		return errToolOwnership
	}
	if tool == nil {
		tool = &toolCall{name: block.Name}
		p.tools[block.ID] = tool
	} else {
		if tool.complete || tool.ended || tool.name != block.Name || tool.index != index ||
			!consistentToolInput(tool.initialInput, fingerprint, true) ||
			!consistentToolInput(tool.inputDeltas, fingerprint, false) {
			return errToolOwnership
		}
		tool.initialInput, tool.inputDeltas = nil, nil
		delete(p.partialTools, index)
	}
	tool.complete, tool.fingerprint = true, fingerprint
	return nil
}

func consistentToolInput(raw []byte, want [sha256.Size]byte, allowPlaceholder bool) bool {
	if len(raw) == 0 {
		return true
	}
	fingerprint, ok := inputFingerprint(raw)
	if allowPlaceholder && fingerprint == sha256.Sum256([]byte("{}")) {
		return ok
	}
	return ok && fingerprint == want
}

func (p *turnProjection) checkOwner(request toolRequest) (bool, error) {
	tool := p.tools[request.toolID]
	if tool == nil {
		return false, nil
	}
	if tool.ended || tool.name != request.name || (tool.complete && tool.fingerprint != request.fingerprint) {
		return false, errToolOwnership
	}
	return tool.complete, nil
}

func (p *turnProjection) toolResults(raw json.RawMessage) error {
	var message wireMessage
	if json.Unmarshal(raw, &message) != nil || message.Role != "user" {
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
		if block.Type != "tool_result" || !controlID.MatchString(block.ToolUseID) {
			continue
		}
		tool := p.tools[block.ToolUseID]
		if tool == nil {
			p.tools[block.ToolUseID] = &toolCall{ended: true}
			continue
		}
		if tool.complete && !tool.ended {
			p.emit(driver.Event{Type: "tool_end", Tool: tool.name})
		}
		tool.ended = true
	}
	return nil
}

type resultUsage struct {
	Input      providerapi.TokenCount `json:"input_tokens"`
	Output     providerapi.TokenCount `json:"output_tokens"`
	CacheWrite providerapi.TokenCount `json:"cache_creation_input_tokens"`
	CacheRead  providerapi.TokenCount `json:"cache_read_input_tokens"`
}

func (f streamFrame) resultUsage() (*providerapi.Usage, error) {
	if len(f.Usage) == 0 {
		return nil, nil
	}
	var usage *resultUsage
	if json.Unmarshal(f.Usage, &usage) != nil {
		return nil, errors.New("invalid Claude Code result usage")
	}
	if usage == nil {
		return nil, nil
	}
	var total providerapi.TokenCount
	for _, count := range []providerapi.TokenCount{usage.Input, usage.Output, usage.CacheWrite, usage.CacheRead} {
		if count < 0 || count > math.MaxInt64-total {
			return nil, errors.New("invalid Claude Code result token counts")
		}
		total += count
	}
	return &providerapi.Usage{
		InputTokens: usage.Input, OutputTokens: usage.Output, TotalTokens: total,
		CacheWriteTokens: usage.CacheWrite, CacheReadTokens: usage.CacheRead,
	}, nil
}

func (p *turnProjection) finish(frame streamFrame) error {
	if frame.IsError == nil {
		return errors.New("Claude Code result lacks an explicit is_error flag")
	}
	usage, err := frame.resultUsage()
	if err != nil {
		return err
	}
	if usage != nil {
		p.emit(driver.Event{Type: "usage", Usage: usage})
	}
	switch frame.TerminalReason {
	case "", "completed", "end_turn":
		if frame.Subtype == "success" && !*frame.IsError {
			return nil
		}
	}
	return errors.New("Claude Code reported an unsuccessful turn result")
}

func (f streamFrame) interrupted() bool {
	switch f.TerminalReason {
	case "interrupt", "interrupted", "canceled", "cancelled":
		return true
	default:
		return false
	}
}
