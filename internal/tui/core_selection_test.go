package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

func tuiBoundRoot(root localipc.RootViewSnapshot, driverID, ref string) localipc.RootViewSnapshot {
	root.Selection.Driver = driverID
	root.Selection.Model = ref
	root.Selection.Provider, _, _ = driver.SplitModelRef(ref)
	return root
}

func TestCoreTUIStartTurnSelectionAndHandoffBoundary(t *testing.T) {
	dir := tuiPickerConfig(t)
	for _, tc := range []struct {
		name, driverID, boundModel string
		commands                   []string
		params                     localipc.StartTurnParams
		handoff                    bool
		rejection                  string
	}{
		{name: "new tree defaults"},
		{name: "only mode", driverID: "native", boundModel: "router/vendor/model",
			commands: []string{"/mode agent"}, params: localipc.StartTurnParams{Mode: new("agent")}},
		{name: "native across HTTP providers", driverID: "native", boundModel: "other/another",
			commands: []string{"/model router/vendor/model"}, params: localipc.StartTurnParams{Model: new("router/vendor/model")}},
		{name: "new tree inferred official", commands: []string{"/model build-room/shared"},
			params: localipc.StartTurnParams{Driver: new("codex"), Model: new("build-room/shared")}},
		{name: "explicit native", commands: []string{"/model native local/model"},
			params: localipc.StartTurnParams{Driver: new("native"), Model: new("local/model")}},
		{name: "official same full reference", driverID: "codex", boundModel: "build-room/shared",
			commands: []string{"/model build-room/shared"}, params: localipc.StartTurnParams{Model: new("build-room/shared")}},
		{name: "official strict plan rejection", driverID: "codex", boundModel: "build-room/shared",
			commands: []string{"/mode plan"}, params: localipc.StartTurnParams{Mode: new("plan")}, rejection: "strict_plan_unsupported"},
		{name: "official across instances", driverID: "codex", boundModel: "build-room/shared",
			commands: []string{"/model codex second-room/shared"}, handoff: true},
		{name: "official model change", driverID: "codex", boundModel: "build-room/shared",
			commands: []string{"/model build-room/different"}, handoff: true},
		{name: "driver switch", driverID: "native", boundModel: "router/vendor/model",
			commands: []string{"/model build-room/shared"}, handoff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var target CoreTarget
			if tc.driverID != "" {
				target.TreeID = tuiTreeA
			}
			w := tuiOpenSelectionWire(t, target, dir, true, localipc.TurnSelection)
			m := w.coreModel
			load := m.Init()
			if target.TreeID != "" {
				root := tuiBoundRoot(tuiRoot(tuiTreeA, tuiRun2, "completed", "", 1, 3), tc.driverID, tc.boundModel)
				tuiReplyRoot(t, m, w.peer, load, root)
				tuiSubscribe(t, w.peer, tuiTreeA, 3, 3)
				tuiViewContains(t, m, "当前 · "+tc.driverID+" · "+tc.boundModel+" · agent")
			}
			for _, command := range tc.commands {
				if tuiSelectionSlash(m, command) != nil || m.work != nil {
					t.Fatalf("%s issued Core work", command)
				}
			}
			m.input.SetValue("prompt")
			staged := m.selections[target.TreeID]
			write := tuiPress(m, tea.KeyEnter)
			if tc.handoff {
				if write != nil || m.work != nil || w.starts.Load() != 0 || m.input.Value() != "prompt" || m.selections[target.TreeID] != staged {
					t.Fatal("handoff case wrote a start or lost an edit")
				}
				tuiViewContains(t, m, "需交接确认", "下一轮")
				return
			}
			want := tc.params
			want.Input = "prompt"
			if target.TreeID != "" {
				want.SessionID = new(target.TreeID)
			}
			req := w.startRequest(t, want)
			if tc.rejection != "" {
				tuiSend(t, w.peer, localipc.Error{RequestID: req.RequestID, Code: tc.rejection})
				tuiStep(t, m, write)
				if m.input.Value() != "prompt" || m.selections[target.TreeID] != staged {
					t.Fatal("admission rejection consumed the submitted draft or choice")
				}
				tuiViewContains(t, m, tc.rejection, "下一轮 · plan")
			}
		})
	}
}

