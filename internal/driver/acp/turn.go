package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

var errTurnUsed = errors.New("ACP handle already ran a turn")

type turnRequest struct {
	ctx   context.Context
	input string
	opts  driver.TurnOptions
	done  chan turnResult
}

type turnResult struct {
	text string
	err  error
}

func (h *Handle) RunTurn(ctx context.Context, input string, opts driver.TurnOptions) (string, error) {
	if !h.ran.CompareAndSwap(false, true) {
		return "", errTurnUsed
	}
	req := turnRequest{ctx: ctx, input: input, opts: opts, done: make(chan turnResult, 1)}
	t := h.transport
	select {
	case h.turns <- req:
		result := <-req.done
		return result.text, result.err
	case <-t.cleaned:
		if t.idleFault != nil {
			return "", t.idleFault
		}
		return "", errClosing
	}
}

func (h *Handle) serve() {
	t := h.transport
	used := false
	for {
		select {
		case <-t.work.Done():
		case <-t.closing.Done():
		case <-t.failed:
		case m := <-t.incoming:
			t.idleFault = h.idleMessage(m, !used)
			if t.idleFault == nil {
				continue
			}
		case req := <-h.turns:
			used = true
			text, err := h.runTurn(req)
			req.done <- turnResult{text, err}
			if err != nil {
				return
			}
			if t.idleFault == nil {
				continue
			}
		}
		if t.idleFault == nil {
			select {
			case <-t.failed:
				if !used || (!errors.Is(t.readFailure, errStdoutEOF) && !errors.Is(t.readFailure, errProcessExit)) {
					t.idleFault = t.readFailure
				}
			default:
				if !used {
					t.idleFault = t.rootError(nil)
				}
			}
		}
		_ = t.reclaimAfter(t.work, t.idleFault)
		return
	}
}

func (h *Handle) idleMessage(m rpcMessage, checkModel bool) error {
	if m.method != "" && m.id != nil {
		return h.transport.reject(m.id)
	}
	update, err := checkUpdateSession(m, h.ref)
	if err == nil && checkModel {
		err = h.checkModelUpdate(update)
	}
	return err
}

func (h *Handle) localCancellation(ctx context.Context) error {
	t := h.transport
	var first driver.Cancellation
	for _, work := range []context.Context{ctx, t.work, t.closing} {
		if err := contextError(work); err != nil {
			at := cleanupStart(work, err)
			if errors.Is(context.Cause(work), driver.TaskBudgetExceeded) {
				err = driver.TaskBudgetExceeded
			}
			if first.At.IsZero() || at.Before(first.At) {
				first = driver.Cancellation{At: at, Cause: err}
			}
		}
	}
	if first.Cause == nil {
		return nil
	}
	return first
}

func (h *Handle) runTurn(req turnRequest) (string, error) {
	t := h.transport
	t.budget.addWork(req.ctx)
	ctx, cancel := context.WithCancel(req.ctx)
	defer cancel()
	stopWork := context.AfterFunc(t.work, cancel)
	stopClose := context.AfterFunc(t.closing, cancel)
	defer stopWork()
	defer stopClose()

	if err := h.preparePrompt(ctx, req); err != nil {
		cancel()
		if cause := h.localCancellation(req.ctx); cause != nil && errors.Is(err, context.Canceled) {
			err = cause
		}
		return "", errors.Join(err, t.reclaimAfter(req.ctx, err))
	}

	out := startOutput(req.opts.Emit)
	turn := turnProjection{tools: make(map[string]toolProjection), out: out}
	id := t.requestID()
	written, end := h.writePrompt(ctx, id, req.input, &turn)
	if cause := h.localCancellation(req.ctx); cause != nil {
		end.err, end.localCancel = cause, true
	} else if end.err == nil {
		end = h.receivePrompt(ctx, req.ctx, id, &turn, end)
	}
	return h.finishPrompt(ctx, req.ctx, id, written, &turn, end)
}

