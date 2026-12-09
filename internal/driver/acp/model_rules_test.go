package acp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

const (
	modelConfigID = "inference/selector"
	otherModel    = "vendor/other"
	rulesCap      = `{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"systemPrompt":{}}}}`
)

func asJSON(value any) json.RawMessage {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return data
}

func selector(current string, values any) map[string]any {
	return map[string]any{
		"id": modelConfigID, "category": "model", "name": "Model", "type": "select",
		"currentValue": current, "options": values,
	}
}

func option(value, name string) map[string]string {
	return map[string]string{"value": value, "name": name}
}

func flatOptions(current string) json.RawMessage {
	return asJSON([]any{selector(current, []any{option(otherModel, "Other"), option(testModel, "Target")})})
}

func kimiModeOptions(model, id, category, current string) json.RawMessage {
	mode := map[string]any{
		"id": id, "name": "Mode", "type": "select", "currentValue": current,
		"options": []any{option("default", "Default"), option("auto", "Auto"), option("yolo", "YOLO")},
	}
	if category != "" {
		mode["category"] = category
	}
	return asJSON([]any{selector(model, []any{option(otherModel, "Other"), option(testModel, "Target")}), mode})
}

func kimiModeState(current string) map[string]any {
	return map[string]any{
		"currentModeId":  current,
		"availableModes": []map[string]string{{"id": "default", "name": "Default"}, {"id": "auto", "name": "Auto"}},
	}
}

func bindingResult(ref string, options json.RawMessage) json.RawMessage {
	result := map[string]any{}
	if ref != "" {
		result["sessionId"] = ref
	}
	if options != nil {
		result["configOptions"] = options
	}
	return asJSON(result)
}

func turnScenario(mode string) scenario {
	return scenario{Turn: mode, SessionResult: bindingResult(opaqueRef, flatOptions(testModel))}
}

func TestKimiRejectsNonDefaultPermissionModeAtBinding(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		modes        map[string]any
		options      json.RawMessage
	}{
		{"new mode state", "session/new", kimiModeState("auto"), flatOptions(testModel)},
		{"resume mode category", "session/resume", nil, kimiModeOptions(testModel, "permissions", "mode", "yolo")},
		{"load mode ID", "session/load", nil, kimiModeOptions(testModel, "mode", "", "auto")},
		{"conflicting mode representations", "session/new", kimiModeState("default"), kimiModeOptions(testModel, "mode", "mode", "yolo")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := turnScenario("script")
			ref := opaqueRef
			result := map[string]any{"configOptions": tc.options}
			if tc.method == "session/new" {
				ref = ""
				result["sessionId"] = opaqueRef
			}
			if tc.method == "session/load" {
				s.InitializeResult = json.RawMessage(loadOnly)
			}
			if tc.modes != nil {
				result["modes"] = tc.modes
			}
			s.SessionResult = asJSON(result)
			f := namedKimi(t, newFixture(t, s))
			d := f.backend().WithVerifiedRuleFreeRef(ref)
			var h driver.Handle
			var err error
			if ref == "" {
				h, err = d.Open(t.Context(), f.spec(ref))
			} else {
				h, err = d.Resume(t.Context(), ref, f.spec(ref))
			}
			requireFailure(t, h, err, errPermissionMode, tc.method)
			f.requests(t, "initialize", tc.method)
		})
	}
}

func TestKimiRequiresDefaultModeBeforePrompt(t *testing.T) {
	t.Run("missing mode evidence", func(t *testing.T) {
		f := namedKimi(t, newFixture(t, turnScenario("script")))
		h := f.open(t, t.Context())
		text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: unexpectedFixtureApproval})
		assertTurnError(t, text, err, errPermissionMode)
		requireTreeClose(t, h)
		f.requests(t, "initialize", "session/new")
	})
	t.Run("binding mode notification preserved", func(t *testing.T) {
		s := turnScenario("script")
		s.BindingUpdates = []json.RawMessage{asJSON(map[string]any{
			"sessionUpdate": "current_mode_update",
			"currentModeId": kimiDefaultMode,
		})}
		f := namedKimi(t, newFixture(t, s))
		h := f.open(t, t.Context())
		if _, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: unexpectedFixtureApproval}); err != nil {
			t.Fatal(err)
		}
		requireTreeClose(t, h)
		f.requests(t, "initialize", "session/new", "session/prompt")
	})
}

