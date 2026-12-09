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
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/version"
)

const (
	ID                = providerconfig.ACPDriver
	ErrAuthRequired   = driver.SelectionError("auth_required")
	ErrUnknownSession = driver.SelectionError("unknown_session")
	LimitedSteps      = driver.SelectionError("step_limit_unsupported")

	startupWait       = 10 * time.Second
	maxSessionIDBytes = 4 << 10
)

// ErrInterrupted identifies an independently cancelled ACP prompt.
var ErrInterrupted = fmt.Errorf("ACP Agent interrupted the turn: %w", context.Canceled)

type Driver struct {
	instance            providerconfig.OfficialInstance
	configDir           string
	ephemeral           bool
	prepareLaunch       func(providerconfig.OfficialInstance, string, string, bool) (agentenv.Launch, error)
	ruleOrigins         *sync.Map
	verifiedRuleFreeRef string
	fixtureRules        ruleDelivery
}

var _ driver.Driver = Driver{}

func NewDriver(instance providerconfig.OfficialInstance, configDir string, ephemeral bool) Driver {
	return Driver{
		instance: instance, configDir: configDir, ephemeral: ephemeral,
		prepareLaunch: agentenv.Prepare, ruleOrigins: &sync.Map{},
	}
}

// WithVerifiedRuleFreeRef supplies the host's proof that this continuation in
// the same instance and workspace has never received nonempty system rules.
func (d Driver) WithVerifiedRuleFreeRef(ref string) Driver {
	d.verifiedRuleFreeRef = ref
	return d
}

func (Driver) Describe() driver.Capabilities {
	return driver.Capabilities{
		Modes: []driver.Mode{driver.Agent}, Effects: driver.MutatingEffects,
		NeedsApprovalBridge: true, NativeResume: true,
	}
}

// CheckSelection validates the ACP mode and effective permission profile.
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
	if s.Permission != driver.MutatingEffects {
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

func (d Driver) Resume(ctx context.Context, ref string, spec driver.TurnSpec) (driver.Handle, error) {
	if !ValidSessionID(ref) || ref != spec.Selection.BackendRef {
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
	if err := CheckSelection(s); err != nil {
		return err
	}
	if spec.TaskRegistered {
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

func (d Driver) bind(work context.Context, ref string, spec driver.TurnSpec) (driver.Handle, error) {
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
	type binding struct {
		handle *Handle
		err    error
	}
	bound := make(chan binding, 1)
	go func() {
		h, err := d.bindSession(startup, t, launch, ref, spec)
		bound <- binding{h, err}
		if err == nil {
			h.serve()
		}
	}()
	outcome := <-bound
	if outcome.err != nil {
		return nil, outcome.err
	}
	return outcome.handle, nil
}

func (d Driver) bindSession(startup context.Context, t *transport, launch agentenv.Launch, ref string, spec driver.TurnSpec) (_ *Handle, err error) {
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
	}, func(m rpcMessage) error {
		_, err := checkUpdateSession(m, "")
		return err
	})
	if err != nil {
		return nil, err
	}
	caps, err := initializeResult(raw)
	if err != nil {
		return nil, err
	}

	method = "session/new"
	params := sessionParams{Cwd: launch.Dir, MCPServers: [0]struct{}{}, SessionID: ref}
	if ref != "" {
		method = caps.resumeMethod
	}
	params.SystemPrompt, err = d.planRules(launch, ref, caps.systemPrompt, spec.Rules)
	h := &Handle{
		transport: t, turns: make(chan turnRequest), modelID: spec.ModelID,
		rules: spec.Rules, ruleErr: err,
		workspace: launch.Dir, kimi: d.instance.ACPProfile() == providerconfig.KimiCodeACPProfile,
		priorTools: make(map[string]struct{}), idleTurns: make(map[string]struct{}),
	}
	var earlyRef string
	raw, err = t.call(startup, method, params, func(m rpcMessage) error {
		if m.method != "session/update" {
			return nil
		}
		id, update, err := readUpdate(m)
		if err != nil {
			return err
		}
		if (ref != "" && ref != id) || (earlyRef != "" && earlyRef != id) {
			return errSessionUpdateID
		}
		earlyRef = id
		live := method != "session/load"
		h.notePrePromptTool(update, live)
		if live {
			return h.checkSelectionUpdate(update)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	boundRef, err := sessionResult(raw, ref)
	if err != nil {
		return nil, err
	}
	if earlyRef != "" && earlyRef != boundRef {
		return nil, errSessionUpdateID
	}
	fields, _ := decodeObject(raw)
	if h.kimi {
		confirmed, err := checkKimiMode(fields)
		if err != nil {
			return nil, err
		}
		h.modeConfirmed = h.modeConfirmed || confirmed
	}
	if err := t.checkLive(startup); err != nil {
		return nil, err
	}
	if ref == "" {
		d.rememberRules(launch, boundRef, params.SystemPrompt == nil)
	}
	h.ref = boundRef
	h.model, h.modelErr = readModel(fields["configOptions"], spec.ModelID)
	return h, nil
}

type sessionParams struct {
	Cwd          string        `json:"cwd"`
	MCPServers   [0]struct{}   `json:"mcpServers"`
	SessionID    string        `json:"sessionId,omitempty"`
	SystemPrompt *systemPrompt `json:"systemPrompt,omitempty"`
}

// ValidSessionID validates an opaque ACP session ID without normalizing it.
func ValidSessionID(id string) bool {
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
	turns     chan turnRequest
	ran       atomic.Bool

	// After binding, only the receiver accesses the model and mode snapshots.
	modelID               string
	model                 modelSelector
	modelErr              error
	modeConfirmed         bool
	rules                 driver.RuleBundle
	ruleErr               error
	workspace             string
	kimi                  bool
	priorTools, idleTurns map[string]struct{}
}

var _ driver.Handle = (*Handle)(nil)

func (h *Handle) Ref() string { return h.ref }

func (h *Handle) Close(cleanup context.Context) error {
	t := h.transport
	if cleanup == nil {
		cleanup = context.Background()
	}
	at := cleanupStart(context.Background(), context.Cause(cleanup))
	t.budget.closeAt(cleanup, at)
	t.closeNow(driver.Cancellation{At: at, Cause: context.Canceled})
	<-t.cleaned
	if err := reclaimError(*t.reclaimed.Load()); err != nil {
		return errors.Join(t.idleFault, err)
	}
	return t.idleFault
}
