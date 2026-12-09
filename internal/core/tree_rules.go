package core

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

type rulesRecord driver.RuleSummary

type rulesReceiptRecord struct {
	RunID    string `json:"run_id"`
	TaskID   string `json:"task_id"`
	StartSeq int64  `json:"start_seq"`
	SHA256   string `json:"sha256"`
}

type turnRuleStart struct {
	seq     int64
	taskID  string
	rules   *rulesRecord
	applied bool
	ended   bool
}

var (
	ruleHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	emptyRuleHash   = fmt.Sprintf("%x", sha256.Sum256(nil))
)

func (r *rulesRecord) UnmarshalJSON(raw []byte) error {
	if len(raw) > driver.MaxRuleSummaryBytes {
		return errors.New("committed rules summary exceeds 64 KiB")
	}
	var sources, overrides []json.RawMessage
	var delivery json.RawMessage
	if err := decodeRecordFields(raw, map[string]any{
		"sources": &sources, "overrides": &overrides, "truncated": &r.Truncated,
		"bytes": &r.Bytes, "sha256": &r.SHA256, "delivery": &delivery,
	}, nil); err != nil {
		return err
	}
	r.Sources = make([]driver.RuleSource, len(sources))
	for i, item := range sources {
		s := &r.Sources[i]
		if err := decodeRecordFields(item, map[string]any{
			"level": &s.Level, "file": &s.File, "merged_runes": &s.MergedRunes, "kept_runes": &s.KeptRunes,
		}, nil); err != nil {
			return fmt.Errorf("rules source %d: %w", i, err)
		}
	}
	r.Overrides = make([]driver.RuleOverride, len(overrides))
	for i, item := range overrides {
		o := &r.Overrides[i]
		if err := decodeRecordFields(item, map[string]any{
			"name": &o.Name, "from": &o.From, "to": &o.To, "cleared": &o.Cleared,
		}, nil); err != nil {
			return fmt.Errorf("rules override %d: %w", i, err)
		}
	}
	return decodeRecordFields(delivery, map[string]any{"method": &r.Delivery.Method, "state": &r.Delivery.State}, nil)
}

func (r *rulesRecord) validate(driverID string) error {
	if r.Sources == nil || r.Overrides == nil || !ruleHashPattern.MatchString(r.SHA256) {
		return errors.New("invalid committed rules summary")
	}
	encoded, err := json.Marshal(r)
	if err != nil || len(encoded) > driver.MaxRuleSummaryBytes {
		return errors.New("invalid size of committed rules summary")
	}
	seen := make(map[driver.RuleLevel]bool)
	previous := -1
	for _, source := range r.Sources {
		priority := source.Level.Priority()
		if priority <= previous || !validRuleFile(source.Level, source.File) || source.MergedRunes < 0 ||
			source.MergedRunes > driver.MaxRuleFileBytes {
			return errors.New("invalid committed rules source")
		}
		previous = priority
		seen[source.Level] = true
	}
	lastOverride := make(map[string]driver.RuleLevel)
	previous = -1
	for _, override := range r.Overrides {
		to := override.To.Priority()
		if !driver.ValidRuleBlockName(override.Name) || !seen[override.From] || !seen[override.To] ||
			override.From.Priority() >= to || to < previous ||
			(lastOverride[override.Name] != "" && lastOverride[override.Name] != override.From) {
			return errors.New("invalid committed rules override chain")
		}
		previous = to
		lastOverride[override.Name] = override.To
	}
	remaining, wrapping := driver.MaxRuleRunes, len(providerconfig.AgentsPreamble)
	truncated := false
	for _, source := range slices.Backward(r.Sources) {
		if source.KeptRunes != min(remaining, source.MergedRunes) {
			return errors.New("invalid committed rules budget allocation")
		}
		remaining -= source.KeptRunes
		truncated = truncated || source.KeptRunes < source.MergedRunes
		if source.KeptRunes > 0 {
			wrapping += len("\n\n### \n") + len(source.Level)
		}
	}
	kept := driver.MaxRuleRunes - remaining
	if r.Truncated != truncated || (kept == 0 && (r.Bytes != 0 || r.SHA256 != emptyRuleHash)) ||
		(kept > 0 && (r.Bytes < wrapping+kept || r.Bytes > wrapping+4*kept || r.SHA256 == emptyRuleHash)) {
		return errors.New("invalid committed rules size, truncation, or hash")
	}
	delivery := driver.RuleDelivery{Method: driver.DriverInput, State: driver.RulesPrepared}
	if driverID == driver.NativeID {
		delivery.Method = driver.NativeSystemPrompt
	}
	if kept == 0 && (driverID == driver.NativeID || isOfficialDriver(driverID)) {
		delivery.State = driver.RulesEmpty
	}
	if r.Delivery != delivery {
		return errors.New("invalid committed initial rules delivery")
	}
	return nil
}

func validRuleFile(level driver.RuleLevel, file string) bool {
	if level == driver.GlobalRules || level == driver.ProjectRules {
		return file == providerconfig.AgentsFilename
	}
	alias, prefix := strings.CutPrefix(file, "agents/")
	alias, suffix := strings.CutSuffix(alias, "/"+providerconfig.AgentsFilename)
	return prefix && suffix && driver.ValidRuleAlias(alias)
}