func TestCoreTUISelectionNeedsNegotiatedCapability(t *testing.T) {
	w := tuiOpenSelectionWire(t, CoreTarget{}, "", true)
	m := w.coreModel
	m.Init()
	tuiSelectionSlash(m, "/model local/model")
	tuiSelectionSlash(m, "/mode plan")
	m.input.SetValue("prompt")
	selection := m.selections[""]
	if tuiPress(m, tea.KeyEnter) != nil || m.work != nil || w.starts.Load() != 0 ||
		m.input.Value() != "prompt" || m.selections[""] != selection {
		t.Fatal("unnegotiated selection issued a frame or consumed an edit")
	}
	tuiViewContains(t, m, "unsupported_command", "turn_selection")
}

func TestCoreTUIInitialSelectionBelongsToTheOpeningDraft(t *testing.T) {
	for _, tc := range []struct {
		name        string
		target      CoreTarget
		resolved    string
		model, mode string
	}{
		{name: "blank", model: "router/vendor/model", mode: "plan"},
		{name: "explicit tree", target: CoreTarget{TreeID: tuiTreeA}, resolved: tuiTreeA, mode: "agent"},
		{name: "continued tree", target: CoreTarget{Continue: true}, resolved: tuiTreeA, model: "router/vendor/model", mode: "agent"},
		{name: "no recent root", target: CoreTarget{Continue: true}, model: "router/vendor/model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tuiOpenSelectionWire(t, tc.target, tuiPickerConfig(t), true, localipc.TurnSelection, localipc.LatestRoot)
			m := w.coreModel
			m.cfg.InitialModel, m.cfg.InitialMode = tc.model, driver.Mode(tc.mode)
			load := m.Init()
			if tc.target.Continue {
				req := tuiRequest(t, w.peer, localipc.LatestRoot)
				tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.LatestRootResult{RootID: tc.resolved}})
				if tc.resolved == "" {
					tuiStep(t, m, load)
				}
			}
			if tc.resolved != "" {
				tuiReplyRoot(t, m, w.peer, load, tuiRoot(tuiTreeA, tuiRun1, "completed", "", 1, 3))
				tuiSubscribe(t, w.peer, tuiTreeA, 3, 3)
			}
			if w.starts.Load() != 0 || m.draftKey != tc.resolved || m.phase != coreReady {
				t.Fatalf("initial view = %q, phase = %v, starts = %d", m.draftKey, m.phase, w.starts.Load())
			}
			want := localipc.StartTurnParams{Input: "explicit send"}
			if tc.resolved != "" {
				want.SessionID = new(tc.resolved)
			}
			if tc.model != "" {
				want.Model = new(tc.model)
			}
			if tc.mode != "" {
				want.Mode = new(tc.mode)
			}
			m.input.SetValue(want.Input)
			write := tuiPress(m, tea.KeyEnter)
			req := w.startRequest(t, want)
			tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.StartTurnResult{TreeID: tuiTreeA, RunID: tuiRun2}})
			tuiStep(t, m, write)
			if w.starts.Load() != 1 || m.selections[m.draftKey] != (coreTurnSelection{}) {
				t.Fatalf("next-turn selection remained staged: %+v", m.selections)
			}
		})
	}
}

func TestCoreTUIRejectedEphemeralInitialModelBlocksSend(t *testing.T) {
	dir := tuiPickerConfig(t)
	const draft = "keep this draft"
	const model = "other/another"
	const rejection = "codex 需要持久 Core"
	for _, action := range []string{"/model", "Ctrl+L", "clear model", "/new"} {
		t.Run(action, func(t *testing.T) {
			w := tuiOpenSelectionWire(t, CoreTarget{}, dir, false, localipc.TurnSelection)
			m := w.coreModel
			m.cfg.InitialModel = "build-room/shared"
			m.Init()
			tuiViewContains(t, m, rejection)

			tuiPress(m, tea.KeyTab)
			m.input.SetValue(draft)
			if tuiPress(m, tea.KeyEnter) != nil || m.work != nil || w.starts.Load() != 0 || m.input.Value() != draft {
				t.Fatal("the rejected initial model sent a turn or consumed the draft")
			}
			tuiViewContains(t, m, rejection)

			want := localipc.StartTurnParams{Input: draft, Mode: new("plan")}
			switch action {
			case "/model":
				tuiSelectionSlash(m, "/model "+model)
				m.input.SetValue(draft)
				want.Model = new(model)
			case "Ctrl+L", "clear model":
				tuiSelectionCtrl(m, 'l')
				row := coreModelRow{clear: true}
				if action == "Ctrl+L" {
					row = coreModelRow{ref: model, driverID: driver.NativeID}
					want.Model = new(model)
				}
				tuiSelectionRow(t, m, row)
				tuiPress(m, tea.KeyEnter)
			case "/new":
				tuiSelectionSlash(m, "/new")
				m.input.SetValue(draft)
			}
			if w.starts.Load() != 0 || m.input.Value() != draft || strings.Contains(m.View().Content, rejection) {
				t.Fatal("resolving the model started a turn, lost the draft, or left the rejection visible")
			}
			tuiPress(m, tea.KeyEnter)
			w.startRequest(t, want)
			if w.starts.Load() != 1 {
				t.Fatal("the resolved view did not send exactly one turn")
			}
		})
	}
}

