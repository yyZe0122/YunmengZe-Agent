package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"sync"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/tools"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

func NativeCapabilities() driver.Capabilities {
	return driver.Capabilities{
		Modes: []driver.Mode{driver.Agent, driver.Plan}, Effects: driver.AllEffects,
		StrictPlan: true, NativeResume: true,
	}
}

type taskRequest = driver.TaskArguments

type hostedTaskPlan struct {
	parent context.Context
	work   driver.TaskWork
}

type hostedTaskKey struct{}

func (e *Engine) registerTask(r *tools.Registry, s session.Session, options RunOptions, budget *runBudget) {
	if !e.Config.TaskEnabled() {
		return
	}
	roles := []string{driver.RoleGeneral, driver.RoleExplore}
	if e.Config.WebEnabled() {
		roles = append(roles, driver.RoleWeb)
	}
	roles = append(roles, e.taskRoles...)
	roleEnum, _ := json.Marshal(roles)
	schema := `{"prompt":{"type":"string"},"kind":{"type":"string","enum":` + string(roleEnum) + `},"model":{"type":"string","description":"Full provider/model reference for a new child"},"task_id":{"type":"string"},"independent":{"type":"boolean"},"worktree":{"type":"boolean","description":"Request a retained worktree for a new child in persistent Core. Omit when continuing a child to reuse its binding."}}`
	hosted := options.Tasks.Dispatch != nil
	description := "Use a leaf child for substantial separable work. Explore is always read-only. Set independent=true only when there are no dependencies or overlapping write paths with siblings. At most two independent tasks run together. The parent integrates and verifies results. Supply the returned task_id to continue an existing child. Children inherit plan restrictions."
	if hosted {
		description = "Delegate substantial separable work. Explore is always read-only. Set independent=true only when there are no dependencies or overlapping write paths with siblings. The parent integrates and verifies results. Supply the returned task_id to continue an existing child. Children inherit plan restrictions."
	}
	r.Register(tools.Tool{Name: "task", ReadOnly: true, RootOnly: !hosted, Effects: driver.Task, Description: description, Schema: tools.Schema(schema, "prompt"), Handler: func(ctx context.Context, env tools.Env, raw json.RawMessage) (any, error) {
		a, err := driver.ParseTaskArguments(raw)
		if err != nil {
			return nil, err
		}
		if a.Worktree != nil && *a.Worktree && (!hosted || e.ephemeral) {
			return nil, driver.WorktreeRequiresHost
		}
		if hosted {
			plan, ok := ctx.Value(hostedTaskKey{}).(*hostedTaskPlan)
			if !ok {
				return nil, errors.New("hosted task requires a batch")
			}
			spec := a.Spec()
			if a.ID != "" && options.Tasks.Lookup != nil {
				if saved, owned := options.Tasks.Lookup(a.ID); owned && saved.Driver == "" {
					spec.Selection, err = e.selectTask(ctx, s, env, options.Tasks, a)
					if err != nil {
						return nil, err
					}
				}
			}
			var rules *driver.RuleBundle
			if a.ID == "" && options.worktree == nil && (a.Worktree == nil || !*a.Worktree) {
				// Preserve Native's early rule validation for an ordinary child.
				// Core resolves the backend and validates the actual selection.
				if selected, err := e.selectTask(ctx, s, env, driver.TaskHooks{}, a); err == nil {
					resolved, err := providerconfig.ResolveRules(e.ConfigDir, s.Workspace, selected)
					if err != nil {
						return nil, err
					}
					rules = &resolved
				}
			}
			deadline, _ := ctx.Deadline()
			plan.work = driver.TaskWork{
				Spec: spec, Prompt: a.Prompt, Deadline: deadline,
				Run: func(ctx context.Context, node driver.AdmittedNode, turn driver.TurnOptions) (string, error) {
					return e.runHostedTask(ctx, plan.parent, s.Workspace, node, a, rules, options, turn, budget)
				},
			}
			return tools.Result{}, nil
		}
		selection, err := e.selectTask(ctx, s, env, options.Tasks, a)
		if err != nil {
			return nil, err
		}
		rules, err := providerconfig.ResolveRules(e.ConfigDir, s.Workspace, selection)
		if err != nil {
			return nil, err
		}
		if a.ID == "" {
			item := session.Session{ParentID: s.ID, Kind: selection.Role, Workspace: s.Workspace, Mode: session.Mode(selection.Mode), Model: selection.Model}
			child, err := e.store.Create(ctx, item)
			if err != nil {
				return nil, err
			}
			selection.BackendRef = child.ID
		}
		id := selection.BackendRef
		childOptions := RunOptions{
			Selection: &selection,
			Rules:     &rules,
			Emit:      func(event Event) { event.TaskID = id; options.emit(event) },
			taskStart: func() (driver.RuleReceipt, error) {
				event := Event{Type: "task_start", TaskID: id, Text: selection.Role}
				options.emit(event)
				return nil, nil
			},
			taskEnd: func(err error) {
				status := "completed"
				if err != nil {
					status = err.Error()
				}
				options.emit(Event{Type: "task_end", TaskID: id, Text: status})
			},
		}
		if options.Ask != nil {
			childOptions.Ask = func(ctx context.Context, q Question) (string, error) { q.TaskID = id; return options.Ask(ctx, q) }
		}
		var text string
		runErr := runExpiry(ctx)
		if runErr == nil {
			text, runErr = e.run(ctx, id, a.Prompt, childOptions, budget)
		}
		runErr = runContextError(ctx, runErr)
		return taskResult(driver.AdmittedNode{ParentRef: driver.ParentRef{TaskID: id}}, text, runErr), nil
	}})
}

