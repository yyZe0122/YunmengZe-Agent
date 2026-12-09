package tui

import (
	"crypto/sha256"
	"fmt"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

type tuiHandoffWire struct {
	*tuiSelectionWire
	stream tea.Cmd
	sub    string
}

func tuiHandoffRoot() localipc.RootViewSnapshot {
	return tuiRoot(tuiTreeA, tuiRun2, "completed", "source reply", 1, 3)
}

func openTUIHandoffWire(t *testing.T, root localipc.RootViewSnapshot, caps ...string) *tuiHandoffWire {
	t.Helper()
	w := &tuiHandoffWire{tuiSelectionWire: tuiOpenSelectionWire(t, CoreTarget{TreeID: root.TreeID}, "", true, caps...)}
	load := w.Init()
	if root.TreeID != "" {
		w.stream = tuiReplyRoot(t, w.coreModel, w.peer, load, root)
		w.sub = tuiSubscribe(t, w.peer, root.TreeID, root.HeadSeq, root.HeadSeq)
	}
	return w
}

func (w *tuiHandoffWire) applyEvent(t *testing.T, event localipc.TreeEvent) {
	t.Helper()
	w.stream = w.event(t, w.stream, w.sub, event)
}

func tuiStageHandoff(t *testing.T, m *coreModel, backend, model, input string) {
	t.Helper()
	if tuiSelectionSlash(m, "/model "+backend+" "+model) != nil || m.selections[m.draftKey].model == nil {
		t.Fatal("did not stage the handoff target")
	}
	m.input.SetValue(input)
}

func tuiHandoffResult(root localipc.RootViewSnapshot, driverID, model, body string) localipc.PrepareHandoffResult {
	target := tuiBoundRoot(root, driverID, model).Selection
	target.BackendRef = ""
	return localipc.PrepareHandoffResult{HandoffMetadata: localipc.HandoffMetadata{
		Source: localipc.HandoffBinding{Seq: root.StartSeq, Selection: root.Selection}, Target: target,
		BaseSeq: root.HeadSeq, Bytes: len(body), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(body))),
		ConfirmationSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("confirmation "+model+body))),
	}, Body: body}
}

