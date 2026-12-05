package providerconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/injectscan"
	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
)

const AgentsPreamble = "The following user/project agent rules guide this reply. " +
	"Follow the selected execution mode; plan remains read-only regardless of these instructions."

const ruleIndexFile = "agents/index.json"

type ruleDocument struct {
	source driver.RuleSource
	lines  []string
	blocks []ruleBlock
}

type ruleBlock struct {
	name       string
	start, end int // physical marker lines, zero-based
}

// ResolveRules reads the two rule scopes for an admitted selection. File edits
// are observed when the next node starts, independent of the model snapshot.
func ResolveRules(configDir, workspace string, selection driver.Selection) (driver.RuleBundle, error) {
	var documents []ruleDocument
	keys := [3]string{selection.Provider, selection.Model, selection.Role}
	for _, scope := range []struct {
		root   string
		levels [4]driver.RuleLevel
	}{
		{configDir, [4]driver.RuleLevel{driver.GlobalRules, driver.GlobalProviderRules, driver.GlobalModelRules, driver.GlobalRoleRules}},
		{workspace, [4]driver.RuleLevel{driver.ProjectRules, driver.ProjectProviderRules, driver.ProjectModelRules, driver.ProjectRoleRules}},
	} {
		if scope.root == "" {
			continue
		}
		root, err := pathsecurity.ResolveExisting(scope.root)
		if err != nil {
			return driver.RuleBundle{}, ruleError(scope.levels[0], ".", err)
		}
		if scope.levels[0] == driver.ProjectRules {
			root, err = ruleComponent(root, ".starscode", true)
			if err != nil {
				return driver.RuleBundle{}, ruleError(driver.ProjectRules, ".starscode", err)
			}
			if root == "" {
				continue
			}
		}
		sources, err := readRuleScope(root, scope.levels, keys)
		if err != nil {
			return driver.RuleBundle{}, err
		}
		documents = append(documents, sources...)
	}
	return mergeRules(documents, selection.Driver)
}

func readRuleScope(root string, levels [4]driver.RuleLevel, keys [3]string) ([]ruleDocument, error) {
	var documents []ruleDocument
	add := func(root, file string, level driver.RuleLevel, required bool) error {
		text, found, err := readRuleFile(root, AgentsFilename)
		if err == nil && !found && required {
			err = os.ErrNotExist
		}
		if err != nil {
			return ruleError(level, file, err)
		}
		if found {
			doc, err := parseRuleDocument(text, driver.RuleSource{Level: level, File: file})
			if err != nil {
				return ruleError(level, file, err)
			}
			documents = append(documents, doc)
		}
		return nil
	}
	if err := add(root, AgentsFilename, levels[0], false); err != nil {
		return nil, err
	}
	agents, err := ruleComponent(root, "agents", true)
	if err != nil {
		return nil, ruleError(levels[0], "agents", err)
	}
	if agents == "" {
		return documents, nil
	}
	index, found, err := readRuleFile(agents, "index.json")
	if err != nil {
		return nil, ruleError(levels[0], ruleIndexFile, err)
	}
	if !found {
		return documents, nil
	}
	aliases, err := matchRuleIndex(index, keys)
	if err != nil {
		return nil, ruleError(levels[0], ruleIndexFile, err)
	}
	for i, alias := range aliases {
		if alias == "" {
			continue
		}
		level := levels[i+1]
		file := "agents/" + alias + "/" + AgentsFilename
		dir, err := ruleComponent(agents, alias, true)
		if err == nil && dir == "" {
			err = os.ErrNotExist
		}
		if err != nil {
			return nil, ruleError(level, file, err)
		}
		if err := add(dir, file, level, true); err != nil {
			return nil, err
		}
	}
	return documents, nil
}

func ruleError(level driver.RuleLevel, file string, err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = fmt.Errorf("%s: %w", pathErr.Op, pathErr.Err)
	}
	return fmt.Errorf("%w: %s %s: %w", driver.RulesError, level, file, err)
}

// The parent has already been checked. Lstat catches links even when dangling.
// The resolved identity also catches redirects such as Windows junctions.
func ruleComponent(parent, name string, directory bool) (string, error) {
	path := filepath.Join(parent, name)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("symbolic links are not allowed")
	}
	if directory && !info.IsDir() {
		return "", errors.New("expected a directory")
	}
	if !directory && !info.Mode().IsRegular() {
		return "", errors.New("expected a regular file")
	}
	real, err := pathsecurity.ResolveExisting(path)
	if err != nil {
		return "", err
	}
	if relative, err := filepath.Rel(path, real); err != nil || relative != "." {
		return "", errors.New("redirected paths are not allowed")
	}
	return path, nil
}

