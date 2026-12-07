package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

const (
	maxQueuedMessages = 256
	maxQueuedBytes    = 2 << 20
)

func (m rpcMessage) size() int {
	return len(m.ID) + len(m.Method) + len(m.Params)
}

type interactionAnswer struct {
	value any
	err   error
}

func startInteractionWorker(ctx context.Context, opts driver.TurnOptions) (chan<- serverInteraction, <-chan interactionAnswer, <-chan struct{}) {
	jobs := make(chan serverInteraction, 1)
	answers := make(chan interactionAnswer, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case job := <-jobs:
				if workError(ctx) != nil {
					return
				}
				value, err := job.answer(ctx, opts)
				answers <- interactionAnswer{value, err}
			}
		}
	}()
	return jobs, answers, done
}

type turnInteractions struct {
	tasks         driver.TaskHooks
	pending       []serverInteraction
	bytes         int
	seen          map[rpcID]json.RawMessage // Original ID retained while a reply is pending.
	callbacks     map[requestIdentity]bool
	active        *serverInteraction
	answer        *interactionAnswer
	write         *pipeWrite
	events        []driver.Event
	eventBytes    int
	eventOverflow bool
	deniedCancel  bool
	completed     bool
	terminalErr   error
}

func (s *turnInteractions) written() <-chan error {
	if s.write == nil {
		return nil
	}
	return s.write.result
}

func (s *turnInteractions) pollWrite() error {
	if s.write != nil && s.write.done.Load() {
		return s.finishWrite(<-s.written())
	}
	select {
	case err := <-s.written():
		return s.finishWrite(err)
	default:
		return nil
	}
}

func (s *turnInteractions) finishWrite(err error) error {
	s.bytes -= s.active.message.size()
	s.seen[s.active.key] = nil
	s.active, s.write = nil, nil
	if err != nil {
		return fmt.Errorf("Codex server response write failed: %w", err)
	}
	return nil
}

func (h *Handle) requireWrittenReply(ctx context.Context, state *turnInteractions, reason error) error {
	overlap := driver.Cancellation{At: time.Now(), Cause: reason}
	if err := state.pollWrite(); err != nil || state.write == nil {
		return err
	}
	if state.write.delimiter.Load() {
		// A full-frame acknowledgement can race the final write's return to
		// Go. Harvest that result without draining any later protocol messages.
		wait, cancel := proctree.TeardownContext(ctx, overlap.At.Add(replyWait))
		defer cancel()
		select {
		case err := <-state.written():
			return state.finishWrite(err)
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-wait.Done():
		}
	}
	withdrawn := state.write.state.CompareAndSwap(writeReady, writeWithdrawn)
	failure := h.rpc.sealTurn(ctx, overlap)
	if withdrawn {
		return failure
	}
	// The failure is already sealed. Give the existing write a brief chance
	// to report its outcome while the transport keeps draining the peer.
	wait, cancel := proctree.TeardownContext(ctx, overlap.At.Add(replyWait))
	defer cancel()
	for wait.Err() == nil {
		select {
		case err := <-state.written():
			return errors.Join(failure, state.finishWrite(err))
		case _, ok := <-h.rpc.incoming:
			if !ok {
				return failure
			}
		case <-wait.Done():
			return failure
		}
	}
	return failure
}

