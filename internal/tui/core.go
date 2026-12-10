package tui

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

// CoreTarget opens a blank draft by default, the most recent root with
// Continue, a specific tree with TreeID, or a fixed turn with TreeID and RunID.
type CoreTarget struct {
	TreeID, RunID string
	Continue      bool
}

// CoreConfig supplies an already negotiated IPC client and a canonical workspace.
// For a persistent Core, pass the same dial-only Redial to coreclient.Open and
// here. The former recovers write receipts, the latter resumes subscriptions.
type CoreConfig struct {
	Client       *coreclient.Client
	Workspace    string
	ConfigDir    string // optional, used for local model and slash candidates
	Persistent   bool
	Target       CoreTarget
	Redial       coreclient.Redial
	InitialModel string      // empty leaves the model unset
	InitialMode  driver.Mode // empty leaves the mode unset
	Input        io.Reader
	Output       io.Writer
}

// CoreExit contains the full active turn identity in the final persistent view,
// when known. Both fields are empty when there is no such turn.
type CoreExit struct {
	TreeID, RunID string
}

// RunCore owns the client until the alternate screen is restored. The caller
// owns any ephemeral Core and can use CoreExit to print attach and cancel commands.
func RunCore(ctx context.Context, cfg CoreConfig) (CoreExit, error) {
	hangup, stop := notifyCoreHangup()
	defer stop()
	// The caller's context handles interrupts and termination signals.
	return runCore(ctx, cfg, hangup, tea.WithoutSignalHandler())
}

var coreID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func runCore(ctx context.Context, cfg CoreConfig, hangup <-chan struct{}, options ...tea.ProgramOption) (CoreExit, error) {
	if cfg.Client == nil {
		return CoreExit{}, errors.New("tui: a negotiated Core client is required")
	}
	if !filepath.IsAbs(cfg.Workspace) || cfg.Target.RunID != "" && cfg.Target.TreeID == "" ||
		cfg.Target.Continue && cfg.Target.TreeID != "" || cfg.Target.TreeID != "" && !coreID.MatchString(cfg.Target.TreeID) {
		_ = cfg.Client.Close()
		return CoreExit{}, errors.New("tui: an absolute workspace and a valid Core target are required")
	}
	ack := cfg.Client.Negotiated()
	if ack.Minor < 7 || !slices.Contains(ack.Capabilities, "tree") || !slices.Contains(ack.Capabilities, localipc.RootView) {
		_ = cfg.Client.Close()
		return CoreExit{}, localipc.Error{Code: "unsupported_command", Detail: "Core TUI requires IPC 1.7 with tree and root_view"}
	}
	m := newCoreModel(ctx, cfg)
	programOptions := []tea.ProgramOption{tea.WithContext(ctx), tea.WithOutput(cfg.Output)}
	if cfg.Input != nil {
		programOptions = append(programOptions, tea.WithInput(cfg.Input))
	}
	p := tea.NewProgram(m, append(programOptions, options...)...)
	if hangup != nil {
		go func() {
			select {
			case <-hangup:
				p.Quit()
			case <-m.ctx.Done():
			}
		}()
	}
	_, err := p.Run()
	if closeErr := m.close(); err == nil {
		err = closeErr
	}
	return m.exitResult(), err
}

type corePhase uint8

const (
	coreReady corePhase = iota
	coreOpening
	coreCheckingReceipt
	coreRebuilding
	coreReconnecting
	coreBlocked
)

type coreRunView struct {
	gen uint64
	localipc.RunParams
}

// The latest run and effective binding can advance independently of a pinned view.
type coreRootBinding struct {
	runID                    string
	selection, handoffTarget localipc.HandoffSelection
	handoffState             string
	running                  bool
}

type coreModel struct {
	ctx    context.Context
	stop   context.CancelFunc
	cfg    CoreConfig
	client *coreclient.Client
	work   *coreWork
	resume *coreWork
	stream *coreStream
	phase  corePhase

	initialModelError string

	gen         uint64
	blankGen    uint64
	target      CoreTarget
	root        localipc.RootViewSnapshot
	binding     coreRootBinding
	drafts      map[string]string
	selections  map[string]coreTurnSelection
	unresolved  map[string]string
	draftKey    string
	confirm     coreRunView
	cancelSent  bool
	partial     bool
	truncated   bool
	notice      string
	panel       string
	panelMode   corePanelMode
	sessions    *coreSessionPicker
	modelPicker *coreModelPicker
	slash       coreSlashState
	slashReads  sync.RWMutex
	handoff     *coreHandoffPanel
	handoffInfo *coreHandoffInfo
	tasks       coreTaskTree
	treeSync    coreTreeSync
	output      coreOutput

	history          coreHistory
	historyRequestID uint64
	historyCapable   bool
	paintStats       corePaintStats

	handoffOutcomes map[localipc.RunParams]coreHandoffOutcome

	interactions coreInteractionQueue

	input         textarea.Model
	viewport      coreViewport
	width, height int
}