func (w *tuiHandoffWire) handoffReply(t *testing.T, cmd tea.Cmd, method string, want any, reply localipc.Frame) tea.Msg {
	t.Helper()
	if cmd == nil {
		t.Fatalf("expected %s command", method)
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	req := tuiRequest(t, w.peer, method)
	if !reflect.DeepEqual(req.Params, want) {
		t.Fatalf("%s params = %+v, want %+v", method, req.Params, want)
	}
	switch frame := reply.(type) {
	case localipc.Result:
		frame.RequestID = req.RequestID
		tuiSend(t, w.peer, frame)
	case localipc.Error:
		frame.RequestID = req.RequestID
		tuiSend(t, w.peer, frame)
	default:
		t.Fatalf("unexpected reply type %T", frame)
	}
	return <-done
}

func (w *tuiHandoffWire) prepare(t *testing.T, result localipc.PrepareHandoffResult, mode, body *string) tea.Msg {
	t.Helper()
	params := localipc.PrepareHandoffParams{
		Workspace: w.cfg.Workspace, TreeID: w.root.TreeID, Driver: result.Target.Driver, Model: result.Target.Model,
		Mode: mode, Body: body,
	}
	return w.handoffReply(t, tuiPress(w.coreModel, tea.KeyEnter), localipc.PrepareHandoff, params, localipc.Result{Value: result})
}

func tuiConfirmHandoff(m *coreModel) tea.Cmd {
	tuiPress(m, tea.KeyRight)
	return tuiPress(m, tea.KeyEnter)
}

func TestCoreTUIHandoffPreparationBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, from, bound, to, model string
		mode                         *string
		handoff                      bool
	}{
		{name: "new", to: "codex", model: "desk/one"},
		{name: "native HTTP provider", from: "native", bound: "fixture/two", to: "native", model: "other/two"},
		{name: "mode only", from: "codex", bound: "desk/one", mode: new("plan")},
		{name: "codex model", from: "codex", bound: "desk/one", to: "codex", model: "desk/two", handoff: true},
		{name: "codex instance", from: "codex", bound: "desk/one", to: "codex", model: "laptop/one", handoff: true},
		{name: "claude model", from: "claude", bound: "desk/one", to: "claude", model: "desk/two", handoff: true},
		{name: "claude instance", from: "claude", bound: "desk/one", to: "claude", model: "laptop/one", handoff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var root localipc.RootViewSnapshot
			if tc.from != "" {
				root = tuiBoundRoot(tuiHandoffRoot(), tc.from, tc.bound)
			}
			w := openTUIHandoffWire(t, root, localipc.TurnSelection, localipc.TurnHandoff)
			m := w.coreModel
			if tc.mode != nil {
				tuiSelectionSlash(m, "/mode "+*tc.mode)
			}
			const input = "a new request"
			if tc.to != "" {
				tuiStageHandoff(t, m, tc.to, tc.model, input)
			} else {
				m.input.SetValue(input)
			}
			if tc.handoff {
				result := tuiHandoffResult(root, tc.to, tc.model, "draft")
				m.Update(w.prepare(t, result, nil, nil))
				tuiViewContains(t, m, "来源 "+tc.from+" · "+tc.bound, "→ "+tc.to+" · "+tc.model, "请求 agent", "生效 agent", "base_seq 3", "5 / 8192", "› 放弃")
				if _, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter, IsRepeat: true}); cmd != nil || m.handoff == nil {
					t.Fatal("repeated Enter consumed the preview")
				}
				if tuiPress(m, tea.KeyEnter) != nil || m.handoff != nil || w.starts.Load() != 0 || m.input.Value() != input {
					t.Fatal("default action did not discard without writing")
				}
				return
			}
			want := localipc.StartTurnParams{Input: input, Mode: tc.mode}
			if tc.from != "" {
				want.SessionID = &root.TreeID
			}
			if tc.to != "" {
				want.Driver, want.Model = &tc.to, &tc.model
			}
			cmd := tuiPress(m, tea.KeyEnter)
			req := w.startRequest(t, want) // No prepare may precede this request on the wire.
			tuiSend(t, w.peer, localipc.Error{RequestID: req.RequestID, Code: "run_busy"})
			tuiStep(t, m, cmd)
		})
	}

	t.Run("pinned old root", func(t *testing.T) {
		w := openTUIHandoffWire(t, tuiHandoffRoot(), localipc.TurnSelection, localipc.TurnHandoff)
		m := w.coreModel
		m.target.RunID = m.root.RunID
		selection := m.root.Selection
		w.applyEvent(t, tuiEvent(t, tuiTreeA, 4, "run.started", map[string]any{"run_id": tuiChild, "selection": selection}))
		w.applyEvent(t, tuiEvent(t, tuiTreeA, 5, "run.finished", map[string]string{"run_id": tuiChild, "state": "completed"}))
		tuiStageHandoff(t, m, "codex", "desk/one", "keep draft")
		if tuiPress(m, tea.KeyEnter) != nil || m.handoff != nil || w.starts.Load() != 0 {
			t.Fatal("a pinned historical turn became a handoff source")
		}
		tuiViewContains(t, m, "invalid_handoff", "keep draft")
	})
}

