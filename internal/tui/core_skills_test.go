package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/core"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/skillcatalog"
)

const tuiSkillsProvider = "http://127.0.0.1:1"

func tuiSkillsWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func tuiSkillsConfig(t *testing.T, dir, file, endpoint, providerType, chat string) {
	t.Helper()
	config := fmt.Sprintf(`{"model":"fixture/one","provider":{"fixture":{"type":%q,
		"options":{"baseURL":%q,"apiKey":"test-api-key"},"models":{"one":{}}}},"chat":%s}`, providerType, endpoint, chat)
	tuiSkillsWrite(t, filepath.Join(dir, file), config)
}

func tuiSkillsFile(t *testing.T, root, id, description, body string) {
	t.Helper()
	tuiSkillsWrite(t, filepath.Join(root, id, skillcatalog.SkillFileName), "---\nname: Fixture\ndescription: "+description+"\n---\n"+body)
}

func tuiSkillsDraft(m *coreModel, draft string) tea.Cmd {
	m.input.Reset()
	_, cmd := m.Update(tea.PasteMsg{Content: draft})
	return cmd
}

func tuiSkillsNames(items []coreSlashCandidate) []string {
	var names []string
	for _, item := range items {
		names = append(names, item.name)
	}
	return names
}

func tuiSkillsNoWrites(t *testing.T, roots ...string) {
	t.Helper()
	state := func() map[string]string {
		paths := make(map[string]string)
		for _, root := range roots {
			err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if entry.IsDir() {
					paths[path] = "directory"
					return nil
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				paths[path] = info.ModTime().String() + "\n" + string(data)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		return paths
	}
	before := state()
	t.Cleanup(func() {
		if after := state(); !reflect.DeepEqual(after, before) {
			t.Fatal("candidate operations changed the fixture directories")
		}
	})
}

func TestCoreTUISkillsMetadataAndDiagnostics(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	user := filepath.Join(config, "skills")
	project := filepath.Join(workspace, ".starscode", "skills")
	tuiSkillsConfig(t, config, providerconfig.Filename, tuiSkillsProvider, "claude",
		`{"commands":{"base-only":{"template":"base template"}}}`)
	tuiSkillsConfig(t, config, providerconfig.LocalFilename, tuiSkillsProvider, "claude",
		`{"commands":{"local-only":{"template":"TEMPLATE PRIVATE","description":"local template description"}}}`)
	tuiSkillsConfig(t, filepath.Dir(project), providerconfig.LocalFilename, tuiSkillsProvider, "claude",
		`{"commands":{"project-only":{"template":"project template"}}}`)
	tuiSkillsFile(t, user, "shared", "shadowed user entry", "shadowed body")
	tuiSkillsFile(t, project, "shared", "project override", "PROJECT BODY PRIVATE")
	oversize := strings.Repeat("BODY PRIVATE\n", 90_000)
	tuiSkillsFile(t, user, "alpha", "metadata before an oversized body", oversize)
	tuiSkillsWrite(t, filepath.Join(user, "alpha", "linked.txt"), "LINKED PRIVATE\n"+oversize)
	tuiSkillsFile(t, user, "z-last", "user fallback", "")
	tuiSkillsWrite(t, filepath.Join(project, "z-last", skillcatalog.SkillFileName), "---\nno colon here\n---")
	tuiSkillsNoWrites(t, config, workspace)

	w := tuiOpenSelectionWire(t, CoreTarget{}, config, true)
	m := w.coreModel
	m.cfg.Workspace = workspace
	m.Init()
	cmd := tuiSelectionSlash(m, "/model fixture/one")
	if target := m.selections[""].model; cmd != nil || target == nil || target.driverID != driver.NativeID {
		t.Fatal("an HTTP Claude provider must stage a Native model")
	}
	tuiStep(t, m, tuiSkillsDraft(m, "/local"))
	tuiViewContains(t, m, "/local-only · 自定义命令 · local template description")
	for _, draft := range []string{"/base", "/project"} {
		tuiSkillsDraft(m, draft)
		if matches, _ := m.slashMatches(); len(matches) != 0 {
			t.Fatalf("%s is outside the selected config but matched %+v", draft, matches)
		}
	}
	tuiStep(t, m, tuiSelectionSlash(m, "/skills"))
	tuiViewContains(t, m, "/alpha · 用户技能", "/shared · 项目技能 · project override",
		"/z-last · 用户技能 · user fallback", "技能未加载")
	if diagnostics := m.slash.catalog.diagnostics; len(diagnostics) != 1 || !strings.Contains(diagnostics[0], "invalid frontmatter") {
		t.Fatalf("skill diagnostics = %v", diagnostics)
	}
	want := []string{"/alpha", "/shared", "/z-last"}
	if got := tuiSkillsNames(m.slash.catalog.skills); !slices.Equal(got, want) {
		t.Fatalf("skill IDs = %v, want %v", got, want)
	}
	if view := m.View().Content; strings.Contains(view, "shadowed user entry") ||
		strings.Contains(view, "PRIVATE") || strings.Contains(view, "test-api-key") {
		t.Fatal("the directory included overridden metadata or non-candidate data")
	}
	if w.starts.Load() != 0 {
		t.Fatal("browsing started a turn")
	}
	catalog, _ := skillcatalog.Discover([]skillcatalog.Root{{Path: user, Source: skillcatalog.SourceUser}})
	if _, err := catalog.Read("alpha"); !errors.Is(err, skillcatalog.ErrInvalidSkill) {
		t.Fatalf("oversized body was expected to fail a full read: %v", err)
	}
	if _, err := catalog.ReadLinked("alpha", "linked.txt"); !errors.Is(err, skillcatalog.ErrInvalidSkill) {
		t.Fatalf("oversized linked file was expected to fail a full read: %v", err)
	}

	empty := t.TempDir()
	missingRoot := filepath.Join(empty, ".starscode", "skills")
	withoutProject := readCoreSlashCatalog(config, empty, skillcatalog.Discover)
	if len(withoutProject.diagnostics) != 0 || len(withoutProject.skills) != 3 {
		t.Fatalf("missing project root affected the healthy user catalog: %+v", withoutProject)
	}
	if _, err := os.Stat(missingRoot); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing skill root changed: %v", err)
	}
	tuiSkillsWrite(t, missingRoot, "regular file in place of a directory")
	brokenRoot := readCoreSlashCatalog(config, empty, skillcatalog.Discover)
	if len(brokenRoot.diagnostics) != 1 || len(brokenRoot.skills) != 3 ||
		!slices.Contains(tuiSkillsNames(brokenRoot.candidates), "/local-only") {
		t.Fatalf("unreadable root lost the healthy user catalog or templates: %+v", brokenRoot)
	}

	// When both "code" and "code review" exist, /skills lists both while
	// slash completion excludes the shadowed multi-word skill.
	shadowedWork := t.TempDir()
	shadowedRoot := filepath.Join(shadowedWork, ".starscode", "skills")
	tuiSkillsFile(t, shadowedRoot, "code", "single-word skill", "code body")
	tuiSkillsFile(t, shadowedRoot, "code review", "shadowed multi-word skill", "code review body")
	shadowedCatalog := readCoreSlashCatalog(config, shadowedWork, skillcatalog.Discover)
	if names := tuiSkillsNames(shadowedCatalog.skills); !slices.Contains(names, "/code") || !slices.Contains(names, "/code review") {
		t.Fatalf("/skills should still list both skills, got %v", names)
	}
	if names := tuiSkillsNames(shadowedCatalog.candidates); !slices.Contains(names, "/code") || slices.Contains(names, "/code review") {
		t.Fatalf("completion must exclude multi-word skill shadowed by first-word skill, got %v", names)
	}
}

func TestCoreTUISkillsDisabledOrUnavailable(t *testing.T) {
	var connections atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		connections.Add(1)
		http.Error(w, "unexpected model request", http.StatusBadRequest)
	}))
	t.Cleanup(provider.Close)

	t.Run("disabled", func(t *testing.T) {
		config, workspace := t.TempDir(), t.TempDir()
		tuiSkillsConfig(t, config, providerconfig.Filename, provider.URL, "",
			`{"skills":{"enabled":false},"commands":{"review":{"template":"hidden template","description":"available template"}}}`)
		for _, root := range []string{filepath.Join(config, "skills"), filepath.Join(workspace, ".starscode", "skills")} {
			tuiSkillsWrite(t, filepath.Join(root, "bad", skillcatalog.SkillFileName), "invalid metadata")
		}
		tuiSkillsNoWrites(t, config, workspace)
		scans := 0
		result := readCoreSlashCatalog(config, workspace, func(roots []skillcatalog.Root) (*skillcatalog.Catalog, []skillcatalog.Diagnostic) {
			scans++
			return skillcatalog.Discover(roots)
		})
		if scans != 0 || result.err != nil || len(result.diagnostics) != 0 || result.skillsEnabled {
			t.Fatalf("disabled discovery: %d scans, %+v", scans, result)
		}
		w := tuiOpenSelectionWire(t, CoreTarget{}, config, true)
		m := w.coreModel
		m.cfg.Workspace = workspace
		m.Init()
		tuiStep(t, m, tuiSkillsDraft(m, "/rev"))
		tuiViewContains(t, m, "/review · 自定义命令 · available template")
		tuiPress(m, tea.KeyDown)
		tuiPress(m, tea.KeyEnter)
		if m.input.Value() != "/review" || w.starts.Load() != 0 {
			t.Fatal("selecting a template with file skills disabled failed or started a turn")
		}
		tuiStep(t, m, tuiSelectionSlash(m, "/skills"))
		tuiViewContains(t, m, "文件技能已禁用")
	})

	t.Run("missing snapshot", func(t *testing.T) {
		config := filepath.Join(t.TempDir(), "missing-config")
		w := tuiOpenSelectionWire(t, CoreTarget{}, config, true)
		w.cfg.Workspace = t.TempDir()
		w.Init()
		tuiStep(t, w.coreModel, tuiSkillsDraft(w.coreModel, "/rev"))
		tuiViewContains(t, w.coreModel, coreSlashUnavailable)
		if _, err := os.Stat(config); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("missing config directory changed: %v", err)
		}
	})

	t.Run("damaged snapshot and active Core", func(t *testing.T) {
		config, workspace := t.TempDir(), t.TempDir()
		tuiSkillsConfig(t, config, providerconfig.Filename, provider.URL, "", "{}")
		tuiSkillsWrite(t, filepath.Join(config, providerconfig.LocalFilename), "{")
		tuiSkillsNoWrites(t, config, workspace)
		w := tuiOpenSelectionWire(t, CoreTarget{TreeID: tuiTreeA}, config, true, localipc.HumanInteractions)
		m := w.coreModel
		m.cfg.Workspace = workspace
		root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 9)
		stream := tuiReplyRoot(t, m, w.peer, m.Init(), root)
		sub := tuiSubscribe(t, w.peer, tuiTreeA, 9, 9)
		load := tuiSkillsDraft(m, "/rev")
		stream = w.event(t, stream, sub, tuiDriverEvent(t, tuiTreeA, tuiRun1, 10, driver.Event{Type: "delta", Text: "live response"}))
		p := localipc.Pending{TaskID: tuiTreeA, Kind: localipc.QuestionKind, ID: "11"}
		tuiInteractionEvent(t, w.peer, sub, 11, "interaction.requested", p)
		stream = tuiStep(t, m, stream)
		tuiStep(t, m, load)
		tuiViewContains(t, m, "live response", coreSlashUnavailable)
		detail := tuiInteractionDetail(p)
		m.Update(tuiInteractionReply(t, w.peer, tuiPress(m, tea.KeyF6), detail.InteractionParams, detail))
		const answer = "still connected"
		m.Update(tea.PasteMsg{Content: answer})
		write := tuiPress(m, tea.KeyEnter)
		req := tuiRequest(t, w.peer, "answer_question")
		if want := (localipc.QuestionParams{TreeID: tuiTreeA, TaskID: tuiTreeA, QuestionID: p.ID, Answer: answer}); req.Params != want {
			t.Fatalf("answer = %+v, want %+v", req.Params, want)
		}
		tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.Empty{}})
		tuiStep(t, m, write)
		tuiInteractionEvent(t, w.peer, sub, 12, "interaction.answered", p)
		stream = tuiStep(t, m, stream)
		w.event(t, stream, sub, tuiEvent(t, tuiTreeA, 13, "run.finished", coreEventData{RunID: tuiRun1, State: "completed"}))
		const draft = "/review  中文  \nManual  "
		tuiSkillsDraft(m, draft)
		write = tuiPress(m, tea.KeyEnter)
		req = w.startRequest(t, localipc.StartTurnParams{SessionID: new(tuiTreeA), Input: draft})
		tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.StartTurnResult{TreeID: tuiTreeA, RunID: tuiRun2}})
		load = tuiStep(t, m, write)
		tuiReplyRoot(t, m, w.peer, load, tuiRoot(tuiTreeA, tuiRun2, "running", "", 14, 14))
		tuiSubscribe(t, w.peer, tuiTreeA, 14, 14)
		if w.starts.Load() != 1 || m.root.RunID != tuiRun2 {
			t.Fatal("damaged local config interfered with sending to the established Core")
		}
	})

	if got := connections.Load(); got != 0 {
		t.Fatalf("candidate operations contacted the provider %d times", got)
	}
}

