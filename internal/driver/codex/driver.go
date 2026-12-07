// Package codex binds a StarsCode turn to an isolated official app-server thread.
package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/platform/agentenv"
	"github.com/yyZe0122/starscode/v2/internal/platform/pathsecurity"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/version"
)

const (
	ID                 = providerconfig.CodexDriver
	LimitedSteps       = driver.SelectionError("step_limit_unsupported")
	startupWait        = 10 * time.Second
	sandboxMode        = "workspace-write"
	approvalPolicy     = "untrusted"
	approvalsReviewer  = "user"
	clientName         = "starscode"
	projectDocMaxBytes = 0
	credentialStore    = "file"
	mcpElicitation     = "tool_call_mcp_elicitation"
	defaultUserInput   = "default_mode_request_user_input"
)

var officialThreadID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func ValidThreadID(id string) bool { return officialThreadID.MatchString(id) }

var ErrInterrupted = errors.New("Codex interrupted the turn")

type Driver struct {
	instance  providerconfig.OfficialInstance
	configDir string
	ephemeral bool
	policy    func(context.Context) error
}

func NewDriver(instance providerconfig.OfficialInstance, configDir string, ephemeral bool, policy func(context.Context) error) Driver {
	if policy == nil {
		policy = agentenv.CheckCodexCredentialPolicy
	}
	return Driver{instance, configDir, ephemeral, policy}
}

func (Driver) Describe() driver.Capabilities {
	return driver.Capabilities{
		Modes: []driver.Mode{driver.Agent}, Effects: driver.AllEffects, HostTasks: true, NativeResume: true, NeedsApprovalBridge: true,
		SupportsHandoff: true,
	}
}

func CheckSelection(s driver.Selection) error {
	if s.RequestedMode == driver.Plan || s.Mode == driver.Plan || s.Role == driver.RoleExplore {
		return driver.StrictPlanUnsupported
	}
	if s.RequestedMode != driver.Agent {
		return driver.InvalidSelection
	}
	if s.Mode != driver.Agent || (s.Permission != driver.MutatingEffects && s.Permission != driver.AllEffects) {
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
	if !ValidThreadID(backendRef) || backendRef != spec.Selection.BackendRef {
		return nil, driver.BindingMismatch
	}
	if spec.TaskRegistered != (spec.Selection.Permission&driver.Task != 0) {
		return nil, driver.PermissionUnsupported
	}
	return d.bind(ctx, backendRef, spec)
}

func (d Driver) bind(ctx context.Context, ref string, spec driver.TurnSpec) (_ driver.Handle, err error) {
	if err := CheckSelection(spec.Selection); err != nil {
		return nil, err
	}
	provider, model, ok := driver.SplitModelRef(spec.Selection.Model)
	if !ok || d.instance.Driver() != ID || provider != d.instance.ID() || provider != spec.Selection.Provider ||
		model != spec.ModelID || spec.Selection.Driver != ID {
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
	if err := agentenv.ProbeCodex(startup, launch); err != nil {
		return nil, err
	}
	if err := d.policy(startup); err != nil {
		return nil, err
	}
	if err := startup.Err(); err != nil {
		return nil, err
	}
	args := append(launch.ArgsPrefix,
		"-c", `mcp_oauth_credentials_store="file"`,
		"-c", "project_doc_max_bytes=0",
		"-c", "agents.enabled=false",
		"-c", "features.multi_agent_v2=false",
		"-c", "features."+mcpElicitation+"=true",
		"-c", "features."+defaultUserInput+"=true",
		"-c", "sandbox_workspace_write.network_access=false",
		"-c", "sandbox_workspace_write.writable_roots=[]",
		"-c", "sandbox_workspace_write.exclude_tmpdir_env_var=true",
		"-c", "sandbox_workspace_write.exclude_slash_tmp=true",
		"app-server", "--listen", "stdio://", "--strict-config",
	)
	cmd := exec.Command(launch.Path, args...)
	cmd.Dir, cmd.Env = launch.Dir, launch.Env
	rpc, err := openTransport(cmd)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			cleanup, cancel := proctree.TeardownContext(ctx, proctree.TeardownDeadline(ctx))
			defer cancel()
			err = errors.Join(err, reclaimError(rpc.shutdown(cleanup)))
		}
	}()
	if err := rpc.initialize(startup, launch); err != nil {
		return nil, err
	}
	h := &Handle{rpc: rpc, ref: ref, workspace: launch.Dir, permission: spec.Selection.Permission, rules: spec.Rules,
		resuming: ref != "", taskRegistered: spec.TaskRegistered}
	if !h.resuming {
		h.taskRegistered = h.permission&driver.Task != 0
	}
	if h.resuming {
		h.usageBase = tokenCounts{
			Total: spec.PriorUsage.TotalTokens, Input: spec.PriorUsage.PromptTokens(), Output: spec.PriorUsage.OutputTokens,
			Cached: spec.PriorUsage.CacheReadTokens, Write: spec.PriorUsage.CacheWriteTokens,
		}
	}
	thread, err := rpc.bindThread(startup, ref, launch.Dir, model, h.taskRegistered, h.observeResumeUsage)
	if err != nil {
		return nil, err
	}
	if err := startup.Err(); err != nil {
		return nil, err
	}
	h.ref = thread
	return h, nil
}

