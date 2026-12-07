package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

type turnRef struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

type turnState struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type inputText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type injectedMessage struct {
	Type    string      `json:"type"`
	Role    string      `json:"role"`
	Content []inputText `json:"content"`
}

const (
	rulesReplace = "StarsCode rules for the immediately following turn only. These rules supersede all previous StarsCode rules."
	rulesClear   = "For the immediately following turn, clear all previous StarsCode rules. There are no StarsCode rules for this turn."
)

func (h *Handle) injectRules(ctx context.Context, opts driver.TurnOptions) error {
	content := []inputText{{Type: "input_text", Text: rulesClear}}
	if h.rules.Text != "" {
		if opts.RulesApplied == nil {
			return errors.New("Codex requires a rule receipt callback")
		}
		content = []inputText{{"input_text", rulesReplace}, {"input_text", h.rules.Text}}
	}
	receipt, err := h.rpc.call(ctx, "thread/inject_items", map[string]any{
		"threadId": h.ref, "items": []injectedMessage{{Type: "message", Role: "developer", Content: content}},
	}, h.observeResumeUsage)
	if err != nil {
		return err
	}
	var confirmed map[string]json.RawMessage
	if !bytes.HasPrefix(bytes.TrimSpace(receipt), []byte("{")) || json.Unmarshal(receipt, &confirmed) != nil || len(confirmed) != 0 {
		return errors.New("Codex thread/inject_items did not acknowledge the rules")
	}
	if h.rules.Text != "" {
		if err := opts.RulesApplied(h.rules.SHA256()); err != nil {
			return fmt.Errorf("Codex rules receipt commit: %w", err)
		}
	}
	return nil
}

func (h *Handle) RunTurn(ctx context.Context, input string, opts driver.TurnOptions) (_ string, err error) {
	if !h.ran.CompareAndSwap(false, true) {
		return "", errors.New("Codex handle already ran a turn")
	}
	h.rpc.failTurn = opts.Tasks.Cancel
	defer func() {
		if err != nil {
			// Begin recovery before returning to Core, even if a read or
			// write is still blocked. The owner's Close rejoins this result.
			cleanup, cancel := proctree.TeardownContext(ctx, proctree.TeardownDeadline(ctx))
			defer cancel()
			_ = h.Close(cleanup)
		}
	}()
	if err := h.injectRules(ctx, opts); err != nil {
		return "", err
	}
	var pending []rpcMessage
	var pendingSize int
	var earlyTurn string
	const maxEarlyEvents, maxEarlyBytes = 256, 2 << 20
	raw, err := h.rpc.call(ctx, "turn/start", map[string]any{
		"threadId": h.ref, "input": []inputText{{Type: "text", Text: input}},
	}, func(message rpcMessage) error {
		earlyStart := message.Method == "turn/started"
		if !earlyStart && !projectedMethod(message.Method) {
			return nil
		}
		var owner struct {
			ThreadID string    `json:"threadId"`
			Turn     turnState `json:"turn"`
		}
		if json.Unmarshal(message.Params, &owner) != nil {
			return errors.New("invalid early Codex turn notification")
		}
		if owner.ThreadID != h.ref {
			return nil
		}
		if earlyStart {
			// A start notification on the bound, previously idle thread
			// supplies an interrupt target while its response is in flight.
			if !validItemID(owner.Turn.ID) || owner.Turn.Status != "inProgress" ||
				(earlyTurn != "" && earlyTurn != owner.Turn.ID) {
				h.active.Store(nil)
				return errors.New("invalid early Codex turn identity")
			}
			earlyTurn = owner.Turn.ID
			h.active.Store(&owner.Turn.ID)
			return nil
		}
		pendingSize += len(message.Params)
		if len(pending) == maxEarlyEvents || pendingSize > maxEarlyBytes {
			return errors.New("too many Codex notifications before turn/start response")
		}
		pending = append(pending, message)
		return nil
	})
	if err != nil {
		return "", err
	}
	var reply struct {
		Turn turnState `json:"turn"`
	}
	if json.Unmarshal(raw, &reply) != nil || !validItemID(reply.Turn.ID) || reply.Turn.Status != "inProgress" {
		return "", errors.New("invalid Codex turn/start response")
	}
	if earlyTurn != "" && reply.Turn.ID != earlyTurn {
		h.active.Store(nil)
		return "", errors.New("Codex turn/start disagrees with its start notification")
	}
	h.active.Store(&reply.Turn.ID)
	emit := opts.Emit
	if emit == nil {
		emit = func(driver.Event) {}
	}
	turn := turnProjection{threadID: h.ref, turnID: reply.Turn.ID, items: make(map[string]*projectedItem), total: h.usageBase, emit: emit}
	for {
		var message rpcMessage
		if len(pending) != 0 {
			message, pending = pending[0], pending[1:]
		} else {
			message, err = h.rpc.next(ctx)
			if err != nil {
				return turn.text.String(), err
			}
		}
		if err := context.Cause(ctx); err != nil {
			return turn.text.String(), err
		}
		done, err := turn.project(message)
		if done {
			h.active.Store(nil)
		}
		if done || err != nil {
			return turn.text.String(), err
		}
	}
}

func validItemID(id string) bool { return len(id) <= 128 && driver.SelectionValue(id) }

func projectedMethod(method string) bool {
	switch method {
	case "turn/completed", "item/started", "item/completed", "item/agentMessage/delta",
		"item/reasoning/summaryTextDelta", "item/commandExecution/outputDelta",
		"item/fileChange/outputDelta", "item/mcpToolCall/progress", "thread/tokenUsage/updated":
		return true
	default:
		return false
	}
}

type turnProjection struct {
	threadID, turnID string
	items            map[string]*projectedItem
	total            tokenCounts
	emit             func(driver.Event)
	text             strings.Builder
}
