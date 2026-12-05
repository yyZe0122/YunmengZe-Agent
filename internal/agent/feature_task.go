package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"slices"
	"strings"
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

type taskRequest struct {
	Prompt      string  `json:"prompt"`
	Kind        *string `json:"kind"`
	Model       *string `json:"model"`
	ID          string  `json:"task_id"`
	Independent bool    `json:"independent"`
}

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
	schema := `{"prompt":{"type":"string"},"kind":{"type":"string","enum":` + string(roleEnum) + `},"model":{"type":"string","description":"Full provider/model reference for a new child"},"task_id":{"type":"string"},"independent":{"type":"boolean"}}`
	r.Register(tools.Tool{Name: "task", ReadOnly: true, RootOnly: true, Effects: driver.Task, Description: "Use a leaf child for substantial separable work. Explore is always read-only. Set independent=true only when there are no dependencies or overlapping write paths with siblings. At most two independent tasks run together. The parent integrates and verifies results. Supply the returned task_id to continue an existing child. Children inherit plan restrictions.", Schema: tools.Schema(schema, "prompt"), Handler: func(ctx context.Context, env tools.Env, raw json.RawMessage) (any, error) {
		var a taskRequest
		if err := tools.Decode(raw, &a); err != nil {
			return nil, err
		}
		if strings.TrimSpace(a.Prompt) == "" {
			return nil, errors.New("prompt is required")
		}
		selection, err := e.selectTask(ctx, s, env, options.Tasks, a)
		if err != nil {
			return nil, err
		}
		rules, err := providerconfig.ResolveRules(e.ConfigDir, s.Workspace, selection)
		if err != nil {
			return nil, err
		}
		var node driver.AdmittedNode
		if options.Tasks.Admit != nil {
			node, err = options.Tasks.Admit(ctx, driver.NodeSpec{TaskID: a.ID, Selection: selection})
			if err != nil {
				return nil, err
			}
			selection = node.Selection
			var cancel context.CancelFunc
			ctx, cancel = budget.taskContext(ctx, node.ParentRef, node.Budget)
			defer cancel()
		}
		if a.ID == "" {
			item := session.Session{ParentID: s.ID, Kind: selection.Role, Workspace: s.Workspace, Mode: session.Mode(selection.Mode), Model: selection.Model}
			var child session.Session
			if options.Tasks.Admit != nil {
				child, err = e.store.CreateChild(ctx, node.TaskID, item)
			} else {
				child, err = e.store.Create(ctx, item)
			}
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
				if options.Tasks.Start != nil {
					return options.Tasks.Start(node, rules.Summary())
				}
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
		status := "completed"
		if runErr != nil {
			status = runErr.Error()
		}
		result := map[string]string{"result": text}
		if runErr != nil {
			result["error"] = status
		}
		digestInput, _ := json.Marshal(result)
		result["task_id"] = id
		result["result"] = tools.BoundText(text, 10000)
		if runErr != nil {
			result["error"] = tools.BoundText(status, 1000)
		}
		encoded, _ := json.Marshal(result)
		return tools.Result{Text: string(encoded), Failed: runErr != nil, Digest: sha256.Sum256(digestInput)}, nil
	}})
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
	} else {
		child, err := e.store.Get(ctx, req.ID)
		if hooks.Admit != nil && errors.Is(err, fs.ErrNotExist) {
			return driver.Selection{}, driver.TaskParentMismatch
		}
		if err != nil {
			return driver.Selection{}, err
		}
		if child.ParentID != parent.ID {
			if hooks.Admit != nil {
				return driver.Selection{}, driver.TaskParentMismatch
			}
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
		if hooks.Lookup != nil {
			if saved, ok := hooks.Lookup(child.ID); ok {
				selection.Role, ref, limit = saved.Role, saved.Model, saved.Permission
			}
		}
		a.NodeLimit = &limit
		if req.Kind != nil && *req.Kind != selection.Role {
			return driver.Selection{}, driver.BindingMismatch
		}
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