type initResponse struct {
	UserAgent string `json:"userAgent"`
	CodexHome string `json:"codexHome"`
}

func (t *transport) initialize(ctx context.Context, launch agentenv.Launch) error {
	result, err := t.call(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]string{"name": clientName, "title": "StarsCode", "version": version.Version},
		"capabilities": map[string]bool{"experimentalApi": true},
	}, nil, nil)
	if err != nil {
		return err
	}
	var info initResponse
	if err := json.Unmarshal(result, &info); err != nil {
		return errors.New("invalid Codex initialize response")
	}
	product, _, _ := strings.Cut(info.UserAgent, " ")
	name, build, _ := strings.Cut(product, "/")
	if name == "" || build != agentenv.CodexVersion || !samePath(info.CodexHome, launch.AuthDir) {
		return errors.New("Codex initialize returned an unexpected build version or home")
	}
	if err := t.send(ctx, rpcRequest{Method: "initialized"}, false); err != nil {
		return fmt.Errorf("Codex initialized: %w", err)
	}
	if err := t.checkConfig(ctx, launch.Dir); err != nil {
		return err
	}
	return t.checkRequirements(ctx)
}

type configResponse struct {
	Config struct {
		AuthStore string `json:"cli_auth_credentials_store"`
		MCPStore  string `json:"mcp_oauth_credentials_store"`
		DocsBytes *int   `json:"project_doc_max_bytes"`
		Agents    struct {
			Enabled *bool `json:"enabled"`
		} `json:"agents"`
		Features struct {
			MultiAgentV2 *bool `json:"multi_agent_v2"`
			MCPElicit    *bool `json:"tool_call_mcp_elicitation"`
			UserInput    *bool `json:"default_mode_request_user_input"`
		} `json:"features"`
	} `json:"config"`
}

func (t *transport) checkConfig(ctx context.Context, cwd string) error {
	result, err := t.call(ctx, "config/read", map[string]any{"cwd": cwd, "includeLayers": false}, nil, nil)
	if err != nil {
		return err
	}
	var response configResponse
	if err := json.Unmarshal(result, &response); err != nil {
		return errors.New("invalid Codex config/read response")
	}
	cfg := response.Config
	if cfg.AuthStore != credentialStore || cfg.MCPStore != credentialStore ||
		cfg.DocsBytes == nil || *cfg.DocsBytes != projectDocMaxBytes ||
		!requiredFlag(cfg.Agents.Enabled, false) || !requiredFlag(cfg.Features.MultiAgentV2, false) ||
		!requiredFlag(cfg.Features.MCPElicit, true) || !requiredFlag(cfg.Features.UserInput, true) {
		return errors.New("Codex effective configuration disagrees with the fixed runtime policy")
	}
	return nil
}

