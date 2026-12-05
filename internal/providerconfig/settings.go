package providerconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const (
	defaultMaxIterations   = 32
	DefaultMaxDuration     = 30 * time.Minute
	DefaultRepeatLimit     = 3
	DefaultTaskDepth       = 5
	DefaultTaskTreeNodes   = 128
	DefaultTaskConcurrency = 2
	MaxTaskDepth           = 8
	MaxTaskTreeNodes       = 256
	MaxTaskConcurrency     = 16
)

// ChatConfig holds the local agent's run limits and feature settings.
type ChatConfig struct {
	Compaction    *ChatCompactionConfig        `json:"compaction,omitempty"`
	MaxIterations int                          `json:"max_iterations"`
	MaxDuration   time.Duration                `json:"max_duration"`
	RepeatLimit   int                          `json:"repeat_limit"`
	Commands      map[string]ChatCommandConfig `json:"commands,omitempty"`
	Web           *ChatWebConfig               `json:"web,omitempty"`
	Skills        *ChatFeatureConfig           `json:"skills,omitempty"`
	Task          *ChatTaskConfig              `json:"task,omitempty"`
}

func defaultChatConfig() ChatConfig {
	return ChatConfig{MaxIterations: defaultMaxIterations, MaxDuration: DefaultMaxDuration, RepeatLimit: DefaultRepeatLimit}
}

type chatConfigFields ChatConfig

type chatConfigJSON struct {
	*chatConfigFields
	MaxIterations chatIterations `json:"max_iterations"`
	MaxDuration   chatDuration   `json:"max_duration,omitempty"`
	RepeatLimit   chatRepeat     `json:"repeat_limit,omitempty"`
}

func (c *ChatConfig) UnmarshalJSON(data []byte) error {
	next := defaultChatConfig()
	wire := chatConfigJSON{
		chatConfigFields: (*chatConfigFields)(&next),
		MaxIterations:    chatIterations(next.MaxIterations),
		MaxDuration:      chatDuration(next.MaxDuration),
		RepeatLimit:      chatRepeat(next.RepeatLimit),
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	if err := requireEOF(decoder); err != nil {
		return err
	}
	next.MaxIterations = int(wire.MaxIterations)
	next.MaxDuration = time.Duration(wire.MaxDuration)
	next.RepeatLimit = int(wire.RepeatLimit)
	*c = next
	return nil
}

func (c ChatConfig) MarshalJSON() ([]byte, error) {
	return json.Marshal(chatConfigJSON{
		chatConfigFields: (*chatConfigFields)(&c),
		MaxIterations:    chatIterations(c.MaxIterations),
		MaxDuration:      chatDuration(c.MaxDuration),
		RepeatLimit:      chatRepeat(c.RepeatLimit),
	})
}

type chatIterations int
type chatDuration time.Duration
type chatRepeat int

func (n *chatIterations) UnmarshalJSON(data []byte) error {
	return decodeChatInt(data, "max_iterations", (*int)(n), 0, 256)
}

func (n *chatRepeat) UnmarshalJSON(data []byte) error {
	return decodeChatInt(data, "repeat_limit", (*int)(n), 2, 8)
}

func decodeChatInt(data []byte, name string, target *int, low, high int) error {
	var value *int
	if err := json.Unmarshal(data, &value); err != nil || value == nil || *value < low || *value > high {
		return fmt.Errorf("chat.%s must be an integer in %d..%d", name, low, high)
	}
	*target = *value
	return nil
}

func (d *chatDuration) UnmarshalJSON(data []byte) error {
	var value *string
	if err := json.Unmarshal(data, &value); err != nil || value == nil {
		return fmt.Errorf("chat.max_duration must be a Go duration string")
	}
	duration, err := time.ParseDuration(*value)
	if err != nil || duration < time.Second || duration > 24*time.Hour {
		return fmt.Errorf("chat.max_duration must be a Go duration in 1s..24h")
	}
	*d = chatDuration(duration)
	return nil
}

func (d chatDuration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

type ChatFeatureConfig struct {
	Enabled *bool `json:"enabled,omitempty"`
}

type ChatTaskConfig struct {
	Enabled        *bool `json:"enabled,omitempty"`
	MaxDepth       int   `json:"max_depth"`
	MaxTreeNodes   int   `json:"max_tree_nodes"`
	MaxConcurrency int   `json:"max_concurrency"`
}

func (c *ChatTaskConfig) UnmarshalJSON(data []byte) error {
	var wire struct {
		Enabled        *bool           `json:"enabled"`
		MaxDepth       json.RawMessage `json:"max_depth"`
		MaxTreeNodes   json.RawMessage `json:"max_tree_nodes"`
		MaxConcurrency json.RawMessage `json:"max_concurrency"`
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&wire); err != nil {
		return err
	}
	if err := requireEOF(d); err != nil {
		return err
	}
	next := ChatTaskConfig{Enabled: wire.Enabled, MaxDepth: DefaultTaskDepth, MaxTreeNodes: DefaultTaskTreeNodes, MaxConcurrency: DefaultTaskConcurrency}
	if wire.MaxDepth != nil {
		if err := decodeChatInt(wire.MaxDepth, "task.max_depth", &next.MaxDepth, 0, MaxTaskDepth); err != nil {
			return err
		}
	}
	if wire.MaxTreeNodes != nil {
		if err := decodeChatInt(wire.MaxTreeNodes, "task.max_tree_nodes", &next.MaxTreeNodes, 1, MaxTaskTreeNodes); err != nil {
			return err
		}
	}
	if wire.MaxConcurrency != nil {
		if err := decodeChatInt(wire.MaxConcurrency, "task.max_concurrency", &next.MaxConcurrency, 1, MaxTaskConcurrency); err != nil {
			return err
		}
	}
	*c = next
	return nil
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
func (c ChatConfig) TaskEnabled() bool {
	return c.Task == nil || c.Task.Enabled == nil || *c.Task.Enabled
}
func (c ChatConfig) TaskLimits() (depth, nodes int) {
	if c.Task == nil {
		return DefaultTaskDepth, DefaultTaskTreeNodes
	}
	return c.Task.MaxDepth, c.Task.MaxTreeNodes
}
func (c ChatConfig) TaskConcurrency() int {
	if c.Task == nil {
		return DefaultTaskConcurrency
	}
	return c.Task.MaxConcurrency
}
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
	if err := validateChatCommands(c.Commands); err != nil {
		return err
	}
	return c.validateWeb()
}