func TestCoreTUISlashPrecedenceAndNativeInput(t *testing.T) {
	ctx := tuiTestContext(t)
	config, workspace := t.TempDir(), t.TempDir()
	providerInputs := make(chan string, 8)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		var input string
		for _, message := range payload.Messages {
			if message.Role == "user" {
				input = message.Content
			}
		}
		providerInputs <- input
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fixture reply\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(provider.Close)
	tuiSkillsConfig(t, config, providerconfig.Filename, provider.URL, "",
		`{"compaction":{"enabled":false},"task":{"enabled":false},"commands":{
			"review":{"template":"Template: $ARGUMENTS","description":"review template"},
			"rewrite":{"template":"Rewrite $0"}
		}}`)
	skills := filepath.Join(workspace, ".starscode", "skills")
	tuiSkillsFile(t, skills, "compact", "reserved by the TUI", "wrong compact body")
	tuiSkillsFile(t, skills, "review", "shadowed by the template", "wrong review body")
	tuiSkillsFile(t, skills, "code review", "skill with a space", "Native file body")
	runtimeSnapshot, err := providerconfig.LoadSnapshot(config)
	if err != nil {
		t.Fatal(err)
	}
	app, conn, err := core.StartEphemeral(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	starts := make(chan localipc.StartTurnParams, 8)
	c := tuiSessionClient(t, ctx, tuiWire{Conn: conn, write: func(frame localipc.Frame) bool {
		if req, ok := frame.(localipc.Request); ok && req.Method == "start_turn" {
			starts <- req.Params.(localipc.StartTurnParams)
		}
		return true
	}}, nil)
	m := tuiTestModel(t, ctx, CoreConfig{Client: c, ConfigDir: config, Workspace: workspace})
	m.Init()
	tuiStep(t, m, tuiSkillsDraft(m, "/comp"))
	if candidates, _ := m.slashMatches(); !slices.Equal(candidates, []coreSlashCandidate{{name: "/compact"}}) {
		t.Fatalf("built-in collision candidates = %+v", candidates)
	}
	tuiPress(m, tea.KeyDown)
	tuiPress(m, tea.KeyEnter)
	tuiPress(m, tea.KeyEnter)
	tuiViewContains(t, m, "仅使用自动压缩")
	if len(starts) != 0 || len(providerInputs) != 0 || m.work != nil {
		t.Fatal("/compact collision triggered a backend operation")
	}
	tuiSkillsDraft(m, "/review")
	if matches, _ := m.slashMatches(); !slices.Equal(matches, []coreSlashCandidate{{"/review", "review template", "自定义命令"}}) {
		t.Fatalf("template collision candidates = %+v", matches)
	}

	send := func(input, state, expanded string) {
		t.Helper()
		if edit := m.input.Value(); edit != input {
			t.Fatalf("editor = %q, want %q", edit, input)
		}
		load := tuiStep(t, m, tuiPress(m, tea.KeyEnter))
		select {
		case got := <-starts:
			if got.Input != input || got.Workspace != workspace {
				t.Fatalf("start_turn = %+v, want input %q and workspace %q", got, input, workspace)
			}
		case <-ctx.Done():
			t.Fatal("no start_turn captured")
		}
		stream := tuiStep(t, m, load)
		for m.busy() {
			stream = tuiStep(t, m, stream)
		}
		if m.root.State != state || m.binding.selection.Driver != driver.NativeID {
			t.Fatalf("Native outcome = %s, binding = %+v", m.root.State, m.binding)
		}
		if expanded != "" {
			select {
			case got := <-providerInputs:
				if got != expanded {
					t.Fatalf("Native expansion = %q, want %q", got, expanded)
				}
			case <-ctx.Done():
				t.Fatal("offline Native did not deliver a message")
			}
		}
	}
	const review = "/review  中文  \nSecond  \n"
	tuiSkillsDraft(m, review)
	send(review, "completed", "Template: 中文  \nSecond")

	const rewrite = "/ReWrItE  保留大小写  "
	tuiSkillsDraft(m, rewrite)
	send(rewrite, "completed", "Rewrite 保留大小写")

	tuiStep(t, m, tuiSkillsDraft(m, "/code r"))
	tuiPress(m, tea.KeyUp)
	tuiPress(m, tea.KeyEnter)
	if m.input.Value() != "/code review" || len(starts) != 0 {
		t.Fatalf("completion inserted %q or sent a turn", m.input.Value())
	}
	m.Update(tea.PasteMsg{Content: "  参数 "})
	send("/code review  参数 ", "completed", "Use skill code review:\nNative file body\n\n 参数 ")

	// The Core retains its runtime snapshot while the client can re-read metadata.
	tuiSkillsConfig(t, config, providerconfig.LocalFilename, provider.URL, "",
		`{"commands":{"local-only":{"template":"wrong runtime expansion"}}}`)
	tuiStep(t, m, tuiSelectionSlash(m, "/skills"))
	tuiPress(m, tea.KeyEscape)
	tuiSkillsDraft(m, "/local")
	tuiViewContains(t, m, "/local-only · 自定义命令")
	tuiPress(m, tea.KeyDown)
	tuiPress(m, tea.KeyEnter)

	// The terminal IPC record has the failed state; check the exact error
	// from the same Native implementation with the original snapshot.
	engine, err := agent.Open(ctx, config, workspace, agent.OpenOptions{Ephemeral: true, Snapshot: runtimeSnapshot})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	nativeSession, err := engine.NewSession(ctx, session.Plan, "")
	if err != nil {
		t.Fatal(err)
	}
	expectUnknown := func(input, name string) {
		t.Helper()
		send(input, "failed", "")
		if _, err := engine.Run(ctx, nativeSession.ID, input, agent.RunOptions{}); err == nil ||
			!strings.Contains(err.Error(), "unknown command "+name) {
			t.Fatalf("Native error = %v, want unknown command %s", err, name)
		}
	}
	expectUnknown("/local-only", "/local-only")
	const unknown = "/outside-list  原文  \n"
	tuiSkillsDraft(m, unknown)
	expectUnknown(unknown, "/outside-list")
	if len(providerInputs) != 0 {
		t.Fatal("an unknown Native command reached the provider")
	}
}

func TestCoreTUISlashReservedNamesKeepBuiltins(t *testing.T) {
	for _, name := range []string{"skills", "Help", "status", "q", "exit"} {
		t.Run(name, func(t *testing.T) {
			config := t.TempDir()
			tuiSkillsConfig(t, config, providerconfig.Filename, tuiSkillsProvider, "",
				fmt.Sprintf(`{"commands":{%q:{"template":"reserved"}}}`, name))
			w := tuiOpenSelectionWire(t, CoreTarget{}, config, true)
			m := w.coreModel
			m.cfg.Workspace = t.TempDir()
			m.Init()
			tuiStep(t, m, tuiSelectionSlash(m, "/skills"))
			tuiViewContains(t, m, coreSlashUnavailable, name)
			if err := m.slash.catalog.err; err == nil || !strings.Contains(err.Error(), "name conflicts with built-in slash command") {
				t.Fatalf("reserved command diagnostic = %v", err)
			}
			tuiPress(m, tea.KeyEscape)
			tuiSkillsDraft(m, "/ne")
			if matches, _ := m.slashMatches(); !slices.Equal(tuiSkillsNames(matches), []string{"/new"}) {
				t.Fatalf("reserved template suppressed built-ins: %+v", matches)
			}
			tuiPress(m, tea.KeyDown)
			tuiPress(m, tea.KeyEnter)
			gen := m.gen
			tuiPress(m, tea.KeyEnter)
			if m.gen <= gen || m.input.Value() != "" || w.starts.Load() != 0 {
				t.Fatal("/new no longer worked as a local command")
			}
		})
	}
}

type tuiOfficialSlashDriver struct {
	got chan string
}

func (d tuiOfficialSlashDriver) Ref() string                 { return "offline-session" }
func (d tuiOfficialSlashDriver) Close(context.Context) error { return nil }
func (d tuiOfficialSlashDriver) RunTurn(_ context.Context, input string, _ driver.TurnOptions) (string, error) {
	d.got <- input
	return "offline reply", nil
}

func TestCoreTUIOfficialSlashInputsStayRaw(t *testing.T) {
	config := t.TempDir()
	tuiSkillsConfig(t, config, providerconfig.Filename, tuiSkillsProvider, "",
		`{"commands":{"review":{"template":"Native template $ARGUMENTS"}}}`)
	for _, id := range []string{providerconfig.CodexDriver, providerconfig.ClaudeDriver, providerconfig.ACPDriver} {
		t.Run(id, func(t *testing.T) {
			ctx := tuiTestContext(t)
			root := tuiBoundRoot(tuiHandoffRoot(), id, "desk/one")
			official := tuiOfficialSlashDriver{got: make(chan string, 1)}
			var backend driver.Handle = official
			params := make(chan localipc.StartTurnParams, 1)
			host := &tuiHandoffHost{tuiHost: &tuiHost{root: root}, start: func(p localipc.StartTurnParams) (localipc.StartTurnResult, error) {
				params <- p
				_, err := backend.RunTurn(ctx, p.Input, driver.TurnOptions{})
				// Reject this synthetic write after observing the driver input.
				return localipc.StartTurnResult{}, errors.Join(err, localipc.CommandError("run_busy"))
			}}
			server, handshake := tuiHandoffServer(t, tuiInstance, host)
			tuiSeed(t, server, root.TreeID, root.HeadSeq)
			c := tuiHandoffClient(t, ctx, tuiServePipe(t, ctx, server, nil, ""), handshake, nil)
			m := tuiTestModel(t, ctx, CoreConfig{Client: c, ConfigDir: config, Workspace: t.TempDir(), Persistent: true, Target: CoreTarget{TreeID: root.TreeID}})
			locate := m.Init()
			if cmd := tuiSkillsDraft(m, "/rev"); cmd != nil || m.slash.query != nil {
				t.Fatal("an existing tree was treated as Native while locating")
			}
			tuiViewContains(t, m, coreSlashWaiting)
			tuiStep(t, m, locate)
			if matches, notice := m.slashMatches(); len(matches) != 0 || notice != "" || m.slash.query != nil {
				t.Fatalf("%s inherited Native completion: %+v %q", id, matches, notice)
			}
			tuiSelectionSlash(m, "/skills")
			tuiViewContains(t, m, coreSlashNativeOnly)
			const raw = "/review  中文  \nMixed Case  \n"
			tuiSkillsDraft(m, raw)
			tuiStep(t, m, tuiPress(m, tea.KeyEnter))
			if len(params) != 1 || len(official.got) != 1 {
				t.Fatal("the staged test did not observe exactly one official driver call")
			}
			if p, got := <-params, <-official.got; p.Input != raw || got != raw || p.Driver != nil || p.SessionID == nil || *p.SessionID != root.TreeID {
				t.Fatalf("%s start_turn = %+v, backend input = %q, want %q", id, p, got, raw)
			}
		})
	}
}

func TestCoreTUISlashFollowsStagedDriverAndHandoff(t *testing.T) {
	config := t.TempDir()
	tuiSkillsConfig(t, config, providerconfig.Filename, tuiSkillsProvider, "",
		`{"commands":{"review":{"template":"Native review"}}}`)
	for _, id := range []string{providerconfig.CodexDriver, providerconfig.ClaudeDriver, providerconfig.ACPDriver} {
		t.Run(id, func(t *testing.T) {
			root := tuiHandoffRoot()
			w := &tuiHandoffWire{tuiSelectionWire: tuiOpenSelectionWire(t, CoreTarget{TreeID: root.TreeID},
				config, true, localipc.TurnSelection, localipc.TurnHandoff)}
			m := w.coreModel
			m.cfg.Workspace = t.TempDir()
			w.stream = tuiReplyRoot(t, m, w.peer, m.Init(), root)
			w.sub = tuiSubscribe(t, w.peer, root.TreeID, root.HeadSeq, root.HeadSeq)
			tuiStep(t, m, tuiSkillsDraft(m, "/rev"))
			tuiViewContains(t, m, "/review · 自定义命令")

			const draft = "/review  中文 "
			tuiStageHandoff(t, m, id, "desk/one", draft)
			if cmd := tuiSkillsDraft(m, "/"); cmd != nil || m.slash.query != nil {
				t.Fatalf("%s staged target started Native discovery", id)
			}
			if matches, _ := m.slashMatches(); !slices.Equal(matches, coreSlashBuiltins) || m.binding.selection != root.Selection {
				t.Fatalf("%s stage = %+v, source = %+v", id, matches, m.binding)
			}
			tuiSelectionSlash(m, "/skills")
			tuiViewContains(t, m, coreSlashNativeOnly)
			tuiSkillsDraft(m, draft)
			preview := tuiHandoffResult(root, id, "desk/one", "handoff preview")
			m.Update(w.prepare(t, preview, nil, nil))
			if w.starts.Load() != 0 {
				t.Fatal("inspection bypassed handoff confirmation")
			}
			start := tuiConfirmHandoff(m)
			req := w.startRequest(t, localipc.StartTurnParams{
				SessionID: &root.TreeID, Input: draft, Driver: &id, Model: new("desk/one"),
				Handoff: &localipc.HandoffConfirmation{
					Confirmed: true, BaseSeq: preview.BaseSeq, Body: preview.Body, ConfirmationSHA256: preview.ConfirmationSHA256,
				},
			})
			target := tuiBoundRoot(root, id, "desk/one").Selection
			startEvent := func(runID string, seq int64) localipc.TreeEvent {
				return tuiEvent(t, root.TreeID, seq, "run.started", map[string]any{
					"run_id": runID, "selection": target,
					"handoff": map[string]any{"source": map[string]any{"selection": root.Selection}},
				})
			}
			w.applyEvent(t, startEvent(tuiRun1, 4))
			tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.StartTurnResult{TreeID: root.TreeID, RunID: tuiRun1}})
			tuiStep(t, m, start)
			tuiStep(t, m, tuiSkillsDraft(m, "/rev"))
			tuiViewContains(t, m, "/review · 自定义命令")
			if m.binding.handoffState != localipc.HandoffPending || m.binding.selection != root.Selection || m.selections[m.draftKey].model != nil {
				t.Fatalf("pending handoff replaced the source or retained the consumed stage: %+v", m.binding)
			}

			w.applyEvent(t, tuiEvent(t, root.TreeID, 5, "run.finished", coreEventData{RunID: tuiRun1, State: "cancelled"}))
			tuiViewContains(t, m, "/review · 自定义命令")
			if m.binding.handoffState != localipc.HandoffUnconfirmed || m.binding.selection != root.Selection {
				t.Fatalf("unconfirmed handoff binding = %+v", m.binding)
			}
			w.applyEvent(t, startEvent(tuiChild, 6))
			w.applyEvent(t, tuiEvent(t, root.TreeID, 7, "handoff.applied", coreEventData{RunID: tuiChild}))
			if matches, _ := m.slashMatches(); len(matches) != 0 || m.slash.query != nil ||
				m.binding.handoffState != localipc.HandoffApplied || m.binding.selection != target {
				t.Fatalf("applied handoff binding = %+v, candidates = %+v", m.binding, matches)
			}

			tuiStageHandoff(t, m, driver.NativeID, "fixture/one", "/rev")
			tuiStep(t, m, tuiSkillsDraft(m, "/rev"))
			tuiViewContains(t, m, "/review · 自定义命令", "需交接确认")
			if m.binding.selection != target || w.starts.Load() != 1 {
				t.Fatal("returning to a staged Native target changed the committed binding or started a turn")
			}
		})
	}
}

