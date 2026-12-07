package core

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

func writeTaskTreeConfig(t *testing.T, config, url, chat string) {
	t.Helper()
	if chat != "" {
		chat = `,"chat":` + chat
	}
	writeSelectionConfig(t, config, fmt.Sprintf(`{"model":"test/model","provider":{"test":{"protocol":"openai-chat",
		"options":{"baseURL":%q},"models":{"model":{}}}},"mcp":{"enabled":false}%s}`, url, chat))
}

func taskTreeChat(depth, nodes, steps int) string {
	return fmt.Sprintf(`{"task":{"max_depth":%d,"max_tree_nodes":%d},"max_iterations":%d,
		"max_duration":"2m","skills":{"enabled":false},"compaction":{"enabled":false},"web":{"enabled":false}}`, depth, nodes, steps)
}

func startTaskTreeCore(t *testing.T, config string, log treeLog, store *session.Store) (*Core, *testListener, <-chan driverCall) {
	t.Helper()
	l := newTestListener()
	calls := make(chan driverCall, 3)
	host := &countingDriver{caps: driver.Capabilities{
		Modes: []driver.Mode{driver.Agent, driver.Plan}, Effects: driver.AllEffects, StrictPlan: true, HostTasks: true, NativeResume: true,
	}}
	weak := &countingDriver{caps: driver.Capabilities{Modes: []driver.Mode{driver.Agent, driver.Plan}, Effects: driver.AllEffects}}
	c, err := start(t.Context(), config, startOptions{
		listen: l.listen, log: log, idleFor: 48 * time.Hour,
		drivers: []driverRegistration{{"host", host}, {"weak", weak}},
		factory: func(_ context.Context, _, dir string, _ agent.OpenOptions) (workspaceEngine, error) {
			return &testEngine{dir: dir, store: store, run: controlledRunner(calls), close: func(time.Time) error { return nil }}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, l, calls
}

func startTaskTreeRun(t *testing.T, c *Core, calls <-chan driverCall, p localipc.StartTurnParams) (localipc.StartTurnResult, driverCall, func()) {
	t.Helper()
	p.Input = "root"
	start, err := c.StartTurn(p)
	if err != nil {
		t.Fatal(err)
	}
	call := <-calls
	finish := sync.OnceFunc(func() { call.finish <- nil })
	t.Cleanup(finish)
	return start, call, finish
}

func taskSpec(backend string, mode driver.Mode) NodeSpec {
	return NodeSpec{Selection: driver.Selection{
		Driver: backend, Provider: "test", Model: "test/model", Role: driver.RoleGeneral, RequestedMode: mode,
	}}
}

func emptyTaskRules() driver.RuleSummary {
	return driver.RuleSummary{
		Sources: []driver.RuleSource{}, Overrides: []driver.RuleOverride{}, SHA256: emptyRuleHash,
		Delivery: driver.RuleDelivery{Method: driver.NativeSystemPrompt, State: driver.RulesEmpty},
	}
}

func taskTreeView(t *testing.T, c *Core, id string) localipc.TreeView {
	t.Helper()
	tree := c.tree(id)
	defer c.releaseTree(tree)
	tree.mu.Lock()
	defer tree.mu.Unlock()
	state, err := c.loadTree(tree)
	if err != nil {
		t.Fatal(err)
	}
	return state.view
}

func taskFailure(t *testing.T, err error, want driver.SelectionError) {
	t.Helper()
	requireCode(t, err, localipc.CommandError(want))
}

func TestTaskTreeConfigLimitsAndConfigErrors(t *testing.T) {
	for _, tc := range []struct {
		name, chat string
		want       treeLimits
	}{
		{"omitted", "", treeLimits{5, 128}},
		{"null chat", "null", treeLimits{5, 128}},
		{"omitted task", `{}`, treeLimits{5, 128}},
		{"enabled only", `{"task":{"enabled":false}}`, treeLimits{5, 128}},
		{"lowest", taskTreeChat(0, 1, 32), treeLimits{0, 1}},
		{"highest", taskTreeChat(8, 256, 0), treeLimits{8, 256}},
		{"depth upper", taskTreeChat(9, 256, 32), treeLimits{}},
		{"nodes upper", taskTreeChat(8, 257, 32), treeLimits{}},
		{"depth negative", taskTreeChat(-1, 1, 32), treeLimits{}},
		{"nodes negative", taskTreeChat(0, -1, 32), treeLimits{}},
		{"nodes zero", taskTreeChat(0, 0, 32), treeLimits{}},
		{"wrong types disabled", `{"task":{"enabled":false,"max_depth":"5","max_tree_nodes":true}}`, treeLimits{}},
		{"node wrong type", `{"task":{"max_tree_nodes":"128"}}`, treeLimits{}},
		{"fractional depth", `{"task":{"max_depth":1.5}}`, treeLimits{}},
		{"fractional nodes", `{"task":{"max_tree_nodes":1.5}}`, treeLimits{}},
		{"depth null disabled", `{"task":{"enabled":false,"max_depth":null}}`, treeLimits{}},
		{"nodes null disabled", `{"task":{"enabled":false,"max_tree_nodes":null}}`, treeLimits{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, dir := t.TempDir(), t.TempDir()
			writeTaskTreeConfig(t, config, "http://127.0.0.1", tc.chat)
			synctest.Test(t, func(t *testing.T) {
				log := session.NewMemoryTreeLog()
				c, _, calls := startTaskTreeCore(t, config, log, session.NewMemory())
				if tc.want == (treeLimits{}) {
					_, err := c.StartTurn(localipc.StartTurnParams{Workspace: dir, Input: "root"})
					requireCode(t, err, "config_error")
					if len(c.workspaces) != 0 || len(calls) != 0 {
						t.Fatal("invalid config reached the Native Engine")
					}
					return
				}
				started, run, finish := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir})
				defer finish()
				rows := readTree(t, log, started.TreeID)
				record, err := decodeTreeRecord(rows[0])
				if err != nil {
					t.Fatal(err)
				}
				root := record.(startRecord)
				if *root.Limits != tc.want || root.Budget.Duration <= 0 {
					t.Fatalf("root limits = %+v, budget = %+v", root.Limits, root.Budget)
				}
				if tc.want.MaxDepth == 0 {
					if root.Selection.Permission&driver.Task != 0 {
						t.Fatal("depth zero root kept Task")
					}
					_, err := run.tasks.Admit(run.ctx, taskSpec(driver.NativeID, driver.Agent))
					taskFailure(t, err, driver.TreeDepthLimit)
				}
			})
		})
	}
}

func TestTaskTreeDepthAndPermissionCeilings(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(3, 16, 32))
	synctest.Test(t, func(t *testing.T) {
		log := session.NewMemoryTreeLog()
		c, _, calls := startTaskTreeCore(t, config, log, session.NewMemory())
		started, run, finish := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir, Mode: new("plan")})
		defer finish()
		parent := run.tasks.Parent
		ctx, hooks := run.ctx, run.tasks
		lineage := []string{parent.TaskID}
		var branches []func()
		for depth := 1; depth <= 3; depth++ {
			req := taskSpec("host", driver.Agent)
			if depth == 2 {
				req.Selection.Role = driver.RoleExplore
			}
			branch, stop := startHostedCall(t, ctx, hooks, req)
			branches = append(branches, stop)
			node := branch.node
			lineage = append(lineage, node.TaskID)
			if node.ParentTaskID != parent.TaskID || node.Depth != depth || !slices.Equal(node.Lineage, lineage) ||
				node.Selection.Mode != driver.Plan || node.Selection.Permission&driver.MutatingEffects != 0 ||
				(node.Selection.Permission&driver.Task != 0) != (depth < 3) {
				t.Fatalf("host admission at depth %d = %+v", depth, node)
			}
			parent = node.ParentRef
			ctx, hooks = branch.ctx, branch.opts.Tasks
		}
		_, err := c.AdmitChild(parent, taskSpec("host", driver.Agent))
		taskFailure(t, err, driver.TreeDepthLimit)
		view := taskTreeView(t, c, started.TreeID)
		for i := 1; i <= 3; i++ {
			state := waiting
			if i == 3 {
				state = running
			}
			if view.TreeState[i] != (localipc.TreeNode{TaskID: lineage[i], ParentTaskID: lineage[i-1], State: state}) {
				t.Fatalf("wrong parent edge at depth %d: %+v", i, view.TreeState[i])
			}
		}
		for _, stop := range slices.Backward(branches) {
			stop()
		}
		_, err = c.AdmitChild(run.tasks.Parent, taskSpec("weak", driver.Plan))
		taskFailure(t, err, driver.StrictPlanUnsupported)
		native, stop := startHostedCall(t, run.ctx, run.tasks, taskSpec(driver.NativeID, driver.Plan))
		defer stop()
		if native.node.Selection.Permission != driver.Task || native.node.Depth != 1 || native.node.Selection.Mode != driver.Plan {
			t.Fatalf("read-only Native branch = %+v", native.node)
		}
	})
}