func TestKimiChecksPermissionModeThroughModelSetter(t *testing.T) {
	options := func(model, mode string) json.RawMessage {
		if mode == "" {
			return flatOptions(model)
		}
		return kimiModeOptions(model, "mode", "mode", mode)
	}
	for _, tc := range []struct {
		name, binding, final, notice string
		valid                        bool
	}{
		{name: "default retained", binding: "default", final: "default", notice: "default", valid: true},
		{name: "setter response confirms mode", final: "default", valid: true},
		{name: "setter notification confirms mode", notice: "default", valid: true},
		{name: "model-only update preserves mode", binding: "default", valid: true},
		{name: "setter response drift", binding: "default", final: "yolo", notice: "default"},
		{name: "setter notification drift", binding: "default", final: "default", notice: "auto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := turnScenario("script")
			s.SessionResult = bindingResult(opaqueRef, options(otherModel, tc.binding))
			s.SetResult = bindingResult("", options(testModel, tc.final))
			s.SetNotice = options(testModel, tc.notice)
			f := namedKimi(t, newFixture(t, s))
			h := f.open(t, t.Context())
			text, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: unexpectedFixtureApproval})
			methods := []string{"initialize", "session/new", "session/set_config_option"}
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
				methods = append(methods, "session/prompt")
			} else {
				assertTurnError(t, text, err, errPermissionMode)
			}
			requireTreeClose(t, h)
			f.requests(t, methods...)
		})
	}
}

func TestModelSelectorAndSetterEvidence(t *testing.T) {
	grouped := func(current string) json.RawMessage {
		return asJSON([]any{selector(current, []any{
			map[string]any{"group": "group/1", "name": "One", "options": []any{option(otherModel, "Other")}},
			map[string]any{"group": "group/2", "name": "Two", "options": []any{option(testModel, "Target")}},
		})})
	}
	for _, tc := range []struct {
		name, setter string
		start, reply json.RawMessage
		set, valid   bool
	}{
		{name: "flat already selected", start: flatOptions(testModel), valid: true},
		{name: "grouped already selected", start: grouped(testModel), valid: true},
		{name: "flat notification then full response", start: flatOptions(otherModel), reply: flatOptions(testModel), set: true, valid: true},
		{name: "grouped setter", start: grouped(otherModel), reply: grouped(testModel), set: true, valid: true},
		{name: "notification plus wrong response ID and empty response", start: flatOptions(otherModel), setter: "wrong-id", set: true},
		{name: "notification plus wrong effective value", start: flatOptions(otherModel), reply: flatOptions(otherModel), set: true},
		{name: "notification plus RPC error", start: flatOptions(otherModel), setter: "rpc-error", set: true},
		{name: "different response selector", start: flatOptions(otherModel), reply: json.RawMessage(strings.ReplaceAll(string(flatOptions(testModel)), modelConfigID, "other/id")), set: true},
		{name: "response omits target from candidates", start: flatOptions(otherModel), reply: asJSON([]any{selector(testModel, []any{option(otherModel, "Other")})}), set: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := turnScenario("script")
			s.SessionResult, s.Setter, s.SetNotice = bindingResult(opaqueRef, tc.start), tc.setter, flatOptions(testModel)
			s.SetResult = bindingResult("", tc.reply)
			s.Updates = []json.RawMessage{messageChunk("agent_message_chunk", "OK")}
			f := newFixture(t, s)
			h := f.open(t, t.Context())
			text, err := h.RunTurn(t.Context(), "question", driver.TurnOptions{Approve: unexpectedFixtureApproval})
			methods := []string{"initialize", "session/new"}
			if tc.set {
				methods = append(methods, "session/set_config_option")
			}
			if tc.valid {
				methods = append(methods, "session/prompt")
				if err != nil || text != "OK" {
					t.Fatalf("RunTurn = %q, %v", text, err)
				}
			} else {
				assertTurnError(t, text, err, driver.ModelUnavailable)
			}
			requireTreeClose(t, h)
			reqs := f.requests(t, methods...)
			if tc.set {
				requireParams(t, reqs[2].Params, map[string]string{"sessionId": opaqueRef, "configId": modelConfigID, "value": testModel})
			}
			f.checkExited(t)
		})
	}
}