func TestCoreTUISlashDropsLateCandidatesAcrossTargetsAndViews(t *testing.T) {
	config := t.TempDir()
	tuiSkillsConfig(t, config, providerconfig.Filename, tuiSkillsProvider, "",
		`{"commands":{"review":{"template":"review","description":"old directory"}}}`)
	w := tuiOpenSelectionWire(t, CoreTarget{TreeID: tuiTreeA}, config, true, localipc.TurnSelection)
	m := w.coreModel
	m.cfg.Workspace = t.TempDir()
	a := tuiHandoffRoot()
	b := tuiBoundRoot(tuiRoot(tuiTreeB, tuiRun1, "completed", "", 1, 3), providerconfig.CodexDriver, "desk/one")
	open := func(root localipc.RootViewSnapshot, load tea.Cmd) {
		t.Helper()
		tuiReplyRoot(t, m, w.peer, load, root)
		tuiSubscribe(t, w.peer, root.TreeID, root.HeadSeq, root.HeadSeq)
	}
	open(a, m.Init())
	oldDriver := tuiSkillsDraft(m, "/rev")()
	tuiSelectionSlash(m, "/model codex desk/one")
	tuiSkillsDraft(m, "/rev")
	m.Update(oldDriver)
	if matches, _ := m.slashMatches(); len(matches) != 0 || m.slash.query != nil {
		t.Fatal("a late Native result reappeared on a staged official Driver")
	}
	tuiSelectionSlash(m, "/model native fixture/one")
	fresh := tuiSkillsDraft(m, "/rev")
	m.Update(oldDriver)
	if m.slash.catalog != nil || m.hasPanel() || m.binding.selection != a.Selection {
		t.Fatal("Native → official → Native reused the original request")
	}
	if cmd := tuiPress(m, tea.KeyEscape); cmd != nil || m.confirm.gen != 0 {
		t.Fatal("Esc armed cancellation while the catalog was loading")
	}
	tuiStep(t, m, fresh)
	if matches, notice := m.slashMatches(); len(matches) != 0 || notice != "" {
		t.Fatal("loading completion reopened a dismissed candidate list")
	}

	oldView := tuiSelectionSlash(m, "/skills")()
	open(b, m.enterView(CoreTarget{TreeID: b.TreeID}))
	tuiSelectionCtrl(m, 'l')
	picker := m.modelPicker
	tuiPress(m, tea.KeyDown)
	focus := picker.focus
	m.Update(oldView)
	if m.modelPicker != picker || picker.focus != focus || m.binding.selection != b.Selection || m.slash.catalog != nil {
		t.Fatal("a late catalog changed another tree's binding or model picker focus")
	}

	open(a, m.enterView(CoreTarget{TreeID: a.TreeID}))
	tuiSkillsConfig(t, config, providerconfig.LocalFilename, tuiSkillsProvider, "",
		`{"commands":{"review":{"template":"review","description":"current directory"}}}`)
	fresh = tuiSkillsDraft(m, "/")
	tuiPress(m, tea.KeyDown)
	m.Update(oldView)
	if m.slash.catalog != nil || m.slash.selected != "/compact" || m.hasPanel() || m.binding.selection != a.Selection {
		t.Fatal("A → B → A accepted the original view's result or changed selection")
	}
	tuiStep(t, m, fresh)
	if m.slash.selected != "/compact" || !slices.Contains(m.slash.catalog.candidates,
		coreSlashCandidate{"/review", "current directory", "自定义命令"}) {
		t.Fatal("the current view lost its choice or did not receive the new catalog")
	}
}