func newCoreModel(ctx context.Context, cfg CoreConfig) *coreModel {
	ctx, stop := context.WithCancel(ctx)
	input := textarea.New()
	input.Placeholder = "输入消息"
	input.ShowLineNumbers = false
	input.CharLimit = 0
	input.SetWidth(80)
	input.SetHeight(3)
	input.SetVirtualCursor(false)
	input.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("shift+enter", "ctrl+j"))
	input.Focus()
	return &coreModel{
		ctx: ctx, stop: stop, cfg: cfg, client: cfg.Client,
		historyCapable:  slices.Contains(cfg.Client.Negotiated().Capabilities, localipc.RootHistory),
		handoffOutcomes: make(map[localipc.RunParams]coreHandoffOutcome),
		drafts:          make(map[string]string), selections: make(map[string]coreTurnSelection), unresolved: make(map[string]string),
		input: input, width: 80, height: 24,
	}
}

func (m *coreModel) Init() tea.Cmd {
	next := m.enterView(m.cfg.Target)
	if mode := m.cfg.InitialMode; mode != "" {
		m.stageMode(mode)
	}
	if ref := m.cfg.InitialModel; ref != "" {
		notice, err := m.stageModelFromConfig(ref, "")
		if err != nil {
			m.initialModelError = err.Error()
		}
		m.selectionNotice(notice)
	}
	return next
}

func (m *coreModel) close() error {
	m.stop()
	c := m.client
	err := c.Close()
	// Bubble Tea can exit before dispatching a completed command. Join the
	// worker and settle its receipt without starting more work.
	if w := m.work; w != nil {
		<-w.done
		m.finishWork(w)
		if m.client != c {
			if closeErr := m.client.Close(); err == nil {
				err = closeErr
			}
		}
	}
	// Local reads can outlive Bubble Tea. Wait before the host restores logging.
	m.slashReads.Lock()
	m.slashReads.Unlock()
	return err
}

func (m *coreModel) exitResult() CoreExit {
	if runID := m.activeRun(); m.cfg.Persistent && coreID.MatchString(m.root.TreeID) && coreID.MatchString(runID) {
		return CoreExit{TreeID: m.root.TreeID, RunID: runID}
	}
	return CoreExit{}
}

func (m *coreModel) enterView(target CoreTarget) tea.Cmd {
	m.resetView(target)
	if target.Continue || target.TreeID != "" {
		m.phase = coreOpening
	}
	m.refresh(true)
	return m.advance()
}

func (m *coreModel) resetView(target CoreTarget) {
	hadHandoff := m.handoff != nil
	m.setPanel(coreNoPanel)
	m.gen++
	m.slash = coreSlashState{}
	if target.TreeID == "" && !target.Continue {
		m.blankGen = m.gen
	}
	m.detach()
	m.viewport.offset = 0
	m.setHistoryHead(0)
	if m.work != nil && m.work.stop != nil {
		m.work.stop()
	}
	m.stopResume()
	m.target = target
	m.interactions = coreInteractionQueue{}
	m.binding = coreRootBinding{}
	m.replaceRoot(localipc.RootViewSnapshot{})
	m.cancelSent = false
	m.initialModelError = ""
	m.notice, m.partial, m.truncated = "", false, false
	if hadHandoff {
		m.notice = coreHandoffStale
	}
	m.switchDraft(target.TreeID)
	if notice := m.unresolved[m.draftKey]; notice != "" {
		m.notice = notice
		delete(m.unresolved, m.draftKey)
	}
	m.phase = coreReady
}

func (m *coreModel) switchDraft(treeID string) {
	if m.draftKey != treeID {
		if draft := m.input.Value(); draft != "" {
			m.drafts[m.draftKey] = draft
		}
		m.draftKey = treeID
		m.input.Reset()
	}
	if draft := m.drafts[treeID]; draft != "" {
		if m.input.Value() == "" {
			m.input.SetValue(draft)
			m.input.CursorEnd()
		}
		delete(m.drafts, treeID)
	}
}