func TestTaskTreeLastSlotAndFrozenLimitsAcrossCoreGenerations(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(2, 2, 32))
	synctest.Test(t, func(t *testing.T) {
		log, store := session.NewMemoryTreeLog(), session.NewMemory()
		c, _, calls := startTaskTreeCore(t, config, log, store)
		started, run, finish := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir})
		defer finish()
		var winner AdmittedNode
		var success, denied int
		results := make(chan AdmittedNode, 2)
		errs := make(chan error, 2)
		for range 2 {
			go func() {
				node, err := c.AdmitChild(run.tasks.Parent, taskSpec("host", driver.Agent))
				results <- node
				errs <- err
			}()
		}
		for range 2 {
			if err := <-errs; err == nil {
				success++
			} else {
				taskFailure(t, err, driver.TreeNodeLimit)
				denied++
			}
			if node := <-results; node.TaskID != "" {
				winner = node
			}
		}
		if success != 1 || denied != 1 || len(readTree(t, log, started.TreeID)) != 3 {
			t.Fatalf("last slot: %d successes, %d denials", success, denied)
		}
		finish()
		synctest.Wait()
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(0, 1, 32))
		next, _, nextCalls := startTaskTreeCore(t, config, log, store)
		continued, run, finishNext := startTaskTreeRun(t, next, nextCalls, localipc.StartTurnParams{Workspace: dir, SessionID: &started.TreeID})
		defer finishNext()
		req := taskSpec("host", driver.Agent)
		req.TaskID = winner.TaskID
		branch, stop := startHostedCall(t, run.ctx, run.tasks, req)
		defer stop()
		again := branch.node
		if again.ParentTaskID != winner.ParentTaskID || again.TaskID != winner.TaskID ||
			again.Selection.Permission != winner.Selection.Permission || again.Budget.Duration > winner.Budget.Duration {
			t.Fatalf("full-tree resume = %+v; first = %+v", again, winner)
		}
		_, err := next.AdmitChild(again.ParentRef, taskSpec("host", driver.Agent))
		taskFailure(t, err, driver.TreeNodeLimit)
		oldRows := readTree(t, log, continued.TreeID)
		root, err := decodeTreeRecord(oldRows[5])
		if err != nil || *root.(startRecord).Limits != (treeLimits{2, 2}) {
			t.Fatalf("old tree rebound its limits: %+v, %v", root, err)
		}
		fresh, _, finishFresh := startTaskTreeRun(t, next, nextCalls, localipc.StartTurnParams{Workspace: dir})
		defer finishFresh()
		root, err = decodeTreeRecord(readTree(t, log, fresh.TreeID)[0])
		if err != nil || *root.(startRecord).Limits != (treeLimits{0, 1}) {
			t.Fatalf("fresh tree missed changed limits: %+v, %v", root, err)
		}
	})
}