func (h *Handle) receiveTurn(ctx context.Context, turn *turnProjection, early []rpcMessage, jobs chan<- serverInteraction, answers <-chan interactionAnswer, tasks driver.TaskHooks) (err error) {
	state := turnInteractions{seen: make(map[rpcID]json.RawMessage), callbacks: make(map[requestIdentity]bool), tasks: tasks}
	defer func() {
		if err != nil && state.write != nil {
			err = errors.Join(err, state.pollWrite())
			if state.write == nil {
				return
			}
			state.write.state.CompareAndSwap(writeReady, writeWithdrawn)
			if state.write.state.Load() == writeSending {
				select {
				case writeErr := <-state.write.result:
					if writeErr != nil {
						err = errors.Join(err, fmt.Errorf("Codex server response write failed: %w", writeErr))
					}
				default:
					err = errors.Join(err, errors.New("Codex server response write outcome is unknown"))
				}
			}
		}
	}()
	emit := turn.emit
	turn.emit = func(event driver.Event) {
		if state.active == nil {
			emit(event)
			return
		}
		// Keep projecting notifications while the host owns the slot handoff.
		size := len(event.Type) + len(event.Tool) + len(event.Text)
		if state.eventOverflow || len(state.events) == maxQueuedMessages || size > maxQueuedBytes-state.eventBytes {
			state.eventOverflow = true
			return
		}
		state.events = append(state.events, event)
		state.eventBytes += size
	}
	flushEvents := func() error {
		for _, event := range state.events {
			if err := workError(ctx); err != nil {
				return err
			}
			emit(event)
		}
		state.events, state.eventBytes = nil, 0
		return nil
	}
	for {
		if err := state.pollWrite(); err != nil {
			return err
		}
		if err := workError(ctx); err != nil {
			return err
		}
		if state.active == nil && state.terminalErr == nil {
			if err := flushEvents(); err != nil {
				return err
			}
		}
		if state.completed {
			return state.terminalErr
		}
		if len(early) != 0 {
			message := early[0]
			early[0], early = rpcMessage{}, early[1:]
			if err := h.handleTurnMessage(ctx, turn, &state, message); err != nil {
				return err
			}
			continue
		}
		// Process a message already read from the wire before dispatching a
		// pending interaction or submitting a human decision to the pipe.
		select {
		case read, ok := <-h.rpc.incoming:
			if err := h.handleTurnRead(ctx, turn, &state, read, ok); err != nil {
				return err
			}
			continue
		default:
		}
		select {
		case <-h.rpc.process.Done():
			return h.rpc.exitFailure()
		default:
		}
		switch {
		case state.active == nil && len(state.pending) != 0 && !state.deniedCancel:
			job := state.pending[0]
			if job.verify != nil && !job.verify() {
				return h.rpc.rejectRequest(ctx, job.message, errors.New("Codex server request target could not be verified"))
			}
			state.pending[0], state.pending = serverInteraction{}, state.pending[1:]
			state.active = &job
			jobs <- job
		case state.answer != nil:
			job, answer := state.active, *state.answer
			state.answer = nil
			if answer.err != nil {
				return answer.err
			}
			if job.verify != nil && !job.verify() {
				return h.rpc.rejectRequest(ctx, job.message, errors.New("Codex server request target changed before the response"))
			}
			if err := workError(ctx); err != nil {
				return err
			}
			if err := flushEvents(); err != nil {
				return err
			}
			if result, ok := answer.value.(driver.TaskResult); ok {
				answer.value = job.taskResponse(result)
			}
			if decision, ok := answer.value.(map[string]string); ok && decision["decision"] == "cancel" {
				state.deniedCancel = true
			}
			state.write, err = h.rpc.beginSend(ctx, rpcResult{job.message.ID, answer.value}, true)
			if err != nil {
				return fmt.Errorf("Codex server response write failed: %w", err)
			}
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-h.rpc.process.Done():
			return h.rpc.exitFailure()
		case <-h.rpc.draining:
			return errors.New("Codex transport is closing")
		case read, ok := <-h.rpc.incoming:
			if err := h.handleTurnRead(ctx, turn, &state, read, ok); err != nil {
				return err
			}
		case answer := <-answers:
			state.answer = &answer
		case err := <-state.written():
			if err := state.finishWrite(err); err != nil {
				return err
			}
		}
	}
}

func (h *Handle) handleTurnRead(ctx context.Context, turn *turnProjection, state *turnInteractions, read rpcRead, ok bool) error {
	message, err := h.rpc.received(read, ok)
	if err != nil {
		return err
	}
	return h.handleTurnMessage(ctx, turn, state, message)
}