func TestInvalidModelChoicesMakeNoReceiptOrPrompt(t *testing.T) {
	target := option(testModel, "Target")
	other := option(otherModel, "Other")
	group := func(id string, items ...any) map[string]any {
		return map[string]any{"group": id, "name": "Group", "options": items}
	}
	cfg := selector(testModel, []any{target})
	change := func(field string, value any) map[string]any {
		result := selector(testModel, []any{target})
		result[field] = value
		return result
	}
	for _, tc := range []struct {
		name string
		rows any
	}{
		{"display name trap", []any{selector(otherModel, []any{option(otherModel, testModel)})}},
		{"case fold trap", []any{selector(strings.ToUpper(testModel), []any{option(strings.ToUpper(testModel), testModel)})}},
		{"missing target", []any{selector(otherModel, []any{other})}},
		{"cross-group duplicate value", []any{selector(testModel, []any{group("first", target), group("second", target)})}},
		{"flat duplicate value", []any{selector(testModel, []any{target, target})}},
		{"duplicate group", []any{selector(testModel, []any{group("one", target), group("one", other)})}},
		{"mixed shapes", []any{selector(testModel, []any{target, group("one", other)})}},
		{"duplicate model selector", []any{cfg, change("id", "second")}},
		{"duplicate config ID", []any{cfg, change("category", "thought_level")}},
		{"wrong category type", []any{change("category", 7)}},
		{"wrong selector type", []any{change("type", "boolean")}},
		{"wrong selector ID type", []any{change("id", 7)}},
		{"wrong current value type", []any{change("currentValue", nil)}},
		{"wrong option value type", []any{change("options", []any{target, map[string]any{"value": 7, "name": "Other"}})}},
		{"wrong option name type", []any{change("options", []any{map[string]any{"value": testModel, "name": 7}})}},
		{"wrong group ID type", []any{change("options", []any{map[string]any{"group": 1, "name": "Group", "options": []any{target}}})}},
		{"wrong group name type", []any{change("options", []any{map[string]any{"group": "g", "name": nil, "options": []any{target}}})}},
		{"wrong options type", []any{change("options", "target")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := turnScenario("script")
			s.SessionResult = bindingResult(opaqueRef, asJSON(tc.rows))
			s.InitializeResult = json.RawMessage(rulesCap)
			f := newFixture(t, s)
			d := f.backend()
			d.fixtureRules.appendNew = true
			spec := f.spec("")
			spec.Rules = rulesBundle("system rules")
			h := bindTestTurn(t, d, spec)
			requireTurnRejected(t, h, driver.ModelUnavailable)
			requireTreeClose(t, h)
			f.requests(t, "initialize", "session/new")
		})
	}
}