func taskResult(node driver.AdmittedNode, text string, err error) tools.Result {
	result := map[string]string{"result": text}
	if err != nil {
		result["error"] = err.Error()
	}
	digestInput, _ := json.Marshal(result)
	result["task_id"] = node.TaskID
	if node.WorktreeKey != "" {
		result["worktree_key"] = node.WorktreeKey
		result["base_commit"] = node.BaseCommit
	}
	result["result"] = tools.BoundText(text, 10000)
	if err != nil {
		result["error"] = tools.BoundText(err.Error(), 1000)
	}
	encoded, _ := json.Marshal(result)
	return tools.Result{Text: string(encoded), Failed: err != nil, Digest: sha256.Sum256(digestInput)}
}

func (e *Engine) runHostedTask(ctx, parentCtx context.Context, workspace string, node driver.AdmittedNode, req taskRequest, rules *driver.RuleBundle, parentOptions RunOptions, turn driver.TurnOptions, budget *runBudget) (text string, err error) {
	ctx, cancel := budget.taskContext(ctx, parentCtx, node.ParentRef, node.Budget)
	defer cancel()
	ctx, finish, err := e.beginRun(ctx)
	if err != nil {
		return "", err
	}
	defer finish()
	defer observeTaskCancellation(ctx, turn.Tasks)()
	defer func() { err = runContextError(ctx, err) }()
	budget.bindTaskHooks(turn.Tasks, false)
	if node.Workspace == "" {
		node.Workspace = workspace
	}
	return e.runTaskSession(ctx, node, req.Prompt, req.ID == "", rules, parentOptions.Ask, turn, budget)
}

// RunHostedTask starts a Native budget segment under a non-Native parent.
// The private session is bound to the host's admitted parent and node IDs.
func (e *Engine) RunHostedTask(ctx context.Context, node driver.AdmittedNode, prompt string, create bool, turn driver.TurnOptions) (_ string, err error) {
	ctx, finish, err := e.beginRun(ctx)
	if err != nil {
		return "", err
	}
	defer finish()
	ctx, budget := newRunBudget(ctx, providerconfig.ChatConfig{MaxIterations: node.Budget.Steps, MaxDuration: node.Budget.Duration})
	defer func() { err = budget.finish(ctx, err) }()
	defer observeTaskCancellation(ctx, turn.Tasks)()
	budget.bindTaskHooks(turn.Tasks, true)
	return e.runTaskSession(ctx, node, prompt, create, nil, nil, turn, budget)
}

