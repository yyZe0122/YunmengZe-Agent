package driver

import (
	"regexp"
	"slices"
)

const (
	MaxRuleFileBytes    = 128 << 10
	MaxRuleRunes        = 16_000
	MaxRuleSummaryBytes = 64 << 10

	RulesError SelectionError = "rules_error"

	NativeSystemPrompt = "native_system_prompt"
	DriverInput        = "driver_input"
	RulesPrepared      = "prepared"
	RulesEmpty         = "empty"
	RulesApplied       = "applied"
)

type RuleLevel string

const (
	GlobalRules          RuleLevel = "global"
	GlobalProviderRules  RuleLevel = "global/provider"
	GlobalModelRules     RuleLevel = "global/model"
	GlobalRoleRules      RuleLevel = "global/role"
	ProjectRules         RuleLevel = "project"
	ProjectProviderRules RuleLevel = "project/provider"
	ProjectModelRules    RuleLevel = "project/model"
	ProjectRoleRules     RuleLevel = "project/role"
)

var ruleLevels = [...]RuleLevel{
	GlobalRules, GlobalProviderRules, GlobalModelRules, GlobalRoleRules,
	ProjectRules, ProjectProviderRules, ProjectModelRules, ProjectRoleRules,
}

func (l RuleLevel) Priority() int { return slices.Index(ruleLevels[:], l) }

var (
	ruleAlias = regexp.MustCompile(`^rule-[a-z0-9][a-z0-9_-]{0,47}$`)
	ruleBlock = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
)

func ValidRuleAlias(alias string) bool    { return ruleAlias.MatchString(alias) }
func ValidRuleBlockName(name string) bool { return ruleBlock.MatchString(name) }

// RuleBundle carries the exact prompt text and its non-sensitive provenance.
type RuleBundle struct {
	Text    string
	summary RuleSummary
}

func NewRuleBundle(text string, summary RuleSummary) RuleBundle {
	return RuleBundle{Text: text, summary: summary.Clone()}
}

func (b RuleBundle) Summary() RuleSummary { return b.summary.Clone() }
func (b RuleBundle) SHA256() string       { return b.summary.SHA256 }

type RuleSummary struct {
	Sources   []RuleSource   `json:"sources"`
	Overrides []RuleOverride `json:"overrides"`
	Truncated bool           `json:"truncated"`
	Bytes     int            `json:"bytes"`
	SHA256    string         `json:"sha256"`
	Delivery  RuleDelivery   `json:"delivery"`
}

func (s RuleSummary) Clone() RuleSummary {
	s.Sources = slices.Clone(s.Sources)
	s.Overrides = slices.Clone(s.Overrides)
	return s
}

type RuleSource struct {
	Level       RuleLevel `json:"level"`
	File        string    `json:"file"`
	MergedRunes int       `json:"merged_runes"`
	KeptRunes   int       `json:"kept_runes"`
}

type RuleOverride struct {
	Name    string    `json:"name"`
	From    RuleLevel `json:"from"`
	To      RuleLevel `json:"to"`
	Cleared bool      `json:"cleared"`
}

type RuleDelivery struct {
	Method string `json:"method"`
	State  string `json:"state"`
}

// RuleReceipt confirms that a specific node start's rules are in a request.
type RuleReceipt func(sha256 string) error