func (m *coreModel) moveBlankDraft(treeID string) {
	if draft := m.drafts[""]; draft != "" && m.drafts[treeID] == "" {
		m.drafts[treeID] = draft
	}
	delete(m.drafts, "")
	m.moveBlankSelection(treeID)
	if m.draftKey == treeID {
		m.switchDraft(treeID)
		m.refresh(false)
	}
}

func (m *coreModel) turnView() coreRunView {
	return coreRunView{m.gen, localipc.RunParams{TreeID: m.root.TreeID, RunID: m.root.RunID}}
}

func (m *coreModel) busy() bool {
	return m.root.State == "running" || m.binding.running || m.work != nil && m.work.gen == m.gen && m.work.kind == coreStart
}

func (m *coreModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		anchor, follow := m.outputAnchor(), m.atOutputBottom()
		width := m.width
		m.width, m.height = max(4, msg.Width), max(1, msg.Height)
		m.input.SetWidth(m.width)
		m.input.SetHeight(min(3, max(1, m.height-4)))
		if m.width != width {
			m.reflowOutput()
		}
		m.refreshOutputFrame()
		m.restoreOutputAnchor(anchor, follow)
	case *coreWork:
		switch msg {
		case m.work:
			cmd = m.finishWork(msg)
		case m.resume:
			m.finishConcurrentResume(msg)
		default:
			return m, m.checkInteraction()
		}
		cmd = tea.Batch(cmd, m.retryResume(), m.retrySessions(), m.advance())
	case coreStreamMsg:
		cmd = m.applyStream(msg)
	case coreHistoryReply:
		m.applyHistory(msg)
	case corePaintTick:
		if m.applyPaint(msg) {
			cmd = m.nextStream()
		}
	case coreSessionsMsg:
		m.applySessions(msg)
		cmd = m.retrySessions()
	case coreTreeReply:
		cmd = m.applyTreeReply(msg)
	case coreInteractionReply:
		m.applyInteractionReply(msg)
	case coreHandoffPrepared:
		m.applyHandoffPrepared(msg)
	case coreHandoffInfoReply:
		m.applyHandoffInfo(msg)
	case coreSlashReply:
		m.applySlashCatalog(msg)
	case tea.PasteMsg:
		if card := m.currentInteraction(); card != nil {
			if m.canEditInteraction(card) && card.manuallyFocused() {
				card.editor.insert(msg.Content)
				card.notice = ""
				m.refresh(false)
			}
		} else if p := m.modelPicker; p != nil {
			if p.editor != nil {
				p.editor.insert(msg.Content)
				p.notice = ""
				m.refresh(false)
			}
		} else if p := m.handoff; p != nil {
			if p.editor != nil && p.stop == nil {
				p.editor.insert(msg.Content)
				p.notice = ""
				m.refresh(false)
			}
		} else if !m.hasPanel() {
			cmd = m.updateChatInput(msg)
		}
	case tea.KeyPressMsg:
		cmd = m.coreKey(msg)
	default:
		if !m.hasPanel() {
			cmd = m.updateChatInput(msg)
		}
	}
	return m, tea.Batch(cmd, m.checkInteraction(), m.updateSlash())
}

