// Package agent composes the local coding loop for the Native driver.
package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/providers"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/tools"
	"github.com/yyZe0122/starscode/v2/pkg/providerapi"
)

type Engine struct {
	snapshot     *providerconfig.Snapshot
	life         context.Context
	cancel       context.CancelFunc
	runs         map[*runLifetime]struct{}
	runsDone     chan struct{}
	runsDoneAt   time.Time
	closeDone    chan struct{}
	closeErr     error
	mcpClients   map[string]*mcpConnection
	store        *session.Store
	ephemeral    bool
	fileVersions tools.FileVersions
	Config       providerconfig.ChatConfig
	ConfigDir    string
	Workspace    string
	Main         string
	Roles        map[string]string
	taskRoles    []string
	Models       []providerconfig.ModelRef
	appendResult func(context.Context, string, string, providerapi.Message, providerapi.Usage) (int64, error)
	mcp          providerconfig.MCPConfig
	mu           sync.Mutex
	providers    map[string]binding
	promptRatios map[calibrationKey]promptRatio
}

var errEngineClosed = errors.New("engine is closed")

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
type Event = driver.Event

type RunOptions struct {
	Emit  func(Event)
	Ask   func(context.Context, Question) (string, error)
	Inbox <-chan string

	Selection      *driver.Selection
	Tasks          driver.TaskHooks
	Rules          *driver.RuleBundle
	RulesApplied   driver.RuleReceipt
	Handoff        *driver.Handoff
	HandoffApplied driver.HandoffReceipt
	taskStart      func() (driver.RuleReceipt, error)
	taskEnd        func(error)
	taskParentID   string
	taskWorkspace  string
	worktree       *os.Root
}

type OpenOptions struct {
	Ephemeral  bool
	Snapshot   *providerconfig.Snapshot
	SessionDir string
}

func (o RunOptions) emit(e Event) {
	if o.Emit != nil {
		o.Emit(e)
	}
}

func Open(ctx context.Context, configDir, workspace string, options OpenOptions) (*Engine, error) {
	if !options.Ephemeral && options.SessionDir == "" {
		return nil, errors.New("persistent engine requires SessionDir")
	}
	dir, err := absoluteEnginePath(configDir)
	if err != nil {
		return nil, err
	}
	workspace, err = absoluteEnginePath(workspace)
	if err != nil {
		return nil, err
	}
	snapshot := options.Snapshot
	if snapshot == nil {
		if options.Ephemeral {
			snapshot, err = providerconfig.LoadSnapshot(dir)
		} else {
			snapshot, err = providerconfig.PrepareSnapshot(dir)
		}
		if err != nil {
			return nil, err
		}
	}
	config, main := snapshot.Chat, snapshot.Main
	life, cancel := context.WithCancel(ctx)
	opened := false
	defer func() {
		if !opened {
			cancel()
		}
	}()
	e := &Engine{Config: config, ConfigDir: dir, Workspace: workspace, Main: main, Roles: snapshot.Roles, taskRoles: snapshot.TaskRoles(), Models: snapshot.Models, mcp: snapshot.MCP, providers: map[string]binding{}, snapshot: snapshot, life: life, cancel: cancel, mcpClients: map[string]*mcpConnection{}}
	if options.Snapshot == nil {
		if _, err := e.resolve(main); err != nil {
			return nil, err
		}
	}
	if options.Ephemeral {
		e.ephemeral = true
		e.store = session.NewMemory()
	} else {
		e.store, err = session.Open(options.SessionDir)
		if err != nil {
			return nil, err
		}
	}
	e.appendResult = e.store.AppendWithLease
	opened = true
	return e, nil
}