func TestCoreTUIInitialCrossDriverModelRequiresHandoffConfirmation(t *testing.T) {
	root := tuiHandoffRoot()
	w := &tuiHandoffWire{tuiSelectionWire: tuiOpenSelectionWire(t, CoreTarget{TreeID: root.TreeID},
		tuiPickerConfig(t), true, localipc.TurnSelection, localipc.TurnHandoff)}
	m := w.coreModel
	m.cfg.InitialModel = "build-room/shared"
	w.stream = tuiReplyRoot(t, m, w.peer, m.Init(), root)
	w.sub = tuiSubscribe(t, w.peer, root.TreeID, root.HeadSeq, root.HeadSeq)
	m.input.SetValue("continue with handoff")
	preview := tuiHandoffResult(root, "codex", m.cfg.InitialModel, "summary")
	m.Update(w.prepare(t, preview, nil, nil))
	if w.starts.Load() != 0 || m.handoff == nil || m.handoff.prepared == nil {
		t.Fatal("initial model bypassed the handoff preview")
	}
	tuiViewContains(t, m, "→ codex · build-room/shared", "› 放弃")
	if tuiPress(m, tea.KeyEnter) != nil || w.starts.Load() != 0 || m.input.Value() != "continue with handoff" {
		t.Fatal("handoff started without confirmation")
	}
}

func TestCoreTUIBindingMismatchRechecksCurrentRoot(t *testing.T) {
	w := tuiOpenSelectionWire(t, CoreTarget{TreeID: tuiTreeA}, tuiPickerConfig(t), true, localipc.TurnSelection)
	m := w.coreModel
	root := tuiRoot(tuiTreeA, tuiRun1, "completed", "", 1, 3)
	tuiReplyRoot(t, m, w.peer, m.Init(), root)
	tuiSubscribe(t, w.peer, tuiTreeA, 3, 3)
	tuiSelectionSlash(m, "/model router/vendor/model")
	m.input.SetValue("prompt")
	write := tuiPress(m, tea.KeyEnter)
	req := w.startRequest(t, localipc.StartTurnParams{SessionID: new(tuiTreeA), Input: "prompt", Model: new("router/vendor/model")})
	tuiSend(t, w.peer, localipc.Error{RequestID: req.RequestID, Code: "binding_mismatch"})
	load := tuiStep(t, m, write)
	tuiViewContains(t, m, "binding_mismatch", "当前 · native · fixture/one · plan")
	latest := tuiBoundRoot(tuiRoot(tuiTreeA, tuiRun2, "completed", "", 4, 6), "codex", "build-room/shared")
	tuiReplyRoot(t, m, w.peer, load, latest)
	tuiSubscribe(t, w.peer, tuiTreeA, 6, 6)
	tuiViewContains(t, m, "binding_mismatch", "当前 · codex · build-room/shared · agent", "下一轮 · native · router/vendor/model · 需交接确认")
	if m.input.Value() != "prompt" || tuiPress(m, tea.KeyEnter) != nil || m.work != nil || w.starts.Load() != 1 {
		t.Fatal("the race lost the draft, retried the write or bypassed handoff")
	}
}

