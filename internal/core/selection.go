package core

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/acp"
	"github.com/yyZe0122/starscode/v2/internal/driver/claude"
	"github.com/yyZe0122/starscode/v2/internal/driver/codex"
	"github.com/yyZe0122/starscode/v2/internal/driver/native"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

type driverRegistration struct {
	id      string
	backend driver.Driver
}

type registeredDriver struct {
	capabilities driver.Capabilities
	bind         func(native.Engine) driver.Driver
}

func registerDrivers(extra []driverRegistration) (map[string]registeredDriver, error) {
	registered := map[string]registeredDriver{
		driver.NativeID: {
			capabilities: (native.Driver{}).Describe(),
			bind:         func(engine native.Engine) driver.Driver { return native.NewDriver(engine) },
		},
		codex.ID:  {capabilities: (codex.Driver{}).Describe()},
		claude.ID: {capabilities: (claude.Driver{}).Describe()},
		acp.ID:    {capabilities: (acp.Driver{}).Describe()},
	}
	for _, entry := range extra {
		if _, exists := registered[entry.id]; exists {
			return nil, fmt.Errorf("duplicate driver %q", entry.id)
		}
		if !driver.SelectionValue(entry.id) || entry.backend == nil {
			return nil, errors.New("driver registration requires an ID and a backend")
		}
		caps := entry.backend.Describe()
		caps.Modes = slices.Clone(caps.Modes)
		registered[entry.id] = registeredDriver{capabilities: caps, bind: func(native.Engine) driver.Driver { return entry.backend }}
	}
	return registered, nil
}

type rootChoice struct {
	spec       driver.TurnSpec
	adapter    registeredDriver
	resolved   *providerconfig.Resolved
	official   driver.Driver
	acpProfile *acpProfileRecord
	limits     treeLimits
	budget     budgetRecord
}

func isOfficialDriver(id string) bool {
	return id == codex.ID || id == claude.ID || id == acp.ID
}

func officialName(id string) string {
	switch id {
	case acp.ID:
		return "ACP"
	case claude.ID:
		return "Claude Code"
	default:
		return "Codex"
	}
}

func checkOfficialSelection(s driver.Selection) error {
	switch s.Driver {
	case acp.ID:
		return acp.CheckSelection(s)
	case claude.ID:
		return claude.CheckSelection(s)
	default:
		return codex.CheckSelection(s)
	}
}

func (c *Core) officialDriver(instance providerconfig.OfficialInstance) driver.Driver {
	config, ephemeral := c.configDir, !c.log.Persistent()
	switch instance.Driver() {
	case acp.ID:
		return acp.NewDriver(instance, config, ephemeral)
	case claude.ID:
		return claude.NewDriver(instance, config, ephemeral)
	default:
		return codex.NewDriver(instance, config, ephemeral, c.codexPolicy)
	}
}

func (choice rootChoice) backend(w *workspace) (driver.Driver, error) {
	if isOfficialDriver(choice.spec.Selection.Driver) {
		return choice.official, nil
	}
	if choice.spec.Selection.Driver == driver.NativeID {
		if err := w.engine.PrepareModel(*choice.resolved); err != nil {
			return nil, err
		}
		return choice.adapter.bind(w.engine), nil
	}
	return choice.adapter.bind(nil), nil
}

func checkRootSelection(p localipc.StartTurnParams) error {
	for _, value := range []*string{p.Driver, p.Provider, p.Model, p.Mode, p.Role} {
		if value != nil && !driver.SelectionValue(*value) {
			return driver.InvalidSelection
		}
	}
	if p.Model != nil {
		if _, _, ok := driver.SplitModelRef(*p.Model); !ok {
			return driver.InvalidSelection
		}
	}
	if p.Mode != nil && !driver.Mode(*p.Mode).Valid() {
		return driver.InvalidSelection
	}
	return nil
}

