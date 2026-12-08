package acp

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

const (
	eventTextBytes = 32 << 10
	eventQueueSize = 128
)

var (
	errToolUpdate   = errors.New("invalid ACP tool call state")
	errUsageUpdate  = errors.New("invalid ACP context window usage")
	errEventBacklog = errors.New("ACP event callback backlog exceeded its limit")
	errEventTimeout = errors.New("ACP event callback did not finish")
)

type toolProjection struct {
	label, status string
}

type turnProjection struct {
	tools map[string]toolProjection
	out   *turnOutput
}

func (p *turnProjection) update(fields map[string]json.RawMessage) error {
	kind, ok := readString(fields["sessionUpdate"])
	if !ok || kind == "" {
		return errInvalidUpdate
	}
	switch kind {
	case "agent_message_chunk", "agent_thought_chunk":
		content, ok := decodeObject(fields["content"])
		contentType, typed := readString(content["type"])
		if !ok || !typed || contentType == "" {
			return errInvalidUpdate
		}
		if contentType != "text" {
			return nil
		}
		text, ok := readString(content["text"])
		if !ok {
			return errInvalidUpdate
		}
		event := "delta"
		if kind == "agent_thought_chunk" {
			event = "thinking"
		}
		return p.text(event, text)
	case "tool_call", "tool_call_update":
		return p.tool(fields, kind == "tool_call")
	case "usage_update":
		// These are window snapshots, without a turn-scoped billing total.
		if !unsignedCount(fields["used"]) || !unsignedCount(fields["size"]) {
			return errUsageUpdate
		}
	}
	return nil
}

func unsignedCount(raw json.RawMessage) bool {
	if len(raw) == 0 || raw[0] < '0' || raw[0] > '9' {
		return false
	}
	_, err := strconv.ParseUint(string(raw), 10, 64)
	return err == nil
}

func (p *turnProjection) text(event, text string) error {
	for len(text) > eventTextBytes {
		// Keep worst-case JSON-escaped events below the Core log frame limit.
		end := eventTextBytes
		for !utf8.RuneStart(text[end]) {
			end--
		}
		if err := p.out.push(driver.Event{Type: event, Text: strings.Clone(text[:end])}); err != nil {
			return err
		}
		text = text[end:]
	}
	if text != "" {
		return p.out.push(driver.Event{Type: event, Text: strings.Clone(text)})
	}
	return nil
}

func (p *turnProjection) tool(fields map[string]json.RawMessage, create bool) error {
	id, valid := readString(fields["toolCallId"])
	if !valid || id == "" {
		return errToolUpdate
	}
	status, _ := readString(fields["status"])
	switch status {
	case "":
		if !absentOrNull(fields["status"]) {
			return errToolUpdate
		}
	case "pending", "in_progress", "completed", "failed":
	default:
		return errToolUpdate
	}
	tool, exists := p.tools[id]
	if !exists {
		if !create {
			return errToolUpdate
		}
		kind, _ := readString(fields["kind"])
		tool = toolProjection{label: toolLabel(kind), status: "pending"}
		if err := p.out.push(driver.Event{Type: "tool_start", Tool: tool.label}); err != nil {
			return err
		}
	}
	switch {
	case status == "":
	case terminalToolStatus(tool.status):
		if status != tool.status {
			return errToolUpdate
		}
	case terminalToolStatus(status):
		if err := p.out.push(driver.Event{Type: "tool_end", Tool: tool.label}); err != nil {
			return err
		}
		tool.status = status
	default:
		tool.status = status
	}
	p.tools[id] = tool
	return nil
}

func toolLabel(kind string) string {
	switch kind {
	case "read", "edit", "delete", "move", "search", "execute", "think", "fetch", "switch_mode":
		return kind
	default:
		return "other"
	}
}

func terminalToolStatus(status string) bool {
	return status == "completed" || status == "failed"
}

// One worker owns callback invocation. The receiver can seal the queue and
// reclaim the process even if an invocation already in progress is blocked.
type turnOutput struct {
	queue chan driver.Event
	done  chan struct{}

	mu     sync.Mutex
	sealed bool
	text   strings.Builder
}

func startOutput(emit func(driver.Event)) *turnOutput {
	out := &turnOutput{done: make(chan struct{})}
	if emit == nil {
		close(out.done)
		return out
	}
	out.queue = make(chan driver.Event, eventQueueSize)
	go func() {
		defer close(out.done)
		for event := range out.queue {
			if !out.take(event) {
				return
			}
			emit(event)
		}
	}()
	return out
}

func (o *turnOutput) push(event driver.Event) error {
	if o.queue == nil {
		o.take(event)
		return nil
	}
	select {
	case o.queue <- event:
		return nil
	default:
		return errEventBacklog
	}
}

func (o *turnOutput) take(event driver.Event) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.sealed {
		return false
	}
	if event.Type == "delta" {
		o.text.WriteString(event.Text)
	}
	return true
}

func (o *turnOutput) finish() {
	if o.queue != nil {
		close(o.queue)
	}
}

func (o *turnOutput) seal() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sealed = true
	return o.text.String()
}
