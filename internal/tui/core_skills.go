package tui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/skillcatalog"
)

const (
	coreSlashNativeOnly  = "仅 Native 支持 /skills 与自定义斜杠命令"
	coreSlashUnavailable = "本地候选不可用"
	coreSlashLoading     = "正在读取本地候选"
	coreSlashWaiting     = "正在确认当前 Driver"
)

type coreSlashCandidate struct {
	name, description, origin string
}

var coreSlashBuiltins = []coreSlashCandidate{
	{name: "/compact"}, {name: "/mode"}, {name: "/model"}, {name: "/new"},
	{name: "/quit"}, {name: "/resume"}, {name: "/sessions"}, {name: "/skills"},
}

func coreBuiltinSlashName(command string) string {
	if !strings.HasPrefix(command, "/") || strings.ContainsAny(command, "\r\n") {
		return ""
	}
	name := strings.Fields(command)[0]
	switch name {
	case "/compact", "/new", "/quit", "/skills":
		// These commands use a literal space as the argument delimiter.
		name, _, _ = strings.Cut(command, " ")
	}
	if slices.ContainsFunc(coreSlashBuiltins, func(item coreSlashCandidate) bool { return item.name == name }) {
		return name
	}
	return ""
}

type coreSlashCatalog struct {
	candidates    []coreSlashCandidate
	skills        []coreSlashCandidate
	diagnostics   []string
	skillsEnabled bool
	err           error
}

func readCoreSlashCatalog(configDir, workspace string, discover func([]skillcatalog.Root) (*skillcatalog.Catalog, []skillcatalog.Diagnostic)) coreSlashCatalog {
	snapshot, err := providerconfig.LoadSnapshot(configDir)
	if err != nil {
		return coreSlashCatalog{err: err}
	}
	result := coreSlashCatalog{candidates: slices.Clone(coreSlashBuiltins), skillsEnabled: snapshot.Chat.SkillsEnabled()}
	for name, command := range snapshot.Chat.Commands {
		if providerconfig.ValidChatCommandName(name) {
			result.candidates = append(result.candidates, coreSlashCandidate{"/" + name, command.Description, "自定义命令"})
		}
	}
	if result.skillsEnabled {
		roots := []skillcatalog.Root{
			{Path: filepath.Join(configDir, "skills"), Source: skillcatalog.SourceUser},
			{Path: filepath.Join(workspace, ".starscode", "skills"), Source: skillcatalog.SourceProject},
		}
		var directories []skillcatalog.Root
		for _, root := range roots {
			// A regular file at the root can otherwise look missing to ReadDir.
			if info, err := os.Stat(root.Path); err == nil && !info.IsDir() {
				result.diagnostics = append(result.diagnostics, root.Path+" · 路径不是目录")
				continue
			}
			directories = append(directories, root)
		}
		catalog, diagnostics := discover(directories)
		for _, diagnostic := range diagnostics {
			result.diagnostics = append(result.diagnostics, diagnostic.Error())
		}
		for _, skill := range catalog.Skills() {
			origin := "用户技能"
			if skill.Source == skillcatalog.SourceProject {
				origin = "项目技能"
			}
			item := coreSlashCandidate{"/" + skill.ID, skill.Description, origin}
			result.skills = append(result.skills, item)
			// Native gives a template or single-word file skill matching the first word priority over a multi-word skill.
			word, _, _ := strings.Cut(skill.ID, " ")
			_, shadowed := catalog.Get(word)
			if _, template := snapshot.Chat.LookupCommand(word); !template && (word == skill.ID || !shadowed) && coreBuiltinSlashName(item.name) == "" {
				result.candidates = append(result.candidates, item)
			}
		}
	}
	slices.SortFunc(result.candidates, func(a, b coreSlashCandidate) int { return strings.Compare(a.name, b.name) })
	return result
}

type coreSlashScope struct {
	gen                          uint64
	configDir, workspace, driver string
}

type coreSlashReply struct {
	query   *coreSlashScope
	catalog coreSlashCatalog
}

type coreSlashState struct {
	query            *coreSlashScope
	catalog          *coreSlashCatalog
	prefix, selected string
	dismissed        bool
	scroll           int
}

func (m *coreModel) slashScope() coreSlashScope {
	driverID := m.currentDriver()
	if staged := m.selections[m.draftKey].model; staged != nil {
		driverID = staged.targetDriver(driverID)
	}
	return coreSlashScope{m.gen, m.cfg.ConfigDir, m.cfg.Workspace, driverID}
}

// Each request has its own identity, including when the view or driver returns to a previous value.
func (m *coreModel) updateSlash() tea.Cmd {
	s := &m.slash
	scope, prefix := m.slashScope(), coreSlashPrefix(m.input.Value())
	changed := s.prefix != prefix
	if changed {
		s.prefix, s.selected, s.dismissed = prefix, "", false
	}
	if s.query != nil && *s.query != scope {
		s.query, s.catalog, s.selected = nil, nil, ""
		changed = true
	}
	if changed {
		m.refresh(false)
	}
	if scope.driver != driver.NativeID || scope.configDir == "" || s.query != nil {
		return nil
	}
	if m.panelMode != coreSkillsPanel && (m.hasPanel() || prefix == "" || s.dismissed) {
		return nil
	}
	s.query = &scope
	return func() tea.Msg {
		m.slashReads.RLock()
		defer m.slashReads.RUnlock()
		if m.ctx.Err() != nil {
			return nil
		}
		return coreSlashReply{query: &scope, catalog: readCoreSlashCatalog(scope.configDir, scope.workspace, skillcatalog.Discover)}
	}
}

