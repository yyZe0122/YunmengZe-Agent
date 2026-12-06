package core

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

const (
	interactionTextLimit     = 4 << 10
	interactionOptionLimit   = 512
	interactionAnswerLimit   = 8 << 10
	errInteractionNotPending = localipc.CommandError("interaction_not_pending")
)

type interactionWait struct {
	ctx      context.Context
	deadline time.Time
	detail   localipc.InteractionDetail
	ready    chan struct{}
	answer   string
}

func privateQuestionEvent(event driver.Event) bool {
	return event.Tool == "ask_user" && (event.Type == "tool_start" || event.Type == "tool_end")
}

func validDecision(decision driver.ApprovalDecision) bool {
	return decision == driver.Allow || decision == driver.Deny
}

func validInteractionText(text string, limit int) bool {
	return len(text) <= limit && utf8.ValidString(text)
}

func (c *Core) interactionOptions(call *scheduledCall, opts *driver.TurnOptions) {
	opts.Approve = func(ctx context.Context, req driver.ApprovalRequest) (driver.ApprovalDecision, error) {
		if req.Summary == "" || !validInteractionText(req.Summary, interactionTextLimit) {
			return "", localipc.CommandError("invalid_approval")
		}
		row := interactionRequestRecord{Effects: &req.Effects}
		row.Kind = localipc.ApprovalKind
		detail := localipc.InteractionDetail{Effects: new(uint8(req.Effects)), Summary: req.Summary}
		decision, err := c.requestInteraction(ctx, call, row, detail)
		return driver.ApprovalDecision(decision), err
	}
	opts.Ask = func(ctx context.Context, req driver.Question) (string, error) {
		if !validInteractionText(req.Question, interactionTextLimit) || strings.TrimSpace(req.Question) == "" || len(req.Options) > maxQuestionOptions {
			return "", localipc.CommandError("invalid_question")
		}
		for _, option := range req.Options {
			if !validInteractionText(option, interactionOptionLimit) {
				return "", localipc.CommandError("invalid_question")
			}
		}
		row := interactionRequestRecord{OptionCount: new(len(req.Options)), Multiple: &req.Multiple}
		row.Kind = localipc.QuestionKind
		detail := localipc.InteractionDetail{Question: req.Question, Options: slices.Clone(req.Options), Multiple: &req.Multiple}
		return c.requestInteraction(ctx, call, row, detail)
	}
	opts.Tasks.BindInteractionClock = func(clock driver.InteractionClock) {
		t := call.run.tree
		t.mu.Lock()
		defer t.mu.Unlock()
		if clock == nil || call.clock != nil || call.run.meter == nil {
			return
		}
		if _, metered := call.run.meter(call.ref); !metered {
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if call.held && c.allowedLocked(call) {
			call.clock = clock
			call.effectiveDeadline = time.Time{}
			c.armCallDeadlineLocked(call)
		}
	}
}

func (c *Core) requestInteraction(ctx context.Context, call *scheduledCall, row interactionRequestRecord, detail localipc.InteractionDetail) (string, error) {
	t, ref := call.run.tree, call.ref
	if !t.mu.lockUntil(ctx) {
		return "", context.Cause(ctx)
	}
	defer t.mu.Unlock()
	if t.problem != nil {
		return "", t.problem
	}
	if t.state.calls[ref.TaskID].state != running || call.wait != nil || t.lease.Load() != call.run {
		return "", errInteractionNotPending
	}
	lineage, effects, err := t.state.interactionPath(ref)
	if err != nil {
		return "", selectionFailure(err)
	}
	if row.Effects != nil && *row.Effects&^effects != 0 {
		return "", selectionFailure(driver.PermissionEscalation)
	}
	deadline, _ := ctx.Deadline()
	var preSample driver.BudgetSample
	var preMetered bool
	if call.clock == nil && call.run.meter != nil {
		preSample, preMetered = call.run.meter(ref)
	}
	wait := &interactionWait{ctx: ctx, deadline: deadline, ready: make(chan struct{})}
	c.mu.Lock()
	call.wait = wait
	if preMetered {
		c.tightenMeterBudgetLocked(call, preSample)
	}
	allowed := call.held && c.interactionAllowedLocked(call, time.Now())
	if allowed {
		c.armCallDeadlineLocked(call)
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if call.wait == wait {
			c.clearInteractionLocked(call)
		}
		c.mu.Unlock()
	}()
	if !allowed {
		return "", interactionCancellation(call)
	}
	stop := context.AfterFunc(ctx, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if call.wait == wait {
			c.interactionAllowedLocked(call, time.Now())
		}
	})
	defer stop()

	row.RunID, row.TaskID, row.Lineage = ref.RunID, ref.TaskID, lineage
	row.ID = strconv.FormatInt(t.state.view.Seq+1, 10)
	if err := c.commitRunning(call, interactionRequested, row); err != nil {
		return "", err
	}
	detail.InteractionParams = localipc.InteractionParams{TreeID: ref.TreeID, TaskID: ref.TaskID, Kind: row.Kind, ID: row.ID}
	detail.RunID, detail.Lineage = ref.RunID, lineage
	wait.detail = detail

	at := time.Now()
	var pauseErr error
	if call.clock != nil {
		pauseErr = call.clock(ref, at, true)
	}
	var sample driver.BudgetSample
	var metered bool
	if call.run.meter != nil && pauseErr == nil {
		sample, metered = call.run.meter(ref)
	}
	c.mu.Lock()
	if call.clock == nil && metered {
		c.tightenMeterBudgetLocked(call, sample)
	}
	if c.interactionAllowedLocked(call, time.Now()) {
		if call.clock != nil && pauseErr == nil && !metered {
			pauseErr = driver.TaskParentMismatch
		}
		if pauseErr != nil {
			c.cancelInteractionLocked(call, pauseErr, at)
		} else {
			if call.clock != nil {
				call.pausedDuration = sample.Remaining.Duration
			} else {
				call.pausedDuration = call.remainingDuration(at)
				call.pausedForHuman = true
			}
			call.effectiveDeadline = time.Time{}
			c.armCallDeadlineLocked(call)
		}
	}
	c.releaseSlotLocked(call)
	c.grantSlotsLocked()
	c.mu.Unlock()
	t.mu.Unlock()

	granted := c.waitSlot(call, wait.ready)
	t.mu.Lock()
	if t.problem != nil {
		return "", t.problem
	}
	if !granted {
		return "", interactionCancellation(call)
	}
	c.mu.Lock()
	allowed = c.interactionAllowedLocked(call, time.Now())
	grantedAt := call.grantedAt
	c.mu.Unlock()
	if !allowed {
		return "", interactionCancellation(call)
	}
	if err := c.commitRunning(call, taskState, taskStateRecord{
		RunID: ref.RunID, TaskID: ref.TaskID, Seq: ref.Seq, State: running,
	}); err != nil {
		return "", err
	}
	var resumeErr error
	if call.clock != nil {
		resumeErr = call.clock(ref, grantedAt, false)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if resumeErr != nil {
		c.cancelInteractionLocked(call, resumeErr, time.Now())
	}
	if !c.interactionAllowedLocked(call, time.Now()) {
		return "", interactionCancellation(call)
	}
	if call.clock != nil {
		// The driver now owns the same effective deadline again.
		call.effectiveDeadline = time.Time{}
	}
	// Choosing the return value while holding the scheduler lock makes
	// delivery and cancellation of this invocation mutually exclusive.
	c.clearInteractionLocked(call)
	return wait.answer, nil
}

func (c *Core) clearInteractionLocked(call *scheduledCall) {
	call.wait = nil
	if !call.sealed && !call.retired && call.reason == "" {
		c.armCallDeadlineLocked(call)
	}
}

func (c *Core) interactionAllowedLocked(call *scheduledCall, at time.Time) bool {
	if !c.allowedAtLocked(call, at) {
		return false
	}
	if cause := context.Cause(call.wait.ctx); cause != nil {
		c.cancelInteractionLocked(call, cause, at)
	} else {
		return true
	}
	c.grantSlotsLocked()
	return false
}

func (c *Core) cancelInteractionLocked(call *scheduledCall, cause error, at time.Time) {
	signal := driver.Cancellation{At: at, Cause: cause}
	var original driver.Cancellation
	if errors.As(cause, &original) {
		signal = original
	}
	c.cancelCallLocked(call, cancelFailure, signal)
}

func interactionCancellation(call *scheduledCall) error {
	if cause := context.Cause(call.ctx); cause != nil {
		return cause
	}
	return context.Canceled
}

func (c *Core) GetInteraction(p localipc.InteractionParams) (localipc.InteractionResult, error) {
	var out localipc.InteractionResult
	err := c.withPendingInteraction(p, func(_ *scheduledCall, wait *interactionWait) error {
		out.Interaction = wait.detail
		out.Interaction.Lineage = slices.Clone(wait.detail.Lineage)
		out.Interaction.Options = slices.Clone(wait.detail.Options)
		if wait.detail.Effects != nil {
			out.Interaction.Effects = new(*wait.detail.Effects)
		}
		if wait.detail.Multiple != nil {
			out.Interaction.Multiple = new(*wait.detail.Multiple)
		}
		return nil
	})
	return out, err
}

func (c *Core) AnswerApproval(p localipc.ApprovalParams) error {
	matching := localipc.InteractionParams{TreeID: p.TreeID, TaskID: p.TaskID, Kind: localipc.ApprovalKind, ID: p.ApprovalID}
	decision := driver.ApprovalDecision(p.Decision)
	return c.answerInteraction(matching, p.Decision, &decision)
}

func (c *Core) AnswerQuestion(p localipc.QuestionParams) error {
	matching := localipc.InteractionParams{TreeID: p.TreeID, TaskID: p.TaskID, Kind: localipc.QuestionKind, ID: p.QuestionID}
	return c.answerInteraction(matching, p.Answer, nil)
}

func (c *Core) answerInteraction(p localipc.InteractionParams, answer string, decision *driver.ApprovalDecision) error {
	return c.withPendingInteraction(p, func(call *scheduledCall, wait *interactionWait) error {
		switch {
		case decision != nil && !validDecision(*decision):
			return localipc.CommandError("invalid_decision")
		case decision == nil && (answer == "" || !validInteractionText(answer, interactionAnswerLimit)):
			return localipc.CommandError("invalid_answer")
		}
		row := interactionAnswerRecord{
			interactionRecord: interactionRecord{
				RunID: call.ref.RunID, TaskID: p.TaskID, Kind: p.Kind, ID: p.ID, Lineage: wait.detail.Lineage,
			},
			Decision: decision,
		}
		if err := c.commitWithConfirmation(call.ctx, call.cleanup, call.run.tree, interactionAnswered, row); err != nil {
			if callAppendCanceled(call.ctx, err) {
				return errInteractionNotPending
			}
			return err
		}
		wait.answer, wait.detail = answer, localipc.InteractionDetail{}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.interactionAllowedLocked(call, time.Now()) {
			c.ready = append(c.ready, slotGrant{call, wait.ready})
			c.grantSlotsLocked()
		}
		return nil
	})
}

func (c *Core) withPendingInteraction(p localipc.InteractionParams, run func(*scheduledCall, *interactionWait) error) error {
	if !idPattern.MatchString(p.TreeID) || !idPattern.MatchString(p.TaskID) {
		return errInteractionNotPending
	}
	if !c.beginActivity() {
		return errClosing
	}
	defer c.endActivity()
	t := c.tree(p.TreeID)
	defer c.releaseTree(t)
	if !t.mu.lockUntil(c.life) {
		return errClosing
	}
	defer t.mu.Unlock()
	if t.problem != nil {
		return t.problem
	}
	s, err := c.loadTree(t)
	if errors.Is(err, errNotFound) || errors.Is(err, errUnsupportedTree) {
		return errInteractionNotPending
	}
	if err != nil {
		return err
	}
	invocation := s.calls[p.TaskID]
	pending := localipc.Pending{Kind: p.Kind, ID: p.ID, TaskID: p.TaskID}
	if invocation.state != waiting || invocation.interaction != pending || s.cancelledScope(p.TaskID) {
		return errInteractionNotPending
	}
	r := t.lease.Load()
	if r == nil || r.id != s.active || s.instance != c.instance {
		return errRunUnresolved
	}
	c.mu.Lock()
	call := r.calls[p.TaskID]
	allowed := call != nil && call.ref.Seq == invocation.seq && call.wait != nil &&
		c.interactionAllowedLocked(call, time.Now())
	c.mu.Unlock()
	if !allowed {
		return errInteractionNotPending
	}
	lineage, _, err := s.interactionPath(call.ref)
	if err != nil || call.wait.detail.InteractionParams != p || call.wait.detail.RunID != r.id ||
		!slices.Equal(call.wait.detail.Lineage, lineage) {
		return errInteractionNotPending
	}
	return run(call, call.wait)
}
