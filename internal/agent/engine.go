// Package agent composes the local coding loop. CLI and TUI call Engine directly.
package agent

import (
	"context"
	"errors"
	"path/filepath"
	"sync"

	"github.com/yyZe0122/yunmengze-agent/internal/providerconfig"
	"github.com/yyZe0122/yunmengze-agent/internal/providers"
	"github.com/yyZe0122/yunmengze-agent/internal/session"
	"github.com/yyZe0122/yunmengze-agent/internal/tools"
	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

type Engine struct {
	snapshot         *providerconfig.Snapshot
	life             context.Context
	cancel           context.CancelFunc
	runs             sync.WaitGroup
	closed           bool
	mcpMu            sync.Mutex
	mcpClients       map[string]mcpConnection
	store            *session.Store
	fileVersions     tools.FileVersions
	Config           providerconfig.ChatConfig
	ConfigDir        string
	Workspace        string
	Main             string
	Roles            map[string]string
	Models           []providerconfig.ModelRef
	appendToolResult func(context.Context, string, string, providerapi.Message, providerapi.Usage) (int64, error)
	mcp              providerconfig.MCPConfig
	mu               sync.Mutex
	providers        map[string]binding
	promptRatios     map[calibrationKey]promptRatio
}
type binding struct {
	provider providerapi.Provider
	config   providerconfig.Resolved
}
type Question struct {
	TaskID   string   `json:"task_id,omitempty"`
	Question string   `json:"question"`
	Options  []string `json:"options,omitempty"`
	Multiple bool     `json:"multiple,omitempty"`
}
type Event struct {
	TaskID  string             `json:"task_id,omitempty"`
	Purpose string             `json:"purpose,omitempty"`
	Type    string             `json:"type"`
	Text    string             `json:"text,omitempty"`
	Tool    string             `json:"tool,omitempty"`
	Usage   *providerapi.Usage `json:"usage,omitempty"`
}
type RunOptions struct {
	Emit  func(Event)
	Ask   func(context.Context, Question) (string, error)
	Inbox <-chan string
}

type OpenOptions struct {
	Ephemeral bool
}

func (o RunOptions) emit(e Event) {
	if o.Emit != nil {
		o.Emit(e)
	}
}

func Open(ctx context.Context, configDir, workspace string, options OpenOptions) (*Engine, error) {
	dir, err := filepath.Abs(configDir)
	if err != nil {
		return nil, err
	}
	workspace, err = filepath.Abs(workspace)
	if err != nil {
		return nil, err
	}
	var snapshot *providerconfig.Snapshot
	if options.Ephemeral {
		snapshot, err = providerconfig.LoadSnapshot(dir)
	} else {
		snapshot, err = providerconfig.PrepareSnapshot(dir)
	}
	if err != nil {
		return nil, err
	}
	config, main := snapshot.Chat, snapshot.Main
	life, cancel := context.WithCancel(ctx)
	opened := false
	defer func() {
		if !opened {
			cancel()
		}
	}()
	e := &Engine{Config: config, ConfigDir: dir, Workspace: workspace, Main: main, Roles: snapshot.Roles, Models: snapshot.Models, mcp: snapshot.MCP, providers: map[string]binding{}, snapshot: snapshot, life: life, cancel: cancel, mcpClients: map[string]mcpConnection{}}
	if _, err = e.resolve(main); err != nil {
		return nil, err
	}
	if options.Ephemeral {
		e.store = session.NewMemory()
	} else {
		e.store, err = session.Open(filepath.Join(dir, "sessions"))
		if err != nil {
			return nil, err
		}
	}
	e.appendToolResult = e.store.AppendWithLease
	opened = true
	return e, nil
}
func (e *Engine) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	e.cancel()
	e.mu.Unlock()
	e.runs.Wait()
	for _, client := range e.mcpClients {
		client.cancel()
		_ = client.session.Close()
	}
	return e.store.Close()
}
func (e *Engine) resolve(ref string) (binding, error) {
	if ref == "" {
		ref = e.Main
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if b, ok := e.providers[ref]; ok {
		return b, nil
	}
	resolved, err := e.snapshot.Resolve(ref)
	if err != nil {
		return binding{}, err
	}
	p, err := providers.NewConfigured(*resolved)
	if err != nil {
		return binding{}, err
	}
	b := binding{provider: p, config: *resolved}
	e.providers[ref] = b
	return b, nil
}
func (e *Engine) NewSession(ctx context.Context, mode session.Mode, model string) (session.Session, error) {
	if model == "" {
		model = e.Main
	}
	if _, err := e.resolve(model); err != nil {
		return session.Session{}, err
	}
	return e.store.Create(ctx, session.Session{Workspace: e.Workspace, Mode: mode, Model: model})
}
func (e *Engine) SetModel(ctx context.Context, s session.Session, ref string) error {
	if _, err := e.resolve(ref); err != nil {
		return err
	}
	return e.store.Configure(ctx, s.ID, s.Mode, ref)
}
func (e *Engine) role(name, fallback string) string {
	if ref := e.Roles[name]; ref != "" {
		return ref
	}
	if fallback != "" {
		return fallback
	}
	return e.Main
}
func (e *Engine) beginRun(ctx context.Context) (context.Context, func(), error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, nil, errors.New("engine is closed")
	}
	e.runs.Add(1)
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(e.life, cancel)
	return ctx, func() { stop(); cancel(); e.runs.Done() }, nil
}