func (m *coreModel) applySlashCatalog(msg coreSlashReply) {
	if q := m.slash.query; q == nil || msg.query != q || *q != m.slashScope() || m.slash.catalog != nil {
		return
	}
	m.slash.catalog = &msg.catalog
	m.refresh(false)
}

func (m *coreModel) currentSlashCatalog(scope coreSlashScope) *coreSlashCatalog {
	if q := m.slash.query; q != nil && *q == scope {
		return m.slash.catalog
	}
	return nil
}

func coreSlashPrefix(input string) string {
	if strings.HasPrefix(input, "/") && !strings.ContainsAny(input, "\r\n") {
		return input
	}
	return ""
}

func (m *coreModel) slashMatches() ([]coreSlashCandidate, string) {
	if m.hasPanel() {
		return nil, ""
	}
	prefix := coreSlashPrefix(m.input.Value())
	if prefix == "" || (m.slash.dismissed && m.slash.prefix == prefix) {
		return nil, ""
	}
	scope := m.slashScope()
	candidates := coreSlashBuiltins
	var notice string
	switch scope.driver {
	case "":
		notice = coreSlashWaiting
	case driver.NativeID:
		c := m.currentSlashCatalog(scope)
		switch {
		case scope.configDir == "" || c != nil && c.err != nil:
			notice = coreSlashUnavailable
		case c == nil:
			notice = coreSlashLoading
		default:
			candidates = c.candidates
			if len(c.diagnostics) > 0 {
				notice = "部分技能未加载 · /skills 查看原因"
			}
		}
	}
	var matches []coreSlashCandidate
	for _, item := range candidates {
		if strings.HasPrefix(item.name, prefix) {
			matches = append(matches, item)
		}
	}
	return matches, notice
}

func (m *coreModel) slashIndex(matches []coreSlashCandidate) int {
	if m.slash.prefix != m.input.Value() {
		return -1
	}
	return slices.IndexFunc(matches, func(c coreSlashCandidate) bool { return c.name == m.slash.selected })
}

func (m *coreModel) moveSlash(pressed string) bool {
	matches, _ := m.slashMatches()
	if len(matches) == 0 {
		return false
	}
	i := m.slashIndex(matches)
	switch {
	case pressed == "down":
		i = min(i+1, len(matches)-1)
	case i < 0:
		i = len(matches) - 1
	default:
		i = max(0, i-1)
	}
	m.slash.prefix, m.slash.selected = m.input.Value(), matches[i].name
	m.refresh(false)
	return true
}

func (m *coreModel) acceptSlash() bool {
	matches, _ := m.slashMatches()
	i := m.slashIndex(matches)
	if i < 0 {
		return false
	}
	m.input.SetValue(matches[i].name)
	m.input.CursorEnd()
	m.hideSlash()
	return true
}

func (m *coreModel) dismissSlash() bool {
	matches, notice := m.slashMatches()
	if len(matches) == 0 && notice == "" {
		return false
	}
	m.hideSlash()
	return true
}

func (m *coreModel) hideSlash() {
	m.slash.prefix, m.slash.selected, m.slash.dismissed = m.input.Value(), "", true
	m.confirm = coreRunView{}
	m.refresh(false)
}

func (item coreSlashCandidate) label() string {
	fields := []string{item.name}
	if item.origin != "" {
		fields = append(fields, item.origin)
	}
	if item.description != "" {
		fields = append(fields, item.description)
	}
	return cleanCoreText(answerLine.Replace(strings.Join(fields, " · ")))
}

func (m *coreModel) slashCompletionText(budget int) string {
	matches, notice := m.slashMatches()
	var lines []string
	if notice != "" {
		lines = append(lines, ansi.Truncate(notice, m.width, "…"))
	}
	if len(matches) != 0 {
		selected := m.slashIndex(matches)
		visible := min(len(matches), max(1, min(5, budget-len(lines))))
		start := min(max(0, selected-visible/2), len(matches)-visible)
		for i := start; i < start+visible; i++ {
			marker := "  "
			if i == selected {
				marker = "› "
			}
			lines = append(lines, ansi.Truncate(marker+matches[i].label(), m.width, "…"))
		}
	}
	return strings.Join(lines, "\n")
}

func (m *coreModel) openSkills() {
	m.input.Reset()
	if id := m.slashScope().driver; id != "" && id != driver.NativeID {
		m.selectionNotice(coreSlashNativeOnly)
		return
	}
	m.setPanel(coreSkillsPanel)
	m.slash.scroll = 0
	if m.slash.catalog != nil {
		m.slash.query, m.slash.catalog = nil, nil
	}
	m.refresh(false)
}

func (m *coreModel) skillsRows() []string {
	lines := []string{"文件技能"}
	scope := m.slashScope()
	c := m.currentSlashCatalog(scope)
	switch {
	case scope.driver == "":
		lines = append(lines, coreSlashWaiting)
	case scope.driver != driver.NativeID:
		lines = append(lines, coreSlashNativeOnly)
	case scope.configDir == "":
		lines = append(lines, coreSlashUnavailable)
	case c == nil:
		lines = append(lines, coreSlashLoading)
	case c.err != nil:
		lines = append(lines, coreSlashUnavailable+" · "+c.err.Error())
	case !c.skillsEnabled:
		lines = append(lines, "文件技能已禁用")
	default:
		if len(c.skills) == 0 {
			lines = append(lines, "没有发现文件技能")
		}
		for _, skill := range c.skills {
			lines = append(lines, skill.label())
		}
		for _, diagnostic := range c.diagnostics {
			lines = append(lines, "技能未加载 · "+diagnostic)
		}
	}
	return strings.Split(ansi.Hardwrap(cleanCoreText(strings.Join(lines, "\n")), m.width, true), "\n")
}