func TestModelDriftSealsTextBeforeEndTurn(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts json.RawMessage
	}{
		{"changed value", flatOptions(otherModel)},
		{"selector disappeared", json.RawMessage(`[]`)},
		{"ambiguous selection", asJSON([]any{
			selector(testModel, []any{option(testModel, "Target")}),
			map[string]any{"id": "another", "name": "Model", "category": "model", "type": "select",
				"currentValue": testModel, "options": []any{option(testModel, "Target")}},
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := turnScenario("gated")
			s.Updates = []json.RawMessage{messageChunk("agent_message_chunk", "prefix")}
			s.Tail = []json.RawMessage{
				asJSON(map[string]any{"sessionUpdate": "config_option_update", "configOptions": tc.opts}),
				messageChunk("agent_message_chunk", "after drift"),
			}
			f := newFixture(t, s)
			h := f.open(t, t.Context())
			stdin := auditStdin(h)
			events := make(chan driver.Event, 4)
			result := runAsync(h, t.Context(), "question", driver.TurnOptions{Emit: func(e driver.Event) { events <- e }})
			if event := waitForResult(t, events); event.Text != "prefix" {
				t.Fatalf("first event = %+v", event)
			}
			f.releaseGate(t)
			got := waitForResult(t, result)
			if got.text != "prefix" || !errors.Is(got.err, driver.ModelUnavailable) || len(events) != 0 {
				t.Fatalf("drifting turn = %+v, additional events %d", got, len(events))
			}
			requireTreeClose(t, h)
			if stdin.frames.Load() != 2 || stdin.cancels.Load() != 1 {
				t.Fatal("model drift did not write exactly one complete cancel after the prompt")
			}
			f.protocolFaultRequests(t)
		})
	}
}