func (e *Engine) runTaskSession(ctx context.Context, node driver.AdmittedNode, prompt string, create bool, rules *driver.RuleBundle, fallbackAsk func(context.Context, Question) (string, error), turn driver.TurnOptions, budget *runBudget) (_ string, err error) {
	if err := runExpiry(ctx); err != nil {
		return "", err
	}
	selected := node.Selection
	workspace := node.Workspace
	var root *os.Root
	if node.WorktreeKey != "" {
		root, err = os.OpenRoot(workspace)
		if err != nil {
			return "", err
		}
		defer root.Close()
	}
	if rules == nil {
		resolved, err := providerconfig.ResolveRules(e.ConfigDir, workspace, selected)
		if err != nil {
			return "", err
		}
		rules = &resolved
	}
	if node.CreateMissingSession {
		if _, err := e.store.Get(ctx, node.TaskID); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			create = true
		}
	}
	if create {
		if _, err := e.store.CreateChild(ctx, node.TaskID, session.Session{
			ParentID: node.ParentTaskID, Kind: selected.Role, Workspace: workspace, Mode: session.Mode(selected.Mode), Model: selected.Model,
		}); err != nil && !(node.CreateMissingSession && errors.Is(err, os.ErrExist)) {
			return "", err
		}
	}
	options := RunOptions{
		Selection: &selected, Rules: rules, Emit: turn.Emit, Tasks: turn.Tasks, taskParentID: node.ParentTaskID,
		taskWorkspace: workspace, worktree: root,
		taskStart: func() (driver.RuleReceipt, error) { return turn.TaskStarted(rules.Summary()) },
	}
	if turn.Ask != nil {
		options.Ask = func(ctx context.Context, q Question) (string, error) {
			return turn.Ask(ctx, driver.Question{Question: q.Question, Options: q.Options, Multiple: q.Multiple})
		}
	} else if fallbackAsk != nil {
		options.Ask = func(ctx context.Context, q Question) (string, error) {
			if q.TaskID == "" {
				q.TaskID = node.TaskID
			}
			return fallbackAsk(ctx, q)
		}
	}
	return e.run(ctx, node.TaskID, prompt, options, budget)
}

