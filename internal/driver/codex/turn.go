package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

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
	}, h.observeResumeUsage, nil)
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
	if opts.Approve == nil || opts.Ask == nil {
		return "", driver.ApprovalUnavailable
	}
	if opts.Handoff != nil {
		if h.resuming || opts.HandoffApplied == nil || opts.Handoff.Bytes() == 0 {
			return "", driver.InvalidHandoff
		}
		input = opts.Handoff.UserMessage(input)
	}
	h.rpc.failTurn = opts.Tasks.Cancel
	h.rpc.bindTurnCleanup(ctx)
	work, cancelWork := context.WithCancelCause(ctx)
	var workerDone <-chan struct{}
	defer func() {
		if err != nil {
			err = h.rpc.sealTurn(ctx, err)
		}
		cancelWork(err)
		deadline := time.Now().Add(turnTeardownGrace)
		var trigger driver.Cancellation
		if errors.As(err, &trigger) {
			deadline = trigger.At.Add(turnTeardownGrace)
		}
		cleanup, cancel := proctree.TeardownContext(ctx, deadline)
		defer cancel()
		if err != nil {
			_ = h.Close(cleanup)
		}
		if workerDone != nil {
			select {
			case <-workerDone:
			case <-cleanup.Done():
				err = errors.Join(err, errors.New("Codex interaction worker did not return before teardown cutoff"))
			}
		}
	}()
	if err := h.injectRules(ctx, opts); err != nil {
		return "", err
	}
	var pending []rpcMessage
	var pendingSize int
	var earlyTurn string
	buffer := func(message rpcMessage) error {
		pendingSize += message.size()
		if len(pending) == maxQueuedMessages || pendingSize > maxQueuedBytes {
			return errors.New("too many Codex messages before turn/start response")
		}
		pending = append(pending, message)
		return nil
	}
	startCtx := ctx
	if opts.Handoff != nil {
		var cancel context.CancelFunc
		startCtx, cancel = context.WithTimeout(ctx, startupWait)
		defer cancel()
	}
	raw, err := h.rpc.call(startCtx, "turn/start", map[string]any{
		"threadId": h.ref, "input": []inputText{{Type: "text", Text: input}},
	}, func(message rpcMessage) error {
		earlyStart := message.Method == "turn/started"
		if !earlyStart && !projectedMethod(message.Method) && message.Method != requestResolved {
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
		return buffer(message)
	}, buffer)
	if err != nil {
		if opts.Handoff != nil {
			return "", fmt.Errorf("%w: %w", driver.HandoffUnconfirmed, err)
		}
		return "", err
	}
	var reply struct {
		Turn turnState `json:"turn"`
	}
	if json.Unmarshal(raw, &reply) != nil || !validItemID(reply.Turn.ID) || reply.Turn.Status != "inProgress" {
		return "", turnStartFailure(opts.Handoff, "invalid Codex turn/start response")
	}
	if earlyTurn != "" && reply.Turn.ID != earlyTurn {
		h.active.Store(nil)
		return "", turnStartFailure(opts.Handoff, "Codex turn/start disagrees with its start notification")
	}
	h.active.Store(&reply.Turn.ID)
	if opts.Handoff != nil {
		ref := turnRef{h.ref, reply.Turn.ID}
		if !handoffNoticesMatch(pending, ref) {
			return "", turnStartFailure(opts.Handoff, "early Codex messages disagree with the started turn")
		}
		if err := opts.HandoffApplied(opts.Handoff.SHA256()); err != nil {
			return "", fmt.Errorf("Codex handoff receipt commit: %w", err)
		}
	}
	emit := opts.Emit
	if emit == nil {
		emit = func(driver.Event) {}
	}
	turn := turnProjection{threadID: h.ref, turnID: reply.Turn.ID, items: make(map[string]*projectedItem), total: h.usageBase, emit: emit}
	jobs, answers, done := startInteractionWorker(work, opts)
	workerDone = done
	err = h.receiveTurn(work, &turn, pending, jobs, answers, opts.Tasks)
	return turn.text.String(), err
}

func turnStartFailure(handoff *driver.Handoff, detail string) error {
	if handoff != nil {
		return fmt.Errorf("%w: %s", driver.HandoffUnconfirmed, detail)
	}
	return errors.New(detail)
}

func handoffNoticesMatch(pending []rpcMessage, ref turnRef) bool {
	for _, message := range pending {
		if message.Method == requestResolved {
			continue // Resolution notices identify a request, not a turn.
		}
		var owner struct {
			turnRef
			Turn turnState `json:"turn"`
		}
		if json.Unmarshal(message.Params, &owner) != nil {
			return false
		}
		if message.Method == "turn/completed" {
			owner.TurnID = owner.Turn.ID
		}
		if owner.turnRef != ref {
			return false
		}
	}
	return true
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
