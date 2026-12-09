package core

import (
	"errors"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/acp"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/driver/codex"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
)

func (c *Core) runOfficialChild(call *scheduledCall, node *AdmittedNode, prompt string, opts driver.TurnOptions, finish *finishRecord) (_ string, err error) {
	selected := node.Selection
	if selected.Driver == acp.ID {
		return "", driver.PermissionUnsupported
	}
	snapshot, err := c.loadSnapshot()
	if err != nil {
		return "", err
	}
	instance, err := snapshot.OfficialInstance(selected.Driver, selected.Provider)
	if err != nil {
		return "", err
	}
	rules, err := c.resolveTurnRules(node.Workspace, selected)
	if err != nil {
		return "", err
	}
	_, model, _ := driver.SplitModelRef(selected.Model)
	spec := driver.TurnSpec{Workspace: node.Workspace, Selection: selected, ModelID: model, Rules: rules,
		TaskRegistered: selected.Permission&driver.Task != 0}
	backend := c.officialDriver(instance)
	var handle driver.Handle
	t := call.run.tree
	if !c.canExecute(call) {
		return "", interactionCancellation(call)
	}
	if selected.BackendRef == "" {
		handle, err = backend.Open(call.ctx, spec)
	} else {
		t.mu.Lock()
		binding := t.state.nodes[node.TaskID]
		spec.PriorUsage = binding.usage
		spec.TaskRegistered = binding.selection.Permission&driver.Task != 0
		t.mu.Unlock()
		handle, err = backend.Resume(call.ctx, selected.BackendRef, spec)
	}
	if err != nil {
		var reclaim *proctree.CleanupError
		if errors.As(err, &reclaim) {
			c.recordShutdownError(reclaim)
		}
		return "", err
	}
	defer func() {
		cleanup, stop := proctree.TeardownContext(call.ctx, time.Now().Add(closeGrace))
		defer stop()
		closeErr := handle.Close(cleanup)
		switch h := handle.(type) {
		case *codex.Handle:
			finish.ReclaimScope = h.ReclaimScope()
		case *claude.Handle:
			finish.ReclaimScope = h.ReclaimScope()
			finish.Usage = h.InterruptedUsage()
		}
		var reclaim *proctree.CleanupError
		if errors.As(closeErr, &reclaim) {
			finish.ReclaimError = boundedTurnError(reclaim)
		}
		c.recordShutdownError(closeErr)
		err = errors.Join(err, closeErr)
	}()
	boundRef := selected.BackendRef
	selected.BackendRef = handle.Ref()
	if !validBackendReference(selected) || boundRef != "" && selected.BackendRef != boundRef {
		return "", driver.BindingMismatch
	}
	t.mu.Lock()
	if t.state.backendRefUsed(node.TaskID, selected) {
		t.mu.Unlock()
		return "", driver.BindingMismatch
	}
	opts.RulesApplied, err = c.commitChildStart(call, selected, rules.Summary())
	t.mu.Unlock()
	if err != nil {
		return "", err
	}
	node.Selection = selected
	if !c.canExecute(call) {
		return "", interactionCancellation(call)
	}
	return handle.RunTurn(call.ctx, prompt, opts)
}

func (c *Core) runNativeChild(call *scheduledCall, node AdmittedNode, work driver.TaskWork, opts driver.TurnOptions) (string, error) {
	r := call.run
	w := r.engine
	if w == nil {
		path, info, id, err := resolveWorkspace(r.workspace)
		if err != nil || id != r.workspaceID {
			return "", workspaceChanged(r.workspace)
		}
		w, err = c.workspace(path, info, id)
		if err != nil {
			return "", err
		}
	}
	if err := c.narrowNativeDuration(call, &node); err != nil {
		return "", err
	}
	return w.engine.RunHostedTask(call.ctx, node, work.Prompt, work.Spec.TaskID == "", opts)
}

func (c *Core) narrowNativeDuration(call *scheduledCall, node *AdmittedNode) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	at := time.Now()
	if !call.held || !c.allowedAtLocked(call, at) {
		return interactionCancellation(call)
	}
	node.Budget.Duration = call.remainingDuration(at)
	return nil
}