func TestCoreTUIFirstReceiptMovesNewDraftAndSelection(t *testing.T) {
	w := tuiOpenSelectionWire(t, CoreTarget{}, tuiPickerConfig(t), true, localipc.TurnSelection)
	m := w.coreModel
	m.Init()
	tuiSelectionSlash(m, "/model router/vendor/model")
	tuiSelectionSlash(m, "/mode plan")
	m.input.SetValue("first prompt")
	write := tuiPress(m, tea.KeyEnter)
	req := w.startRequest(t, localipc.StartTurnParams{Input: "first prompt", Model: new("router/vendor/model"), Mode: new("plan")})
	tuiPress(m, tea.KeyTab)
	tuiSelectionSlash(m, "/mode invalid")
	tuiViewContains(t, m, "invalid_selection", "当前 · Core 默认", "下一轮 · native · router/vendor/model · agent")
	m.input.SetValue("typed while the receipt was pending")
	if tuiPress(m, tea.KeyEnter) != nil || m.draftKey != "" {
		t.Fatal("a second Enter submitted or migrated the blank draft early")
	}
	tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.StartTurnResult{TreeID: tuiTreeA, RunID: tuiRun1}})
	load := tuiStep(t, m, write)
	tuiViewContains(t, m, "当前 · Core 默认", "下一轮 · agent")
	root := tuiBoundRoot(tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 2), "native", "router/vendor/model")
	tuiReplyRoot(t, m, w.peer, load, root)
	tuiSubscribe(t, w.peer, tuiTreeA, 2, 2)
	tuiViewContains(t, m, "当前 · native · router/vendor/model · plan", "下一轮 · agent")
	if m.draftKey != tuiTreeA || m.input.Value() != "typed while the receipt was pending" ||
		m.selections[tuiTreeA].model != nil || m.selections[""] != (coreTurnSelection{}) || w.starts.Load() != 1 {
		t.Fatal("the new tree did not inherit only the post-submit edits")
	}
}

func TestCoreTUILateFirstReceiptMovesFollowUpToNewTree(t *testing.T) {
	for _, tc := range []struct {
		name              string
		backToBlank       bool
		returnToTreeAfter bool
	}{
		{name: "move follow-up after switching trees"},
		{name: "preserve a newly opened blank editor", backToBlank: true},
		{name: "preserve a new blank draft after switching back to B", backToBlank: true, returnToTreeAfter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tuiOpenSelectionWire(t, CoreTarget{}, tuiPickerConfig(t), true, localipc.TurnSelection, localipc.ListRoots)
			m := w.coreModel
			m.Init()
			tuiSelectionSlash(m, "/mode plan")
			m.input.SetValue("first prompt")
			write := tuiPress(m, tea.KeyEnter)
			req := w.startRequest(t, localipc.StartTurnParams{Input: "first prompt", Mode: new("plan")})
			tuiSelectionSlash(m, "/model router/vendor/model")
			m.input.SetValue("follow-up for the new tree")

			b := tuiRoot(tuiTreeB, tuiRun1, "completed", "tree B", 1, 3)
			w.switchTree(t, b)
			m.input.SetValue("B draft")
			if tc.backToBlank {
				tuiSelectionSlash(m, "/new")
				tuiSelectionSlash(m, "/model other/another")
				m.input.SetValue("new blank edit")
				if tc.returnToTreeAfter {
					w.switchTree(t, b)
				}
			}
			tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.StartTurnResult{TreeID: tuiTreeA, RunID: tuiRun1}})
			if tuiStep(t, m, write) != nil || w.starts.Load() != 1 {
				t.Fatal("the late receipt started work in another view")
			}
			if tc.returnToTreeAfter {
				if m.draftKey != tuiTreeB || m.drafts[tuiTreeA] != "" || m.selections[tuiTreeA] != (coreTurnSelection{}) {
					t.Fatalf("the late receipt stole edits from the newer blank page: drafts=%+v selections=%+v", m.drafts, m.selections)
				}
				tuiSelectionSlash(m, "/new")
				if m.input.Value() != "new blank edit" || m.selections[""].model == nil || m.selections[""].model.ref != "other/another" {
					t.Fatalf("newer blank page lost its edits: draft=%q selection=%+v", m.input.Value(), m.selections[""])
				}
				return
			}
			if tc.backToBlank {
				if m.draftKey != "" || m.input.Value() != "new blank edit" || m.selections[tuiTreeA] != (coreTurnSelection{}) {
					t.Fatal("the late receipt moved edits from the current blank editor")
				}
				tuiViewContains(t, m, "下一轮 · native · other/another")
				return
			}
			if m.draftKey != tuiTreeB || m.input.Value() != "B draft" {
				t.Fatal("the first receipt edited tree B")
			}
			tuiSelectionSlash(m, "/new")
			if m.draftKey != "" || m.input.Value() != "" || m.selections[""] != (coreTurnSelection{}) {
				t.Fatal("the follow-up remained on the blank page")
			}
			w.switchTree(t, tuiRoot(tuiTreeA, tuiRun1, "running", "new tree", 1, 3))
			if m.input.Value() != "follow-up for the new tree" || m.selections[tuiTreeA].mode != nil {
				t.Fatal("the new tree did not inherit only the edits made while waiting")
			}
			tuiViewContains(t, m, "下一轮 · native · router/vendor/model")
		})
	}
}