func requiredFlag(got *bool, want bool) bool {
	return got != nil && *got == want
}

type managedRequirements struct {
	AuthStore         *string           `json:"cliAuthCredentialsStore"`
	MCPStore          *string           `json:"mcpOauthCredentialsStore"`
	ApprovalPolicies  []json.RawMessage `json:"allowedApprovalPolicies"`
	ApprovalsReviewer []string          `json:"allowedApprovalsReviewers"`
	Sandboxes         []string          `json:"allowedSandboxModes"`
	Features          map[string]bool   `json:"featureRequirements"`
}

func (t *transport) checkRequirements(ctx context.Context) error {
	const method = "configRequirements/read"
	data, err := t.call(ctx, method, nil, nil, nil)
	if err != nil {
		return err
	}
	var response struct {
		Requirements json.RawMessage `json:"requirements"`
	}
	var required managedRequirements
	if json.Unmarshal(data, &response) != nil || json.Unmarshal(response.Requirements, &required) != nil {
		return fmt.Errorf("invalid Codex %s response", method)
	}
	approvalAllowed, err := allowsUntrusted(required.ApprovalPolicies)
	if err != nil {
		return fmt.Errorf("invalid Codex %s response: %w", method, err)
	}
	mcpEnabled, mcpSpecified := required.Features[mcpElicitation]
	inputEnabled, inputSpecified := required.Features[defaultUserInput]
	if (required.AuthStore != nil && *required.AuthStore != credentialStore) ||
		(required.MCPStore != nil && *required.MCPStore != credentialStore) ||
		!approvalAllowed || !allowed(required.ApprovalsReviewer, approvalsReviewer) ||
		!allowed(required.Sandboxes, sandboxMode) || required.Features["multi_agent_v2"] ||
		(mcpSpecified && !mcpEnabled) || (inputSpecified && !inputEnabled) {
		return errors.New("Codex managed requirements conflict with the fixed runtime policy")
	}
	return nil
}

func allowsUntrusted(policies []json.RawMessage) (bool, error) {
	allowed := len(policies) == 0
	for _, policy := range policies {
		var name string
		if err := json.Unmarshal(policy, &name); err == nil {
			switch name {
			case approvalPolicy:
				allowed = true
			case "on-request", "never":
			default:
				return false, errors.New("unknown Codex approval policy")
			}
			continue
		}
		var object map[string]map[string]*bool
		if json.Unmarshal(policy, &object) != nil || len(object) != 1 {
			return false, errors.New("invalid Codex granular approval policy")
		}
		fields := object["granular"]
		if len(fields) != 5 || fields["sandbox_approval"] == nil || fields["rules"] == nil ||
			fields["skill_approval"] == nil || fields["request_permissions"] == nil || fields["mcp_elicitations"] == nil {
			return false, errors.New("invalid Codex granular approval policy")
		}
	}
	return allowed, nil
}

func allowed(values []string, want string) bool {
	return values == nil || slices.Contains(values, want)
}

type threadBinding struct {
	ID        string `json:"id"`
	Cwd       string `json:"cwd"`
	Model     string `json:"model"`
	Parent    string `json:"parentThreadId"`
	Ephemeral *bool  `json:"ephemeral"`
	Status    struct {
		Type string `json:"type"`
	} `json:"status"`
}

type bindingResponse struct {
	Thread            threadBinding `json:"thread"`
	Cwd               string        `json:"cwd"`
	Model             string        `json:"model"`
	ApprovalPolicy    string        `json:"approvalPolicy"`
	ApprovalsReviewer string        `json:"approvalsReviewer"`
	Sandbox           sandboxPolicy `json:"sandbox"`
}

type sandboxPolicy struct {
	Type                string   `json:"type"`
	WritableRoots       []string `json:"writableRoots"`
	NetworkAccess       *bool    `json:"networkAccess"`
	ExcludeTmpdirEnvVar *bool    `json:"excludeTmpdirEnvVar"`
	ExcludeSlashTmp     *bool    `json:"excludeSlashTmp"`
}

