package acp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
)

// Only the prompt receiver mutates these bindings or writes a response.
type promptTurn struct {
	turnProjection
	pending []*permissionRequest
	rpcIDs  inboundRPCIDs
	toolIDs map[string]*permissionRequest // nil after a reply, reserved for the prompt
}

type inboundRPCIDs map[string]struct{}

func (ids inboundRPCIDs) claim(m rpcMessage) bool {
	key, valid := inboundRPCKey(m)
	if _, used := ids[key]; !valid || used {
		return false
	}
	ids[key] = struct{}{}
	return true
}

func (p *promptTurn) enqueue(m rpcMessage, ref string, inWindow bool) promptEnd {
	if !inWindow {
		return permissionFault(m.id, errPermission)
	}
	job, err := readPermission(m, ref, p.workspace, p.kimi)
	if err != nil {
		return permissionFault(m.id, err)
	}
	if _, used := p.toolIDs[job.toolID]; used {
		return permissionFault(m.id, errPermission)
	}
	if len(p.pending) == maxPendingApprovals {
		return permissionFault(m.id, errPendingApprovals)
	}
	if _, ready, err := p.approval(job); err != nil {
		return permissionFault(m.id, err)
	} else if !ready {
		job.by = time.Now().Add(approvalEvidenceWait)
	}
	p.pending = append(p.pending, job)
	p.toolIDs[job.toolID] = job
	return promptEnd{}
}

func permissionFault(id json.RawMessage, cause error) promptEnd {
	return promptEnd{err: errors.Join(errClientRequest, cause), rejectID: id}
}

func (p *promptTurn) evidenceDeadline() (time.Time, promptEnd) {
	for _, job := range p.pending {
		if job.by.IsZero() {
			continue
		}
		if !time.Now().Before(job.by) {
			return time.Time{}, permissionFault(job.id, errPermission)
		}
		// Pending requests are ordered by arrival, and their deadlines never extend.
		return job.by, promptEnd{}
	}
	return time.Time{}, promptEnd{}
}

func (p *promptTurn) approval(job *permissionRequest) (req driver.ApprovalRequest, ready bool, err error) {
	if p.knownOutsidePrompt(job.toolID) {
		return req, false, errPermission
	}
	tool, exists := p.tools[job.toolID]
	if !exists {
		return req, false, nil
	}
	if !tool.owned || terminalToolStatus(tool.status) || tool.evidence.invalid {
		return req, false, errPermission
	}
	observed := tool.evidence
	if observed.kind == "other" && observed.input == ([sha256.Size]byte{}) && observed.path == "" {
		// The locked agent can announce a pending tool before it knows its kind.
		observed.kind = ""
	}
	combined := observed
	combined.merge(job.evidence)
	if combined.invalid {
		return req, false, errPermission
	}
	if combined.name == "" || observed.kind == "" {
		return req, false, nil
	}
	kind, effects, known := approvalAction(combined.name)
	if !known || (kind != observed.kind && !p.genericSearch(combined.name, observed.kind)) {
		return req, false, errPermission
	}
	if p.kimi && observed.input == ([sha256.Size]byte{}) {
		return req, false, nil
	}
	target := observed.path
	if effects == driver.Shell {
		if combined.path != "" {
			return req, false, errPermission
		}
		if observed.command == ([sha256.Size]byte{}) {
			return req, false, nil
		}
		target = observed.cwd
		if target == "" {
			target = p.workspace
		}
		if combined.cwd != "" && combined.cwd != target {
			return req, false, errPermission
		}
	} else {
		if combined.command != ([sha256.Size]byte{}) {
			return req, false, errPermission
		}
		if target == "" && (combined.name == "Glob" || combined.name == "Grep") && observed.input != ([sha256.Size]byte{}) {
			target = p.workspace
		}
	}
	if target == "" {
		return req, false, nil
	}
	if combined.path != "" && combined.path != target {
		return req, false, errPermission
	}
	summary := combined.name + " " + target
	if len(summary) > maxApprovalSummary || !permissionToken(target) {
		return req, false, errPermission
	}
	return driver.ApprovalRequest{Effects: effects, Summary: summary}, true, nil
}

func (p *promptTurn) genericSearch(name, kind string) bool {
	return !p.kimi && kind == "search" && (name == "Glob" || name == "Grep")
}

func (p *promptTurn) receiveCancelled(m rpcMessage, ref string) error {
	if _, valid := permissionFields(m, ref); !valid || !p.rpcIDs.claim(m) {
		return nil
	}
	if len(p.pending) == maxPendingApprovals {
		return errPendingApprovals
	}
	p.pending = append(p.pending, &permissionRequest{id: m.id})
	return nil
}

type approvalAnswer struct {
	decision driver.ApprovalDecision
	err      error
}