func (c *Core) chooseRoot(params localipc.StartTurnParams, workspace string, previous driver.Selection, limit *driver.Permission, limits treeLimits, handoff bool) (rootChoice, error) {
	resuming := previous.Driver != "" && !handoff
	selected := previous
	if previous.Driver == "" {
		selected = driver.Selection{Driver: driver.NativeID, Role: driver.RoleGeneral, RequestedMode: driver.Agent}
	}
	if handoff {
		selected.BackendRef = ""
	}
	if params.Driver != nil {
		selected.Driver = *params.Driver
	}
	if params.Role != nil {
		selected.Role = *params.Role
	}
	if (resuming && selected.Driver != previous.Driver) || (previous.Driver != "" && selected.Role != previous.Role) {
		return rootChoice{}, selectionFailure(driver.BindingMismatch)
	}
	adapter, known := c.drivers[selected.Driver]
	if !known {
		return rootChoice{}, selectionFailure(driver.UnknownDriver)
	}
	if c.ephemeral && isOfficialDriver(selected.Driver) {
		return rootChoice{}, selectionFailure(fmt.Errorf("%w: %s requires a persistent Core", providerconfig.ConfigError, officialName(selected.Driver)))
	}
	if params.Mode != nil {
		selected.RequestedMode = driver.Mode(*params.Mode)
	}
	snapshot, err := c.loadSnapshot()
	if err != nil {
		return rootChoice{}, err
	}
	if !snapshot.HasRole(selected.Role) {
		return rootChoice{}, selectionFailure(driver.UnknownRole)
	}
	if selected.Role == driver.RoleWeb {
		return rootChoice{}, selectionFailure(driver.InvalidSelection)
	}
	ref := selected.Model
	if ref == "" {
		ref = snapshot.Main
	}
	if params.Model != nil {
		ref = *params.Model
	}
	if resuming && (selected.Driver == claude.ID || selected.Driver == acp.ID) &&
		(ref != previous.Model || params.Provider != nil && *params.Provider != previous.Provider) {
		return rootChoice{}, selectionFailure(driver.BindingMismatch)
	}
	if params.Provider != nil {
		prefix, _, _ := strings.Cut(ref, "/")
		if *params.Provider != strings.TrimSpace(prefix) {
			return rootChoice{}, selectionFailure(driver.InvalidSelection)
		}
	}
	if resuming && selected.Driver == codex.ID && ref != previous.Model {
		return rootChoice{}, selectionFailure(driver.BindingMismatch)
	}
	if limits == (treeLimits{}) {
		limits.MaxDepth, limits.MaxTreeNodes = snapshot.Chat.TaskLimits()
	}
	requested := providerconfig.EffectPermissions(snapshot.Chat, snapshot.MCP)
	if limits.MaxDepth == 0 || !adapter.capabilities.HostTasks {
		requested &^= driver.Task
	}
	if resuming && isOfficialDriver(selected.Driver) && previous.Permission&driver.Task == 0 {
		requested &^= driver.Task
	}
	selected, err = selected.Admit(adapter.capabilities, driver.Admission{
		Ancestor: driver.AllEffects, Requested: requested,
		NodeLimit: limit, Resume: resuming, ApprovalBridge: c.bindInteractions != nil,
	})
	if err != nil {
		return rootChoice{}, selectionFailure(err)
	}
	choice := rootChoice{adapter: adapter, limits: limits, budget: budgetRecord{
		Steps: snapshot.Chat.MaxIterations, LimitedSteps: snapshot.Chat.MaxIterations > 0, Duration: snapshot.Chat.MaxDuration,
	}}
	var modelID string
	if isOfficialDriver(selected.Driver) {
		if err := checkOfficialSelection(selected); err != nil {
			return rootChoice{}, selectionFailure(err)
		}
		if resuming && selected.Permission != previous.Permission {
			return rootChoice{}, selectionFailure(driver.PermissionUnsupported)
		}
		switch selected.Driver {
		case codex.ID:
			if choice.budget.LimitedSteps {
				return rootChoice{}, selectionFailure(codex.LimitedSteps)
			}
		case claude.ID:
			if choice.budget.LimitedSteps {
				return rootChoice{}, selectionFailure(claude.LimitedSteps)
			}
			if !c.log.Persistent() {
				return rootChoice{}, selectionFailure(fmt.Errorf("%w: Claude Code requires persistent authentication", providerconfig.ConfigError))
			}
		case acp.ID:
			if choice.budget.LimitedSteps {
				return rootChoice{}, selectionFailure(acp.LimitedSteps)
			}
			if !c.log.Persistent() {
				return rootChoice{}, selectionFailure(fmt.Errorf("%w: ACP requires persistent authentication; ephemeral turns are unsupported", providerconfig.ConfigError))
			}
		}
		provider, model, ok := driver.SplitModelRef(ref)
		if !ok || selected.Driver == claude.ID && !claude.ValidModelID(model) {
			return rootChoice{}, selectionFailure(driver.InvalidSelection)
		}
		instance, err := snapshot.OfficialInstance(selected.Driver, provider)
		if err != nil {
			return rootChoice{}, selectionFailure(err)
		}
		if selected.Driver == acp.ID {
			profile, ok := agentenv.DescribeACPProfile(instance.ACPProfile())
			if !ok {
				return rootChoice{}, selectionFailure(fmt.Errorf("%w: provider[%q].acp_profile: ACP has no verified authentication directory mapping", providerconfig.ConfigError, provider))
			}
			choice.acpProfile = &acpProfileRecord{Name: profile.Name, Version: profile.Version}
		}
		selected.Model, selected.Provider, modelID = ref, provider, model
		choice.official = c.officialDriver(instance)
	} else {
		resolved, err := snapshot.Resolve(ref)
		if err != nil {
			return rootChoice{}, selectionFailure(err)
		}
		selected.Model, selected.Provider, modelID = resolved.SelectionRef, resolved.ProviderID, resolved.ModelID
		if resuming && selected.Driver != driver.NativeID && selected.Model != previous.Model {
			return rootChoice{}, selectionFailure(driver.BindingMismatch)
		}
		choice.resolved = resolved
	}
	rules, err := c.resolveTurnRules(workspace, selected)
	if err != nil {
		return rootChoice{}, selectionFailure(err)
	}
	choice.spec = driver.TurnSpec{Workspace: workspace, Selection: selected, ModelID: modelID, Rules: rules,
		TaskRegistered: isOfficialDriver(selected.Driver) && selected.Permission&driver.Task != 0}
	return choice, nil
}

func (c *Core) resolveTurnRules(workspace string, selected driver.Selection) (driver.RuleBundle, error) {
	rules, err := providerconfig.ResolveRules(c.configDir, workspace, selected)
	if err != nil {
		return driver.RuleBundle{}, err
	}
	if isOfficialDriver(selected.Driver) && rules.Text == "" {
		summary := rules.Summary()
		summary.Delivery.State = driver.RulesEmpty
		rules = driver.NewRuleBundle("", summary)
	}
	return rules, nil
}

func selectionFailure(err error) error {
	if errors.Is(err, providerconfig.ConfigError) {
		return commandError("config_error", err)
	}
	var code driver.SelectionError
	if errors.As(err, &code) {
		failure := commandError(localipc.CommandError(code), err)
		if code == driver.RulesError {
			return rulesCommandError{failure, strings.TrimPrefix(err.Error(), string(code)+": ")}
		}
		return failure
	}
	return commandError("engine_error", err)
}

type rulesCommandError struct {
	error
	detail string
}

func (e rulesCommandError) Unwrap() error         { return e.error }
func (e rulesCommandError) CommandDetail() string { return e.detail }