func (h *Handle) handleTurnMessage(ctx context.Context, turn *turnProjection, state *turnInteractions, message rpcMessage) error {
	if err := workError(ctx); err != nil {
		return err
	}
	if message.serverRequest() {
		key, _ := parseRPCID(message.ID) // validated by the transport
		if id, seen := state.seen[key]; seen {
			reason := errors.New("Codex repeated a server request ID")
			// A ready write can still be withdrawn. Once sending starts, its
			// outcome may be unknown and the ID must never get a second reply.
			if id == nil || (state.active != nil && state.active.key == key && state.write != nil &&
				!state.write.state.CompareAndSwap(writeReady, writeWithdrawn)) {
				return h.rpc.sealTurn(ctx, reason)
			}
			return h.rpc.rejectReply(ctx, rpcMessage{ID: id, Error: invalidServerRequest}, reason)
		}
		count := len(state.pending)
		if state.active != nil {
			count++
		}
		if state.completed || count == maxQueuedMessages || state.bytes+message.size() > maxQueuedBytes {
			return h.rpc.rejectRequest(ctx, message, errors.New("Codex sent a server request outside its active queue"))
		}
		job, err := h.interaction(turn, message, key, state.tasks)
		if err != nil {
			return h.rpc.rejectRequest(ctx, message, err)
		}
		if job.verify != nil && !job.verify() {
			return h.rpc.rejectRequest(ctx, message, errors.New("Codex approval target could not be verified"))
		}
		if job.identity != (requestIdentity{}) {
			if state.callbacks[job.identity] {
				return h.rpc.rejectRequest(ctx, message, errors.New("Codex repeated an interaction callback"))
			}
			state.callbacks[job.identity] = true
		}
		state.seen[key] = message.ID
		state.bytes += message.size()
		state.pending = append(state.pending, job)
		return nil
	}
	if message.Method == requestResolved {
		return h.observeResolution(ctx, state, message)
	}
	done, err := turn.project(message)
	if done {
		h.active.Store(nil)
		if errors.Is(err, ErrInterrupted) {
			// Latch the backend cause before draining replies or reclaiming the process.
			return h.rpc.sealTurn(ctx, err)
		}
	}
	if state.eventOverflow {
		return errors.New("Codex protocol: projected notifications exceeded the interaction buffer limit")
	}
	if done || message.Method == "item/completed" {
		// A peer can observe a frame before the reader selects its result.
		if writeErr := state.pollWrite(); writeErr != nil {
			return writeErr
		}
	}
	if !done {
		if err == nil && message.Method == "item/completed" {
			return h.checkTaskCompletion(ctx, state)
		}
		return err
	}
	if state.write != nil {
		if err := h.requireWrittenReply(ctx, state, errors.New("Codex completed the turn before its server response was written")); err != nil {
			return err
		}
	}
	if state.active != nil || len(state.pending) != 0 {
		return h.rpc.sealTurn(ctx, errors.New("Codex completed the turn with an unresolved server request"))
	}
	state.completed, state.terminalErr = true, err
	return nil
}

func (h *Handle) checkTaskCompletion(ctx context.Context, state *turnInteractions) error {
	completed := func(job serverInteraction) bool { return job.message.Method == taskCall && !job.verify() }
	err := errors.New("Codex completed a dynamic tool item before its task response was written")
	if state.active != nil && completed(*state.active) {
		if state.write == nil {
			return h.rpc.sealTurn(ctx, err)
		}
		if err := h.requireWrittenReply(ctx, state, err); err != nil {
			return err
		}
	}
	if slices.ContainsFunc(state.pending, completed) {
		return h.rpc.sealTurn(ctx, err)
	}
	return nil
}

func (h *Handle) observeResolution(ctx context.Context, state *turnInteractions, message rpcMessage) error {
	var resolved struct {
		Thread string          `json:"threadId"`
		ID     json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(message.Params, &resolved) != nil || !ValidThreadID(resolved.Thread) {
		return errors.New("invalid Codex server request resolution")
	}
	if resolved.Thread != h.ref {
		return nil
	}
	key, ok := parseRPCID(resolved.ID)
	if !ok {
		return errors.New("invalid Codex server request resolution ID")
	}
	if err := state.pollWrite(); err != nil {
		return err
	}
	withdrawn := errors.New("Codex withdrew a pending server request")
	if state.active != nil && state.active.key == key {
		if state.write == nil {
			return h.rpc.sealTurn(ctx, withdrawn)
		}
		return h.requireWrittenReply(ctx, state, withdrawn)
	}
	for i, job := range state.pending {
		if job.key == key {
			if state.deniedCancel && job.message.Method != taskCall {
				state.bytes -= job.message.size()
				state.pending = append(state.pending[:i], state.pending[i+1:]...)
				state.seen[key] = nil
				return nil
			}
			return h.rpc.sealTurn(ctx, withdrawn)
		}
	}
	return nil
}