func (s *treeState) checkRootRules(row startRecord) error {
	if row.Rules == nil {
		if s.recordedRules || isOfficialDriver(row.Selection.Driver) {
			return errors.New("committed root rules disappeared")
		}
		return nil
	}
	if row.Selection.Driver == "" {
		return errors.New("committed root rules require a selection")
	}
	return row.Rules.validate(row.Selection.Driver)
}

func (s *treeState) nativeTaskStart(e driver.Event) bool {
	return e.Type == "task_start" && e.TaskID != "" && e.TaskID != s.view.TreeID &&
		(s.schedulerVersion != 0 && s.calls[e.TaskID].selection.Driver == driver.NativeID ||
			s.schedulerVersion == 0 && (s.selection.Driver == "" || s.selection.Driver == driver.NativeID))
}

func (s *treeState) checkTaskRules(row outputRecord) error {
	driverID := s.calls[row.Event.TaskID].selection.Driver
	if row.Event.Type == "task_start" && isOfficialDriver(driverID) {
		if row.Rules == nil {
			return fmt.Errorf("missing committed %s child rules", officialName(driverID))
		}
		return row.Rules.validate(driverID)
	}
	if s.nativeTaskStart(row.Event) && s.recordedRules {
		if row.Rules == nil {
			return errors.New("missing committed native task rules")
		}
		return row.Rules.validate(driver.NativeID)
	}
	if row.Rules != nil {
		return errors.New("unexpected committed task rules")
	}
	return nil
}

func (s *treeState) checkRulesReceipt(row rulesReceiptRecord) error {
	if s.active == "" || s.active != row.RunID {
		return errors.New("rules receipt does not match the active run")
	}
	if s.schedulerVersion != 0 && (s.calls[row.TaskID].state != running || s.cancelledScope(row.TaskID)) {
		return errors.New("rules receipt requires a running task")
	}
	selected := s.calls[row.TaskID].selection
	if s.rootBackends[identityOf(selected)].acpProfile.Name == providerconfig.KimiCodeACPProfile {
		return errors.New("kimi-code cannot acknowledge nonempty system rules")
	}
	method := driver.NativeSystemPrompt
	if selected.Driver != "" && selected.Driver != driver.NativeID {
		method = driver.DriverInput
	}
	for _, start := range slices.Backward(s.ruleStarts[row.RunID]) {
		if start.taskID == row.TaskID {
			if start.seq == row.StartSeq && !start.ended && !start.applied && start.rules != nil &&
				start.rules.Delivery == (driver.RuleDelivery{Method: method, State: driver.RulesPrepared}) &&
				start.rules.SHA256 == row.SHA256 {
				return nil
			}
			break
		}
	}
	return errors.New("rules receipt does not match an active, unapplied start")
}

func (s *treeState) rulesReady(taskID string) bool {
	for _, start := range slices.Backward(s.ruleStarts[s.active]) {
		if start.taskID == taskID {
			if start.rules == nil {
				return false
			}
			if start.applied {
				return true
			}
			if start.rules.Bytes != 0 {
				return false
			}
			if taskID == s.view.TreeID {
				bound := s.rootBackends[identityOf(s.calls[taskID].selection)]
				if bound.acpProfile.Name == providerconfig.KimiCodeACPProfile && !bound.ruleFree {
					return false
				}
			}
			return true
		}
	}
	return false
}

func nextRuleStart(starts []turnRuleStart, after int64) int {
	return sort.Search(len(starts), func(i int) bool { return starts[i].seq > after })
}

// TurnRules reads one recorded start from the run at the committed tree head.
func (c *Core) TurnRules(params localipc.TurnRulesParams) (localipc.TurnRulesResult, error) {
	if !idPattern.MatchString(params.TreeID) || !idPattern.MatchString(params.RunID) {
		return nil, errNotFound
	}
	if params.AfterSeq < 0 {
		return nil, localipc.CommandError("invalid_cursor")
	}
	if !c.beginActivity() {
		return nil, errClosing
	}
	defer c.endActivity()
	t := c.tree(params.TreeID)
	defer c.releaseTree(t)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.problem != nil {
		return nil, t.problem
	}
	state, err := c.loadTree(t)
	if errors.Is(err, errUnsupportedTree) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	starts, ok := state.ruleStarts[params.RunID]
	if !ok {
		return nil, errNotFound
	}
	i := nextRuleStart(starts, params.AfterSeq)
	if i == len(starts) {
		return localipc.TurnRulesResult{}, nil
	}
	start := starts[i]
	view := localipc.TurnRuleRecord{TaskID: start.taskID, StartSeq: start.seq, State: localipc.RulesUnrecorded}
	if start.rules != nil {
		view.Rules, err = json.Marshal(start.rules)
		if err != nil {
			return nil, commandError(errStorage, err)
		}
		view.State = start.rules.Delivery.State
		if start.applied {
			view.State = driver.RulesApplied
		}
	}
	return localipc.TurnRulesResult{view}, nil
}
