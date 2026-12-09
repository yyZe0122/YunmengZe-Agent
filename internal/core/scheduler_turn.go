package core

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/acp"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/driver/codex"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

func (c *Core) startScheduled(r *turn, seq int64, at time.Time, budget budgetRecord, handle driver.Handle, input, driverID string, handoff *driver.Handoff) {
	ready := make(chan struct{})
	c.mu.Lock()
	r.calls = make(map[string]*scheduledCall)
	root := c.newCallLocked(r, driver.ParentRef{TreeID: r.tree.id, RunID: r.id, TaskID: r.tree.id, Seq: seq}, nil, at, budget)
	r.root, root.launched = root, true
	c.turns[r] = struct{}{}
	if c.closing {
		c.cancelCallLocked(root, cancelClosing, driver.Cancellation{At: c.deadline.Add(-closeGrace), Cause: context.Canceled})
	} else {
		c.ready = append(c.ready, slotGrant{root, ready})
		c.grantSlotsLocked()
	}
	c.mu.Unlock()
	go c.runScheduledRoot(root, ready, handle, input, driverID, handoff)
}

func (c *Core) runScheduledRoot(root *scheduledCall, ready <-chan struct{}, handle driver.Handle, input, driverID string, handoff *driver.Handoff) {
	defer c.endActivity()
	r, t := root.run, root.run.tree
	var runErr error
	if c.waitSlot(root, ready) {
		runErr = c.markRunning(root)
		if runErr == nil && c.canExecute(root) {
			opts := c.turnOptions(root)
			if driverID == driver.NativeID || isOfficialDriver(driverID) || handoff != nil {
				opts.RulesApplied = c.ruleReceipt(root, root.ref.Seq)
			}
			if handoff != nil {
				opts.Handoff = handoff
				opts.HandoffApplied = c.handoffReceipt(root, handle.Ref())
			}
			_, runErr = handle.RunTurn(root.ctx, input, opts)
		}
	}
	state, runErr, interrupted := c.sealAndWaitForChildren(root, runErr)
	finish := finishRecord{RunID: r.id, BackendInterrupted: interrupted}
	closeErr := handle.Close(root.cleanup)
	if closeErr != nil {
		c.recordShutdownError(closeErr)
		if state == completed {
			state = failed
		}
	}
	switch h := handle.(type) {
	case *codex.Handle:
		finish.ReclaimScope = h.ReclaimScope()
	case *claude.Handle:
		finish.ReclaimScope = h.ReclaimScope()
		if interrupted {
			finish.Usage = h.InterruptedUsage()
		}
	case *acp.Handle:
		finish.ReclaimScope = h.ReclaimScope()
	}
	if finish.ReclaimScope != "" {
		var reclaimErr *proctree.CleanupError
		if errors.As(closeErr, &reclaimErr) {
			finish.ReclaimError = boundedTurnError(reclaimErr)
		}
		if runErr == nil {
			runErr = context.Cause(root.ctx)
			// Claude Close can also return a stream failure.
			if closeErr != nil && closeErr != reclaimErr {
				runErr = closeErr
			}
		}
		finish.Error = boundedTurnError(runErr)
	}
	if handoff != nil {
		finish.Error = handoffFinishError(runErr)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	c.writeCancellations(t, r)
	c.finishDormantChildren(root)
	if t.problem == nil {
		if state == completed && t.state.calls[root.ref.TaskID].state != running {
			state = failed
		}
		if state == completed && !t.state.handoffReady() {
			state = failed
			finish.Error = string(driver.HandoffUnconfirmed)
		}
		finish.State = state
		err := c.commitWithConfirmation(root.cleanup, root.cleanup, t, runFinished, finish)
		if err == errAppendDeadline {
			c.recordShutdownError(err)
		} else if err != nil {
			c.stopTree(t, err)
		}
	}
	if t.problem != nil && !t.problemRecorded && c.recordShutdownError(t.problem) {
		t.problemRecorded = true
	}
	c.mu.Lock()
	c.retireCallLocked(root)
	delete(c.turns, r)
	t.lease.Store(nil)
	c.grantSlotsLocked()
	c.mu.Unlock()
}

const maxTurnErrorBytes = 1024

const handoffTurnFailed = "handoff_turn_failed"

func handoffFinishError(err error) string {
	switch {
	case errors.Is(err, driver.HandoffUnconfirmed):
		return string(driver.HandoffUnconfirmed)
	case errors.Is(err, driver.HandoffContextOverflow):
		return string(driver.HandoffContextOverflow)
	case err == nil, errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return ""
	default:
		return handoffTurnFailed
	}
}

func validHandoffFinishError(state, detail string, applied bool) bool {
	switch detail {
	case "":
		return true
	case string(driver.HandoffContextOverflow), string(driver.HandoffUnconfirmed):
		return state != completed && !applied
	case handoffTurnFailed:
		return state != completed
	default:
		return false
	}
}

func boundedTurnError(err error) string {
	if err == nil {
		return ""
	}
	text := strings.ToValidUTF8(err.Error(), "\uFFFD")
	end := min(len(text), maxTurnErrorBytes)
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

func (c *Core) turnOptions(call *scheduledCall) driver.TurnOptions {
	r, t, ref := call.run, call.run.tree, call.ref
	opts := driver.TurnOptions{
		Emit: func(event driver.Event) { c.emit(call, event) },
		TaskStarted: func(summary driver.RuleSummary) (driver.RuleReceipt, error) {
			t.mu.Lock()
			defer t.mu.Unlock()
			return c.commitChildStart(call, t.state.calls[ref.TaskID].selection, summary)
		},
		Tasks: driver.TaskHooks{
			Parent: ref,
			BindMeter: func(meter driver.BudgetMeter) {
				t.mu.Lock()
				defer t.mu.Unlock()
				if c.canExecute(call) && call.meter == nil && meter != nil {
					call.meter = meter
					if call.clock == nil {
						if sample, ok := meter(call.ref); ok {
							c.mu.Lock()
							c.tightenMeterBudgetLocked(call, sample)
							c.mu.Unlock()
						}
					}
				}
			},
			Lookup: func(taskID string) (driver.Selection, bool) {
				t.mu.Lock()
				defer t.mu.Unlock()
				node := t.state.nodes[taskID]
				if node.parent != ref.TaskID || t.lease.Load() != r || t.problem != nil || !c.canExecute(call) ||
					t.state.calls[ref.TaskID].selection.Permission&driver.Task == 0 {
					return driver.Selection{}, false
				}
				return node.selection, true
			},
			Admit: func(ctx context.Context, req driver.NodeSpec) (AdmittedNode, error) {
				return c.admitChild(ctx, ref, req)
			},
			Dispatch: func(ctx context.Context, batch []driver.TaskWork) ([]driver.TaskResult, error) {
				return c.dispatchBatch(ctx, call, batch)
			},
			Cancel: func(signal driver.Cancellation) {
				c.mu.Lock()
				defer c.mu.Unlock()
				c.expireCallLocked(call, signal.At)
				if !call.retired {
					reason := cancelFailure
					if errors.Is(signal.Cause, codex.ErrInterrupted) || errors.Is(signal.Cause, claude.ErrInterrupted) ||
						errors.Is(signal.Cause, acp.ErrInterrupted) {
						reason = cancelBackendInterrupted
					}
					c.cancelCallLocked(call, reason, signal)
					c.grantSlotsLocked()
				}
			},
		},
	}
	if c.bindInteractions != nil {
		c.bindInteractions(call, &opts)
	}
	return opts
}

// The caller holds the tree lock. Binding and the transition to running are
// published together, before the driver can deliver rules or run inference.
func (c *Core) commitChildStart(call *scheduledCall, selected driver.Selection, summary driver.RuleSummary) (driver.RuleReceipt, error) {
	t, ref := call.run.tree, call.ref
	rules := rulesRecord(summary.Clone())
	record := outputRecord{
		RunID: ref.RunID, Event: driver.Event{Type: "task_start", TaskID: ref.TaskID, Text: selected.Role},
		Selection: selectionRecord(selected), Rules: &rules, AdmissionSeq: &ref.Seq,
	}
	if err := c.commitRunning(call, driverOutput, record); err != nil {
		return nil, err
	}
	return c.ruleReceipt(call, t.state.view.Seq), nil
}

func (c *Core) markRunning(call *scheduledCall) error {
	t := call.run.tree
	t.mu.Lock()
	defer t.mu.Unlock()
	return c.commitRunning(call, taskState, taskStateRecord{
		RunID: call.ref.RunID, TaskID: call.ref.TaskID, Seq: call.ref.Seq, State: running,
	})
}

func (c *Core) emit(call *scheduledCall, event driver.Event) {
	t, ref := call.run.tree, call.ref
	if event.Type == "task_start" || event.Type == "task_end" || event.TaskID != "" && event.TaskID != ref.TaskID {
		return
	}
	if !c.canExecute(call) {
		return
	}
	record := outputRecord{RunID: ref.RunID, Event: event}
	if call.parent != nil {
		record.Event.TaskID = ref.TaskID
		record.AdmissionSeq = &ref.Seq
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state.calls[ref.TaskID].selection.Driver == driver.NativeID && privateQuestionEvent(event) {
		record.Event.Text = ""
	}
	if t.state.checkTaskOutput(record) == nil {
		_ = c.commitRunning(call, driverOutput, record)
	}
}

func (c *Core) ruleReceipt(call *scheduledCall, startSeq int64) driver.RuleReceipt {
	return func(sha256 string) error {
		if !c.canExecute(call) {
			return context.Canceled
		}
		t, ref := call.run.tree, call.ref
		t.mu.Lock()
		defer t.mu.Unlock()
		row := rulesReceiptRecord{RunID: ref.RunID, TaskID: ref.TaskID, StartSeq: startSeq, SHA256: sha256}
		if err := t.state.checkRulesReceipt(row); err != nil {
			return commandError(errStorage, err)
		}
		return c.commitRunning(call, rulesApplied, row)
	}
}

func (c *Core) handoffReceipt(call *scheduledCall, backendRef string) driver.HandoffReceipt {
	return func(sha256 string) error {
		t, ref := call.run.tree, call.ref
		t.mu.Lock()
		defer t.mu.Unlock()
		return c.commitRunning(call, handoffApplied, handoffReceiptRecord{
			RunID: ref.RunID, TaskID: ref.TaskID, StartSeq: ref.Seq, BackendRef: backendRef, SHA256: sha256,
		})
	}
}

// The caller holds the tree lock. A cancelled append may finish before the
// cancellation marker, but a new append cannot start after the call is sealed.
func (c *Core) commitRunning(call *scheduledCall, typ string, record any) error {
	t := call.run.tree
	if t.lease.Load() != call.run || !c.canExecute(call) {
		return context.Canceled
	}
	if t.problem != nil {
		return t.problem
	}
	err := c.commitWithConfirmation(call.ctx, call.cleanup, t, typ, record)
	if err == nil || callAppendCanceled(call.ctx, err) {
		return err
	}
	if !errors.Is(err, errStorage) {
		err = commandError(errStorage, err)
	}
	c.mu.Lock()
	if call.reason == "" {
		c.cancelCallLocked(call, cancelFailure, driver.Cancellation{At: time.Now(), Cause: err})
		c.grantSlotsLocked()
	}
	c.mu.Unlock()
	return err
}

type childDispatch struct {
	index int
	call  *scheduledCall
	node  AdmittedNode
	ready chan struct{}
}

type childCompletion struct {
	index  int
	result driver.TaskResult
}

func (c *Core) dispatchBatch(ctx context.Context, parent *scheduledCall, batch []driver.TaskWork) ([]driver.TaskResult, error) {
	t, r := parent.run.tree, parent.run
	results := make([]driver.TaskResult, len(batch))
	settled := make(chan childCompletion, len(batch))
	t.mu.Lock()
	var children []childDispatch
	var seqs []int64
	for i, work := range batch {
		if ctx.Err() != nil || !c.canExecute(parent) {
			settled <- childCompletion{index: i}
			continue
		}
		if work.Run == nil && work.Prompt == "" {
			settled <- childCompletion{i, driver.TaskResult{Err: driver.InvalidSelection}}
			continue
		}
		node, err := c.admitLocked(t, r, parent.ref, work.Spec, ctx, work.Deadline)
		if err != nil {
			settled <- childCompletion{i, driver.TaskResult{Err: err}}
			continue
		}
		c.mu.Lock()
		call := r.calls[node.TaskID]
		c.mu.Unlock()
		call.settle = func(out driver.TaskResult) {
			if out.Node.TaskID == "" {
				out.Node = node
			}
			settled <- childCompletion{i, out}
		}
		children = append(children, childDispatch{i, call, node, make(chan struct{})})
		seqs = append(seqs, node.Seq)
	}
	var resume chan struct{}
	var handoffErr error
	if len(children) != 0 {
		handoffErr = c.commitRunning(parent, taskState, taskStateRecord{
			RunID: r.id, TaskID: parent.ref.TaskID, Seq: parent.ref.Seq, State: waiting, Children: seqs,
		})
		c.mu.Lock()
		if !parent.sealed {
			if handoffErr == nil {
				resume = make(chan struct{})
				parent.resume = resume
				c.releaseSlotLocked(parent)
			}
			for _, child := range children {
				child.call.launched = true
				if handoffErr == nil && c.allowedLocked(child.call) {
					c.ready = append(c.ready, slotGrant{child.call, child.ready})
				}
			}
			c.grantSlotsLocked()
		} else {
			// The sealed parent finishes these admissions without starting them.
			children = nil
		}
		c.mu.Unlock()
		for _, child := range children {
			go c.runScheduledChild(child, batch[child.index], handoffErr)
		}
	}
	t.mu.Unlock()

	for range batch {
		item := <-settled
		results[item.index] = item.result
		if onSettled := batch[item.index].Settled; onSettled != nil {
			onSettled(item.result)
		}
	}
	if resume != nil && c.waitSlot(parent, resume) {
		handoffErr = c.markRunning(parent)
	}
	if handoffErr == nil {
		handoffErr = context.Cause(ctx)
	}
	if handoffErr == nil && !c.canExecute(parent) {
		handoffErr = interactionCancellation(parent)
	}
	return results, handoffErr
}

func (c *Core) runScheduledChild(child childDispatch, work driver.TaskWork, batchErr error) {
	call := child.call
	out := driver.TaskResult{Node: child.node, Err: batchErr}
	var finish finishRecord
	if out.Err == nil && c.waitSlot(call, child.ready) {
		out.Err = c.bindTaskWorkspace(call, &out.Node)
		driverID := out.Node.Selection.Driver
		if out.Err == nil && driverID != driver.NativeID && !isOfficialDriver(driverID) {
			out.Err = c.markRunning(call)
		}
		if out.Err == nil && c.canExecute(call) {
			out.Executed = true
			opts := c.turnOptions(call)
			switch {
			case isOfficialDriver(driverID):
				out.Text, out.Err = c.runOfficialChild(call, &out.Node, work.Prompt, opts, &finish)
			case driverID == driver.NativeID && work.Run != nil:
				node := out.Node
				if out.Err = c.narrowNativeDuration(call, &node); out.Err == nil {
					out.Text, out.Err = work.Run(call.ctx, node, opts)
				}
			case work.Run != nil:
				out.Text, out.Err = work.Run(call.ctx, out.Node, opts)
			default:
				out.Text, out.Err = c.runNativeChild(call, out.Node, work, opts)
			}
		}
	}
	t := call.run.tree
	state, err, interrupted := c.sealAndWaitForChildren(call, out.Err)
	out.Err, finish.BackendInterrupted = err, interrupted
	t.mu.Lock()
	defer t.mu.Unlock()
	c.writeCancellations(t, call.run)
	c.finishDormantChildren(call)
	c.finishChild(call, state, out, finish)
}

func (c *Core) sealAndWaitForChildren(call *scheduledCall, err error) (string, error, bool) {
	c.mu.Lock()
	c.expireCallLocked(call, time.Now())
	var pending []<-chan struct{}
	for _, child := range call.run.calls {
		if child.parent == call && child.launched && !child.retired {
			pending = append(pending, child.done)
		}
	}
	if len(pending) != 0 && call.reason == "" {
		if err == nil {
			err = errors.New("parent returned before dispatched children finished")
		}
		var signal driver.Cancellation
		if !errors.As(err, &signal) {
			err = driver.Cancellation{At: time.Now(), Cause: err}
		}
	}
	state := c.sealCallLocked(call, err)
	interrupted := call.reason == cancelBackendInterrupted
	c.grantSlotsLocked()
	c.mu.Unlock()
	// Status and Close enforce the cutoff. Keep the lease until every child
	// releases it, even when a driver or an append is still returning past it.
	for _, done := range pending {
		<-done
	}
	return state, err, interrupted
}

func (c *Core) finishDormantChildren(parent *scheduledCall) {
	for _, call := range c.dormantChildren(parent.run, parent) {
		err := errors.New("parent finished before dispatching the admitted task")
		c.mu.Lock()
		state := c.sealCallLocked(call, err)
		c.mu.Unlock()
		c.writeCancellations(parent.run.tree, parent.run)
		c.finishChild(call, state, driver.TaskResult{Err: err}, finishRecord{})
	}
}

func (c *Core) finishCancelledAdmissions(t *turnTree, r *turn) {
	if t.lease.Load() != r {
		return
	}
	for _, call := range c.dormantChildren(r, nil) {
		c.mu.Lock()
		state := c.sealCallLocked(call, nil)
		c.mu.Unlock()
		c.finishChild(call, state, driver.TaskResult{}, finishRecord{})
	}
}

func (c *Core) dormantChildren(r *turn, parent *scheduledCall) []*scheduledCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	var dormant []*scheduledCall
	for _, call := range r.calls {
		if !call.launched && !call.retired && (call.parent == parent && parent != nil || parent == nil && call.reason != "") {
			dormant = append(dormant, call)
		}
	}
	return dormant
}

// Only subtree cancellation can hand off a known uncommitted row to a parent.
// Respect any earlier cutoff on the branch while walking the parent chain.
func (c *Core) commitCleanup(call *scheduledCall, typ string, row any) (expired bool, err error) {
	for owner := call; owner != nil; owner = owner.parent {
		err = c.commitWithConfirmation(owner.cleanup, owner.cleanup, call.run.tree, typ, row)
		if err != errAppendDeadline {
			return expired, err
		}
		expired = true
		parent := owner.parent
		c.mu.Lock()
		retry := owner.reason == cancelSubtree && parent != nil &&
			(parent.cleanup.deadline.IsZero() || !parent.cleanup.deadline.After(owner.cleanup.deadline))
		c.mu.Unlock()
		if !retry {
			break
		}
	}
	return expired, err
}

// finishChild runs with the tree lock held after the executor has returned.
func (c *Core) finishChild(call *scheduledCall, state string, out driver.TaskResult, finish finishRecord) {
	t, ref := call.run.tree, call.ref
	if cause := context.Cause(call.ctx); cause != nil && !errors.Is(out.Err, cause) {
		out.Err = errors.Join(out.Err, cause)
	}
	if t.problem == nil {
		var typ string
		var record any
		projected := t.state.calls[ref.TaskID]
		if projected.started {
			if state == completed && projected.state != running {
				state = failed
				out.Err = errors.New("parent finished before reacquiring its slot")
			}
			event := driver.Event{Type: "task_end", TaskID: ref.TaskID, State: driver.TaskTerminal(state), Text: state}
			if finish.BackendInterrupted {
				event.Usage = finish.Usage
			}
			if out.Err != nil {
				event.Text = boundedTurnError(out.Err)
			}
			typ, record = driverOutput, outputRecord{
				RunID: ref.RunID, Event: event, AdmissionSeq: &ref.Seq,
				ReclaimScope: finish.ReclaimScope, ReclaimError: finish.ReclaimError, BackendInterrupted: finish.BackendInterrupted,
			}
		} else {
			if state == completed {
				state = failed
				out.Err = errors.New("child returned without recording its actual start")
			}
			typ, record = taskState, taskStateRecord{
				RunID: ref.RunID, TaskID: ref.TaskID, Seq: ref.Seq, State: state,
			}
		}
		expired, err := c.commitCleanup(call, typ, record)
		if expired && !errors.Is(out.Err, context.DeadlineExceeded) {
			out.Err = errors.Join(out.Err, context.DeadlineExceeded)
		}
		if err != nil {
			stop := err != errAppendDeadline || finish.BackendInterrupted
			if !stop {
				c.mu.Lock()
				stop = c.allowedLocked(call.run.root)
				c.mu.Unlock()
			}
			if stop {
				c.stopTree(t, err)
			}
		}
	}
	if t.problem != nil {
		out.Err = errors.Join(out.Err, t.problem)
	}
	parent := call.parent
	c.mu.Lock()
	c.retireCallLocked(call)
	if t.problem == nil && parent.resume != nil && t.state.calls[parent.ref.TaskID].state == queued && c.allowedLocked(parent) {
		c.ready = append(c.ready, slotGrant{parent, parent.resume})
		parent.resume = nil
	}
	c.grantSlotsLocked()
	c.mu.Unlock()
	if call.settle != nil {
		call.settle(out)
	}
}