func TestTaskTreeRejectsForeignStaleAndForgedParentage(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(4, 16, 32))
	synctest.Test(t, func(t *testing.T) {
		log := session.NewMemoryTreeLog()
		c, _, calls := startTaskTreeCore(t, config, log, session.NewMemory())
		one, first, finishFirst := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir})
		defer finishFirst()
		two, second, finishSecond := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir})
		defer finishSecond()
		req := taskSpec("host", driver.Agent)
		branch, stopBranch := startHostedCall(t, first.ctx, first.tasks, req)
		defer stopBranch()
		parent := branch.node
		child, err := c.AdmitChild(parent.ParentRef, req)
		if err != nil {
			t.Fatal(err)
		}
		resume := req
		resume.TaskID = child.TaskID
		beforeOne := taskTreeView(t, c, one.TreeID).Seq
		beforeTwo := taskTreeView(t, c, two.TreeID).Seq
		for _, wrong := range []ParentRef{
			second.tasks.Parent, first.tasks.Parent,
			{TreeID: one.TreeID, RunID: one.RunID, TaskID: session.NewID(), Seq: parent.Seq},
			{TreeID: one.TreeID, RunID: one.RunID, TaskID: parent.TaskID, Seq: parent.Seq - 1},
			{TreeID: two.TreeID, RunID: one.RunID, TaskID: parent.TaskID, Seq: parent.Seq},
		} {
			_, err := c.AdmitChild(wrong, resume)
			taskFailure(t, err, driver.TaskParentMismatch)
		}
		branch.opts.Emit(driver.Event{Type: "delta", TaskID: child.TaskID, Text: "forged"})
		branch.opts.Emit(driver.Event{Type: "task_end", TaskID: parent.TaskID, State: driver.TaskCompleted, Text: completed})
		if taskTreeView(t, c, one.TreeID).Seq != beforeOne || taskTreeView(t, c, two.TreeID).Seq != beforeTwo || first.ctx.Err() != nil {
			t.Fatal("rejected requests or forged outputs changed a head or cancelled siblings")
		}
		stopBranch()
		leaf, stopLeaf := startHostedCall(t, first.ctx, first.tasks, taskSpec(driver.NativeID, driver.Agent))
		stopLeaf()
		_, err = c.AdmitChild(leaf.node.ParentRef, req)
		taskFailure(t, err, driver.TaskParentMismatch)
		if _, err := c.AdmitChild(second.tasks.Parent, req); err != nil {
			t.Fatalf("valid sibling tree stopped: %v", err)
		}
		finishFirst()
		synctest.Wait()
		_, next, finishNext := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir, SessionID: &one.TreeID})
		defer finishNext()
		_, err = c.AdmitChild(parent.ParentRef, req)
		taskFailure(t, err, driver.TaskParentMismatch)
		if _, err := c.AdmitChild(next.tasks.Parent, req); err != nil {
			t.Fatalf("new run rejected its valid parent: %v", err)
		}
	})
}