func (h *Handle) preparePrompt(ctx context.Context, req turnRequest) error {
	if err := h.localCancellation(req.ctx); err != nil {
		return err
	}
	if h.modelErr != nil {
		return h.modelErr
	}
	if h.ruleErr != nil {
		return h.ruleErr
	}
	if req.opts.Handoff != nil {
		return driver.InvalidHandoff
	}
	if !utf8.ValidString(req.input) {
		return errors.New("ACP user input is not valid UTF-8")
	}
	if err := h.drainIdle(ctx); err != nil {
		return err
	}
	if err := h.confirmModel(ctx); err != nil {
		return err
	}
	if err := h.drainIdle(ctx); err != nil {
		return err
	}
	if h.rules.Text != "" {
		if err := h.commitRules(ctx, req); err != nil {
			return err
		}
	}
	if err := h.drainIdle(ctx); err != nil {
		return err
	}
	return h.localCancellation(req.ctx)
}

func (h *Handle) drainIdle(ctx context.Context) error {
	t := h.transport
	for {
		if err := t.checkLive(ctx); err != nil {
			return err
		}
		select {
		case m := <-t.incoming:
			if err := h.idleMessage(m, true); err != nil {
				return err
			}
		default:
			return nil
		}
	}
}

func (h *Handle) commitRules(ctx context.Context, req turnRequest) error {
	if req.opts.RulesApplied == nil {
		return fmt.Errorf("%w: ACP rule receipt callback is missing", driver.RulesError)
	}
	if err := h.localCancellation(req.ctx); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		if err := contextError(ctx); err != nil {
			done <- err
			return
		}
		done <- req.opts.RulesApplied(h.rules.SHA256())
	}()
	t := h.transport
	for {
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("%w: ACP rule receipt commit failed", driver.RulesError)
			}
			return nil
		case m := <-t.incoming:
			if err := h.idleMessage(m, true); err != nil {
				return err
			}
		case <-t.failed:
			return t.readFailure
		case <-ctx.Done():
			return contextError(ctx)
		}
	}
}

type promptParams struct {
	SessionID string       `json:"sessionId"`
	Prompt    [1]textBlock `json:"prompt"`
}

type promptEnd struct {
	stopped, localCancel bool
	err                  error
	rejectID             json.RawMessage
	buffered             []rpcMessage
}

func (end promptEnd) terminal() bool { return end.stopped || end.err != nil }

func (h *Handle) writePrompt(ctx context.Context, id int64, input string, turn *turnProjection) (bool, promptEnd) {
	ctx, abort := context.WithCancel(ctx)
	defer abort()
	var end promptEnd
	var confirmed bool
	var pendingFault error
	var faultTimeout *time.Timer
	request := rpcRequest{Version: rpcVersion, ID: id, Method: "session/prompt", Params: promptParams{
		SessionID: h.ref, Prompt: [1]textBlock{{Type: "text", Text: input}},
	}}
	written, err := h.transport.write(ctx, request, func(m rpcMessage) {
		if m.window != id {
			if m.method != "" {
				end = h.promptFrame(m, id, turn)
				if end.err != nil {
					abort()
				}
			}
			return
		}
		// The delimiter is in flight. Retain candidate frames in wire order
		// without letting them reach Emit before delivery is confirmed.
		if len(end.buffered) == eventQueueSize {
			end.err = errEventBacklog
			abort()
			return
		}
		end.buffered = append(end.buffered, m)
		if m.method == "" && m.numberID == id && promptResponse(m).stopped {
			// The peer consumed the complete request, even if the final Write
			// has yet to report completion locally.
			confirmed = true
			abort()
			return
		}
		if pendingFault == nil {
			if m.method != "" && m.id != nil {
				pendingFault = errClientRequest
			} else {
				_, pendingFault = checkUpdateSession(m, h.ref)
			}
			if pendingFault != nil {
				// Give the delimiter a bounded chance to complete so rejection
				// can be written safely after the prompt.
				faultTimeout = time.AfterFunc(replyWait, abort)
			}
		}
	})
	if faultTimeout != nil {
		faultTimeout.Stop()
	}
	if !written && !confirmed {
		end.buffered = nil
		if end.err == nil {
			end.err = pendingFault
			if end.err == nil {
				end.err = err
			}
		}
	}
	return written || confirmed, end
}

func cancelledPrompt(cause error, m rpcMessage, buffered []rpcMessage, received bool) promptEnd {
	if len(buffered) == 0 && received {
		buffered = []rpcMessage{m}
	}
	return promptEnd{err: cause, localCancel: true, buffered: buffered}
}