func TestCoreTUIOpeningTreeDefersModeToggleAndInheritsDriver(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target CoreTarget
	}{
		{"explicit tree", CoreTarget{TreeID: tuiTreeA}},
		{"continue", CoreTarget{Continue: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tuiOpenSelectionWire(t, tc.target, "", true, localipc.TurnSelection, localipc.LatestRoot)
			m := w.coreModel
			load := m.Init()
			if tc.target.Continue {
				req := tuiRequest(t, w.peer, localipc.LatestRoot)
				tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.LatestRootResult{RootID: tuiTreeA}})
			}
			tuiPress(m, tea.KeyTab)
			if m.selections[m.draftKey].mode != nil {
				t.Fatal("Tab staged a mode before root_view")
			}
			const ref = "unlisted/vendor/model"
			tuiSelectionSlash(m, "/model "+ref)
			pending := m.selections[m.draftKey].model
			if pending == nil || pending.ref != ref || pending.driverID != "" {
				t.Fatalf("bare model before root_view = %+v", pending)
			}
			tuiViewContains(t, m, "下一轮 · 沿用当前 Driver · "+ref)
			if tc.target.Continue {
				tuiSelectionSlash(m, "/mode plan")
				if mode := m.selections[m.draftKey].mode; mode == nil || *mode != driver.Plan {
					t.Fatal("an explicit mode was not staged before the binding arrived")
				}
			}

			root := tuiBoundRoot(tuiRoot(tuiTreeA, tuiRun1, "completed", "", 1, 3), "codex", ref)
			tuiReplyRoot(t, m, w.peer, load, root)
			tuiSubscribe(t, w.peer, tuiTreeA, 3, 3)
			if m.selections[tuiTreeA].model != pending {
				t.Fatal("the first root view lost the pending model selection")
			}
			if tc.target.Continue {
				tuiViewContains(t, m, "下一轮 · codex · "+ref+" · plan")
			}
			tuiPress(m, tea.KeyTab)
			tuiViewContains(t, m, "当前 · codex · "+ref+" · plan", "下一轮 · codex · "+ref+" · agent")
			m.input.SetValue("prompt")
			write := tuiPress(m, tea.KeyEnter)
			req := w.startRequest(t, localipc.StartTurnParams{SessionID: new(tuiTreeA), Input: "prompt", Model: new(ref), Mode: new("agent")})
			tuiSend(t, w.peer, localipc.Error{RequestID: req.RequestID, Code: "run_busy"})
			tuiStep(t, m, write)

			tuiSelectionSlash(m, "/model unlisted/other")
			tuiViewContains(t, m, "沿用当前 Driver · codex", "下一轮 · codex · unlisted/other · agent · 需交接确认")
		})
	}
}

func TestCoreTUIStartReceiptKeepsCurrentBindingUntilRootView(t *testing.T) {
	w := tuiOpenSelectionWire(t, CoreTarget{TreeID: tuiTreeA}, tuiPickerConfig(t), true, localipc.TurnSelection)
	m := w.coreModel
	root := tuiRoot(tuiTreeA, tuiRun1, "completed", "", 1, 3)
	tuiReplyRoot(t, m, w.peer, m.Init(), root)
	tuiSubscribe(t, w.peer, tuiTreeA, 3, 3)
	tuiSelectionSlash(m, "/model router/vendor/model")
	m.input.SetValue("prompt")
	write := tuiPress(m, tea.KeyEnter)
	req := w.startRequest(t, localipc.StartTurnParams{SessionID: new(tuiTreeA), Input: "prompt", Model: new("router/vendor/model")})
	tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.StartTurnResult{TreeID: tuiTreeA, RunID: tuiRun2}})
	load := tuiStep(t, m, write)
	tuiViewContains(t, m, "当前 · native · fixture/one · plan")
	if m.selections[tuiTreeA] != (coreTurnSelection{}) || m.input.Value() != "" {
		t.Fatal("successful receipt left the submitted draft or selection staged")
	}
	latest := tuiBoundRoot(tuiRoot(tuiTreeA, tuiRun2, "running", "", 4, 6), "native", "router/vendor/model")
	tuiReplyRoot(t, m, w.peer, load, latest)
	tuiSubscribe(t, w.peer, tuiTreeA, 6, 6)
	tuiViewContains(t, m, "当前 · native · router/vendor/model · agent")
}