func absoluteEnginePath(path string) (string, error) {
	if runtime.GOOS == "windows" && strings.HasPrefix(path, `\\?\`) {
		return path, nil
	}
	return filepath.Abs(path)
}

func (e *Engine) Close() error {
	return e.CloseBy(time.Now().Add(teardownGrace))
}

// CloseBy seals Engine admission and shares the first close result. The host
// supplies an absolute deadline so late closers use the same remaining budget.
func (e *Engine) CloseBy(deadline time.Time) error {
	e.mu.Lock()
	if done := e.closeDone; done != nil {
		e.mu.Unlock()
		<-done
		return e.closeErr
	}
	e.closeDone = make(chan struct{})
	trigger := time.Now()
	e.runsDone = make(chan struct{})
	if len(e.runs) == 0 {
		e.finishRuns(time.Time{})
	}
	clients := e.mcpClients
	e.mcpClients = nil
	for run := range e.runs {
		run.stopBy(trigger, deadline)
	}
	e.cancel()
	e.mu.Unlock()

	ctx, cancel := teardownContext(context.Background(), deadline)
	defer cancel()
	e.closeErr = closeMCPConnections(ctx, clients)
	select {
	case <-e.runsDone:
	case <-ctx.Done():
	}
	exitedInTime := false
	select {
	case <-e.runsDone:
		exitedInTime = !e.runsDoneAt.After(deadline)
	default:
	}
	if exitedInTime {
		storeDone := make(chan error, 1)
		go func() { storeDone <- e.store.Close() }()
		select {
		case err := <-storeDone:
			e.closeErr = errors.Join(e.closeErr, err)
		case <-ctx.Done():
			e.closeErr = errors.Join(e.closeErr, fmt.Errorf("engine closing session store: %w", ctx.Err()))
		}
	} else {
		e.closeErr = errors.Join(e.closeErr, fmt.Errorf("engine teardown waiting for active runs: %w", context.DeadlineExceeded))
	}
	close(e.closeDone)
	return e.closeErr
}

// A shorter close budget can tighten cleanup already using this lifetime.
func (r *runLifetime) stopBy(trigger, deadline time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished {
		return
	}
	r.latchCaller()
	r.latch(trigger, context.Canceled)
	if limit := deadline.Add(-teardownGrace); limit.Before(r.trigger) {
		r.latch(limit, r.cause)
	}
	r.cancel(context.Canceled)
}

func (e *Engine) finishRuns(at time.Time) {
	e.runsDoneAt = at
	close(e.runsDone)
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
	return e.bindModel(*resolved)
}

// PrepareModel validates the chosen adapter locally and caches it for Run.
func (e *Engine) PrepareModel(resolved providerconfig.Resolved) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, err := e.bindModel(resolved)
	return err
}

// bindModel is called with e.mu held.
func (e *Engine) bindModel(resolved providerconfig.Resolved) (binding, error) {
	if b, ok := e.providers[resolved.SelectionRef]; ok {
		return b, nil
	}
	p, err := providers.NewConfigured(resolved)
	if err != nil {
		return binding{}, fmt.Errorf("%w: %w", driver.ModelUnavailable, err)
	}
	b := binding{provider: p, config: resolved}
	e.providers[resolved.SelectionRef] = b
	return b, nil
}

func (e *Engine) NewSession(ctx context.Context, mode session.Mode, model string) (session.Session, error) {
	return e.newSession(ctx, mode, model, driver.RoleGeneral)
}

func (e *Engine) NewSelectedSession(ctx context.Context, selection driver.Selection) (string, error) {
	item, err := e.newSession(ctx, session.Mode(selection.Mode), selection.Model, selection.Role)
	return item.ID, err
}

func (e *Engine) newSession(ctx context.Context, mode session.Mode, model, role string) (session.Session, error) {
	ctx, finish, err := e.beginRun(ctx)
	if err != nil {
		return session.Session{}, err
	}
	defer finish()
	if model == "" {
		model = e.Main
	}
	if _, err := e.resolve(model); err != nil {
		return session.Session{}, err
	}
	return e.store.Create(ctx, session.Session{Workspace: e.Workspace, Mode: mode, Model: model, Kind: role})
}
func (e *Engine) SetModel(ctx context.Context, s session.Session, ref string) error {
	return e.ConfigureSession(ctx, s.ID, s.Mode, ref)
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
	if e.closeDone != nil {
		return nil, nil, errEngineClosed
	}
	if cause := context.Cause(e.life); cause != nil {
		return nil, nil, cause
	}
	ctx, run := newRunLifetime(ctx)
	if e.runs == nil {
		e.runs = make(map[*runLifetime]struct{})
	}
	e.runs[run] = struct{}{}
	stopEngine := context.AfterFunc(e.life, func() { run.stop(cancellationTime(e.life), context.Cause(e.life)) })
	return ctx, func() {
		stopEngine()
		run.finish()
		e.mu.Lock()
		delete(e.runs, run)
		if e.runsDone != nil && len(e.runs) == 0 {
			e.finishRuns(time.Now())
		}
		e.mu.Unlock()
	}, nil
}