func TestResumeRechecksModelFromFinalResponse(t *testing.T) {
	for _, tc := range []struct {
		name, final string
		load        bool
	}{
		{"resume empty object", `{}`, false},
		{"resume null configOptions", `{"configOptions":null}`, false},
		{"load configOptions omitted after matching history", `{}`, true},
		{"load null configOptions after matching history", `{"configOptions":null}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := turnScenario("script")
			s.SessionResult = json.RawMessage(tc.final)
			method := "session/resume"
			if tc.load {
				s.InitializeResult = json.RawMessage(loadOnly)
				s.Bind, s.HistoryModel = "history", flatOptions(testModel)
				method = "session/load"
			}
			f := newFixture(t, s)
			h := bindTestTurn(t, f.backend(), f.spec(opaqueRef))
			requireTurnRejected(t, h, driver.ModelUnavailable)
			requireTreeClose(t, h)
			f.requests(t, "initialize", method)
		})
	}
}

func TestEarlyNewSessionUpdateOwnership(t *testing.T) {
	for _, ref := range []string{opaqueRef, "other/new/session"} {
		t.Run(ref, func(t *testing.T) {
			s := turnScenario("script")
			s.EarlyRef = ref
			f := newFixture(t, s)
			h, err := f.backend().Open(t.Context(), f.spec(""))
			if ref != opaqueRef {
				requireFailure(t, h, err, errSessionUpdateID, "session/new")
				f.requests(t, "initialize", "session/new")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			_, err = h.RunTurn(t.Context(), "input", driver.TurnOptions{Approve: unexpectedFixtureApproval, Emit: func(driver.Event) { t.Error("projected the early notification") }})
			if err != nil {
				t.Fatal(err)
			}
			requireTreeClose(t, h.(*Handle))
			f.requests(t, "initialize", "session/new", "session/prompt")
		})
	}
}

func rulesBundle(text string) driver.RuleBundle {
	digest := sha256.Sum256([]byte(text))
	return driver.NewRuleBundle(text, driver.RuleSummary{SHA256: hex.EncodeToString(digest[:])})
}

func bindTestTurn(t *testing.T, d Driver, spec driver.TurnSpec) *Handle {
	t.Helper()
	var h driver.Handle
	var err error
	if spec.Selection.BackendRef == "" {
		h, err = d.Open(t.Context(), spec)
	} else {
		h, err = d.Resume(t.Context(), spec.Selection.BackendRef, spec)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	return h.(*Handle)
}

func TestRuleDeliveryReplacesAndClearsAcrossProcesses(t *testing.T) {
	t.Run("resume", func(t *testing.T) { testRuleSequence(t, false) })
	t.Run("load", func(t *testing.T) { testRuleSequence(t, true) })
}

func testRuleSequence(t *testing.T, load bool) {
	t.Helper()
	s := turnScenario("script")
	s.InitializeResult, s.Rules = json.RawMessage(rulesCap), "replace"
	resume := "session/resume"
	if load {
		s.InitializeResult = json.RawMessage(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"systemPrompt":{}}}}`)
		resume = "session/load"
	}
	f := newFixture(t, s)
	d := f.backend()
	d.fixtureRules = ruleDelivery{appendNew: true, replaceOnResume: true, clearOnResume: true}
	ref := ""
	for i, rule := range []string{"system A α\nwith line", "system A α\nwith line", "system B 🛰", ""} {
		before := len(f.events(t))
		if ref != "" {
			s.SessionResult = bindingResult("", flatOptions(testModel))
			writeJSON(t, filepath.Join(f.workspace, "scenario.json"), s)
		}
		spec := f.spec(ref)
		spec.Rules = rulesBundle(rule)
		h := bindTestTurn(t, d, spec)
		opts := driver.TurnOptions{Approve: unexpectedFixtureApproval}
		receipts := 0
		opts.RulesApplied = func(hash string) error {
			receipts++
			if hash != spec.Rules.SHA256() {
				t.Errorf("turn %d receipt hash = %s", i, hash)
			}
			for _, event := range f.events(t)[before:] {
				if event.Kind == "inference" {
					t.Error("inference preceded the rules receipt")
				}
			}
			return nil
		}
		if _, err := h.RunTurn(t.Context(), turnInput, opts); err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
		wantReceipts := 1
		if rule == "" {
			wantReceipts = 0
		}
		if receipts != wantReceipts || h.Ref() != opaqueRef {
			t.Fatalf("turn %d: receipts %d, ref %q", i, receipts, h.Ref())
		}
		requireTreeClose(t, h)
		f.checkExited(t)
		events := f.events(t)[before:]
		var lifecycle, prompt []wireMessage
		var inference []string
		method := resume
		if ref == "" {
			method = "session/new"
		}
		for _, event := range events {
			switch {
			case event.Kind == "recv" && event.Message.Method == method:
				lifecycle = append(lifecycle, event.Message)
			case event.Kind == "recv" && event.Message.Method == "session/prompt":
				prompt = append(prompt, event.Message)
			case event.Kind == "inference":
				inference = append(inference, event.Detail)
			case event.Kind == "fixture-error":
				t.Fatal(event.Detail)
			}
		}
		if len(lifecycle) != 1 || len(prompt) != 1 || len(inference) != 1 || inference[0] != rule {
			t.Fatalf("turn %d inference = %q, lifecycle = %d, prompt = %d", i, inference, len(lifecycle), len(prompt))
		}
		requireParams(t, lifecycle[0].Params, sessionParams{
			Cwd: f.workspace, SessionID: ref,
			SystemPrompt: &systemPrompt{Mode: "append", Content: [1]textBlock{{Type: "text", Text: rule}}},
		})
		assertPromptParams(t, prompt[0], opaqueRef)
		ref = h.Ref()
	}
}

func TestRuleDeliveryFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name, mode, init, rule string
		path                   ruleDelivery
		kimi, cold, seed       bool
	}{
		{name: "advertised but deferred replacement", mode: "defer-replacement", init: rulesCap, rule: "B", path: ruleDelivery{appendNew: true}, seed: true},
		{name: "empty retains old instructions", mode: "retain-on-empty", init: rulesCap, path: ruleDelivery{appendNew: true, replaceOnResume: true}, seed: true},
		{name: "cold empty resume", mode: "replace", init: rulesCap, path: ruleDelivery{appendNew: true, replaceOnResume: true, clearOnResume: true}, cold: true},
		{name: "kimi runtime escalates static capability", mode: "replace", init: rulesCap, rule: "A", path: ruleDelivery{appendNew: true}, kimi: true},
		{name: "verified path without runtime marker", mode: "replace", init: resumeOnly, rule: "A", path: ruleDelivery{appendNew: true}},
		{name: "verified path with null runtime marker", mode: "replace", init: `{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"systemPrompt":null}}}`, rule: "A", path: ruleDelivery{appendNew: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := turnScenario("script")
			s.InitializeResult, s.Rules = json.RawMessage(tc.init), tc.mode
			if tc.kimi {
				s.SessionResult = bindingResult(opaqueRef, kimiModeOptions(testModel, "mode", "mode", kimiDefaultMode))
			}
			f := newFixture(t, s)
			if tc.kimi {
				f = namedKimi(t, f)
			}
			d := f.backend()
			d.fixtureRules = tc.path
			ref, method := "", "session/new"
			if tc.seed {
				spec := f.spec("")
				spec.Rules = rulesBundle("A")
				h := bindTestTurn(t, d, spec)
				if _, err := h.RunTurn(t.Context(), turnInput, driver.TurnOptions{Approve: unexpectedFixtureApproval, RulesApplied: func(string) error { return nil }}); err != nil {
					t.Fatal(err)
				}
				requireTreeClose(t, h)
				f.requests(t, "initialize", "session/new", "session/prompt")
				f.checkExited(t)
				if err := os.Remove(filepath.Join(f.workspace, "events.jsonl")); err != nil {
					t.Fatal(err)
				}
				ref = h.Ref()
			}
			if tc.cold {
				ref = opaqueRef
			}
			if ref != "" {
				method = "session/resume"
				s.SessionResult = bindingResult("", flatOptions(testModel))
				writeJSON(t, filepath.Join(f.workspace, "scenario.json"), s)
			}
			spec := f.spec(ref)
			spec.Rules = rulesBundle(tc.rule)
			h := bindTestTurn(t, d, spec)
			requireTurnRejected(t, h, driver.RulesError)
			requireTreeClose(t, h)
			reqs := f.requests(t, "initialize", method)
			requireParams(t, reqs[1].Params, sessionParams{Cwd: f.workspace, SessionID: ref})
			if tc.seed {
				data, err := os.ReadFile(filepath.Join(f.workspace, "system-prompt.txt"))
				if err != nil || string(data) != "A" {
					t.Fatalf("fixture's effective rule = %q, %v", data, err)
				}
			}
		})
	}
}

func namedKimi(t *testing.T, f fixture) fixture {
	t.Helper()
	writeJSON(t, filepath.Join(f.configDir, providerconfig.Filename), map[string]any{
		"model": "work/" + testModel,
		"provider": map[string]map[string]string{
			"work": {"driver": ID, "executable": fixtureBinary, "acp_profile": "kimi-code"},
		},
	})
	snapshot, err := providerconfig.LoadSnapshot(f.configDir)
	if err != nil {
		t.Fatal(err)
	}
	f.instance, err = snapshot.OfficialInstance(ID, "work")
	if err != nil {
		t.Fatal(err)
	}
	profile, known := agentenv.DescribeACPProfile(f.instance.ACPProfile())
	if !known || profile.Version != "2.9.1" || profile.Capabilities.SystemPromptAppend {
		t.Fatalf("unexpected locked profile: %+v", profile)
	}
	return f
}