func (w *tuiSelectionWire) switchTree(t *testing.T, root localipc.RootViewSnapshot) (tea.Cmd, string) {
	t.Helper()
	m := w.coreModel
	list := tuiSelectionCtrl(m, 's')
	done := make(chan tea.Msg, 1)
	go func() { done <- list() }()
	req := tuiRequest(t, w.peer, localipc.ListRoots)
	tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.ListRootsResult{
		Roots: []localipc.RootSummary{{RootID: root.TreeID, UpdatedAt: "2026-12-09T00:00:00Z"}},
	}})
	m.Update(<-done)
	load := tuiPress(m, tea.KeyEnter)
	if load == nil {
		t.Fatalf("the picker did not query %s", root.TreeID)
	}
	stream := tuiReplyRoot(t, m, w.peer, load, root)
	return stream, tuiSubscribe(t, w.peer, root.TreeID, root.HeadSeq, root.HeadSeq)
}

func TestCoreTUILateRejectionRestoresDraftToOriginTree(t *testing.T) {
	w := tuiOpenSelectionWire(t, CoreTarget{TreeID: tuiTreeA}, "", true, localipc.TurnSelection, localipc.ListRoots)
	m := w.coreModel
	a := tuiBoundRoot(tuiRoot(tuiTreeA, tuiRun2, "completed", "tree A", 1, 3), "codex", "build-room/shared")
	tuiReplyRoot(t, m, w.peer, m.Init(), a)
	tuiSubscribe(t, w.peer, tuiTreeA, 3, 3)
	tuiPress(m, tea.KeyTab)
	aSelection := m.selections[tuiTreeA]
	m.input.SetValue("Rejected prompt P")
	write := tuiPress(m, tea.KeyEnter)
	req := w.startRequest(t, localipc.StartTurnParams{SessionID: new(tuiTreeA), Input: "Rejected prompt P", Mode: new("plan")})
	m.input.SetValue("Follow-up Q")

	w.switchTree(t, tuiRoot(tuiTreeB, tuiRun1, "completed", "tree B", 1, 3))
	tuiSelectionSlash(m, "/model unlisted/b")
	bSelection, bNotice := m.selections[tuiTreeB], m.notice
	m.input.SetValue("B draft")
	tuiSend(t, w.peer, localipc.Error{RequestID: req.RequestID, Code: "strict_plan_unsupported", Detail: "driver cannot enforce plan"})
	if tuiStep(t, m, write) != nil || m.root.TreeID != tuiTreeB || m.input.Value() != "B draft" ||
		m.selections[tuiTreeB] != bSelection || m.notice != bNotice || w.starts.Load() != 1 {
		t.Fatal("the rejection from A affected the current tree B")
	}

	w.switchTree(t, a)
	if m.input.Value() != "Rejected prompt P\nFollow-up Q" || m.selections[tuiTreeA] != aSelection {
		t.Fatal("returning to A did not restore both drafts and the rejected selection")
	}
	tuiViewContains(t, m, "Rejected prompt P", "Follow-up Q", "下一轮 · plan", "strict_plan_unsupported", "driver cannot enforce plan")
}