func (h *Handle) receivePrompt(ctx, work context.Context, id int64, turn *turnProjection, prior promptEnd) promptEnd {
	t := h.transport
	buffered := prior.buffered
	for {
		var m rpcMessage
		var err error
		if len(buffered) > 0 {
			m = buffered[0]
		} else {
			m, err = t.next(ctx)
		}
		if !prior.localCancel {
			if cause := h.localCancellation(work); cause != nil {
				return cancelledPrompt(cause, m, buffered, err == nil)
			}
		}
		if err != nil {
			return promptEnd{err: err}
		}
		end := h.promptFrame(m, id, turn)
		if end.terminal() {
			if !prior.localCancel && m.method == "" {
				if cause := h.localCancellation(work); cause != nil {
					return cancelledPrompt(cause, m, buffered, true)
				}
			}
			if len(buffered) > 0 {
				end.buffered = buffered[1:]
			}
			return end
		}
		if len(buffered) > 0 {
			buffered = buffered[1:]
		}
	}
}

func (h *Handle) promptFrame(m rpcMessage, id int64, turn *turnProjection) promptEnd {
	switch {
	case m.method != "" && m.id != nil:
		return promptEnd{err: errClientRequest, rejectID: m.id}
	case m.method == "session/update":
		update, err := checkUpdateSession(m, h.ref)
		if err == nil {
			err = h.checkModelUpdate(update)
		}
		if err == nil && m.window == id {
			err = turn.update(update)
		}
		return promptEnd{err: err}
	case m.method == "" && m.numberID == id:
		return promptResponse(m)
	default:
		return promptEnd{}
	}
}

func promptResponse(m rpcMessage) promptEnd {
	if m.code != nil {
		return promptEnd{err: errors.New("ACP Agent rejected the prompt")}
	}
	fields, _ := decodeObject(m.result)
	reason, _ := readString(fields["stopReason"])
	switch reason {
	case "end_turn":
		return promptEnd{stopped: true}
	case "cancelled":
		return promptEnd{stopped: true, err: context.Canceled}
	case "max_tokens", "max_turn_requests", "refusal":
		return promptEnd{stopped: true, err: errors.New("ACP prompt stopped: " + reason)}
	default:
		return promptEnd{err: errors.New("ACP prompt has no recognized stop reason")}
	}
}

func (h *Handle) finishPrompt(ctx, work context.Context, id int64, written bool, turn *turnProjection, end promptEnd) (string, error) {
	t := h.transport
	firstErr := end.err
	if !end.stopped && !end.localCancel {
		// A protocol fault seals the published prefix immediately.
		turn.out.seal()
	}
	var protocolCtx context.Context
	if firstErr != nil {
		t.budget.start(cleanupStart(work, firstErr))
		var cancel context.CancelFunc
		protocolCtx, cancel = t.budget.protocolContext()
		defer cancel()
	}
	if written && end.localCancel {
		end.stopped = h.cancelAndDrain(protocolCtx, work, id, turn, end)
	} else if written && !end.stopped {
		peerStopped := false
		discard := func(m rpcMessage) {
			if m.method == "" && m.numberID == id && promptResponse(m).stopped {
				peerStopped = true
			}
		}
		for _, m := range end.buffered {
			discard(m)
		}
		if end.rejectID != nil {
			var err error
			written, err = t.replyError(protocolCtx, end.rejectID, discard)
			if err != nil {
				firstErr = errors.Join(firstErr, err)
			}
		}
		if written && !peerStopped {
			if m, ok := t.poll(protocolCtx); ok {
				discard(m)
			}
		}
		if written && !peerStopped && h.sendCancel(protocolCtx, discard) && !peerStopped {
			h.drainFailedPrompt(protocolCtx, id)
		}
	}
	t.promptWindow.Store(0)
	turn.out.finish()
	if end.stopped && firstErr != nil {
		// The ordered peer terminal lets us reclaim while the host drains
		// events already admitted to the publisher.
		reclaimed := make(chan error, 1)
		go func() { reclaimed <- t.reclaimProcess() }()
		select {
		case <-turn.out.done:
		case <-protocolCtx.Done():
		}
		text := turn.out.seal()
		reclaimErr := <-reclaimed
		// Keep live deadline sources until the publisher is drained or sealed.
		t.finishCleanup()
		return text, errors.Join(firstErr, reclaimErr)
	}
	if end.stopped {
		outputCtx, cancel := context.WithTimeout(ctx, teardownWait-reclaimReserve)
		defer cancel()
		if err := h.finishOutput(outputCtx, turn.out, end.buffered); err != nil {
			firstErr = errEventTimeout
			if cause := h.localCancellation(work); cause != nil {
				firstErr = cause
			}
		}
	}
	text := turn.out.seal()
	if firstErr != nil {
		cause := firstErr
		if t.idleFault != nil {
			cause = errors.Join(t.idleFault, firstErr)
		}
		return text, errors.Join(firstErr, t.reclaimAfter(work, cause))
	}
	return text, nil
}