func (h *Handle) approvalWorker(ctx context.Context, approve func(context.Context, driver.ApprovalRequest) (driver.ApprovalDecision, error)) (chan<- driver.ApprovalRequest, <-chan approvalAnswer) {
	jobs := make(chan driver.ApprovalRequest)
	answers := make(chan approvalAnswer, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case req := <-jobs:
				if err := h.transport.checkLive(ctx); err != nil {
					answers <- approvalAnswer{err: err}
					return
				}
				decision, err := approve(ctx, req)
				answers <- approvalAnswer{decision, err}
			}
		}
	}()
	return jobs, answers
}

func (h *Handle) deliverApproval(ctx, work context.Context, id int64, turn *promptTurn, answer approvalAnswer) promptEnd {
	job := turn.pending[0]
	if !turn.staging || answer.err != nil {
		return promptEnd{err: errApprovalBridge}
	}
	option := job.allowID
	switch answer.decision {
	case driver.Allow:
	case driver.Deny:
		option = job.denyID
	default:
		return promptEnd{err: errApprovalBridge}
	}
	wire, err := encodeFrame(permissionResult(job.id, option))
	if err != nil {
		return promptEnd{err: err}
	}
	writeCtx, stop := context.WithTimeout(ctx, replyWait)
	defer stop()
	t := h.transport
	const (
		writeReady = iota
		writeStarted
		writeSkipped
	)
	var bodyState, delimiterState atomic.Uint32
	var end promptEnd
	bufferedBytes := 0
	receive := func(m rpcMessage) {
		if !end.terminal() {
			if cancelled := h.promptCancellation(work, nil); cancelled.terminal() {
				end = cancelled
				end.buffered = []rpcMessage{m}
				delimiterState.CompareAndSwap(writeReady, writeSkipped)
				stop()
				return
			}
			var settling *permissionRequest
			if delimiterState.Load() == writeStarted {
				settling = job
			}
			end = h.promptFrame(m, id, turn, settling)
			if end.terminal() && delimiterState.CompareAndSwap(writeReady, writeSkipped) {
				stop()
			}
			return
		}
		bufferedBytes += len(m.id) + len(m.method) + len(m.params) + len(m.result)
		if len(end.buffered) < maxPendingApprovals && bufferedBytes <= maxStagedOutput {
			end.buffered = append(end.buffered, m)
		} else if end.err == nil {
			end.err = errEventBacklog
		}
	}
	check := func() promptEnd {
		if end.terminal() {
			return end.withPending(turn)
		}
		if cancelled := h.promptCancellation(work, nil); cancelled.terminal() {
			return cancelled
		}
		if _, expired := turn.evidenceDeadline(); expired.terminal() {
			return expired
		}
		if req, ready, err := turn.approval(job); err != nil || !ready || req != job.presented {
			return permissionFault(job.id, errPermission)
		}
		return promptEnd{err: t.checkLive(writeCtx)}
	}
	if end := check(); end.terminal() {
		return end
	}
	body, delimiter := wire[:len(wire)-1], wire[len(wire)-1:]
	complete, err := t.writeWhile(writeCtx, receive, func() error {
		if cause := h.localCancellation(work); cause != nil {
			return cause
		}
		if !bodyState.CompareAndSwap(writeReady, writeStarted) {
			return context.Canceled
		}
		return t.writeStdin(body)
	})
	// A writer that never took the body may no longer start it. Only then
	// can cancellation safely use stdin without a confirmed response.
	skipped := bodyState.CompareAndSwap(writeReady, writeSkipped)
	if complete && err == nil {
		// Notice any invalidation already available before committing the line.
		for !end.terminal() {
			m, ok := t.poll(writeCtx)
			if !ok {
				break
			}
			receive(m)
		}
	}
	if next := check(); next.terminal() {
		next.unsafeWrite = !skipped
		return next
	}
	if !complete || err != nil {
		return promptEnd{err: err, unsafeWrite: !skipped}
	}
	complete, err = t.writeWhile(writeCtx, receive, func() error {
		if cause := h.localCancellation(work); cause != nil {
			return cause
		}
		if !delimiterState.CompareAndSwap(writeReady, writeStarted) {
			return context.Canceled
		}
		return t.writeStdin(delimiter)
	})
	if complete {
		turn.pending[0] = nil
		turn.pending = turn.pending[1:]
		turn.toolIDs[job.toolID] = nil
	}
	if end.terminal() {
		end.unsafeWrite = !complete
		end = end.withPending(turn)
		if end.err != nil {
			return end
		}
	}
	if cancelled := h.promptCancellation(work, nil); cancelled.terminal() {
		end.err, end.localCancel, end.unsafeWrite = cancelled.err, cancelled.localCancel, !complete
		return end
	}
	if err != nil || !complete {
		return promptEnd{err: err, unsafeWrite: true}
	}
	if err := turn.publishStaged(); err != nil {
		return promptEnd{err: err}
	}
	return end
}