func TestKimiEmptyRulesOnVerifiedNewAndResume(t *testing.T) {
	s := turnScenario("script")
	s.Rules = "replace"
	s.SessionResult = asJSON(wireObject{
		"sessionId": opaqueRef, "modes": kimiModeState(kimiDefaultMode), "configOptions": flatOptions(testModel),
	})
	f := namedKimi(t, newFixture(t, s))
	d := f.backend()
	h := bindTestTurn(t, d, f.spec(""))
	opts := driver.TurnOptions{Approve: unexpectedFixtureApproval, RulesApplied: func(string) error {
		t.Error("empty bundle issued a rules receipt")
		return nil
	}}
	if _, err := h.RunTurn(t.Context(), turnInput, opts); err != nil {
		t.Fatal(err)
	}
	requireTreeClose(t, h)
	reqs := f.requests(t, "initialize", "session/new", "session/prompt")
	requireParams(t, reqs[1].Params, sessionParams{Cwd: f.workspace})
	f.checkExited(t)
	if err := os.Remove(filepath.Join(f.workspace, "events.jsonl")); err != nil {
		t.Fatal(err)
	}
	s.SessionResult = bindingResult("", kimiModeOptions(testModel, "mode", "mode", kimiDefaultMode))
	writeJSON(t, filepath.Join(f.workspace, "scenario.json"), s)
	h = bindTestTurn(t, d, f.spec(h.Ref()))
	if _, err := h.RunTurn(t.Context(), turnInput, opts); err != nil {
		t.Fatal(err)
	}
	requireTreeClose(t, h)
	reqs = f.requests(t, "initialize", "session/resume", "session/prompt")
	requireParams(t, reqs[1].Params, sessionParams{Cwd: f.workspace, SessionID: h.Ref()})
}

func TestRuleReceiptGatesPromptAfterModelConfirmation(t *testing.T) {
	for _, mode := range []string{"success", "missing", "error", "unknown", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			s := turnScenario("script")
			s.InitializeResult = json.RawMessage(rulesCap)
			s.SessionResult = bindingResult(opaqueRef, flatOptions(otherModel))
			s.SetResult = bindingResult("", flatOptions(testModel))
			f := newFixture(t, s)
			d := f.backend()
			d.fixtureRules.appendNew = true
			spec := f.spec("")
			spec.Rules = rulesBundle("A")
			h := bindTestTurn(t, d, spec)
			work, cancel := context.WithCancel(t.Context())
			defer cancel()
			opts := driver.TurnOptions{Approve: unexpectedFixtureApproval}
			var calls atomic.Int32
			if mode != "missing" {
				opts.RulesApplied = func(hash string) error {
					calls.Add(1)
					if hash != spec.Rules.SHA256() {
						t.Errorf("receipt hash = %q", hash)
					}
					events := f.events(t)
					last := events[len(events)-1]
					if last.Kind != "recv" || last.Message.Method != "session/set_config_option" {
						t.Errorf("unexpected last wire event before rules receipt: %+v", last)
					}
					switch mode {
					case "error":
						return errors.New("append failed")
					case "unknown":
						return errors.New("append outcome unknown")
					case "cancelled":
						cancel()
					}
					return nil
				}
			}
			text, err := h.RunTurn(work, turnInput, opts)
			methods := []string{"initialize", "session/new", "session/set_config_option"}
			switch mode {
			case "success":
				if err != nil {
					t.Fatal(err)
				}
				methods = append(methods, "session/prompt")
			case "cancelled":
				assertTurnError(t, text, err, context.Canceled)
			default:
				assertTurnError(t, text, err, driver.RulesError)
			}
			var wantCalls int32 = 1
			if mode == "missing" {
				wantCalls = 0
			}
			if calls.Load() != wantCalls {
				t.Fatalf("receipt calls = %d, want %d", calls.Load(), wantCalls)
			}
			requireTreeClose(t, h)
			f.requests(t, methods...)
		})
	}
}

func TestCancellationWhileRuleReceiptIsInFlight(t *testing.T) {
	s := turnScenario("script")
	s.InitializeResult = json.RawMessage(rulesCap)
	f := newFixture(t, s)
	d := f.backend()
	d.fixtureRules.appendNew = true
	spec := f.spec("")
	spec.Rules = rulesBundle("A")
	h := bindTestTurn(t, d, spec)
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	work, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	done := runAsync(h, work, turnInput, driver.TurnOptions{RulesApplied: func(string) error {
		close(entered)
		<-release
		return nil
	}})
	waitForResult(t, entered)
	at := time.Now()
	cancel(driver.Cancellation{At: at, Cause: context.Canceled})
	got := waitForResult(t, done)
	requireCancellation(t, got.err, at)
	requireTreeClose(t, h)
	f.requests(t, "initialize", "session/new")
	f.checkExited(t)
}