func TestCoreTUIHandoffCapabilityAndRejections(t *testing.T) {
	for _, cap := range []string{localipc.TurnHandoff, localipc.TurnSelection} {
		t.Run(cap, func(t *testing.T) {
			w := openTUIHandoffWire(t, tuiHandoffRoot(), cap)
			m := w.coreModel
			tuiStageHandoff(t, m, "codex", "desk/one", "keep draft")
			staged := m.selections[tuiTreeA]
			if tuiPress(m, tea.KeyEnter) != nil || m.handoff != nil || w.starts.Load() != 0 {
				t.Fatal("prepare used an incompletely negotiated connection")
			}
			tuiViewContains(t, m, "unsupported_command", "keep draft")
			info := tuiPress(m, tea.KeyF7)
			if cap == localipc.TurnHandoff {
				m.Update(w.handoffReply(t, info, localipc.GetTurnHandoff, m.turnView().RunParams,
					localipc.Result{Value: localipc.TurnHandoffResult{}}))
				tuiViewContains(t, m, "此轮无交接记录")
			} else {
				tuiStep(t, m, info)
				tuiViewContains(t, m, "unsupported_command")
			}
			if m.selections[tuiTreeA] != staged {
				t.Fatal("capability rejection displaced the staged choice")
			}
		})
	}
	for _, tc := range []struct {
		from, to, code string
	}{
		{"native", "codex", "run_busy"},
		{"native", "codex", "run_unresolved"},
		{"native", "codex", "strict_plan_unsupported"},
		{"native", "codex", "config_error"},
		{"native", "acp", "handoff_unsupported"},
		{"acp", "native", "handoff_unsupported"},
	} {
		t.Run(tc.from+"/"+tc.to+"/"+tc.code, func(t *testing.T) {
			root := tuiBoundRoot(tuiHandoffRoot(), tc.from, "fixture/two")
			w := openTUIHandoffWire(t, root, localipc.TurnSelection, localipc.TurnHandoff)
			m := w.coreModel
			tuiStageHandoff(t, m, tc.to, "desk/one", "keep draft")
			staged := m.selections[tuiTreeA]
			want := localipc.PrepareHandoffParams{Workspace: m.cfg.Workspace, TreeID: tuiTreeA, Driver: tc.to, Model: "desk/one"}
			m.Update(w.handoffReply(t, tuiPress(m, tea.KeyEnter), localipc.PrepareHandoff, want,
				localipc.Error{Code: tc.code, Detail: "fixture admission"}))
			tuiViewContains(t, m, tc.code, "fixture admission", "keep draft")
			if tuiConfirmHandoff(m) != nil || tuiPress(m, tea.KeyEscape) != nil || w.starts.Load() != 0 ||
				m.handoff != nil || m.input.Value() != "keep draft" || m.selections[tuiTreeA] != staged {
				t.Fatal("the rejected preparation authorized a write or consumed the draft")
			}
		})
	}
	t.Run("known active lease", func(t *testing.T) {
		root := tuiHandoffRoot()
		root.State, root.TreeState[0].State = "running", "running"
		w := openTUIHandoffWire(t, root, localipc.TurnSelection, localipc.TurnHandoff)
		tuiStageHandoff(t, w.coreModel, "codex", "desk/one", "preserved")
		if tuiPress(w.coreModel, tea.KeyEnter) != nil || w.handoff != nil {
			t.Fatal("the known active root sent preparation")
		}
		tuiViewContains(t, w.coreModel, "run_busy", "preserved")
	})
}