func readRuleFile(dir, name string) (string, bool, error) {
	path, err := ruleComponent(dir, name, false)
	if err != nil || path == "" {
		return "", false, err
	}
	file, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, driver.MaxRuleFileBytes+1))
	if err != nil {
		return "", false, err
	}
	if len(raw) > driver.MaxRuleFileBytes {
		return "", false, fmt.Errorf("exceeds %d bytes", driver.MaxRuleFileBytes)
	}
	if !utf8.Valid(raw) {
		line := 1
		for len(raw) != 0 {
			r, size := utf8.DecodeRune(raw)
			if r == utf8.RuneError && size == 1 {
				return "", false, fmt.Errorf("line %d: invalid UTF-8", line)
			}
			if r == '\n' {
				line++
			}
			raw = raw[size:]
		}
	}
	return strings.TrimPrefix(string(raw), "\ufeff"), true, nil
}

func parseRuleDocument(text string, source driver.RuleSource) (ruleDocument, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if err := injectscan.Scan(text); err != nil {
		return ruleDocument{}, err
	}
	doc := ruleDocument{source: source, lines: strings.Split(text, "\n")}
	seen := make(map[string]bool)
	var current ruleBlock
	for i, raw := range doc.lines {
		line := strings.Trim(raw, " \t")
		if !strings.HasPrefix(line, "<!-- starscode:") {
			continue
		}
		if line == "<!-- starscode:end -->" {
			if current.name == "" {
				return ruleDocument{}, fmt.Errorf("line %d: block end without an open block", i+1)
			}
			current.end = i
			doc.blocks = append(doc.blocks, current)
			current = ruleBlock{}
			continue
		}
		name, start := strings.CutPrefix(line, "<!-- starscode:block ")
		name, closed := strings.CutSuffix(name, " -->")
		if !start || !closed || !driver.ValidRuleBlockName(name) {
			return ruleDocument{}, fmt.Errorf("line %d: invalid StarsCode block directive", i+1)
		}
		if current.name != "" {
			return ruleDocument{}, fmt.Errorf("line %d: nested block %q", i+1, name)
		}
		if seen[name] {
			return ruleDocument{}, fmt.Errorf("line %d: repeated block %q", i+1, name)
		}
		seen[name] = true
		current = ruleBlock{name: name, start: i}
	}
	if current.name != "" {
		return ruleDocument{}, fmt.Errorf("line %d: unclosed block %q", current.start+1, current.name)
	}
	return doc, nil
}

func mergeRules(documents []ruleDocument, driverID string) (driver.RuleBundle, error) {
	summary := driver.RuleSummary{
		Sources: make([]driver.RuleSource, len(documents)), Overrides: []driver.RuleOverride{},
		Delivery: driver.RuleDelivery{Method: driver.NativeSystemPrompt, State: driver.RulesPrepared},
	}
	winners := make(map[string]driver.RuleLevel)
	for _, doc := range documents {
		for _, block := range doc.blocks {
			if previous, exists := winners[block.name]; exists {
				summary.Overrides = append(summary.Overrides, driver.RuleOverride{
					Name: block.name, From: previous, To: doc.source.Level,
					Cleared: strings.TrimSpace(strings.Join(doc.lines[block.start+1:block.end], "\n")) == "",
				})
			}
			winners[block.name] = doc.source.Level
		}
	}
	bodies := make([]string, len(documents))
	remaining := driver.MaxRuleRunes
	for i := len(documents) - 1; i >= 0; i-- {
		doc := documents[i]
		var lines []string
		previous := 0
		for _, block := range doc.blocks {
			lines = append(lines, doc.lines[previous:block.start]...)
			if winners[block.name] == doc.source.Level {
				lines = append(lines, doc.lines[block.start+1:block.end]...)
			}
			previous = block.end + 1
		}
		lines = append(lines, doc.lines[previous:]...)
		body := []rune(strings.TrimSpace(strings.Join(lines, "\n")))
		source := doc.source
		source.MergedRunes, source.KeptRunes = len(body), min(len(body), remaining)
		summary.Truncated = summary.Truncated || source.KeptRunes < source.MergedRunes
		remaining -= source.KeptRunes
		bodies[i], summary.Sources[i] = string(body[:source.KeptRunes]), source
	}
	var text strings.Builder
	for i, body := range bodies {
		if body != "" {
			if text.Len() == 0 {
				text.WriteString(AgentsPreamble)
			}
			text.WriteString("\n\n### " + string(summary.Sources[i].Level) + "\n" + body)
		}
	}
	summary.Bytes = text.Len()
	digest := sha256.Sum256([]byte(text.String()))
	summary.SHA256 = hex.EncodeToString(digest[:])
	if driverID != driver.NativeID {
		summary.Delivery.Method = driver.DriverInput
	} else if summary.Bytes == 0 {
		summary.Delivery.State = driver.RulesEmpty
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		return driver.RuleBundle{}, fmt.Errorf("%w: summarize rules: %w", driver.RulesError, err)
	}
	if len(raw) > driver.MaxRuleSummaryBytes {
		return driver.RuleBundle{}, fmt.Errorf("%w: rule summary exceeds %d bytes", driver.RulesError, driver.MaxRuleSummaryBytes)
	}
	return driver.NewRuleBundle(text.String(), summary), nil
}
