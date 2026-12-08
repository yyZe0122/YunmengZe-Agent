// Package acp binds StarsCode sessions to managed ACP v1 Agent processes.
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/version"
)

const (
	ID                 = providerconfig.ACPDriver
	ErrAuthRequired    = driver.SelectionError("auth_required")
	ErrUnknownSession  = driver.SelectionError("unknown_session")
	ErrTurnUnsupported = driver.SelectionError("acp_turn_unsupported")

	startupWait       = 10 * time.Second
	maxSessionIDBytes = 4 << 10
)

type Driver struct {
	instance      providerconfig.OfficialInstance
	configDir     string
	ephemeral     bool
	prepareLaunch func(providerconfig.OfficialInstance, string, string, bool) (agentenv.Launch, error)
}

var _ driver.Driver = Driver{}

func NewDriver(instance providerconfig.OfficialInstance, configDir string, ephemeral bool) Driver {
	return Driver{instance: instance, configDir: configDir, ephemeral: ephemeral, prepareLaunch: agentenv.Prepare}
}

func (Driver) Describe() driver.Capabilities {
	return driver.Capabilities{
		Modes: []driver.Mode{driver.Agent}, Effects: driver.MutatingEffects,
		NeedsApprovalBridge: true, NativeResume: true,
	}
}

func (d Driver) Open(ctx context.Context, spec driver.TurnSpec) (driver.Handle, error) {
	if spec.Selection.BackendRef != "" {
		return nil, driver.BindingMismatch
	}
	return d.bind(ctx, "", spec)
}

func (d Driver) Resume(ctx context.Context, ref string, spec driver.TurnSpec) (driver.Handle, error) {
	if !validSessionID(ref) || ref != spec.Selection.BackendRef {
		return nil, driver.BindingMismatch
	}
	return d.bind(ctx, ref, spec)
}

func (d Driver) checkBinding(spec driver.TurnSpec) error {
	if d.ephemeral {
		return fmt.Errorf("%w: ACP requires persistent authentication", providerconfig.ConfigError)
	}
	s := spec.Selection
	provider, model, ok := driver.SplitModelRef(s.Model)
	if !ok || d.instance.Driver() != ID || s.Driver != ID || !driver.ValidRole(d.instance.ID()) ||
		provider != d.instance.ID() || provider != s.Provider || model != spec.ModelID ||
		strings.ContainsFunc(model, unicode.IsControl) {
		return driver.BindingMismatch
	}
	if s.RequestedMode == driver.Plan || s.Mode == driver.Plan || s.Role == driver.RoleExplore {
		return driver.StrictPlanUnsupported
	}
	if s.RequestedMode != driver.Agent || s.Mode != driver.Agent {
		return driver.InvalidSelection
	}
	if s.Permission != driver.MutatingEffects || spec.TaskRegistered {
		return driver.PermissionUnsupported
	}
	if !filepath.IsAbs(spec.Workspace) || !utf8.ValidString(spec.Workspace) {
		return errWorkspace
	}
	return nil
}

var errWorkspace = errors.New("ACP requires a verified absolute workspace directory")

func verifyLaunch(workspace string, launch agentenv.Launch) error {
	if !filepath.IsAbs(launch.Path) {
		return errors.New("ACP requires a prepared absolute executable path")
	}
	if !filepath.IsAbs(launch.Dir) || !utf8.ValidString(launch.Dir) {
		return errWorkspace
	}
	working, err := os.Stat(launch.Dir)
	if err != nil || !working.IsDir() {
		return errWorkspace
	}
	requested, err := os.Stat(workspace)
	if err != nil || !os.SameFile(working, requested) {
		return errWorkspace
	}
	return nil
}

func (d Driver) bind(work context.Context, ref string, spec driver.TurnSpec) (_ driver.Handle, err error) {
	if err := d.checkBinding(spec); err != nil {
		return nil, err
	}
	startup, cancel := context.WithTimeout(work, startupWait)
	defer cancel()
	if err := contextError(startup); err != nil {
		return nil, err
	}
	launch, err := d.prepareLaunch(d.instance, d.configDir, spec.Workspace, d.ephemeral)
	if err != nil {
		return nil, err
	}
	if err := verifyLaunch(spec.Workspace, launch); err != nil {
		return nil, err
	}
	if err := contextError(startup); err != nil {
		return nil, err
	}
	t, err := startTransport(work, launch)
	if err != nil {
		return nil, err
	}
	method := "initialize"
	defer func() {
		if err != nil {
			failure := fmt.Errorf("ACP instance %q %s: %w", d.instance.ID(), method, err)
			if errors.Is(err, ErrAuthRequired) {
				if diagnostic, ok := agentenv.ACPLoginDiagnostic(d.instance); ok {
					failure = fmt.Errorf("%w: %w", ErrAuthRequired, diagnostic)
				}
			}
			err = errors.Join(failure, t.reclaimAfter(startup, err))
		}
	}()

	raw, err := t.call(startup, method, map[string]any{
		"protocolVersion":    1,
		"clientInfo":         map[string]string{"name": "starscode", "title": "StarsCode", "version": version.Version},
		"clientCapabilities": struct{}{},
	}, "")
	if err != nil {
		return nil, err
	}
	resumeMethod, err := initializeResult(raw)
	if err != nil {
		return nil, err
	}

	method = "session/new"
	params := sessionParams{Cwd: launch.Dir, MCPServers: [0]struct{}{}, SessionID: ref}
	if ref != "" {
		method = resumeMethod
	}
	raw, err = t.call(startup, method, params, ref)
	if err != nil {
		return nil, err
	}
	ref, err = sessionResult(raw, ref)
	if err != nil {
		return nil, err
	}
	if err := t.checkLive(startup); err != nil {
		return nil, err
	}
	go t.watchBound(work, ref)
	return &Handle{transport: t, ref: ref}, nil
}

type sessionParams struct {
	Cwd        string      `json:"cwd"`
	MCPServers [0]struct{} `json:"mcpServers"`
	SessionID  string      `json:"sessionId,omitempty"`
}

func validSessionID(id string) bool {
	return id != "" && len(id) <= maxSessionIDBytes && utf8.ValidString(id) && !strings.ContainsFunc(id, unicode.IsControl)
}

func sessionResult(raw json.RawMessage, ref string) (string, error) {
	fields, ok := decodeObject(raw)
	if ok {
		value := fields["sessionId"]
		if ref != "" && value == nil {
			return ref, nil
		}
		if id, valid := readSessionID(value); valid && (ref == "" || id == ref) {
			return id, nil
		}
	}
	return "", errors.New("invalid session binding result")
}

type Handle struct {
	transport *transport
	ref       string
}

var _ driver.Handle = (*Handle)(nil)

func (h *Handle) Ref() string { return h.ref }

func (*Handle) RunTurn(context.Context, string, driver.TurnOptions) (string, error) {
	return "", ErrTurnUnsupported
}

func (h *Handle) Close(cleanup context.Context) error {
	t := h.transport
	cleanup, cancel := bindTeardownContext(cleanup)
	defer cancel()
	cleanupErr := t.reclaim(cleanup)
	terminal := *t.terminal.Load()
	if terminal.Cause == errClosing {
		return cleanupErr
	}
	if cleanupErr == nil {
		return terminal
	}
	return errors.Join(terminal, cleanupErr)
}
