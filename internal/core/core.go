// Package core hosts turns and their committed views over local IPC.
package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

const (
	idleTimeout = 60 * time.Second
	closeGrace  = 3 * time.Second
)

const errClosing = localipc.CommandError("core_closing")

// Core owns one IPC generation. The caller closes it on process shutdown.
type Core struct {
	endpoint         endpoint.Endpoint
	listener         net.Listener
	configDir        string
	ephemeral        bool
	instance         string
	server           *localipc.Server
	log              treeLog
	factory          engineFactory
	drivers          map[string]registeredDriver
	idleFor          time.Duration
	life             context.Context
	cancel           context.CancelFunc
	cutoff           *shutdownCutoff
	bindInteractions func(*scheduledCall, *driver.TurnOptions)
	codexPolicy      func(context.Context) error

	mu          sync.Mutex
	closing     bool
	deadline    time.Time
	active      int
	idle        *time.Timer
	idleEpoch   uint64
	conns       map[net.Conn]struct{}
	workspaces  []*workspace
	trees       map[string]*turnTree
	workers     sync.WaitGroup
	done        chan struct{}
	closeErr    error
	shutdownErr error
	turns       map[*turn]struct{}
	ready       []slotGrant
	slots       int
	slotLimit   int

	configMu sync.Mutex
	snapshot *providerconfig.Snapshot

	worktreeTests worktreeTestHooks
}

// shutdownCutoff keeps terminal writes independent of run cancellation and
// exposes the same shutdown deadline to writes already in progress.
type shutdownCutoff struct {
	core *Core
	done chan struct{}
}

func (ctx *shutdownCutoff) Deadline() (time.Time, bool) {
	ctx.core.mu.Lock()
	defer ctx.core.mu.Unlock()
	return ctx.core.deadline, ctx.core.closing
}

func (ctx *shutdownCutoff) Done() <-chan struct{} { return ctx.done }
func (ctx *shutdownCutoff) Value(any) any         { return nil }

func (ctx *shutdownCutoff) Err() error {
	select {
	case <-ctx.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

type startOptions struct {
	listen        func(context.Context, endpoint.Endpoint) (net.Listener, error)
	log           treeLog
	factory       engineFactory
	drivers       []driverRegistration
	idleFor       time.Duration
	worktreeTests worktreeTestHooks
	codexPolicy   func(context.Context) error
}

// Start takes ownership of the endpoint. ctx applies only to startup.
func Start(ctx context.Context, configDir string) (*Core, error) {
	return start(ctx, configDir, startOptions{})
}

func start(ctx context.Context, configDir string, options startOptions) (*Core, error) {
	drivers, err := registerDrivers(options.drivers)
	if err != nil {
		return nil, err
	}
	ep, err := endpoint.Resolve(configDir)
	if err != nil {
		return nil, err
	}
	if options.log == nil {
		options.log, err = session.OpenTreeLog(ep.ConfigDir())
		if err != nil {
			return nil, err
		}
	}
	if options.listen == nil {
		options.listen = endpoint.Listen
	}
	if options.idleFor == 0 {
		options.idleFor = idleTimeout
	}
	listener, err := options.listen(ctx, ep)
	if err != nil {
		return nil, err
	}
	c, err := assembleCore(ep.ConfigDir(), drivers, options, false)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	c.endpoint, c.listener = ep, listener
	c.workers.Add(1)
	c.mu.Lock()
	c.armIdleLocked()
	c.mu.Unlock()
	go c.accept()
	return c, nil
}

func assembleCore(configDir string, drivers map[string]registeredDriver, options startOptions, ephemeral bool) (*Core, error) {
	if options.factory == nil {
		options.factory = openNative
	}
	c := &Core{
		configDir: configDir, ephemeral: ephemeral, instance: session.NewID(), log: options.log,
		factory: options.factory, drivers: drivers, idleFor: options.idleFor, done: make(chan struct{}),
		conns: make(map[net.Conn]struct{}), trees: make(map[string]*turnTree),
		turns:         make(map[*turn]struct{}),
		worktreeTests: options.worktreeTests, codexPolicy: options.codexPolicy,
	}
	if !ephemeral {
		c.bindInteractions = c.interactionOptions
	}
	server, err := localipc.NewServer(c.instance, []string{
		"tree", localipc.TurnSelection, localipc.TurnRules, localipc.TurnDeadline, localipc.HumanInteractions, localipc.TurnHandoff,
		localipc.LatestRoot, localipc.RootView, localipc.ListRoots, localipc.RootHistory,
	}, c)
	if err != nil {
		return nil, err
	}
	c.server = server
	c.cutoff = &shutdownCutoff{core: c, done: make(chan struct{})}
	life := proctree.WithTeardownContextSource(context.Background(), func() context.Context { return c.cutoff })
	c.life, c.cancel = context.WithCancel(life)
	return c, nil
}

func (c *Core) InstanceID() string          { return c.instance }
func (c *Core) Endpoint() endpoint.Endpoint { return c.endpoint }

// Wait returns the result of the single shutdown.
func (c *Core) Wait() error {
	<-c.done
	return c.closeErr
}

// Close begins shutdown if necessary, then waits for its shared result.
func (c *Core) Close() error {
	c.mu.Lock()
	c.closeLocked(nil)
	c.mu.Unlock()
	return c.Wait()
}

func (c *Core) accept() {
	defer c.workers.Done()
	for {
		conn, err := c.listener.Accept()
		if err != nil {
			if errors.Is(err, endpoint.ErrIdentityMismatch) {
				continue
			}
			c.mu.Lock()
			c.closeLocked(err)
			c.mu.Unlock()
			return
		}
		c.mu.Lock()
		if c.closing {
			c.mu.Unlock()
			_ = conn.Close()
			return
		}
		c.conns[conn] = struct{}{}
		c.beginLocked()
		c.mu.Unlock()
		go c.serve(conn)
	}
}

func (c *Core) serve(conn net.Conn) {
	defer c.endActivity()
	_ = c.server.Serve(conn)
	c.mu.Lock()
	delete(c.conns, conn)
	last := len(c.conns) == 0
	if c.ephemeral {
		c.closeLocked(nil)
	}
	c.mu.Unlock()
	if last && !c.ephemeral {
		// Keep this activity registered across the gap between receipt
		// registration and the start of the write's host goroutine.
		_ = c.server.WaitWrites(context.Background())
	}
}

func (c *Core) beginActivity() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return false
	}
	c.beginLocked()
	return true
}