func TestTaskTreeUsesLiveBudgetAndKeepsOnlyFirstExplicitDeadline(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(4, 16, 0))
	synctest.Test(t, func(t *testing.T) {
		log := session.NewMemoryTreeLog()
		c, _, calls := startTaskTreeCore(t, config, log, session.NewMemory())
		started, run, finish := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir})
		defer finish()
		meter := driver.TaskBudget{Steps: 2, LimitedSteps: true, Duration: 2 * time.Second}
		run.tasks.BindMeter(func(call driver.ParentRef) (driver.BudgetSample, bool) {
			return driver.BudgetSample{At: time.Now(), Remaining: meter}, call == run.tasks.Parent
		})
		for _, request := range []driver.BudgetRequest{
			{Steps: new(3)}, {Steps: new(0)}, {Duration: new(3 * time.Second)}, {Duration: new(time.Duration(-1))}, {Deadline: new(time.Now())},
		} {
			req := taskSpec("host", driver.Agent)
			req.Budget = request
			_, err := c.AdmitChild(run.tasks.Parent, req)
			taskFailure(t, err, driver.TaskBudgetExceeded)
		}
		at := time.Now()
		req := taskSpec("host", driver.Plan)
		req.Budget = driver.BudgetRequest{Steps: new(1), Duration: new(time.Second), Deadline: new(at.Add(4 * time.Second))}
		branch, stop := startHostedCall(t, run.ctx, run.tasks, req)
		defer stop()
		parent := branch.node
		if parent.Budget.Steps != 1 || parent.Budget.Duration != time.Second {
			t.Fatalf("narrowed parent = %+v", parent)
		}
		excess := taskSpec("host", driver.Agent)
		excess.Permission = new(driver.FileWrite)
		_, err := c.AdmitChild(parent.ParentRef, excess)
		taskFailure(t, err, driver.PermissionEscalation)
		excess.Permission = nil
		excess.Budget.Deadline = new(at.Add(5 * time.Second))
		_, err = c.AdmitChild(parent.ParentRef, excess)
		taskFailure(t, err, driver.TaskBudgetExceeded)
		meter.Duration -= 750 * time.Millisecond
		time.Sleep(750 * time.Millisecond)
		excess.Budget = driver.BudgetRequest{Duration: new(500 * time.Millisecond)}
		_, err = c.AdmitChild(parent.ParentRef, excess)
		taskFailure(t, err, driver.TaskBudgetExceeded)
		child, err := c.AdmitChild(parent.ParentRef, taskSpec("host", driver.Agent))
		if err != nil || child.Budget.Duration != 250*time.Millisecond || child.Budget.Steps != 1 ||
			!child.Budget.Deadline.Equal(*req.Budget.Deadline) {
			t.Fatalf("actual ancestor remainder = %+v, %v", child, err)
		}
		stop()
		meter.Steps = 0
		_, err = c.AdmitChild(run.tasks.Parent, taskSpec("host", driver.Agent))
		taskFailure(t, err, driver.TaskBudgetExceeded)
		meter.LimitedSteps = false
		short, cancel := context.WithTimeout(run.ctx, time.Second)
		defer cancel()
		leaf, err := run.tasks.Admit(short, taskSpec(driver.NativeID, driver.Agent))
		if deadline, _ := short.Deadline(); err != nil || leaf.Budget.LimitedSteps || !leaf.Budget.Deadline.Equal(deadline) {
			t.Fatalf("unlimited steps and tool deadline = %+v, %v", leaf, err)
		}
		finish()
		synctest.Wait()
		time.Sleep(24 * time.Hour)
		_, next, finishNext := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir, SessionID: &started.TreeID})
		defer finishNext()
		resume := taskSpec(driver.NativeID, driver.Agent)
		resume.TaskID = leaf.TaskID
		again, err := next.tasks.Admit(next.ctx, resume)
		if err != nil || !again.Budget.Deadline.IsZero() || again.Budget.Duration > leaf.Budget.Duration {
			t.Fatalf("one tool deadline escaped its invocation: %+v, %v", again, err)
		}
		resume = taskSpec("host", driver.Agent)
		resume.TaskID = parent.TaskID
		resume.Permission = new(driver.FileWrite)
		_, err = c.AdmitChild(next.tasks.Parent, resume)
		taskFailure(t, err, driver.PermissionEscalation)
		resume.Permission = nil
		resume.Budget.Steps = new(2)
		_, err = c.AdmitChild(next.tasks.Parent, resume)
		taskFailure(t, err, driver.TaskBudgetExceeded)
		resume.Budget = driver.BudgetRequest{}
		_, err = c.AdmitChild(next.tasks.Parent, resume)
		taskFailure(t, err, driver.TaskBudgetExceeded)
	})
}

