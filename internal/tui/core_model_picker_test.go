package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

type tuiSelectionWire struct {
	*coreModel
	peer   net.Conn
	starts atomic.Int32
}

func tuiOpenSelectionWire(t *testing.T, target CoreTarget, dir string, persistent bool, caps ...string) *tuiSelectionWire {
	t.Helper()
	ctx := tuiTestContext(t)
	c, peer := tuiPipe(t, ctx)
	w := &tuiSelectionWire{peer: peer}
	conn := tuiWire{Conn: c, write: func(frame localipc.Frame) bool {
		if req, ok := frame.(localipc.Request); ok && req.Method == "start_turn" {
			w.starts.Add(1)
		}
		return true
	}}
	handshake := coreclient.Handshake{MinMinor: 7, MaxMinor: 7, Capabilities: append([]string{localipc.RootView, "tree"}, caps...)}
	type opened struct {
		client *coreclient.Client
		err    error
	}
	ready := make(chan opened, 1)
	go func() {
		client, err := coreclient.Open(ctx, conn, handshake, nil)
		ready <- opened{client, err}
	}()
	if _, ok := tuiRead(t, peer).(localipc.Hello); !ok {
		t.Fatal("expected a handshake hello")
	}
	tuiSend(t, peer, localipc.HelloAck{Major: 1, Minor: 7, Capabilities: handshake.Capabilities, InstanceID: tuiInstance})
	result := <-ready
	if result.err != nil {
		t.Fatal(result.err)
	}
	cfg := tuiConfig(t, result.client, target, nil)
	cfg.ConfigDir, cfg.Persistent = dir, persistent
	w.coreModel = tuiTestModel(t, ctx, cfg)
	return w
}

func tuiPickerConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	tuiWritePickerConfig(t, dir, filepath.Join(dir, "uninstalled.exe"))
	return dir
}

