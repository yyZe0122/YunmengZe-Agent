package providerconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/modelcatalog"
)

func (r *taskRoles) UnmarshalJSON(data []byte) error {
	var roles []string
	if err := json.Unmarshal(data, &roles); err != nil || roles == nil {
		return errors.New("roles must be an array of task role names")
	}
	seen := make(map[string]bool, len(roles))
	for _, role := range roles {
		switch {
		case !driver.ValidRole(role):
			return fmt.Errorf("roles: %q must match ^[a-z][a-z0-9_-]{0,63}$", role)
		case driver.BuiltinRole(role):
			return fmt.Errorf("roles: %q is a built-in role", role)
		case seen[role]:
			return fmt.Errorf("roles: duplicate role %q", role)
		}
		seen[role] = true
	}
	*r = roles
	return nil
}

// Role names and reference syntax remain strict even for disabled capabilities.
func validateModelRoles(config File) error {
	if len(config.Models) == 0 {
		return nil
	}
	for role, ref := range config.Models {
		role = strings.TrimSpace(role)
		if role == "" {
			return errors.New("models map has empty role key")
		}
		if role == RoleMain {
			return errors.New(`models.main is not allowed; use top-level "model"`)
		}
		if _, ok := allowedModelRoles[role]; !ok {
			return fmt.Errorf("models.%s is not a supported role (allowed: %s)", role, allowedModelRoleList())
		}
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		if !ValidModelRef(ref) {
			return fmt.Errorf("models.%s must use provider/model format", role)
		}
	}
	return nil
}

// ValidModelRef reports whether ref has a nonempty provider and model separated by the first slash.
func ValidModelRef(ref string) bool {
	providerID, modelID, ok := strings.Cut(ref, "/")
	return ok && strings.TrimSpace(providerID) != "" && strings.TrimSpace(modelID) != ""
}

// lookupModel finds a model entry under provider.models (OpenCode-style).
// Selection modelID is everything after the first '/' in "provider/model…"; catalog
// keys match that segment exactly and may themselves contain '/'.
// Also accept a mistaken key "providerID/modelID" when selection modelID is bare.
// Empty catalog: ok with zero Model (pass-through wire id = modelID).
func lookupModel(catalog map[string]Model, providerID, modelID string) (Model, bool) {
	if len(catalog) == 0 {
		return Model{}, true
	}
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return Model{}, false
	}
	if m, ok := catalog[modelID]; ok {
		return m, true
	}
	// Mistaken catalog key: "provider/model" while selection model segment is bare.
	providerID = strings.TrimSpace(providerID)
	if providerID != "" {
		if m, ok := catalog[providerID+"/"+modelID]; ok {
			return m, true
		}
	}
	return Model{}, false
}

