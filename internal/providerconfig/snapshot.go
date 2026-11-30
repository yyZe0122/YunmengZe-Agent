package providerconfig

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/yyZe0122/yunmengze-agent/internal/modelcatalog"
)

// Snapshot is immutable for the Engine lifetime, including resolved secret values.
type Snapshot struct {
	path           string
	file           File
	providerErrors map[string]error
	resolutions    map[string]modelResolution
	Chat           ChatConfig
	MCP            MCPConfig
	Main           string
	Roles          map[string]string
	Models         []ModelRef
}

type modelResolution struct {
	model *Resolved
	err   error
}

// PrepareSnapshot creates missing templates and reuses the prepared config path and environment.
func PrepareSnapshot(dir string) (*Snapshot, error) {
	prepared, err := EnsureConfig(dir)
	if err != nil {
		return nil, err
	}
	return loadSnapshot(prepared.Path)
}

// LoadSnapshot loads existing configuration without creating files or directories.
func LoadSnapshot(dir string) (*Snapshot, error) {
	path, err := findConfigPath(dir)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, fmt.Errorf("provider config not found in %s (expected %s or %s)", dir, LocalFilename, Filename)
	}
	if err := LoadEnvFromConfigDir(dir); err != nil {
		return nil, err
	}
	return loadSnapshot(path)
}

func loadSnapshot(path string) (*Snapshot, error) {
	file, err := decodeConfigFile(path)
	if err != nil {
		return nil, err
	}
	if err = validateModelRoles(file); err != nil {
		return nil, err
	}
	snapshot := &Snapshot{path: path, file: file, providerErrors: make(map[string]error), Main: strings.TrimSpace(file.Model), Roles: make(map[string]string)}
	if snapshot.Main == "" {
		return nil, errors.New("provider config model is required")
	}
	for role, ref := range file.Models {
		if ref = strings.TrimSpace(ref); ref != "" {
			snapshot.Roles[strings.TrimSpace(role)] = ref
		}
	}
	base := filepath.Dir(path)
	for name, provider := range file.Provider {
		provider.Options.APIKey, err = resolveValue(provider.Options.APIKey, base)
		if err != nil {
			snapshot.providerErrors[name] = fmt.Errorf("provider %s apiKey: %w", name, err)
			continue
		}
		provider.Options.Headers, err = resolveValues(provider.Options.Headers, base)
		if err != nil {
			snapshot.providerErrors[name] = fmt.Errorf("provider %s headers: %w", name, err)
			continue
		}
		file.Provider[name] = provider
	}
	snapshot.Chat = defaultChatConfig()
	if file.Chat != nil {
		snapshot.Chat = *file.Chat
	}
	if err = snapshot.Chat.resolveWeb(base); err != nil {
		return nil, err
	}
	if err = snapshot.Chat.validate(); err != nil {
		return nil, err
	}
	if file.MCP != nil {
		snapshot.MCP = *file.MCP
	}
	if err = snapshot.MCP.validate(); err != nil {
		return nil, err
	}
	if snapshot.MCP.IsEnabled() {
		for name, server := range snapshot.MCP.Servers {
			server.Env, err = resolveValues(server.Env, base)
			if err != nil {
				return nil, fmt.Errorf("mcp %s env: %w", name, err)
			}
			server.Headers, err = resolveValues(server.Headers, base)
			if err != nil {
				return nil, fmt.Errorf("mcp %s headers: %w", name, err)
			}
			snapshot.MCP.Servers[name] = server
		}
	}
	modelcatalog.Init(base)
	snapshot.Models = collectModelRefs(file)
	snapshot.resolutions = make(map[string]modelResolution, len(snapshot.Models))
	for i, model := range snapshot.Models {
		resolved, resolveErr := snapshot.resolve(model.ID)
		snapshot.resolutions[model.ID] = modelResolution{model: resolved, err: resolveErr}
		if resolveErr != nil {
			snapshot.Models[i].Unavailable = resolveErr.Error()
		}
	}
	if err := snapshot.resolutions[snapshot.Main].err; err != nil {
		return nil, fmt.Errorf("main model: %w", err)
	}
	for _, role := range []struct {
		name    string
		enabled bool
	}{
		{RoleSubagent, snapshot.Chat.TaskEnabled()},
		{RoleCompact, snapshot.Chat.CompactionEnabled()},
		{RoleWeb, snapshot.Chat.TaskEnabled() && snapshot.Chat.WebEnabled()},
	} {
		if ref := snapshot.Roles[role.name]; role.enabled && ref != "" {
			if err := snapshot.resolutions[ref].err; err != nil {
				return nil, fmt.Errorf("models.%s: %w", role.name, err)
			}
		}
	}
	return snapshot, nil
}
func (s *Snapshot) Resolve(ref string) (*Resolved, error) {
	ref = strings.TrimSpace(ref)
	if result, ok := s.resolutions[ref]; ok {
		if result.model == nil {
			return nil, result.err
		}
		resolved := *result.model
		return &resolved, result.err
	}
	return s.resolve(ref)
}

func (s *Snapshot) resolve(ref string) (*Resolved, error) {
	provider, model, ok := strings.Cut(ref, "/")
	provider, model = strings.TrimSpace(provider), strings.TrimSpace(model)
	if !ok || provider == "" || model == "" {
		return nil, errors.New("model must use provider/model format")
	}
	configured, exists := s.file.Provider[provider]
	if !exists {
		return nil, fmt.Errorf("selected provider %q is not configured", provider)
	}
	if err := s.providerErrors[provider]; err != nil {
		return nil, err
	}
	resolved, err := resolveProvider(s.path, provider, model, configured)
	return &resolved, err
}