func TestCoreTUIHandoffEditsExactBytesAndDiscards(t *testing.T) {
	root := tuiHandoffRoot()
	w := openTUIHandoffWire(t, root, localipc.TurnSelection, localipc.TurnHandoff)
	m := w.coreModel
	const input = " next request "
	tuiStageHandoff(t, m, "codex", "desk/one", input)
	tuiSelectionSlash(m, "/mode agent")
	m.input.SetValue(input)
	m.input.CursorStart()
	cursor, staged := m.input.Cursor(), m.selections[tuiTreeA]
	before := tuiHandoffResult(root, "codex", "desk/one", "/draft")
	m.Update(w.prepare(t, before, new("agent"), nil))
	tuiPress(m, 'e')
	tuiSelectionCtrl(m, 'u')
	for _, body := range []string{" \n\t", "\xff"} {
		m.Update(tea.PasteMsg{Content: body})
		if tuiPress(m, tea.KeyEnter) != nil || m.handoff.editor.text != body {
			t.Fatal("invalid body left the editor or issued a request")
		}
		tuiViewContains(t, m, "invalid_handoff", "重新准备")
		tuiSelectionCtrl(m, 'u')
	}
	const prefix = "/summary\n\x1b[31m交"
	const suffix = "\n[Reply excerpt truncated]\nlast-z"
	space := driver.MaxHandoffBytes - len(prefix) - len(suffix)
	body := prefix + strings.Repeat("译", space/3) + strings.Repeat("x", space%3) + suffix
	m.Update(tea.PasteMsg{Content: body + "!"})
	if tuiPress(m, tea.KeyEnter) != nil || len(m.handoff.editor.text) != 8193 {
		t.Fatal("8193 bytes escaped the editor")
	}
	tuiViewContains(t, m, "8193 / 8192", "invalid_handoff")
	tuiPress(m, tea.KeyBackspace)
	exact := tuiHandoffResult(root, "codex", "desk/one", body)
	m.Update(w.prepare(t, exact, new("agent"), &body))
	tuiViewContains(t, m, "/summary", "8192 / 8192")
	if strings.Contains(m.panelText(), "\x1b") {
		t.Fatal("the preview left a raw escape")
	}
	tuiPress(m, tea.KeyEnd)
	tuiViewContains(t, m, "[Reply excerpt truncated]", "last-z")
	tuiPress(m, 'e')
	tuiPress(m, tea.KeyBackspace)
	m.Update(tea.PasteMsg{Content: "Q"})
	edited := body[:len(body)-1] + "Q"
	latest := tuiHandoffResult(root, "codex", "desk/one", edited)
	late := w.prepare(t, latest, new("agent"), &edited)
	if tuiPress(m, tea.KeyEscape) != nil || m.handoff != nil || w.starts.Load() != 0 ||
		m.input.Value() != input || m.selections[tuiTreeA] != staged || *m.input.Cursor() != *cursor || m.root.HeadSeq != root.HeadSeq {
		t.Fatal("Esc did not restore the original draft, cursor, staged choice and tree")
	}
	m.Update(late)
	if m.handoff != nil || m.work != nil {
		t.Fatal("the abandoned read reopened the panel")
	}

	m.Update(w.prepare(t, before, new("agent"), nil))
	tuiPress(m, 'e')
	tuiSelectionCtrl(m, 'u')
	m.Update(tea.PasteMsg{Content: edited})
	m.Update(w.prepare(t, latest, new("agent"), &edited))
	write := tuiConfirmHandoff(m)
	req := w.startRequest(t, localipc.StartTurnParams{
		SessionID: new(tuiTreeA), Input: input, Driver: new("codex"), Model: new("desk/one"), Mode: new("agent"),
		Handoff: &localipc.HandoffConfirmation{Confirmed: true, BaseSeq: latest.BaseSeq, Body: edited, ConfirmationSHA256: latest.ConfirmationSHA256},
	})
	if w.starts.Load() != 1 || m.handoff != nil {
		t.Fatal("confirmed handoff did not freeze exactly one request")
	}
	tuiSend(t, w.peer, localipc.Error{RequestID: req.RequestID, Code: "invalid_handoff"})
	tuiStep(t, m, write)
	tuiViewContains(t, m, "invalid_handoff", "重新准备")
	if tuiPress(m, tea.KeyEnter) != nil || m.input.Value() != input || m.selections[tuiTreeA] != staged {
		t.Fatal("start race bypassed re-preparation or consumed the draft")
	}
	tuiPress(m, tea.KeyEscape)
	m.Update(w.prepare(t, before, new("agent"), nil))
	if w.starts.Load() != 1 || !strings.Contains(ansi.Strip(m.View().Content), "› 放弃") {
		t.Fatal("a fresh prepare carried the old authorization")
	}
}

