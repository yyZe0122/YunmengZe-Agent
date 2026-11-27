package providerconfig

import (
	"fmt"
	"strings"
)

// ChatConfig contains only settings used by the local agent.
type ChatConfig struct {
	Compaction    *ChatCompactionConfig        `json:"compaction,omitempty"`
	MaxIterations int                          `json:"max_iterations,omitempty"`
	Commands      map[string]ChatCommandConfig `json:"commands,omitempty"`
	Web           *ChatWebConfig               `json:"web,omitempty"`
	Skills        *ChatFeatureConfig           `json:"skills,omitempty"`
	Vision        *ChatFeatureConfig           `json:"vision,omitempty"`
	Task          *ChatFeatureConfig           `json:"task,omitempty"`
}
type ChatFeatureConfig struct {
	Enabled *bool `json:"enabled,omitempty"`
}
type ChatCompactionConfig = ChatFeatureConfig
type ChatCommandConfig struct {
	Description string `json:"description,omitempty"`
	Template    string `json:"template"`
}
type ChatWebConfig struct {
	Enabled    *bool  `json:"enabled,omitempty"`
	Search     string `json:"search,omitempty"`
	SearxNGURL string `json:"searxng_url,omitempty"`
	TavilyKey  string `json:"tavily_key,omitempty"`
}

const (
	WebSearchDDG     = "ddg"
	WebSearchSearxNG = "searxng"
	WebSearchTavily  = "tavily"
)

func (c ChatConfig) CompactionEnabled() bool {
	return featureEnabled(c.Compaction)
}
func featureEnabled(c *ChatFeatureConfig) bool {
	return c == nil || c.Enabled == nil || *c.Enabled
}
func (c ChatConfig) SkillsEnabled() bool { return featureEnabled(c.Skills) }
func (c ChatConfig) VisionEnabled() bool { return featureEnabled(c.Vision) }
func (c ChatConfig) TaskEnabled() bool   { return featureEnabled(c.Task) }
func (c ChatConfig) WebEnabled() bool {
	return c.Web == nil || c.Web.Enabled == nil || *c.Web.Enabled
}
func (c ChatConfig) WebSearchBackend() string {
	if c.Web == nil || strings.TrimSpace(c.Web.Search) == "" {
		return WebSearchDDG
	}
	return strings.ToLower(strings.TrimSpace(c.Web.Search))
}
func (c ChatConfig) validate() error {
	if c.MaxIterations < 0 || c.MaxIterations > 256 {
		return fmt.Errorf("chat.max_iterations must be 0..256")
	}
	if err := validateChatCommands(c.Commands); err != nil {
		return err
	}
	return c.validateWeb()
}