func TestCoreTUISelectionAndDraftFollowTreeAcrossLateReceipt(t *testing.T) {
	w := tuiOpenSelectionWire(t, CoreTarget{}, tuiPickerConfig(t), true, localipc.TurnSelection, localipc.ListRoots)
	m := w.coreModel
	m.Init()
	tuiSelectionSlash(m, "/model unlisted/blank")
	tuiSelectionSlash(m, "/mode agent")
	blank := m.selections[""]
	m.input.SetValue("blank draft")
	a := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 3)
	a.Selection.RequestedMode = "agent" // The actual effective mode is plan.
	stream, sub := w.switchTree(t, a)
	tuiPress(m, tea.KeyTab)
	tuiViewContains(t, m, "当前 · native · fixture/one · plan", "下一轮 · plan")
	tuiSelectionSlash(m, "/mode")
	tuiViewContains(t, m, "下一轮 · agent")
	tuiSelectionSlash(m, "/model router/vendor/model")
	m.input.SetValue("A's prompt")
	if tuiPress(m, tea.KeyEnter) != nil || m.work != nil {
		t.Fatal("a running tree sent a staged choice")
	}
	finished := func(runID string, seq int64) localipc.TreeEvent {
		return tuiEvent(t, tuiTreeA, seq, "run.finished", map[string]string{"run_id": runID, "state": "completed"})
	}
	stream = w.event(t, stream, sub, finished(tuiRun1, 4))
	a2 := tuiBoundRoot(tuiRoot(tuiTreeA, tuiRun2, "completed", "", 5, 6), "native", "other/another")
	stream = w.event(t, stream, sub, tuiEvent(t, tuiTreeA, 5, "run.started", map[string]any{"run_id": tuiRun2, "selection": a2.Selection}))
	w.event(t, stream, sub, finished(tuiRun2, 6))
	if m.work != nil || w.starts.Load() != 0 || m.input.Value() != "A's prompt" {
		t.Fatal("external run events changed or submitted the draft")
	}
	tuiViewContains(t, m, "当前 · native · other/another · agent", "下一轮 · native · router/vendor/model · agent")
	write := tuiPress(m, tea.KeyEnter)
	req := w.startRequest(t, localipc.StartTurnParams{SessionID: new(tuiTreeA), Input: "A's prompt", Model: new("router/vendor/model"), Mode: new("agent")})
	m.input.SetValue("A's new draft")

	b := tuiRoot(tuiTreeB, tuiRun1, "completed", "", 1, 3)
	w.switchTree(t, b)
	tuiSelectionSlash(m, "/model unlisted/b")
	tuiSelectionSlash(m, "/mode plan")
	bSelection := m.selections[tuiTreeB]
	m.input.SetValue("B's draft")
	w.switchTree(t, a2)
	if m.input.Value() != "A's new draft" {
		t.Fatalf("return to A restored %q", m.input.Value())
	}
	// Reselect the same values so receipt matching has to use the edit identities.
	tuiSelectionSlash(m, "/model router/vendor/model")
	tuiSelectionSlash(m, "/mode agent")
	aSelection := m.selections[tuiTreeA]
	m.input.SetValue("A edited after returning")
	tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.StartTurnResult{TreeID: tuiTreeA, RunID: tuiChild}})
	if tuiStep(t, m, write) != nil || m.root.RunID != tuiRun2 || m.input.Value() != "A edited after returning" ||
		m.selections[tuiTreeA] != aSelection || w.starts.Load() != 1 {
		t.Fatal("the late receipt affected the newly opened A or submitted another turn")
	}
	if m.selections[tuiTreeB] != bSelection || m.selections[""] != blank || m.drafts[tuiTreeB] != "B's draft" || m.drafts[""] != "blank draft" {
		t.Fatal("switching while the receipt was pending mixed tree or blank edits")
	}
}

func TestCoreTUIPinnedTurnUsesLatestEffectiveBinding(t *testing.T) {
	w := tuiOpenSelectionWire(t, CoreTarget{TreeID: tuiTreeA, RunID: tuiRun1}, tuiPickerConfig(t), true, localipc.TurnSelection)
	m := w.coreModel
	root := tuiRoot(tuiTreeA, tuiRun1, "completed", "old reply", 1, 3)
	stream := tuiReplyRoot(t, m, w.peer, m.Init(), root)
	sub := tuiSubscribe(t, w.peer, tuiTreeA, 3, 3)
	tuiSelectionSlash(m, "/model router/vendor/model")
	m.input.SetValue("prompt")
	latest := tuiBoundRoot(tuiRoot(tuiTreeA, tuiRun2, "running", "", 4, 4), "codex", "build-room/shared")
	stream = w.event(t, stream, sub, tuiEvent(t, tuiTreeA, 4, "run.started", map[string]any{
		"run_id": tuiRun2, "selection": latest.Selection, "handoff": map[string]any{"source": map[string]any{"selection": root.Selection}},
	}))
	tuiViewContains(t, m, "当前 · native · fixture/one · plan")
	if strings.Contains(m.View().Content, "需交接确认") {
		t.Fatal("a pending handoff changed the effective binding")
	}
	w.event(t, stream, sub, tuiEvent(t, tuiTreeA, 5, "handoff.applied", map[string]string{"run_id": tuiRun2}))
	tuiViewContains(t, m, "old reply", "当前 · codex · build-room/shared · agent", "需交接确认")
	if m.root.RunID != tuiRun1 || m.input.Value() != "prompt" || tuiPress(m, tea.KeyEnter) != nil || w.starts.Load() != 0 {
		t.Fatal("the pinned historical view displaced the current binding or sent a turn")
	}
}