func tuiWritePickerConfig(t *testing.T, dir, executable string) {
	t.Helper()
	program, err := json.Marshal(executable)
	if err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{
		"model":"router/vendor/model",
		"models":{"compact":"build-room/shared"},
		"provider":{
			"desk":{"driver":"claude","executable":%[1]s},
			"build-room":{"driver":"codex","executable":%[1]s},
			"bridge":{"driver":"acp","executable":%[1]s,"acp_profile":"kimi-code"},
			"router":{"type":"claude","options":{"baseURL":"https://example.invalid","apiKey":"test-secret"},"models":{"vendor/model":{}}},
			"other":{"options":{"baseURL":"https://other.example.invalid"},"models":{"another":{}}}
		}
	}`, program)
	if err := os.WriteFile(filepath.Join(dir, providerconfig.Filename), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func tuiSelectionCtrl(m *coreModel, code rune) tea.Cmd {
	_, cmd := m.Update(tea.KeyPressMsg{Code: code, Mod: tea.ModCtrl})
	return cmd
}

func tuiSelectionSlash(m *coreModel, command string) tea.Cmd {
	m.input.SetValue(command)
	return tuiPress(m, tea.KeyEnter)
}

func tuiSelectionRow(t *testing.T, m *coreModel, row coreModelRow) {
	t.Helper()
	for m.modelPicker.rows[m.modelPicker.focus] != row {
		focus := m.modelPicker.focus
		tuiPress(m, tea.KeyDown)
		if m.modelPicker.focus == focus {
			t.Fatalf("picker did not list %+v", row)
		}
	}
}

func (w *tuiSelectionWire) startRequest(t *testing.T, want localipc.StartTurnParams) localipc.Request {
	t.Helper()
	want.Workspace = w.cfg.Workspace
	req := tuiRequest(t, w.peer, "start_turn")
	if !reflect.DeepEqual(req.Params, want) {
		t.Fatalf("start_turn fields = %+v, want %+v", req.Params, want)
	}
	return req
}

func (w *tuiSelectionWire) event(t *testing.T, cmd tea.Cmd, sub string, event localipc.TreeEvent) tea.Cmd {
	t.Helper()
	tuiSend(t, w.peer, localipc.Event{SubscriptionID: sub, Event: event})
	return tuiStep(t, w.coreModel, cmd)
}

func TestCoreTUIModelPickerUsesDeclaredInstances(t *testing.T) {
	dir, binDir := t.TempDir(), t.TempDir()
	program := filepath.Join(binDir, "official.sh")
	script := "#!/bin/sh\nprintf 'started\\n' > \"${0%/*}/official-started\"\n"
	if runtime.GOOS == "windows" {
		program = filepath.Join(binDir, "official.cmd")
		script = "@echo off\r\n>\"%~dp0official-started\" echo started\r\n"
	}
	if err := os.WriteFile(program, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	tuiWritePickerConfig(t, dir, program)
	w := tuiOpenSelectionWire(t, CoreTarget{}, dir, true, localipc.TurnSelection)
	m := w.coreModel
	m.Init()
	m.input.SetValue("my draft\nsecond line")
	m.input.CursorUp()
	m.input.SetCursorColumn(2)
	cursor := *m.input.Cursor()
	tuiSelectionCtrl(m, 'l')
	tuiViewContains(t, m, "router/vendor/model · native", "build-room/shared · codex", "实例 bridge · acp", "实例 desk · claude", "实例 build-room · codex")
	if strings.Contains(m.View().Content, "test-secret") || m.View().Cursor != nil {
		t.Fatal("the model panel exposed credentials or left the cursor in the chat editor")
	}
	tuiSelectionRow(t, m, coreModelRow{ref: "router/vendor/model", driverID: driver.NativeID})
	tuiPress(m, tea.KeyTab)
	if m.selections[""].mode != nil {
		t.Fatal("Tab changed mode while the picker owned focus")
	}
	tuiPress(m, tea.KeyEscape)
	if m.modelPicker != nil || m.input.Value() != "my draft\nsecond line" || *m.input.Cursor() != cursor {
		t.Fatal("Esc did not restore the chat draft and cursor")
	}
	tuiSelectionSlash(m, "/model")
	tuiSelectionRow(t, m, coreModelRow{driverID: providerconfig.ClaudeDriver, instanceID: "desk"})
	tuiPress(m, tea.KeyUp)
	tuiPress(m, tea.KeyDown)
	tuiPress(m, tea.KeyEnter)
	tuiViewContains(t, m, "输入 desk 的模型名")
	m.Update(tea.PasteMsg{Content: "vendor/model"})
	tuiPress(m, tea.KeyEnter)
	tuiViewContains(t, m, "当前 · Core 默认", "下一轮 · claude · desk/vendor/model")
	if m.hasPanel() || w.starts.Load() != 0 {
		t.Fatal("picking an official model started a turn or left the picker open")
	}
	m.input.SetValue("keep this draft")
	tuiSelectionCtrl(m, 'l')
	tuiSelectionRow(t, m, coreModelRow{ref: "router/vendor/model", driverID: driver.NativeID})
	tuiPress(m, tea.KeyEnter)
	tuiViewContains(t, m, "下一轮 · native · router/vendor/model")
	if m.hasPanel() || m.input.Value() != "keep this draft" || w.starts.Load() != 0 {
		t.Fatal("confirming a known model changed the draft or started a turn")
	}
	if _, err := os.Stat(filepath.Join(binDir, "official-started")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("official launch marker must be absent after using the picker, stat error: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != providerconfig.Filename {
		t.Fatalf("pickers changed their config directory: %v (%v)", entries, err)
	}
}

func TestCoreTUIEphemeralPickerRejectsOfficialDrivers(t *testing.T) {
	w := tuiOpenSelectionWire(t, CoreTarget{}, tuiPickerConfig(t), false, localipc.TurnSelection)
	m := w.coreModel
	m.Init()
	for _, instance := range []struct{ id, driver string }{
		{"bridge", "acp"}, {"build-room", "codex"}, {"desk", "claude"},
	} {
		tuiSelectionCtrl(m, 'l')
		tuiSelectionRow(t, m, coreModelRow{driverID: instance.driver, instanceID: instance.id})
		tuiViewContains(t, m, "需要持久 Core · 实例 "+instance.id+" · "+instance.driver)
		tuiPress(m, tea.KeyEnter)
		if m.modelPicker.editor != nil || m.selections[""].model != nil {
			t.Fatalf("ephemeral picker staged or opened input for %s", instance.driver)
		}
		tuiPress(m, tea.KeyEscape)
		tuiSelectionSlash(m, "/model "+instance.driver+" "+instance.id+"/model")
		tuiViewContains(t, m, instance.driver+" 需要持久 Core")
		if w.starts.Load() != 0 || m.work != nil || m.selections[""].model != nil {
			t.Fatalf("ephemeral slash command staged or started %s", instance.driver)
		}
	}
}

func TestCoreTUIModelsUnavailableKeepsCoreAndManualInputUsable(t *testing.T) {
	for _, kind := range []string{"unset", "missing", "damaged"} {
		t.Run(kind, func(t *testing.T) {
			var dir string
			if kind != "unset" {
				dir = t.TempDir()
			}
			if kind == "damaged" {
				if err := os.WriteFile(filepath.Join(dir, providerconfig.Filename), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			w := tuiOpenSelectionWire(t, CoreTarget{TreeID: tuiTreeA}, dir, kind == "damaged", localipc.TurnSelection, localipc.HumanInteractions)
			m := w.coreModel
			root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 9)
			stream := tuiReplyRoot(t, m, w.peer, m.Init(), root)
			sub := tuiSubscribe(t, w.peer, tuiTreeA, 9, 9)
			if kind == "damaged" {
				tuiStep(t, m, tuiSelectionSlash(m, "/skills"))
				tuiViewContains(t, m, coreSlashUnavailable)
				tuiPress(m, tea.KeyEscape)
			}
			m.input.SetValue("normal draft")
			tuiSelectionCtrl(m, 'l')
			tuiViewContains(t, m, "本地候选不可用", "手输 provider/model", "指定 native")
			stream = w.event(t, stream, sub, tuiDriverEvent(t, tuiTreeA, tuiRun1, 10, driver.Event{Type: "delta", Text: "live response"}))
			tuiViewContains(t, m, "live response", "本地候选不可用")

			pending := localipc.Pending{TaskID: tuiTreeA, Kind: localipc.ApprovalKind, ID: "11"}
			tuiInteractionEvent(t, w.peer, sub, 11, "interaction.requested", pending)
			stream = tuiStep(t, m, stream)
			if m.modelPicker == nil || m.panelMode == coreInteractionPanel {
				t.Fatal("a live interaction stole model picker focus")
			}
			detail := tuiInteractionDetail(pending)
			ask := tuiPress(m, tea.KeyF6)
			m.Update(tuiInteractionReply(t, w.peer, ask, detail.InteractionParams, detail))
			if m.modelPicker != nil || m.panelMode != coreInteractionPanel {
				t.Fatal("F6 did not replace the model picker with the interaction card")
			}
			tuiPress(m, tea.KeyUp)
			answer := tuiPress(m, tea.KeyEnter)
			req := tuiRequest(t, w.peer, "answer_approval")
			if req.Params != (localipc.ApprovalParams{TreeID: tuiTreeA, TaskID: tuiTreeA, ApprovalID: "11", Decision: "allow"}) {
				t.Fatalf("approval params = %+v", req.Params)
			}
			tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.Empty{}})
			tuiStep(t, m, answer)
			tuiInteractionEvent(t, w.peer, sub, 12, "interaction.answered", pending)
			stream = tuiStep(t, m, stream)
			w.event(t, stream, sub, tuiEvent(t, tuiTreeA, 13, "run.finished", map[string]string{"run_id": tuiRun1, "state": "completed"}))
			write := tuiPress(m, tea.KeyEnter)
			start := w.startRequest(t, localipc.StartTurnParams{SessionID: new(tuiTreeA), Input: "normal draft"})
			tuiSend(t, w.peer, localipc.Error{RequestID: start.RequestID, Code: "run_busy"})
			tuiStep(t, m, write)

			for _, ref := range []string{"p/", "p/ model", "p/model ", " p/model"} {
				tuiSelectionSlash(m, "/model "+ref)
				tuiViewContains(t, m, "invalid_selection")
				if m.selections[tuiTreeA].model != nil || m.work != nil || w.starts.Load() != 1 {
					t.Fatalf("invalid slash reference %q was submitted or staged", ref)
				}
			}
			m.input.SetValue("keep this prompt")
			for _, ref := range []string{"p/", "p/ model", "p/\xff"} {
				tuiSelectionCtrl(m, 'l')
				tuiPress(m, tea.KeyEnter)
				m.Update(tea.PasteMsg{Content: ref})
				tuiPress(m, tea.KeyEnter)
				tuiViewContains(t, m, "invalid_selection")
				if m.modelPicker.editor == nil || m.selections[tuiTreeA].model != nil {
					t.Fatalf("invalid panel input %q left its editor or changed the staged model", ref)
				}
				tuiPress(m, tea.KeyEscape)
			}
			tuiSelectionCtrl(m, 'l')
			tuiPress(m, tea.KeyEnter)
			m.Update(tea.PasteMsg{Content: "unlisted/vendor/model"})
			tuiPress(m, tea.KeyEnter)
			tuiViewContains(t, m, "沿用当前 Driver · native", "下一轮 · native · unlisted/vendor/model")
			write = tuiPress(m, tea.KeyEnter)
			start = w.startRequest(t, localipc.StartTurnParams{SessionID: new(tuiTreeA), Input: "keep this prompt", Model: new("unlisted/vendor/model")})
			tuiSend(t, w.peer, localipc.Error{RequestID: start.RequestID, Code: "unknown_model"})
			tuiStep(t, m, write)
			tuiViewContains(t, m, "unknown_model", "下一轮 · native · unlisted/vendor/model")
		})
	}
}