func TestCoreTUIHandoffInvalidatesAcrossHeadAndViewChanges(t *testing.T) {
	for _, name := range []string{"ahead then advanced", "source mismatch", "external start", "tree A B A", "mode edited", "model edited", "eviction"} {
		t.Run(name, func(t *testing.T) {
			root := tuiHandoffRoot()
			caps := []string{localipc.TurnSelection, localipc.TurnHandoff, localipc.ListRoots}
			var w *tuiHandoffWire
			if name == "eviction" {
				w = &tuiHandoffWire{tuiSelectionWire: tuiOpenSelectionWire(t, CoreTarget{TreeID: root.TreeID}, "", true, caps...)}
				w.stream = tuiReplyRoot(t, w.coreModel, w.peer, w.Init(), root)
				req := tuiRequest(t, w.peer, "subscribe")
				w.sub = req.RequestID
				tuiSend(t, w.peer, localipc.Result{RequestID: w.sub, Value: localipc.SubscribeResult{Mode: "snapshot", HeadSeq: 80}})
			} else {
				w = openTUIHandoffWire(t, root, caps...)
			}
			m := w.coreModel
			tuiStageHandoff(t, m, "codex", "desk/one", "original")
			result := tuiHandoffResult(root, "codex", "desk/one", "summary")
			switch name {
			case "ahead then advanced":
				result.BaseSeq++
				m.Update(w.prepare(t, result, nil, nil))
				tuiViewContains(t, m, "正在追平树头")
				if tuiConfirmHandoff(m) != nil {
					t.Fatal("preview accepted the ahead response before catch-up")
				}
				w.applyEvent(t, tuiEvent(t, tuiTreeA, 4, "rules.applied", map[string]any{}))
				tuiViewContains(t, m, "确认并发送")
				tuiPress(m, tea.KeyRight)
				w.applyEvent(t, tuiEvent(t, tuiTreeA, 5, "rules.applied", map[string]any{}))
			case "source mismatch":
				result.Source.Selection.BackendRef = tuiTreeB
				m.Update(w.prepare(t, result, nil, nil))
			case "external start":
				delay := w.prepare(t, result, nil, nil)
				w.applyEvent(t, tuiEvent(t, tuiTreeA, 4, "run.started", map[string]any{
					"run_id": tuiChild, "selection": root.Selection,
				}))
				m.Update(delay)
				tuiViewContains(t, m, "run_busy")
			case "tree A B A":
				delay := w.prepare(t, result, nil, nil)
				w.switchTree(t, tuiRoot(tuiTreeB, tuiRun1, "completed", "", 1, 3))
				w.switchTree(t, root)
				m.Update(delay)
				if m.handoff != nil || m.input.Value() != "original" || w.starts.Load() != 0 {
					t.Fatal("the old preparation was accepted after reopening A")
				}
				return
			case "mode edited":
				delay := w.prepare(t, result, nil, nil)
				tuiPress(m, tea.KeyTab)
				m.Update(delay)
				tuiViewContains(t, m, "下一轮 · codex · desk/one · plan")
			case "model edited":
				delay := w.prepare(t, result, nil, nil)
				tuiSelectionCtrl(m, 'l')
				tuiPress(m, tea.KeyDown)
				tuiPress(m, tea.KeyDown)
				tuiPress(m, tea.KeyEnter)
				m.Update(tea.PasteMsg{Content: "second/one"})
				tuiPress(m, tea.KeyEnter)
				m.Update(delay)
				tuiViewContains(t, m, "下一轮 · codex · second/one · 需交接确认")
				if m.handoff != nil || m.input.Value() != "original" || w.starts.Load() != 0 {
					t.Fatal("the previous model's preparation survived editing the target instance")
				}
				return
			case "eviction":
				m.Update(w.prepare(t, result, nil, nil))
				tuiPress(m, tea.KeyRight)
				tuiSend(t, w.peer, localipc.Snapshot{SubscriptionID: w.sub, View: localipc.TreeView{TreeID: tuiTreeA, Seq: 80}})
				load := tuiStep(t, m, w.stream)
				root.HeadSeq = 80
				tuiReplyRoot(t, m, w.peer, load, root)
				tuiSubscribe(t, w.peer, tuiTreeA, 80, 80)
				tuiViewContains(t, m, "事件历史已截断")
			}
			tuiViewContains(t, m, coreHandoffStale)
			if tuiConfirmHandoff(m) != nil || m.input.Value() != "original" || w.starts.Load() != 0 {
				t.Fatal("a stale preview authorized a start or consumed the draft")
			}
			if name == "external start" {
				tuiPress(m, tea.KeyEscape)
				if _, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape, IsRepeat: true}); cmd != nil || m.confirm != (coreRunView{}) {
					t.Fatal("holding Esc after discarding the stale preview armed cancellation")
				}
			}
		})
	}
}