func TestCoreTUISlashBusyDraftAndPanelKeys(t *testing.T) {
	t.Run("busy draft and card answer", func(t *testing.T) {
		config, workspace := t.TempDir(), t.TempDir()
		tuiSkillsConfig(t, config, providerconfig.Filename, tuiSkillsProvider, "", "{}")
		tuiSkillsFile(t, filepath.Join(workspace, ".starscode", "skills"), "code review", "working with a busy Core", "")
		root := tuiRoot(tuiTreeA, tuiRun1, "running", "", 1, 9)
		w := tuiOpenSelectionWire(t, CoreTarget{TreeID: root.TreeID}, config, true, localipc.HumanInteractions)
		m := w.coreModel
		m.cfg.Workspace = workspace
		stream := tuiReplyRoot(t, m, w.peer, m.Init(), root)
		sub := tuiSubscribe(t, w.peer, root.TreeID, root.HeadSeq, root.HeadSeq)
		tuiStep(t, m, tuiSkillsDraft(m, "/code r"))
		tuiPress(m, tea.KeyTab)
		mode := m.selections[m.draftKey].mode
		if mode == nil || *mode != driver.Agent {
			t.Fatal("slash completion captured the chat Tab")
		}
		tuiPress(m, tea.KeyDown)
		if cmd := tuiPress(m, tea.KeyEscape); cmd != nil || m.confirm.gen != 0 || m.cancelSent || m.input.Value() != "/code r" {
			t.Fatal("candidate Esc armed cancellation or changed the draft")
		}
		if matches, notice := m.slashMatches(); len(matches) != 0 || notice != "" {
			t.Fatal("Esc did not close the overlay")
		}
		tuiSkillsDraft(m, "/code")
		tuiPress(m, tea.KeyUp)
		if cmd := tuiPress(m, tea.KeyEnter); cmd != nil || m.input.Value() != "/code review" || m.work != nil {
			t.Fatal("completion sent work or lost the spaced skill ID")
		}
		if cmd := tuiPress(m, tea.KeyEnter); cmd != nil || m.input.Value() != "/code review" || m.work != nil {
			t.Fatal("busy Enter did not retain the next draft")
		}
		p := localipc.Pending{TaskID: root.TreeID, Kind: localipc.QuestionKind, ID: "10"}
		tuiInteractionEvent(t, w.peer, sub, 10, "interaction.requested", p)
		stream = tuiStep(t, m, stream)
		if m.work != nil || w.starts.Load() != 0 || m.panelMode == coreInteractionPanel {
			t.Fatal("completion started a turn, cancelled, submitted an answer, or changed focus")
		}
		detail := tuiInteractionDetail(p)
		m.Update(tuiInteractionReply(t, w.peer, tuiPress(m, tea.KeyF6), detail.InteractionParams, detail))
		const answer = "/quit  保留为答案\n第二行\t"
		m.Update(tea.PasteMsg{Content: strings.TrimSuffix(answer, "\t")})
		tuiPress(m, tea.KeyTab)
		write := tuiPress(m, tea.KeyEnter)
		req := tuiRequest(t, w.peer, "answer_question")
		if want := (localipc.QuestionParams{TreeID: root.TreeID, TaskID: root.TreeID, QuestionID: p.ID, Answer: answer}); req.Params != want {
			t.Fatalf("/quit card answer = %+v, want %+v", req.Params, want)
		}
		tuiSend(t, w.peer, localipc.Result{RequestID: req.RequestID, Value: localipc.Empty{}})
		tuiStep(t, m, write)
		tuiInteractionEvent(t, w.peer, sub, 11, "interaction.answered", p)
		stream = tuiStep(t, m, stream)
		w.event(t, stream, sub, tuiEvent(t, root.TreeID, 12, "run.finished", coreEventData{RunID: root.RunID, State: "completed"}))
		if m.work != nil || w.starts.Load() != 0 || m.input.Value() != "/code review" || m.busy() {
			t.Fatal("terminal event submitted or lost the completed next draft")
		}
		cmd := tuiSelectionSlash(m, "/quit")
		if cmd == nil {
			t.Fatal("chat /quit produced no command")
		}
		if _, ok := cmd().(tea.QuitMsg); !ok {
			t.Fatal("chat /quit did not quit")
		}
	})

	t.Run("handoff editor", func(t *testing.T) {
		root := tuiHandoffRoot()
		w := openTUIHandoffWire(t, root, localipc.TurnSelection, localipc.TurnHandoff)
		m := w.coreModel
		const prompt = "/review  prompt "
		tuiStageHandoff(t, m, providerconfig.CodexDriver, "desk/one", prompt)
		m.Update(w.prepare(t, tuiHandoffResult(root, "codex", "desk/one", "before editing"), nil, nil))
		tuiPress(m, 'e')
		tuiSelectionCtrl(m, 'u')
		const body = "/quit  交接正文\n \t"
		m.Update(tea.PasteMsg{Content: strings.TrimSuffix(body, "\t")})
		tuiPress(m, tea.KeyTab)
		m.Update(w.prepare(t, tuiHandoffResult(root, "codex", "desk/one", body), nil, new(body)))
		if m.handoff == nil || m.handoff.prepared == nil || m.handoff.prepared.Body != body ||
			m.input.Value() != prompt || m.work != nil || w.starts.Load() != 0 {
			t.Fatal("the handoff editor ran /quit, started a turn, or changed the chat draft")
		}
	})
}
