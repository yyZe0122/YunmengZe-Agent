package providerconfig

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/modelcatalog"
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
	return loadSnapshot(prepared.Path, prepared.env)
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
	env, err := LoadEnvFromConfigDir(dir)
	if err != nil {
		return nil, err
	}
	return loadSnapshot(path, env)
}

func loadSnapshot(path string, env map[string]string) (*Snapshot, error) {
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
	values := configValues{base, env}
	for name, provider := range file.Provider {
		if provider.Driver != "" {
			continue
		}
		provider.Options.APIKey, err = values.resolve(provider.Options.APIKey)
		if err != nil {
			snapshot.providerErrors[name] = fmt.Errorf("provider %s apiKey: %w", name, err)
			continue
		}
		provider.Options.Headers, err = values.resolveMap(provider.Options.Headers)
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
	if err = snapshot.Chat.resolveWeb(values); err != nil {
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
			server.Env, err = values.resolveMap(server.Env)
			if err != nil {
				return nil, fmt.Errorf("mcp %s env: %w", name, err)
			}
			server.Headers, err = values.resolveMap(server.Headers)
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
		if id, _, ok := strings.Cut(model.ID, "/"); ok && ValidModelRef(model.ID) && file.Provider[strings.TrimSpace(id)].Driver != "" {
			continue
		}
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

// TaskRoles are the configured additions to the built-in task roles.
func (s *Snapshot) TaskRoles() []string { return slices.Clone([]string(s.file.Roles)) }

func (s *Snapshot) HasRole(role string) bool {
	return driver.BuiltinRole(role) || slices.Contains(s.file.Roles, role)
}

func (s *Snapshot) TaskModel(parentModel, role string) string {
	if role == driver.RoleWeb && s.Roles[RoleWeb] != "" {
		return s.Roles[RoleWeb]
	}
	if subagent := s.Roles[RoleSubagent]; subagent != "" {
		return subagent
	}
	return parentModel
}

// ProviderInstance identifies a declared provider without its configuration.
type ProviderInstance struct {
	ID     string
	Driver string
}

// ProviderInstances returns the declared instances in ID order.
func (s *Snapshot) ProviderInstances() []ProviderInstance {
	instances := make([]ProviderInstance, 0, len(s.file.Provider))
	for id, provider := range s.file.Provider {
		driverID := provider.Driver
		if driverID == "" {
			driverID = driver.NativeID
		}
		instances = append(instances, ProviderInstance{ID: id, Driver: driverID})
	}
	slices.SortFunc(instances, func(a, b ProviderInstance) int { return strings.Compare(a.ID, b.ID) })
	return instances
}

// ModelDriver selects the backend declared for a full model reference.
func (s *Snapshot) ModelDriver(ref string) (string, error) {
	provider, _, ok := driver.SplitModelRef(ref)
	if !ok {
		return "", driver.InvalidSelection
	}
	configured, ok := s.file.Provider[provider]
	if !ok {
		return "", driver.UnknownProvider
	}
	if configured.Driver == "" {
		return driver.NativeID, nil
	}
	return configured.Driver, nil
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
		return nil, fmt.Errorf("%w: model must use provider/model format", driver.InvalidSelection)
	}
	configured, exists := s.file.Provider[provider]
	if !exists {
		return nil, fmt.Errorf("%w: selected provider %q is not configured", driver.UnknownProvider, provider)
	}
	if configured.Driver != "" {
		return nil, providerFieldError(provider, "driver", "official instance cannot be selected by Native")
	}
	modelConfig, exists := lookupModel(configured.Models, provider, model)
	if !exists {
		return nil, fmt.Errorf("%w: %w", driver.UnknownModel, errModelNotInCatalog(provider, model, configured.Models))
	}
	if err := s.providerErrors[provider]; err != nil {
		return nil, fmt.Errorf("%w: %w", driver.ModelUnavailable, err)
	}
	resolved, err := resolveProvider(s.path, provider, model, configured, modelConfig)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", driver.ModelUnavailable, err)
	}
	return &resolved, nil
}

// EffectPermissions narrows the available effects to the enabled features.
func EffectPermissions(chat ChatConfig, mcp MCPConfig) driver.Permission {
	permission := driver.AllEffects
	if !chat.TaskEnabled() {
		permission &^= driver.Task
	}
	if !mcp.IsEnabled() {
		permission &^= driver.MCP
	}
	return permission
}