func (m *coreModel) coreKey(msg tea.KeyPressMsg) tea.Cmd {
	pressed := msg.String()
	if msg.IsRepeat && (pressed == "enter" || pressed == "esc") {
		return nil
	}
	switch pressed {
	case "ctrl+c":
		return tea.Quit
	case "ctrl+l":
		if m.modelPicker != nil {
			m.closePanel()
		} else {
			m.openModelPicker()
		}
		return nil
	case "ctrl+s":
		if m.sessions != nil {
			m.closePanel()
			return nil
		}
		return m.openSessions()
	case "f5":
		m.togglePanel(coreTasksPanel)
		return nil
	case "f6":
		m.toggleInteractions()
		return nil
	case "f7":
		return m.openHandoffInfo()
	case "ctrl+o":
		m.togglePanel(coreOutputPanel)
		return nil
	case "esc":
		if m.closePanel() || m.dismissSlash() {
			return nil
		}
		if m.canCancel() {
			if m.confirm == m.turnView() {
				return m.cancelRun()
			}
			m.confirm = m.turnView()
			m.refresh(false)
		}
		return nil
	}
	if m.sessions != nil {
		return m.sessionsKey(pressed)
	}
	if m.modelPicker != nil {
		m.modelPickerKey(msg)
		return nil
	}
	if p := m.handoff; p != nil {
		return m.handoffKey(p, msg)
	}
	if p := m.handoffInfo; p != nil {
		m.scrollPanel(&p.scroll, pressed, m.handoffInfoRows(p), nil)
		return nil
	}
	switch m.panelMode {
	case coreInteractionPanel:
		return m.interactionKey(msg)
	case coreTasksPanel:
		m.tasksKey(pressed)
		return nil
	case coreSkillsPanel:
		m.scrollPanel(&m.slash.scroll, pressed, m.skillsRows(), nil)
		return nil
	case coreOutputPanel:
		if pressed == "pgup" || pressed == "pgdown" {
			return m.pageOutput(pressed == "pgup")
		}
		if (pressed == "enter" || pressed == "up" || pressed == "down") && m.outputKey(pressed) {
			m.refresh(false)
		}
		return nil
	}
	if m.panel != "" {
		return nil
	}
	switch pressed {
	case "tab":
		m.toggleMode()
		return nil
	case "up", "down":
		if m.moveSlash(pressed) {
			return nil
		}
	case "enter":
		if m.acceptSlash() {
			return nil
		}
		input := m.input.Value()
		command := strings.TrimSpace(input)
		switch coreBuiltinSlashName(command) {
		case "/quit":
			m.hideSlash()
			return tea.Quit
		case "/new":
			m.input.Reset()
			return m.enterView(CoreTarget{})
		case "/compact":
			m.input.Reset()
			m.selectionNotice("仅使用自动压缩")
			return nil
		case "/skills":
			m.openSkills()
			return nil
		case "/sessions", "/resume":
			return m.resumeCommand(strings.Fields(command))
		case "/model":
			m.modelCommand(strings.TrimLeftFunc(input, unicode.IsSpace)[len("/model"):])
			return nil
		case "/mode":
			m.modeCommand(strings.Fields(command)[1:])
			return nil
		}
		if m.canCancel() && m.confirm == m.turnView() {
			return m.cancelRun()
		}
		if command != "" && m.readyToWrite() {
			return m.startTurn(input)
		}
		return nil
	case "pgup", "pgdown":
		return m.pageOutput(pressed == "pgup")
	}
	return m.updateChatInput(msg)
}

func (m *coreModel) updateChatInput(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	before := m.input.Value()
	m.input, cmd = m.input.Update(msg)
	if m.confirm.gen != 0 && m.input.Value() != before {
		m.confirm = coreRunView{}
		m.refresh(false)
	}
	return cmd
}

func (m *coreModel) canCancel() bool {
	return m.readyToWrite() && m.root.State == "running" && !m.cancelSent
}

func (m *coreModel) readyToWrite() bool {
	return m.phase == coreReady && m.work == nil && m.resume == nil
}

func (m *coreModel) advance() tea.Cmd {
	// A new view can follow the existing transport while an old write is in flight.
	// Connect or rebuild only after the write has handed back its connection.
	if m.work != nil && !(m.work.allowsResume() && m.work.gen != m.gen && m.phase == coreReady) {
		return nil
	}
	switch m.phase {
	case coreReady:
		if m.stream == nil && m.root.HeadSeq > 0 {
			return m.follow()
		}
		return m.requestInitialHistory()
	case coreBlocked:
	default:
		return m.loadView()
	}
	return nil
}

func (m *coreModel) startTurn(input string) tea.Cmd {
	if m.initialModelError != "" {
		m.refresh(true)
		return nil
	}
	c := m.client
	selection := m.selections[m.draftKey]
	if selection.needsHandoff(m.binding.selection) {
		return m.openHandoff(input, selection)
	}
	if m.busy() {
		return nil
	}
	if selection != (coreTurnSelection{}) && !slices.Contains(c.Negotiated().Capabilities, localipc.TurnSelection) {
		m.selectionNotice("unsupported_command · Core 未启用 turn_selection")
		return nil
	}
	params := localipc.StartTurnParams{Workspace: m.cfg.Workspace, Input: input}
	if m.root.TreeID != "" {
		params.SessionID = new(m.root.TreeID)
	}
	if target := selection.model; target != nil {
		params.Model = new(target.ref)
		if target.explicitDriver || target.driverID != "" && target.driverID != m.currentDriver() {
			params.Driver = new(target.driverID)
		}
	}
	if selection.mode != nil {
		params.Mode = new(string(*selection.mode))
	}
	return m.sendTurn(params, selection)
}