func TestTaskTreeFixesFirstExplicitDeadlineOnResume(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(4, 16, 5))
	synctest.Test(t, func(t *testing.T) {
		log, store := session.NewMemoryTreeLog(), session.NewMemory()
		c, _, calls := startTaskTreeCore(t, config, log, store)
		started, run, finish := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir})
		defer finish()
		req := taskSpec("host", driver.Agent)
		first, err := c.AdmitChild(run.tasks.Parent, req)
		if err != nil || !first.Budget.Deadline.IsZero() {
			t.Fatalf("initial admission = %+v, %v", first, err)
		}
		finish()
		synctest.Wait()

		params := localipc.StartTurnParams{Workspace: dir, SessionID: &started.TreeID}
		_, next, finishNext := startTaskTreeRun(t, c, calls, params)
		defer finishNext()
		cutoff := time.Now().Add(time.Second)
		req.TaskID, req.Budget.Deadline = first.TaskID, &cutoff
		resumed, err := c.AdmitChild(next.tasks.Parent, req)
		if err != nil || !resumed.Budget.Deadline.Equal(cutoff) {
			t.Fatalf("resume with first explicit deadline = %+v, %v", resumed, err)
		}
		finishNext()
		synctest.Wait()
		time.Sleep(2 * time.Second)

		cold, _, coldCalls := startTaskTreeCore(t, config, log, store)
		_, last, finishLast := startTaskTreeRun(t, cold, coldCalls, params)
		defer finishLast()
		req.Budget.Deadline = nil
		_, err = cold.AdmitChild(last.tasks.Parent, req)
		taskFailure(t, err, driver.TaskBudgetExceeded)
	})
}

