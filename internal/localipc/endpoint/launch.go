package endpoint

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"
)

const launchTimeout = 10 * time.Second

var launches launchGroup

type launchGroup struct {
	mu       sync.Mutex
	attempts map[string]*launchAttempt
}

type launchAttempt struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	joined int // protected by launchGroup.mu
	err    error
}

type dialFunc func(context.Context, Endpoint) (net.Conn, error)

// DialOrLaunch starts Core only when Dial reports its endpoint absent. launch
// should arrange startup promptly and respect cancellation of the shared attempt.
func DialOrLaunch(ctx context.Context, ep Endpoint, launch func(context.Context) error) (net.Conn, error) {
	return launches.dialOrLaunch(ctx, ep, Dial, launch)
}

func (g *launchGroup) dialOrLaunch(ctx context.Context, ep Endpoint, dial dialFunc, launch func(context.Context) error) (net.Conn, error) {
	if err := ep.validate(); err != nil {
		return nil, err
	}
	conn, err := dial(ctx, ep)
	if !errors.Is(err, ErrNotRunning) {
		return conn, err
	}
	attempt, err := g.join(ctx, ep, dial, launch)
	if err != nil {
		return nil, err
	}
	defer g.leave(attempt)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-attempt.done:
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if attempt.err != nil {
		return nil, attempt.err
	}
	deadline, _ := attempt.ctx.Deadline()
	dialCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	return dial(dialCtx, ep)
}

func (g *launchGroup) join(ctx context.Context, ep Endpoint, dial dialFunc, launch func(context.Context) error) (*launchAttempt, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		g.mu.Lock()
		attempt := g.attempts[ep.key]
		if attempt == nil {
			shared, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchTimeout)
			attempt = &launchAttempt{ctx: shared, cancel: cancel, done: make(chan struct{}), joined: 1}
			if g.attempts == nil {
				g.attempts = make(map[string]*launchAttempt)
			}
			g.attempts[ep.key] = attempt
			g.mu.Unlock()
			go g.run(attempt, ep, dial, launch)
			return attempt, nil
		}
		if attempt.joined != 0 {
			attempt.joined++
			g.mu.Unlock()
			return attempt, nil
		}
		g.mu.Unlock()
		// An abandoned attempt is still unwinding. Keep one callback per key.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-attempt.done:
		}
	}
}

func (g *launchGroup) leave(attempt *launchAttempt) {
	g.mu.Lock()
	defer g.mu.Unlock()
	attempt.joined--
	if attempt.joined == 0 {
		attempt.cancel()
	}
}

func (g *launchGroup) run(attempt *launchAttempt, ep Endpoint, dial dialFunc, launch func(context.Context) error) {
	attempt.err = waitForCore(attempt.ctx, ep, dial, launch)
	attempt.cancel()
	g.mu.Lock()
	delete(g.attempts, ep.key)
	close(attempt.done)
	g.mu.Unlock()
}

func waitForCore(ctx context.Context, ep Endpoint, dial dialFunc, launch func(context.Context) error) error {
	probe := func() error {
		conn, err := dial(ctx, ep)
		if err == nil {
			_ = conn.Close()
		}
		return err
	}
	if err := probe(); !errors.Is(err, ErrNotRunning) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := launch(ctx); err != nil && !errors.Is(err, ErrAlreadyRunning) {
		if probe() == nil {
			return nil
		}
		return err
	}
	for delay := 10 * time.Millisecond; ; delay = min(2*delay, 100*time.Millisecond) {
		if err := probe(); !errors.Is(err, ErrNotRunning) {
			return err
		}
		if err := waitContext(ctx, delay); err != nil {
			return err
		}
	}
}

func waitContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