func (m *coreModel) sendTurn(params localipc.StartTurnParams, selection coreTurnSelection) tea.Cmd {
	c := m.client
	m.input.Reset()
	m.notice = ""
	work := &coreWork{
		kind: coreStart, input: params.Input, draftKey: m.draftKey, selection: selection,
		prevRun: m.root.RunID,
	}
	if params.Handoff != nil {
		work.handoffBase = params.Handoff.BaseSeq
	}
	cmd := m.begin(work, func(ctx context.Context) coreWorkResult {
		started, next, err := c.StartTurn(ctx, params)
		if err == nil && (!coreID.MatchString(started.RunID) || params.SessionID != nil && *params.SessionID != started.TreeID) {
			err = localipc.Error{Code: "run_unresolved", Detail: "Core returned an invalid start_turn identity"}
		}
		return coreWorkResult{started: started, client: next, err: err}
	})
	m.refresh(false)
	return cmd
}

func (m *coreModel) cancelRun() tea.Cmd {
	c, turn := m.client, m.turnView()
	m.confirm, m.cancelSent = coreRunView{}, true
	cmd := m.begin(&coreWork{kind: coreCancel, turn: turn}, func(ctx context.Context) coreWorkResult {
		next, err := c.CancelRun(ctx, turn.RunParams)
		return coreWorkResult{client: next, err: err}
	})
	m.refresh(false)
	return cmd
}

func (m *coreModel) acceptStart(started localipc.StartTurnResult, prevRun string, replayAfter int64) {
	delete(m.unresolved, m.draftKey)
	delete(m.unresolved, started.TreeID)
	if m.draftKey == "" {
		// The editor already holds anything typed while the new tree was starting.
		delete(m.drafts, "")
		m.moveBlankSelection(started.TreeID)
		m.draftKey = started.TreeID
	}
	sameTree := m.root.TreeID == started.TreeID
	if sameTree && m.root.RunID != "" && m.root.RunID != prevRun {
		// The live subscription already projected started or a newer run on this tree.
		return
	}
	m.target.TreeID = started.TreeID
	if m.target.RunID != "" {
		m.target.RunID = started.RunID
	}
	sameRun := sameTree && m.root.RunID == started.RunID
	if sameRun && (m.phase == coreReady || m.phase == coreReconnecting) {
		// The existing subscription may have already projected this run.
		return
	}
	m.gen++
	m.setHistoryHead(0)
	if m.sessions != nil {
		m.sessions.gen = m.gen
	}
	m.detach()
	if !sameRun {
		// The confirmed base precedes the start even if a pinned view already
		// consumed its events without projecting them.
		m.replaceRoot(localipc.RootViewSnapshot{TreeID: started.TreeID, RunID: started.RunID, HeadSeq: replayAfter, State: "running"})
	}
	if replayAfter > 0 {
		m.setHistoryHead(replayAfter)
		m.phase = coreReady
	} else {
		m.phase = coreCheckingReceipt
	}
}

func (m *coreModel) replaceRoot(root localipc.RootViewSnapshot) {
	m.installRoot(root, false)
}

func (m *coreModel) installRoot(root localipc.RootViewSnapshot, keepOutput bool) {
	sameRun := m.root.TreeID == root.TreeID && m.root.RunID == root.RunID
	if !sameRun || root.State != "running" {
		m.confirm, m.cancelSent = coreRunView{}, false
	}
	m.stopTreeQuery()
	m.treeSync = coreTreeSync{treeSeq: root.HeadSeq}
	if !sameRun {
		if w := m.resumeWork(); w != nil && w.turn == m.turnView() && !m.supportsRootHistory() {
			// Leave the current run's blocks with the pending exact lookup.
			w.priorOutput = m.output.blocks
		}
		m.tasks = coreTaskTree{expanded: map[string]bool{root.TreeID: true}}
	}
	if !sameRun || !sameTaskEdges(m.root.TreeState, root.TreeState) {
		m.tasks.reindex(root.TreeState)
	}
	m.tasks.admitted = make(map[int64]string)
	m.tasks.waiting = make(map[string]map[int64]struct{})
	m.tasks.cancelled = make(map[string]bool)
	m.root = root
	if p := m.handoffInfo; p != nil && p.turn != m.turnView() {
		m.stopHandoffInfo()
	}
	m.replacePending(root.Pending)
	if !keepOutput {
		m.resetOutput()
	}
}