func TestTaskTreeSamplesIntermediateParentRemainingSteps(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(4, 16, 3))
	synctest.Test(t, func(t *testing.T) {
		log := session.NewMemoryTreeLog()
		c, _, calls := startTaskTreeCore(t, config, log, session.NewMemory())
		started, run, finish := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir})
		defer finish()
		samples := map[driver.ParentRef]driver.TaskBudget{
			run.tasks.Parent: {Steps: 3, LimitedSteps: true, Duration: time.Minute},
		}
		run.tasks.BindMeter(func(call driver.ParentRef) (driver.BudgetSample, bool) {
			remaining, ok := samples[call]
			return driver.BudgetSample{At: time.Now(), Remaining: remaining}, ok
		})
		req := taskSpec("host", driver.Agent)
		req.Budget.Steps = new(1)
		branch, stop := startHostedCall(t, run.ctx, run.tasks, req)
		defer stop()
		parent := branch.node
		if parent.Budget.Steps != 1 || parent.Selection.Permission&driver.Task == 0 {
			t.Fatalf("intermediate parent = %+v", parent)
		}
		samples[run.tasks.Parent] = driver.TaskBudget{Steps: 2, LimitedSteps: true, Duration: time.Minute}
		samples[parent.ParentRef] = driver.TaskBudget{Steps: 0, LimitedSteps: true, Duration: time.Minute}
		head := taskTreeView(t, c, started.TreeID).Seq
		_, err := c.AdmitChild(parent.ParentRef, taskSpec("host", driver.Agent))
		taskFailure(t, err, driver.TaskBudgetExceeded)
		if rows := readTree(t, log, started.TreeID); int64(len(rows)) != head {
			t.Fatalf("exhausted parent's request changed the log: %+v", rows)
		}
	})
}

func TestTaskTreeMaxSizeSnapshotOnOldConnection(t *testing.T) {
	config, dir := t.TempDir(), t.TempDir()
	writeTaskTreeConfig(t, config, "http://127.0.0.1", taskTreeChat(8, 256, 0))
	synctest.Test(t, func(t *testing.T) {
		log := session.NewMemoryTreeLog()
		c, l, calls := startTaskTreeCore(t, config, log, session.NewMemory())
		started, run, finish := startTaskTreeRun(t, c, calls, localipc.StartTurnParams{Workspace: dir})
		defer finish()
		base := run.tasks.Parent
		expected := map[string]string{base.TaskID: ""}
		parent := base
		ctx, hooks := run.ctx, run.tasks
		var branches []func()
		for range 8 {
			branch, stop := startHostedCall(t, ctx, hooks, taskSpec("host", driver.Agent))
			branches = append(branches, stop)
			node := branch.node
			expected[node.TaskID], parent = parent.TaskID, node.ParentRef
			ctx, hooks = branch.ctx, branch.opts.Tasks
		}
		for _, stop := range slices.Backward(branches) {
			stop()
		}
		text := strings.Repeat("😀<&\x01\u2028", 900)
		run.emit(driver.Event{Type: "delta", Text: text})
		work := driver.TaskWork{Spec: taskSpec(driver.NativeID, driver.Agent), Run: func(_ context.Context, _ AdmittedNode, opts driver.TurnOptions) (string, error) {
			if _, err := opts.TaskStarted(emptyTaskRules()); err != nil {
				return "", err
			}
			opts.Emit(driver.Event{Type: "delta", Text: text})
			return "", nil
		}}
		for _, result := range dispatchTaskResults(run.tasks, run.ctx, slices.Repeat([]driver.TaskWork{work}, 247)) {
			if result.Err != nil {
				t.Fatal(result.Err)
			}
			expected[result.Node.TaskID] = base.TaskID
		}
		peer := versionedPeer(t, l, 0, "tree")
		boundary := subscribeWire(t, peer, "full", started.TreeID, 0)
		frame, ok := readWire(t, peer).(localipc.Snapshot)
		wire, err := localipc.EncodeFrame(frame)
		if !ok || err != nil || len(wire)-4 > localipc.MaxPayloadBytes || boundary.Mode != "snapshot" ||
			frame.View.Seq != boundary.HeadSeq || len(frame.View.TreeState) != 256 || len(frame.View.PartialText) != 248 {
			t.Fatalf("old connection snapshot: %t, %v, %d bytes, %d nodes, %d texts", ok, err, len(wire), len(frame.View.TreeState), len(frame.View.PartialText))
		}
		for _, node := range frame.View.TreeState {
			if want, exists := expected[node.TaskID]; !exists || want != node.ParentTaskID {
				t.Fatalf("missing or wrong parent edge: %+v", node)
			}
			delete(expected, node.TaskID)
		}
		for _, partial := range frame.View.PartialText {
			if !partial.Truncated || !strings.HasPrefix(text, partial.Text) || partial.Text == "" {
				t.Fatalf("invalid truncation for %s: %d bytes, flag %t", partial.TaskID, len(partial.Text), partial.Truncated)
			}
		}
		finish()
		if _, ok := readWire(t, peer).(localipc.Event); !ok {
			t.Fatal("max-size snapshot did not reserve a terminal publication")
		}
	})
}