func (c *Core) beginLocked() {
	c.workers.Add(1)
	c.active++
	c.disarmIdleLocked()
}

func (c *Core) endActivity() {
	c.mu.Lock()
	c.active--
	c.armIdleLocked()
	c.mu.Unlock()
	c.workers.Done()
}

func (c *Core) armIdleLocked() {
	if c.closing || c.active != 0 {
		return
	}
	c.idleEpoch++
	epoch := c.idleEpoch
	c.idle = time.AfterFunc(c.idleFor, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if !c.closing && c.active == 0 && c.idleEpoch == epoch {
			c.closeLocked(nil)
		}
	})
}

func (c *Core) disarmIdleLocked() {
	if c.idle != nil {
		c.idleEpoch++
		c.idle.Stop()
		c.idle = nil
	}
}

func (c *Core) closeLocked(cause error) {
	if c.closing {
		return
	}
	c.closing = true
	trigger := time.Now()
	defaultDeadline := trigger.Add(closeGrace)
	c.deadline = defaultDeadline
	c.disarmIdleLocked()
	conns := make([]net.Conn, 0, len(c.conns))
	for conn := range c.conns {
		conns = append(conns, conn)
	}
	for run := range c.turns {
		c.expireCallLocked(run.root, trigger)
		c.cancelCallLocked(run.root, cancelClosing, driver.Cancellation{At: trigger, Cause: context.Canceled})
		for _, call := range run.calls {
			if prior := call.cleanup.deadline; !call.retired && !prior.IsZero() && prior.Before(c.deadline) {
				c.deadline = prior
			}
		}
	}
	for run := range c.turns {
		for _, call := range run.calls {
			if !call.retired {
				call.cleanup.tightenLocked(c.deadline)
			}
		}
	}
	engines := make([]engineShutdown, 0, len(c.workspaces))
	for _, w := range c.workspaces {
		if w.engine != nil {
			engines = append(engines, engineShutdown{w.engine, c.deadline})
		}
	}
	c.ready = nil
	c.cancel()
	timer := time.AfterFunc(time.Until(c.deadline), func() { close(c.cutoff.done) })
	go c.shutdown(cause, c.deadline, timer, conns, engines)
}

type shutdownResult struct {
	err    error
	doneAt time.Time
}

type engineShutdown struct {
	engine   workspaceEngine
	deadline time.Time
}

func (c *Core) shutdown(cause error, deadline time.Time, timer *time.Timer, conns []net.Conn, engines []engineShutdown) {
	jobs := 1 + len(conns) + len(engines)
	if c.listener != nil {
		jobs++
	}
	results := make(chan shutdownResult, jobs)
	runJob := func(job func() error) {
		err := job()
		results <- shutdownResult{err: err, doneAt: time.Now()}
	}
	if c.listener != nil {
		go runJob(c.listener.Close)
	}
	for _, conn := range conns {
		go runJob(func() error {
			err := conn.Close()
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		})
	}
	for _, engine := range engines {
		go runJob(func() error { return engine.engine.CloseBy(engine.deadline) })
	}
	go runJob(func() error {
		c.workers.Wait()
		return c.server.WaitWrites(c.cutoff)
	})
	closeErr := collectShutdown(deadline, jobs, results, c.cutoff.Done())
	timer.Stop()
	c.mu.Lock()
	c.closeErr = errors.Join(cause, closeErr, c.shutdownErr)
	close(c.done)
	c.mu.Unlock()
}

func collectShutdown(deadline time.Time, jobs int, results <-chan shutdownResult, cutoff <-chan struct{}) error {
	var closeErr error
	completed := 0
	timedOut := false
	record := func(result shutdownResult) {
		completed++
		closeErr = errors.Join(closeErr, result.err)
		if result.doneAt.After(deadline) {
			timedOut = true
		}
	}
collect:
	for completed < jobs {
		select {
		case result := <-results:
			record(result)
		case <-cutoff:
			for completed < jobs {
				select {
				case result := <-results:
					record(result)
				default:
					timedOut = true
					break collect
				}
			}
		}
	}
	if timedOut && !errors.Is(closeErr, context.DeadlineExceeded) {
		closeErr = errors.Join(closeErr, fmt.Errorf("core shutdown: %w", context.DeadlineExceeded))
	}
	return closeErr
}

func (c *Core) recordShutdownError(err error) bool {
	if err == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closing {
		return false
	}
	c.shutdownErr = errors.Join(c.shutdownErr, err)
	return true
}

func commandError(code localipc.CommandError, err error) error {
	return fmt.Errorf("%w: %w", code, err)
}
