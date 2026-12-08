// Package claude binds a StarsCode session to an isolated Claude Code process.
package claude

import (
	"context"
	"crypto/rand"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

const (
	ID            = providerconfig.ClaudeDriver
	PinnedVersion = "2.1.332"
	LimitedSteps  = driver.SelectionError("step_limit_unsupported")
	startupWait   = 10 * time.Second
)

var sessionIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func ValidSessionID(id string) bool { return sessionIDPattern.MatchString(id) }

// ValidModelID reports whether a model name can be passed to Claude Code.
func ValidModelID(model string) bool {
	return model != "" && !strings.HasPrefix(model, "-") && !strings.ContainsFunc(model, unicode.IsControl)
}

var ErrInterrupted = fmt.Errorf("Claude Code interrupted the turn: %w", context.Canceled)

type Driver struct {
	instance  providerconfig.OfficialInstance
	configDir string
	ephemeral bool
}

var _ driver.Driver = Driver{}

func NewDriver(instance providerconfig.OfficialInstance, configDir string, ephemeral bool) Driver {
	return Driver{instance: instance, configDir: configDir, ephemeral: ephemeral}
}

func (Driver) Describe() driver.Capabilities {
	return driver.Capabilities{
		Modes: []driver.Mode{driver.Agent}, Effects: driver.MutatingEffects | driver.Task,
		HostTasks: true, NativeResume: true, NeedsApprovalBridge: true, SupportsHandoff: true,
	}
}

// CheckSelection validates the two supported tool registration profiles.
func CheckSelection(s driver.Selection) error {
	if s.Driver != ID {
		return driver.BindingMismatch
	}
	if s.RequestedMode == driver.Plan || s.Mode == driver.Plan || s.Role == driver.RoleExplore {
		return driver.StrictPlanUnsupported
	}
	if s.RequestedMode != driver.Agent || s.Mode != driver.Agent {
		return driver.InvalidSelection
	}
	if s.Permission != driver.MutatingEffects && s.Permission != driver.MutatingEffects|driver.Task {
		return driver.PermissionUnsupported
	}
	return nil
}

func (d Driver) Open(ctx context.Context, spec driver.TurnSpec) (driver.Handle, error) {
	if spec.Selection.BackendRef != "" {
		return nil, driver.BindingMismatch
	}
	return d.bind(ctx, "", spec)
}

func (d Driver) Resume(ctx context.Context, backendRef string, spec driver.TurnSpec) (driver.Handle, error) {
	if !ValidSessionID(backendRef) || backendRef != spec.Selection.BackendRef {
		return nil, driver.BindingMismatch
	}
	if spec.TaskRegistered != (spec.Selection.Permission&driver.Task != 0) {
		return nil, driver.PermissionUnsupported
	}
	return d.bind(ctx, backendRef, spec)
}

func (d Driver) bind(ctx context.Context, ref string, spec driver.TurnSpec) (driver.Handle, error) {
	if d.ephemeral {
		return nil, fmt.Errorf("%w: Claude Code requires persistent authentication", providerconfig.ConfigError)
	}
	if err := CheckSelection(spec.Selection); err != nil {
		return nil, err
	}
	taskRegistered := spec.Selection.Permission&driver.Task != 0
	if spec.TaskRegistered && !taskRegistered {
		return nil, driver.PermissionUnsupported
	}
	provider, model, ok := driver.SplitModelRef(spec.Selection.Model)
	if !ok || d.instance.Driver() != ID || !driver.ValidRole(d.instance.ID()) ||
		provider != d.instance.ID() || provider != spec.Selection.Provider || model != spec.ModelID || !ValidModelID(model) {
		return nil, driver.BindingMismatch
	}

	startup, cancel := context.WithTimeout(ctx, startupWait)
	defer cancel()
	if err := workError(startup); err != nil {
		return nil, err
	}
	launch, err := agentenv.Prepare(d.instance, d.configDir, spec.Workspace, d.ephemeral)
	if err != nil {
		return nil, err
	}
	if err := probeVersion(startup, launch); err != nil {
		return nil, fmt.Errorf("%w: Claude Code version probe: %w", providerconfig.ConfigError, err)
	}
	if err := workError(startup); err != nil {
		return nil, err
	}

	source, sessionFlag := "resume", "--resume="
	if ref == "" {
		ref = newSessionID()
		source, sessionFlag = "startup", "--session-id="
	}
	denied := disallowedTools
	args := launch.ArgsPrefix
	if taskRegistered {
		denied = disallowedDelegation
		args = append(args, "--mcp-config", taskMCPConfig)
		launch.Env = append(launch.Env, "MCP_CONNECTION_NONBLOCKING=0")
	}
	args = append(args,
		"-p", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--include-partial-messages", "--replay-user-messages",
		"--setting-sources=", "--strict-mcp-config",
		"--permission-mode", permissionMode, "--permission-prompt-tool", "stdio",
		"--tools", launchTools(), "--disallowedTools", denied,
		"--model", model, sessionFlag+ref,
	)
	h, err := bindSession(ctx, startup, launchCommand(launch, args...), ref, launch.Dir, source, spec.Rules, taskRegistered)
	if err != nil {
		return nil, err
	}
	return h, nil
}

func newSessionID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}
