package codex

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

type itemNotice struct {
	ID        string            `json:"id"`
	Type      string            `json:"type"`
	Text      string            `json:"text"`
	Summary   []string          `json:"summary"`
	Status    string            `json:"status"`
	Source    string            `json:"source"`
	Cwd       string            `json:"cwd"`
	Process   string            `json:"processId"`
	Changes   []fileChange      `json:"changes"`
	Questions []json.RawMessage `json:"questions"`
	mcpTarget
}

type turnNotice struct {
	turnRef
	ItemID       string      `json:"itemId"`
	Delta        string      `json:"delta"`
	SummaryIndex int         `json:"summaryIndex"`
	Item         itemNotice  `json:"item"`
	TokenUsage   *tokenUsage `json:"tokenUsage"`
	Turn         turnState   `json:"turn"`
}

type projectedItem struct {
	kind     string
	started  bool
	finished bool
	silent   bool
	terminal commandTarget
	changes  []fileChange
	mcp      mcpTarget
	parts    map[int]*strings.Builder
}

type commandTarget struct{ cwd, processID string }

func (p *turnProjection) project(message rpcMessage) (bool, error) {
	if !projectedMethod(message.Method) {
		return false, nil
	}
	// Route before decoding item contents so another thread's output
	// cannot influence the active turn.
	var owner struct {
		turnRef
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if json.Unmarshal(message.Params, &owner) != nil {
		return false, errors.New("invalid Codex turn notification")
	}
	id := owner.TurnID
	if message.Method == "turn/completed" {
		id = owner.Turn.ID
	}
	if owner.ThreadID != p.threadID || id != p.turnID {
		return false, nil
	}
	var n turnNotice
	if json.Unmarshal(message.Params, &n) != nil {
		return false, errors.New("invalid Codex notification payload")
	}
	switch message.Method {
	case "turn/completed":
		switch n.Turn.Status {
		case "completed":
			return true, nil
		case "failed":
			return true, errors.New("Codex turn failed")
		case "interrupted":
			return true, ErrInterrupted
		default:
			return false, errors.New("invalid Codex turn completion status")
		}
	case "item/started", "item/completed":
		return false, p.lifecycle(n.Item, message.Method == "item/completed")
	case "item/agentMessage/delta":
		return false, p.delta(n.ItemID, "agentMessage", 0, n.Delta)
	case "item/reasoning/summaryTextDelta":
		return false, p.delta(n.ItemID, "reasoning", n.SummaryIndex, n.Delta)
	case "item/commandExecution/outputDelta":
		return false, p.progress(n.ItemID, "commandExecution")
	case "item/fileChange/outputDelta":
		return false, p.progress(n.ItemID, "fileChange")
	case "item/mcpToolCall/progress":
		return false, p.progress(n.ItemID, "mcpToolCall")
	case "thread/tokenUsage/updated":
		return false, p.usage(n.TokenUsage)
	}
	return false, nil
}

func toolName(kind string) string {
	switch kind {
	case "commandExecution":
		return "shell"
	case "fileChange":
		return "write"
	case "mcpToolCall":
		return "mcp"
	case "webSearch":
		return "web"
	case "imageView":
		return "view_image"
	}
	return ""
}

func (p *turnProjection) item(id, kind string) (*projectedItem, error) {
	if !validItemID(id) {
		return nil, errors.New("invalid Codex item ID")
	}
	item, exists := p.items[id]
	if !exists {
		item = &projectedItem{kind: kind}
		p.items[id] = item
		if name := toolName(kind); name != "" {
			p.emit(driver.Event{Type: "tool_start", Tool: name})
		}
	} else if item.kind != kind {
		return nil, errors.New("Codex item changed type within the turn")
	}
	return item, nil
}

func (p *turnProjection) lifecycle(n itemNotice, done bool) error {
	name := toolName(n.Type)
	if n.Type != "agentMessage" && n.Type != "reasoning" && n.Type != dynamicToolItem && name == "" {
		return nil
	}
	item, err := p.item(n.ID, n.Type)
	if err != nil || item.finished {
		return err
	}
	if n.Type == "agentMessage" && len(n.Questions) != 0 {
		item.silent = true
	}
	if !done {
		return item.bindTargets(n)
	}
	switch n.Type {
	case dynamicToolItem:
		// Dynamic arguments and response contents belong only to the RPC.
	case "agentMessage":
		if !item.silent {
			err = p.finishText(item, 0, n.Text)
		}
	case "reasoning":
		for index, text := range n.Summary {
			if err := p.finishText(item, index, text); err != nil {
				return err
			}
		}
	default:
		status := ""
		switch n.Status {
		case "completed", "failed", "declined", "interrupted":
			status = n.Status
		}
		p.emit(driver.Event{Type: "tool_end", Tool: name, Text: status})
	}
	item.finished, item.parts = true, nil
	return err
}

func (item *projectedItem) bindTargets(n itemNotice) error {
	switch n.Type {
	case "commandExecution":
		target := commandTarget{cwd: n.Cwd}
		if n.Source == "unifiedExecStartup" {
			target.processID = n.Process
		}
		if item.started && item.terminal != target &&
			(item.terminal.cwd != target.cwd || item.terminal.processID != "" || target.processID == "") {
			return errors.New("Codex command item changed its terminal target")
		}
		item.terminal = target
	case "fileChange":
		if item.started && !reflect.DeepEqual(item.changes, n.Changes) {
			return errors.New("Codex file item changed its approval targets")
		}
		item.changes = n.Changes
	case "mcpToolCall":
		if item.started && item.mcp != n.mcpTarget {
			return errors.New("Codex MCP item changed its approval target")
		}
		item.mcp = n.mcpTarget
	}
	item.started = true
	return nil
}

func (p *turnProjection) progress(id, kind string) error {
	item, err := p.item(id, kind)
	if err == nil && !item.finished {
		// Tool output may echo command arguments, patches or credentials.
		p.emit(driver.Event{Type: "tool_progress", Tool: toolName(kind)})
	}
	return err
}

func (p *turnProjection) delta(id, kind string, index int, delta string) error {
	if index < 0 {
		return errors.New("invalid Codex reasoning summary index")
	}
	item, err := p.item(id, kind)
	if err != nil || item.finished || item.silent || delta == "" {
		return err
	}
	if item.parts == nil {
		item.parts = make(map[int]*strings.Builder)
	}
	part := item.parts[index]
	if part == nil {
		part = new(strings.Builder)
		item.parts[index] = part
	}
	part.WriteString(delta)
	p.emitItemText(kind, delta)
	return nil
}

func (p *turnProjection) finishText(item *projectedItem, index int, full string) error {
	if part := item.parts[index]; part != nil {
		var ok bool
		full, ok = strings.CutPrefix(full, part.String())
		if !ok {
			return errors.New("Codex completed text disagrees with its streamed prefix")
		}
	}
	p.emitItemText(item.kind, full)
	return nil
}

func (p *turnProjection) emitItemText(kind, text string) {
	if kind == "agentMessage" {
		p.text.WriteString(text)
		p.emitText("delta", "", text)
	} else {
		p.emitText("thinking", "", text)
	}
}

func (p *turnProjection) emitText(kind, tool, text string) {
	// Each UTF-8 byte can grow to at most six JSON bytes. The remaining
	// space in a 256 KiB line covers driver, log and CRC metadata.
	const chunkBytes = 32 << 10
	for len(text) > 0 {
		end := min(len(text), chunkBytes)
		for end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
		p.emit(driver.Event{Type: kind, Tool: tool, Text: text[:end]})
		text = text[end:]
	}
}

type tokenCounts struct {
	Total  providerapi.TokenCount `json:"totalTokens"`
	Input  providerapi.TokenCount `json:"inputTokens"`
	Cached providerapi.TokenCount `json:"cachedInputTokens"`
	Write  providerapi.TokenCount `json:"cacheWriteInputTokens"`
	Output providerapi.TokenCount `json:"outputTokens"`
}

type tokenUsage struct {
	Total *tokenCounts `json:"total"`
	Last  *tokenCounts `json:"last"`
}

func (u *tokenUsage) valid() bool {
	return u != nil && u.Total != nil && u.Last != nil && u.Total.valid() && u.Last.valid()
}

func (a tokenCounts) subtract(b tokenCounts) tokenCounts {
	return tokenCounts{a.Total - b.Total, a.Input - b.Input, a.Cached - b.Cached, a.Write - b.Write, a.Output - b.Output}
}

func (u tokenCounts) valid() bool {
	return u.Total >= 0 && u.Input >= 0 && u.Cached >= 0 && u.Cached <= u.Input &&
		u.Write >= 0 && u.Write <= u.Input-u.Cached && u.Output >= 0
}

func (a *tokenCounts) advance(next tokenCounts) tokenCounts {
	delta := next.subtract(*a)
	if !delta.valid() {
		return tokenCounts{} // stale per-thread snapshot
	}
	*a = next
	return delta
}

// A bound thread can replay a historical snapshot before accepting any new
// input. Consume it during resume or rule injection without emitting usage.
func (h *Handle) observeResumeUsage(message rpcMessage) error {
	if !h.resuming || message.Method != "thread/tokenUsage/updated" {
		return nil
	}
	var owner turnRef
	if json.Unmarshal(message.Params, &owner) != nil {
		return errors.New("invalid Codex token usage notification")
	}
	if owner.ThreadID != h.ref {
		return nil
	}
	var notice turnNotice
	if !validItemID(owner.TurnID) || json.Unmarshal(message.Params, &notice) != nil || !notice.TokenUsage.valid() {
		return errors.New("invalid Codex token usage")
	}
	h.usageBase.advance(*notice.TokenUsage.Total)
	return nil
}

func (p *turnProjection) usage(notice *tokenUsage) error {
	if !notice.valid() {
		return errors.New("invalid Codex token usage")
	}
	// A new turn ID can still carry the previous request's last sample.
	// Only a cumulative advance belongs to this turn.
	usage := p.total.advance(*notice.Total)
	if usage != (tokenCounts{}) {
		p.emit(driver.Event{Type: "usage", Usage: &providerapi.Usage{
			TotalTokens: usage.Total, InputTokens: usage.Input - usage.Cached - usage.Write, OutputTokens: usage.Output,
			CacheReadTokens: usage.Cached, CacheWriteTokens: usage.Write,
		}})
	}
	return nil
}