func (e *Engine) selectTask(ctx context.Context, parent session.Session, env tools.Env, hooks driver.TaskHooks, req taskRequest) (driver.Selection, error) {
	if req.Kind != nil && !driver.SelectionValue(*req.Kind) {
		return driver.Selection{}, driver.InvalidSelection
	}
	if req.Model != nil {
		if _, _, ok := driver.SplitModelRef(*req.Model); !ok {
			return driver.Selection{}, driver.InvalidSelection
		}
	}
	selection := driver.Selection{Driver: driver.NativeID, Role: driver.RoleGeneral, RequestedMode: driver.Mode(parent.Mode)}
	features := providerconfig.EffectPermissions(e.Config, e.mcp)
	a := driver.Admission{Ancestor: features, Requested: features &^ driver.Task, Resume: req.ID != ""}
	if env.Permission != nil {
		a.Ancestor &= *env.Permission
	}
	if env.ReadOnly || parent.Mode == session.Plan {
		a.Ancestor &^= driver.MutatingEffects
	}
	ref := e.role(providerconfig.RoleSubagent, parent.Model)
	var saved driver.Selection
	if req.ID == "" {
		if req.Kind != nil {
			selection.Role = *req.Kind
		}
		if selection.Role == driver.RoleWeb {
			ref = e.role(providerconfig.RoleWeb, ref)
		}
		if req.Model != nil {
			ref = *req.Model
		}
	} else if hooks.Dispatch != nil {
		if hooks.Lookup == nil {
			return driver.Selection{}, driver.TaskParentMismatch
		}
		var ok bool
		saved, ok = hooks.Lookup(req.ID)
		if !ok {
			return driver.Selection{}, driver.TaskParentMismatch
		}
	}
	if saved.Driver != "" {
		selection.Role, selection.BackendRef, ref = saved.Role, req.ID, saved.Model
		a.NodeLimit = &saved.Permission
	} else if req.ID != "" {
		child, err := e.store.Get(ctx, req.ID)
		if err != nil {
			return driver.Selection{}, err
		}
		if hooks.Dispatch != nil && (child.ParentID != parent.ID || child.Workspace != parent.Workspace) {
			return driver.Selection{}, driver.TaskParentMismatch
		}
		if child.ParentID != parent.ID {
			return driver.Selection{}, errors.New("task_id does not belong to this parent session")
		}
		if !driver.Mode(child.Mode).Valid() || !driver.ValidRole(child.Kind) {
			return driver.Selection{}, driver.InvalidSelection
		}
		selection.Role, selection.BackendRef, ref = child.Kind, child.ID, child.Model
		limit := driver.MutatingEffects
		if child.Mode == session.Plan || child.Kind == driver.RoleExplore {
			limit = 0
		}
		a.NodeLimit = &limit
	}
	if req.ID != "" && req.Kind != nil && *req.Kind != selection.Role {
		return driver.Selection{}, driver.BindingMismatch
	}
	if !driver.SelectionValue(selection.Role) {
		return driver.Selection{}, driver.InvalidSelection
	}
	if !driver.BuiltinRole(selection.Role) && !slices.Contains(e.taskRoles, selection.Role) {
		return driver.Selection{}, driver.UnknownRole
	}
	if selection.Role == driver.RoleWeb && !e.Config.WebEnabled() {
		return driver.Selection{}, errors.New("web tasks are disabled")
	}
	selected, err := selection.Admit(NativeCapabilities(), a)
	if err != nil {
		return driver.Selection{}, err
	}
	b, err := e.resolve(ref)
	if err != nil {
		return driver.Selection{}, err
	}
	if req.ID != "" && req.Model != nil && *req.Model != b.config.SelectionRef {
		return driver.Selection{}, driver.BindingMismatch
	}
	selected.Provider, selected.Model = b.config.ProviderID, b.config.SelectionRef
	return selected, nil
}

func independentTask(call providerapi.ToolCall) bool {
	if call.Name != "task" {
		return false
	}
	var args struct {
		Independent bool `json:"independent"`
	}
	return json.Unmarshal([]byte(call.Arguments), &args) == nil && args.Independent
}

// Save completed calls in order while running. On cancellation, save ready
// results across gaps and wait for every dispatched task before returning.
func dispatchIndependentTasks(ctx context.Context, calls []providerapi.ToolCall, start int, run func(int), save func(int) bool) int {
	end := start
	for end < len(calls) && independentTask(calls[end]) {
		end++
	}
	if end == start {
		return start
	}

	var group sync.WaitGroup
	var done [2]<-chan int
	ready := make([]bool, end-start)
	nextStart, nextSave := start, start
	cancelSignal := ctx.Done()
	canStart := true
	for {
		for slot := range done {
			if !canStart || nextStart == end || runExpired(ctx) {
				break
			}
			if done[slot] != nil {
				continue
			}
			index := nextStart
			nextStart++
			completed := make(chan int, 1)
			done[slot] = completed
			group.Go(func() {
				run(index)
				completed <- index
			})
		}
		if done[0] == nil && done[1] == nil {
			break
		}

		select {
		case index := <-done[0]:
			done[0] = nil
			ready[index-start] = true
		case index := <-done[1]:
			done[1] = nil
			ready[index-start] = true
		case <-cancelSignal:
			cancelSignal = nil
		}
		for index := nextSave; index < nextStart; index++ {
			if !ready[index-start] {
				if !runExpired(ctx) {
					break
				}
				continue
			}
			ready[index-start] = false
			if index == nextSave {
				nextSave++
			}
			if !save(index) {
				canStart = false
			}
		}
	}
	group.Wait()
	return end
}