func (h *Handle) cancelAndDrain(ctx, work context.Context, id int64, turn *turnProjection, end promptEnd) bool {
	var tail promptEnd
	receive := func(m rpcMessage) {
		if !tail.terminal() {
			tail = h.promptFrame(m, id, turn)
			if tail.err != nil && !tail.stopped {
				turn.out.seal()
			}
		} else if !tail.stopped && m.method == "" && m.numberID == id && promptResponse(m).stopped {
			tail.stopped = true
		}
	}
	for _, m := range end.buffered {
		receive(m)
	}
	end.buffered = nil
	if !tail.terminal() {
		if m, ok := h.transport.poll(ctx); ok {
			receive(m)
		}
	}
	written := !tail.stopped && h.sendCancel(ctx, receive)
	if written && !tail.terminal() {
		tail = h.receivePrompt(ctx, work, id, turn, end)
	}
	if !tail.stopped {
		turn.out.seal()
		if written && tail.rejectID != nil {
			_, _ = h.transport.replyError(ctx, tail.rejectID, func(rpcMessage) {})
		}
	}
	return tail.stopped
}

func (h *Handle) sendCancel(ctx context.Context, receive func(rpcMessage)) bool {
	ctx, cancel := context.WithTimeout(ctx, replyWait)
	defer cancel()
	written, _ := h.transport.write(ctx, rpcNotification{
		Version: rpcVersion, Method: "session/cancel", Params: map[string]string{"sessionId": h.ref},
	}, receive)
	return written
}

func (h *Handle) drainFailedPrompt(ctx context.Context, id int64) {
	ctx, cancel := context.WithTimeout(ctx, replyWait)
	defer cancel()
	for {
		m, err := h.transport.next(ctx)
		if err != nil || m.method == "" && m.numberID == id && promptResponse(m).stopped {
			return
		}
	}
}

func (h *Handle) finishOutput(ctx context.Context, output *turnOutput, buffered []rpcMessage) error {
	t := h.transport
	incoming := t.incoming
	failed := t.failed
	recordFailed := func() {
		if t.idleFault == nil && !errors.Is(t.readFailure, errStdoutEOF) && !errors.Is(t.readFailure, errProcessExit) {
			t.idleFault = t.readFailure
			t.budget.start(cleanupStart(t.work, t.idleFault))
		}
	}
	tick := time.NewTicker(cutoffPoll)
	defer tick.Stop()
	for {
		var m rpcMessage
		if len(buffered) > 0 {
			m, buffered = buffered[0], buffered[1:]
		} else {
			select {
			case <-output.done:
				return nil
			default:
			}
			if t.budget.started() && !time.Now().Before(t.budget.protocolDeadline()) {
				select {
				case <-failed:
					recordFailed()
				default:
				}
				return context.DeadlineExceeded
			}
			select {
			case <-output.done:
				return nil
			case <-ctx.Done():
				select {
				case <-failed:
					recordFailed()
				default:
				}
				select {
				case <-output.done:
					return nil
				default:
					return contextError(ctx)
				}
			case <-tick.C:
				continue
			case <-failed:
				recordFailed()
				failed, incoming, buffered = nil, nil, nil
				continue
			case m = <-incoming:
			}
		}
		if err := h.idleMessage(m, false); err != nil {
			if t.idleFault == nil {
				t.idleFault = err
				t.budget.start(cleanupStart(t.work, err))
			}
			failed, incoming, buffered = nil, nil, nil
		}
	}
}
