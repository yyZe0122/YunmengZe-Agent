package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

const interruptWriteWait = 250 * time.Millisecond

type turnFailure struct {
	replyID   string
	interrupt bool
}

type userFrame struct {
	Type            string      `json:"type"`
	SessionID       string      `json:"session_id"`
	UUID            string      `json:"uuid"`
	ParentToolUseID *string     `json:"parent_tool_use_id"`
	ClientComposed  bool        `json:"client_composed,omitempty"`
	Message         userMessage `json:"message"`
}

type userMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type receiptError struct {
	kind  string
	cause error
}

func (e receiptError) Error() string { return "Claude Code " + e.kind + " receipt commit failed" }
func (e receiptError) Unwrap() error { return e.cause }

func (h *Handle) RunTurn(ctx context.Context, input string, opts driver.TurnOptions) (_ string, err error) {
	if !h.ran.CompareAndSwap(false, true) {
		return "", errors.New("Claude Code handle already ran a turn")
	}
	defer close(h.turnDone)
	work, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopBinding := context.AfterFunc(h.work, func() { cancel(context.Cause(h.work)) })
	defer stopBinding()
	if cause := workError(h.work); cause != nil {
		cancel(cause)
	}
	var cleanupOnce, sealOnce sync.Once
	var closeErr error
	var failure atomic.Pointer[turnFailure]
	closeTurn := func() {
		cleanupOnce.Do(func() {
			cleanup, cancel := failureCleanup(work)
			defer cancel()
			sealed := failure.Load()
			if sealed != nil && sealed.replyID != "" && !h.partialResponse.Load() {
				reply, stop := context.WithTimeout(cleanup, interruptWriteWait)
				_ = h.send(reply, controlError(sealed.replyID), false)
				stop()
			}
			if h.userStarted.Load() && workError(work) != nil && (sealed == nil || sealed.interrupt) {
				h.interrupt(cleanup)
			}
			closeErr = h.Close(cleanup)
		})
	}
	stopCancellation := context.AfterFunc(work, closeTurn)
	defer func() {
		stopCancellation()
		if err == nil {
			err = workError(work)
		}
		if err == nil {
			return
		}
		closeTurn()
		var reclaim *proctree.CleanupError
		if errors.As(closeErr, &reclaim) {
			err = errors.Join(err, reclaim)
		}
	}()

	if opts.Approve == nil || opts.Ask == nil {
		return "", driver.ApprovalUnavailable
	}
	if h.taskRegistered && opts.Tasks.Dispatch == nil {
		return "", driver.PermissionUnsupported
	}
	if opts.Handoff != nil {
		if h.resuming || opts.HandoffApplied == nil || opts.Handoff.Bytes() == 0 {
			return "", driver.InvalidHandoff
		}
		input = opts.Handoff.UserMessage(input)
	}
	if !utf8.ValidString(input) {
		return "", errors.New("Claude Code user input is not valid UTF-8")
	}
	if err := h.checkLive(work); err != nil {
		if opts.Handoff != nil {
			return "", unconfirmed(err)
		}
		return "", err
	}
	user := &userFrame{
		Type: "user", SessionID: h.ref, UUID: newSessionID(), ClientComposed: opts.Handoff != nil,
		Message: userMessage{Role: "user", Content: input},
	}
	h.handoffReady.Store(!user.ClientComposed)
	h.turnUser.Store(user)
	if h.rules.Text != "" {
		var err error
		if opts.RulesApplied == nil {
			err = errors.New("Claude Code requires a rule receipt callback")
		} else if cause := opts.RulesApplied(h.rules.SHA256()); cause != nil {
			err = receiptError{kind: "rules", cause: cause}
		}
		if err != nil {
			if user.ClientComposed {
				return "", unconfirmed(err)
			}
			return "", err
		}
	}

	if err := h.deliverUser(work, user, opts); err != nil {
		return "", err
	}
	turn := turnProjection{
		publish: opts.Emit, streamed: make(map[int][]byte),
		tools: make(map[string]*toolCall), partialTools: make(map[int]*toolCall),
		taskRegistered: h.taskRegistered,
	}
	err = h.receiveTurn(work, &turn, opts, func(reason error, action turnFailure) error {
		sealOnce.Do(func() {
			if workError(work) != nil {
				return
			}
			var signal driver.Cancellation
			if !errors.As(reason, &signal) {
				signal = driver.Cancellation{At: time.Now(), Cause: reason}
			}
			failure.Store(&action)
			if opts.Tasks.Cancel != nil {
				opts.Tasks.Cancel(signal)
			}
			cancel(signal)
		})
		return workError(work)
	})
	return turn.text.String(), err
}

func (h *Handle) deliverUser(ctx context.Context, user *userFrame, opts driver.TurnOptions) error {
	if opts.Handoff == nil {
		return h.send(ctx, user, true)
	}
	delivery, cancel := context.WithTimeout(ctx, startupWait)
	defer cancel()
	if err := h.send(delivery, user, true); err != nil {
		return unconfirmed(err)
	}
	// The stdout reader forwards the matching echo as the first turn frame.
	if _, err := h.nextTurn(delivery); err != nil {
		return unconfirmed(err)
	}
	if err := opts.HandoffApplied(opts.Handoff.SHA256()); err != nil {
		return receiptError{kind: "handoff", cause: err}
	}
	h.handoffReady.Store(true)
	return nil
}

func (f streamFrame) replays(user *userFrame) bool {
	if f.Type != "user" || !f.IsReplay || f.UUID != user.UUID {
		return false
	}
	var message wireMessage
	if json.Unmarshal(f.Message, &message) != nil || message.Role != user.Message.Role {
		return false
	}
	var text string
	if json.Unmarshal(message.Content, &text) == nil {
		return text == user.Message.Content
	}
	var blocks []contentBlock
	return json.Unmarshal(message.Content, &blocks) == nil && len(blocks) == 1 &&
		blocks[0].Type == "text" && blocks[0].Text == user.Message.Content
}

func unconfirmed(err error) error { return fmt.Errorf("%w: %w", driver.HandoffUnconfirmed, err) }

func (h *Handle) interrupt(cleanup context.Context) {
	if len(h.writeSlot) != 0 || h.partialResponse.Load() {
		return
	}
	write, cancel := context.WithTimeout(cleanup, interruptWriteWait)
	defer cancel()
	_ = h.send(write, map[string]any{
		"type": "control_request", "request_id": "interrupt-1",
		"request": map[string]string{"subtype": "interrupt"},
	}, false)
}