func TestCoreTUIPinnedTurnBlocksStartUntilLatestRunFinishes(t *testing.T) {
	for _, tc := range []struct {
		name         string
		latestInView bool
	}{
		{name: "latest run from subscription"},
		{name: "latest run from root_view", latestInView: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tuiOpenSelectionWire(t, CoreTarget{TreeID: tuiTreeA, RunID: tuiRun1}, "", true, localipc.TurnSelection)
			m := w.coreModel
			load := m.Init()
			latest := tuiRoot(tuiTreeA, tuiRun2, "running", "latest", 4, 4)
			var stream tea.Cmd
			var sub string
			if tc.latestInView {
				query := tuiRequest(t, w.peer, localipc.RootView)
				tuiSend(t, w.peer, localipc.Result{RequestID: query.RequestID, Value: localipc.RootViewResult{RootView: latest}})
				status := tuiRequest(t, w.peer, "status")
				if status.Params != (localipc.RunParams{TreeID: tuiTreeA, RunID: tuiRun1}) {
					t.Fatalf("pinned status query = %+v", status.Params)
				}
				tuiSend(t, w.peer, localipc.Result{RequestID: status.RequestID, Value: localipc.StatusResult{State: "completed"}})
				stream = tuiStep(t, m, load)
				sub = tuiSubscribe(t, w.peer, tuiTreeA, 4, 4)
			} else {
				old := tuiRoot(tuiTreeA, tuiRun1, "completed", "old reply", 1, 3)
				stream = tuiReplyRoot(t, m, w.peer, load, old)
				sub = tuiSubscribe(t, w.peer, tuiTreeA, 3, 3)
				stream = w.event(t, stream, sub, tuiEvent(t, tuiTreeA, 4, "run.started", map[string]any{"run_id": tuiRun2, "selection": latest.Selection}))
			}

			tuiPress(m, tea.KeyTab)
			m.input.SetValue("next prompt")
			if m.root.RunID != tuiRun1 || m.root.State != "completed" || tuiPress(m, tea.KeyEnter) != nil ||
				m.input.Value() != "next prompt" || m.work != nil || w.starts.Load() != 0 {
				t.Fatal("the historical view allowed a start while the latest run was active")
			}
			tuiViewContains(t, m, "下一轮 · plan", "输入保留为下一轮草稿")
			w.event(t, stream, sub, tuiEvent(t, tuiTreeA, 5, "run.finished", map[string]string{"run_id": tuiRun2, "state": "completed"}))
			if m.root.RunID != tuiRun1 || m.input.Value() != "next prompt" || w.starts.Load() != 0 {
				t.Fatal("finishing the latest run moved the pinned view or submitted the draft")
			}
			write := tuiPress(m, tea.KeyEnter)
			req := w.startRequest(t, localipc.StartTurnParams{SessionID: new(tuiTreeA), Input: "next prompt", Mode: new("plan")})
			tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.StartTurnResult{TreeID: tuiTreeA, RunID: tuiChild}})
			load = tuiStep(t, m, write)
			tuiReplyRoot(t, m, w.peer, load, tuiRoot(tuiTreeA, tuiChild, "running", "new turn", 6, 6))
			tuiSubscribe(t, w.peer, tuiTreeA, 6, 6)
			if m.input.Value() != "" || m.selections[tuiTreeA] != (coreTurnSelection{}) || w.starts.Load() != 1 {
				t.Fatal("the successful send did not consume exactly one draft and mode selection")
			}
		})
	}
}