func errModelNotInCatalog(providerID, modelID string, catalog map[string]Model) error {
	keys := make([]string, 0, len(catalog))
	for k := range catalog {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	hint := `; catalog key must equal the model segment of selection (after first "/"; may contain "/") or set models.<key>.id for wire override`
	if providerID != "" && modelID != "" {
		for _, k := range keys {
			if k == providerID+"/"+modelID {
				hint = fmt.Sprintf(`; catalog key %q matches provider/model — use bare or nested model segment %q as the key`, k, modelID)
				break
			}
		}
	}
	return fmt.Errorf("model %q is not in provider %q catalog (keys: %s)%s", modelID, providerID, strings.Join(keys, ", "), hint)
}

func decodeConfigFile(path string) (File, error) {
	file, err := os.Open(path)
	if err != nil {
		return File{}, fmt.Errorf("open provider config %s: %w", path, err)
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(file, 1<<20))
	decoder.DisallowUnknownFields()
	var config File
	if err := decoder.Decode(&config); err != nil {
		return File{}, fmt.Errorf("decode provider config %s: %w", path, err)
	}
	if err := requireEOF(decoder); err != nil {
		return File{}, fmt.Errorf("decode provider config %s: %w", path, err)
	}
	return config, nil
}

// resolveProvider consumes credentials already resolved by the config loader.
func resolveProvider(path, providerID, modelID string, provider Provider, modelConfig Model) (Resolved, error) {
	protocol, err := resolveProtocol(provider.Protocol, provider.Type)
	if err != nil {
		return Resolved{}, fmt.Errorf("provider %q: %w", providerID, err)
	}
	// OpenCode: selection = providerID + "/" + modelID; modelID may contain '/'.
	// Wire id = models.<key>.id if set, else modelID (never strip provider prefix).
	wireID := strings.TrimSpace(modelConfig.ID)
	if wireID == "" {
		wireID = modelID
	}
	baseURL := strings.TrimSpace(provider.Options.BaseURL)
	if baseURL == "" {
		return Resolved{}, fmt.Errorf("provider %q baseURL is required", providerID)
	}
	responseFormat := strings.TrimSpace(modelConfig.ResponseFormat)
	if responseFormat == "" {
		responseFormat = strings.TrimSpace(provider.Options.ResponseFormat)
	}
	if protocol != ProtocolOpenAIChat && responseFormat != "" {
		return Resolved{}, fmt.Errorf("provider %q responseFormat is only supported by openai-chat", providerID)
	}
	if modelConfig.Temperature != nil && (*modelConfig.Temperature < 0 || *modelConfig.Temperature > 2) {
		return Resolved{}, fmt.Errorf("model %q temperature must be between 0 and 2", modelID)
	}
	if err := applyModelLimits(&modelConfig, modelID); err != nil {
		return Resolved{}, err
	}
	reasoningEffort := strings.TrimSpace(modelConfig.ReasoningEffort)
	if reasoningEffort != "" && protocol != ProtocolOpenAIChat && protocol != ProtocolOpenAIResponses {
		return Resolved{}, fmt.Errorf("model %q reasoningEffort is only supported by OpenAI-compatible protocols", modelID)
	}
	if modelConfig.NativeCompaction && protocol != ProtocolOpenAIResponses {
		return Resolved{}, fmt.Errorf("model %q nativeCompaction requires openai-responses", modelID)
	}
	return Resolved{
		NativeCompaction: modelConfig.NativeCompaction,
		Source:           path, SelectionRef: providerID + "/" + modelID,
		ProviderID: providerID, Protocol: protocol, ModelID: wireID,
		BaseURL: baseURL, APIKey: provider.Options.APIKey,
		CompletionPath:  strings.TrimSpace(provider.Options.CompletionPath),
		ResponseFormat:  responseFormat,
		Temperature:     modelConfig.Temperature,
		MaxTokens:       modelConfig.MaxTokens,
		ContextWindow:   modelConfig.ContextWindow,
		ReasoningEffort: reasoningEffort,

		AnthropicVersion: strings.TrimSpace(provider.Options.AnthropicVersion),
		Headers:          provider.Options.Headers,
	}, nil
}

func applyModelLimits(modelConfig *Model, modelID string) error {
	if modelConfig.MaxTokens < 0 {
		return fmt.Errorf("model %q maxTokens must not be negative", modelID)
	}
	if modelConfig.ContextWindow < 0 {
		return fmt.Errorf("model %q contextWindow must not be negative", modelID)
	}
	if modelConfig.Limit != nil {
		if modelConfig.Limit.Context < 0 {
			return fmt.Errorf("model %q limit.context must not be negative", modelID)
		}
		if modelConfig.Limit.Output < 0 {
			return fmt.Errorf("model %q limit.output must not be negative", modelID)
		}
		if modelConfig.ContextWindow == 0 && modelConfig.Limit.Context > 0 {
			modelConfig.ContextWindow = modelConfig.Limit.Context
		}
		if modelConfig.MaxTokens == 0 && modelConfig.Limit.Output > 0 {
			modelConfig.MaxTokens = modelConfig.Limit.Output
		}
	}

	query := strings.TrimSpace(modelConfig.ID)
	if query == "" {
		query = modelID
	}
	limits := modelcatalog.Lookup(query)
	if modelConfig.ContextWindow == 0 {
		modelConfig.ContextWindow = limits.Context
	}
	if modelConfig.MaxTokens == 0 {
		output := limits.Output
		if output <= 0 {
			output = modelcatalog.DefaultMaxOutput
		}
		modelConfig.MaxTokens = min(output, 16384, max(1, modelConfig.ContextWindow/4))
	}
	if modelConfig.MaxTokens >= modelConfig.ContextWindow {
		return fmt.Errorf("model %q maxTokens must be smaller than contextWindow", modelID)
	}
	return nil
}

func resolveProtocol(protocol, providerType string) (string, error) {
	protocol = strings.TrimSpace(protocol)
	providerType = strings.TrimSpace(providerType)
	if protocol == "" && providerType == "" {
		return ProtocolOpenAIChat, nil
	}
	resolvedProtocol, err := normalizeProtocol(protocol)
	if err != nil && protocol != "" {
		return "", err
	}
	resolvedType, err := normalizeProtocol(providerType)
	if err != nil && providerType != "" {
		return "", fmt.Errorf("unsupported type %q", providerType)
	}
	if resolvedProtocol != "" && resolvedType != "" && resolvedProtocol != resolvedType {
		return "", fmt.Errorf("protocol %q conflicts with type %q", protocol, providerType)
	}
	if resolvedProtocol != "" {
		return resolvedProtocol, nil
	}
	return resolvedType, nil
}

func normalizeProtocol(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return "", nil
	case ProtocolOpenAIChat, "openai-chat-completions", "chat-completions", "openai-compatible", "openai-compat", "ollama", "lmstudio", "llamacpp", "vllm", "litellm":
		return ProtocolOpenAIChat, nil
	case ProtocolOpenAIResponses, "openai", "responses":
		return ProtocolOpenAIResponses, nil
	case ProtocolAnthropicMessages, "anthropic", "anthropic-compatible", "claude":
		return ProtocolAnthropicMessages, nil
	case ProtocolGeminiGenerate, "gemini", "google", "google-generative-ai":
		return ProtocolGeminiGenerate, nil
	default:
		return "", fmt.Errorf("unsupported protocol %q", value)
	}
}

func requireEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("configuration contains multiple JSON values")
		}
		return err
	}
	return nil
}

type configValues struct {
	dir string
	env map[string]string
}

func (c configValues) resolve(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if inner, ok := placeholder(value, "env"); ok {
		if value := strings.TrimSpace(os.Getenv(inner)); value != "" {
			return value, nil
		}
		if value := strings.TrimSpace(c.env[envKey(inner)]); value != "" {
			return value, nil
		}
		return "", fmt.Errorf("environment variable %s is unavailable", inner)
	}
	if inner, ok := placeholder(value, "file"); ok {
		path := inner
		if !filepath.IsAbs(path) {
			path = filepath.Join(c.dir, path)
		}
		content, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			return "", err
		}
		resolved := strings.TrimSpace(string(content))
		if resolved == "" {
			return "", errors.New("referenced file is empty")
		}
		return resolved, nil
	}
	return value, nil
}

func (c configValues) resolveMap(values map[string]string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	resolved := make(map[string]string, len(values))
	for name, value := range values {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, errors.New("header name is required")
		}
		resolvedValue, err := c.resolve(value)
		if err != nil {
			return nil, fmt.Errorf("header %q: %w", name, err)
		}
		resolved[name] = resolvedValue
	}
	return resolved, nil
}

func placeholder(value, kind string) (string, bool) {
	prefix := "{" + kind + ":"
	if !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, "}") {
		return "", false
	}
	inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(value, prefix), "}"))
	return inner, inner != ""
}