func (s sandboxPolicy) workspaceOnly(cwd string) bool {
	if s.Type != "workspaceWrite" || s.NetworkAccess == nil || *s.NetworkAccess ||
		!requiredFlag(s.ExcludeTmpdirEnvVar, true) || !requiredFlag(s.ExcludeSlashTmp, true) ||
		s.WritableRoots == nil || len(s.WritableRoots) > 1 {
		return false
	}
	// workspaceWrite grants the thread cwd implicitly. The wire list contains
	// explicit roots, so an empty list already denotes the verified workspace.
	if len(s.WritableRoots) == 0 {
		return true
	}
	root := s.WritableRoots[0]
	resolved, err := pathsecurity.ResolveExisting(root)
	return err == nil && samePath(root, cwd) && samePath(resolved, cwd)
}

func (t *transport) bindThread(ctx context.Context, ref, cwd, model string, taskRegistered bool, onNotification func(rpcMessage) error) (string, error) {
	method := "thread/start"
	params := map[string]any{
		"sandbox":        sandboxMode,
		"approvalPolicy": approvalPolicy, "approvalsReviewer": approvalsReviewer,
	}
	if ref == "" {
		params["cwd"], params["model"] = cwd, model
		if taskRegistered {
			params["dynamicTools"] = taskToolDefinition
		}
	} else {
		method = "thread/resume"
		// Verify the persisted model and cwd. Reapply the sandbox and
		// approval policy for the resumed thread.
		params["threadId"], params["excludeTurns"] = ref, true
	}
	raw, err := t.call(ctx, method, params, onNotification, nil)
	if err != nil {
		return "", err
	}
	var reply bindingResponse
	if json.Unmarshal(raw, &reply) != nil {
		return "", fmt.Errorf("invalid Codex %s response", method)
	}
	thread := reply.Thread
	if thread.Status.Type != "idle" {
		return "", fmt.Errorf("Codex %s did not return an idle thread", method)
	}
	if !ValidThreadID(thread.ID) || (ref != "" && thread.ID != ref) || thread.Parent != "" ||
		thread.Ephemeral == nil || *thread.Ephemeral || !samePath(reply.Cwd, cwd) || !samePath(thread.Cwd, cwd) ||
		reply.Model != model || (thread.Model != "" && thread.Model != model) ||
		reply.ApprovalPolicy != approvalPolicy || reply.ApprovalsReviewer != approvalsReviewer || !reply.Sandbox.workspaceOnly(cwd) {
		return "", fmt.Errorf("Codex %s returned an incompatible thread binding", method)
	}
	return thread.ID, nil
}

func samePath(reported, expected string) bool {
	return filepath.IsAbs(reported) && pathsecurity.Contains(reported, expected) && pathsecurity.Contains(expected, reported)
}

type Handle struct {
	rpc            *transport
	ref            string
	workspace      string
	permission     driver.Permission
	rules          driver.RuleBundle
	resuming       bool
	taskRegistered bool
	usageBase      tokenCounts
	ran            atomic.Bool
	active         atomic.Pointer[string]
	stop           sync.Once
	reclaimed      atomic.Pointer[proctree.Termination]
}

func (h *Handle) Ref() string { return h.ref }

func (h *Handle) Close(cleanup context.Context) error {
	h.stop.Do(func() {
		if turnID := h.active.Load(); turnID != nil {
			write, cancel := context.WithTimeout(cleanup, replyWait)
			defer cancel()
			_ = h.rpc.send(write, rpcRequest{
				ID: h.rpc.nextID.Add(1), Method: "turn/interrupt", Params: turnRef{h.ref, *turnID},
			}, true)
		}
	})
	result := h.rpc.shutdown(cleanup)
	h.reclaimed.Store(&result)
	return reclaimError(result)
}

// ReclaimScope is available after Close has returned.
func (h *Handle) ReclaimScope() string { return h.reclaimed.Load().Scope }

func reclaimError(result proctree.Termination) error {
	if result.Err == nil {
		return nil
	}
	return &proctree.CleanupError{Process: "Codex app-server", Result: result}
}