func TestCoreTUIHandoffHistoricalDetailsKeepLatestBinding(t *testing.T) {
	w := tuiOpenSelectionWire(t, CoreTarget{TreeID: tuiTreeA, RunID: tuiRun1}, "", true,
		localipc.TurnSelection, localipc.TurnHandoff)
	m := w.coreModel
	load := m.Init()
	latest := tuiHandoffRoot()
	latest.StartSeq, latest.HeadSeq = 8, 10
	req := tuiRequest(t, w.peer, localipc.RootView)
	tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.RootViewResult{RootView: latest}})
	status := tuiRequest(t, w.peer, "status")
	if status.Params != (localipc.RunParams{TreeID: tuiTreeA, RunID: tuiRun1}) {
		t.Fatalf("old turn status query = %+v", status.Params)
	}
	tuiSend(t, w.peer, localipc.Result{RequestID: status.RequestID, Value: localipc.StatusResult{State: "cancelled"}})
	tuiStep(t, m, load)
	tuiSubscribe(t, w.peer, tuiTreeA, 10, 10)
	wire := tuiHandoffWire{tuiSelectionWire: w}
	old := tuiRoot(tuiTreeA, tuiRun1, "cancelled", "", 1, 3)
	prepared := tuiHandoffResult(old, "codex", "prior/model", "body must stay private")
	prepared.Target.BackendRef = "old-thread"
	record := &localipc.TurnHandoffRecord{HandoffMetadata: prepared.HandoffMetadata, State: localipc.HandoffApplied,
		Effective: localipc.HandoffBinding{Seq: 5, Selection: prepared.Target}}
	m.Update(wire.handoffReply(t, tuiPress(m, tea.KeyF7), localipc.GetTurnHandoff,
		localipc.RunParams{TreeID: tuiTreeA, RunID: tuiRun1}, localipc.Result{Value: localipc.TurnHandoffResult{Handoff: record}}))
	tuiViewContains(t, m, "applied", "prior/model", "backend_ref old-thread", "当前 · native · fixture/two · agent")
	if m.binding.selection != latest.Selection || m.binding.handoffState != "" || strings.Contains(m.View().Content, prepared.Body) {
		t.Fatal("history changed the latest root binding, delivery state or exposed the summary")
	}
}

func TestCoreTUIHandoffEvictionReloadsEffectiveBinding(t *testing.T) {
	w := tuiOpenSelectionWire(t, CoreTarget{TreeID: tuiTreeA}, "", true, localipc.TurnHandoff)
	m := w.coreModel
	root := tuiRoot(tuiTreeA, tuiRun2, "running", "", 4, 4)
	root.HandoffState = localipc.HandoffPending
	stream := tuiReplyRoot(t, m, w.peer, m.Init(), root)
	sub := tuiRequest(t, w.peer, "subscribe")
	tuiSend(t, w.peer, localipc.Result{RequestID: sub.RequestID, Value: localipc.SubscribeResult{Mode: "snapshot", HeadSeq: 80}})
	tuiViewContains(t, m, "当前 · native · fixture/two · agent · 交接待投递")
	tuiSend(t, w.peer, localipc.Snapshot{SubscriptionID: sub.RequestID, View: localipc.TreeView{TreeID: tuiTreeA, Seq: 80}})
	load := tuiStep(t, m, stream)
	if m.root.HeadSeq != 4 || m.binding.handoffState != localipc.HandoffPending {
		t.Fatal("an ambiguous snapshot advanced the committed binding or cursor")
	}
	root = tuiBoundRoot(tuiRoot(tuiTreeA, tuiRun2, "cancelled", "", 4, 80), "codex", "desk/one")
	root.HandoffState = localipc.HandoffApplied
	tuiReplyRoot(t, m, w.peer, load, root)
	tuiSubscribe(t, w.peer, tuiTreeA, 80, 80)
	tuiViewContains(t, m, "事件历史已截断", "当前 · codex · desk/one · agent · 交接已生效", "cancelled")
}
