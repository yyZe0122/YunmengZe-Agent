package endpoint

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

type connResult struct {
	conn net.Conn
	err  error
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting at test barrier")
		var zero T
		return zero
	}
}

func waitUntil(t *testing.T, ready func() bool) {
	t.Helper()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	limit := time.NewTimer(5 * time.Second)
	defer limit.Stop()
	for !ready() {
		select {
		case <-tick.C:
		case <-limit.C:
			t.Fatal("timed out waiting for test state")
		}
	}
}

func testConnection() net.Conn {
	conn, peer := net.Pipe()
	_ = peer.Close()
	return conn
}

func startDial(ctx context.Context, g *launchGroup, ep Endpoint, dial dialFunc, launch func(context.Context) error) <-chan connResult {
	result := make(chan connResult, 1)
	go func() {
		conn, err := g.dialOrLaunch(ctx, ep, dial, launch)
		result <- connResult{conn, err}
	}()
	return result
}

func waitForJoin(t *testing.T, group *launchGroup, ep Endpoint, count int) {
	t.Helper()
	waitUntil(t, func() bool {
		group.mu.Lock()
		defer group.mu.Unlock()
		attempt := group.attempts[ep.key]
		return attempt != nil && attempt.joined == count
	})
}

func TestLaunchSharesAttemptThroughLeaderCancellation(t *testing.T) {
	var group launchGroup
	ep := Endpoint{key: "shared"}
	var ready atomic.Bool
	var launches atomic.Int32
	gate := make(chan struct{})
	started := make(chan context.Context, 1)
	dial := func(ctx context.Context, ep Endpoint) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !ready.Load() {
			return nil, fmt.Errorf("dial: %w", ErrNotRunning)
		}
		return testConnection(), nil
	}
	launch := func(ctx context.Context) error {
		launches.Add(1)
		started <- ctx
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-gate:
			ready.Store(true)
			return ErrAlreadyRunning
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	leader, cancelLeader := context.WithCancel(ctx)
	defer cancelLeader()
	first := startDial(leader, &group, ep, dial, launch)
	shared := receive(t, started)
	deadline, ok := shared.Deadline()
	if remaining := time.Until(deadline); !ok || remaining <= 9*time.Second || remaining > 10*time.Second {
		t.Fatalf("shared remaining budget = %v", remaining)
	}
	others := []<-chan connResult{
		startDial(ctx, &group, ep, dial, launch),
		startDial(ctx, &group, ep, dial, launch),
		startDial(ctx, &group, ep, dial, launch),
	}
	waitForJoin(t, &group, ep, 4)
	cancelLeader()
	if got := receive(t, first); got.conn != nil || !errors.Is(got.err, context.Canceled) || shared.Err() != nil {
		t.Fatalf("leader = %+v, shared = %v", got, shared.Err())
	}
	close(gate)
	connections := make(map[net.Conn]bool)
	for _, result := range others {
		got := receive(t, result)
		if got.err != nil || got.conn == nil || connections[got.conn] {
			t.Fatalf("expected an independent connection, got %+v", got)
		}
		connections[got.conn] = true
		_ = got.conn.Close()
	}
	if got := launches.Load(); got != 1 {
		t.Fatalf("launch calls = %d, want 1", got)
	}
}

func TestLaunchCancelsWhenLastWaiterLeavesAndCanRestart(t *testing.T) {
	var group launchGroup
	ep := Endpoint{key: "restart"}
	var count atomic.Int32
	var ready atomic.Bool
	started, stopped, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	dial := func(context.Context, Endpoint) (net.Conn, error) {
		if ready.Load() {
			return testConnection(), nil
		}
		return nil, ErrNotRunning
	}
	launch := func(ctx context.Context) error {
		if count.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			close(stopped)
			<-release
			return ctx.Err()
		}
		ready.Store(true)
		return nil
	}
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	secondCtx, cancelSecond := context.WithCancel(context.Background())
	defer cancelSecond()
	first := startDial(firstCtx, &group, ep, dial, launch)
	receive(t, started)
	second := startDial(secondCtx, &group, ep, dial, launch)
	waitForJoin(t, &group, ep, 2)
	cancelFirst()
	if result := receive(t, first); !errors.Is(result.err, context.Canceled) {
		t.Fatal(result.err)
	}
	select {
	case <-stopped:
		t.Fatal("shared attempt canceled with an active waiter")
	default:
	}
	cancelSecond()
	if result := receive(t, second); !errors.Is(result.err, context.Canceled) {
		t.Fatal(result.err)
	}
	receive(t, stopped)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	retryEntered := make(chan struct{}, 1)
	retry := startDial(ctx, &group, ep, func(ctx context.Context, ep Endpoint) (net.Conn, error) {
		select {
		case retryEntered <- struct{}{}:
		default:
		}
		return dial(ctx, ep)
	}, launch)
	receive(t, retryEntered)
	close(release)
	if result := receive(t, retry); result.err != nil || result.conn == nil || count.Load() != 2 {
		t.Fatalf("retry = %+v, launch calls = %d", result, count.Load())
	} else {
		_ = result.conn.Close()
	}
}

func TestLaunchProbeAndFailurePaths(t *testing.T) {
	failed := errors.New("could not start Core")
	for _, test := range []struct {
		name  string
		dial  []error
		want  error
		calls int
	}{
		{"identity", []error{ErrIdentityMismatch}, ErrIdentityMismatch, 0},
		{"insecure", []error{ErrInsecureEndpoint}, ErrInsecureEndpoint, 0},
		{"context", []error{context.DeadlineExceeded}, context.DeadlineExceeded, 0},
		{"became ready before launch", []error{ErrNotRunning, nil, nil}, nil, 0},
		{"identity before launch", []error{ErrNotRunning, ErrIdentityMismatch}, ErrIdentityMismatch, 0},
		{"launch failed", []error{ErrNotRunning, ErrNotRunning, ErrNotRunning}, failed, 1},
		{"launch failed but ready", []error{ErrNotRunning, ErrNotRunning, nil, nil}, nil, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var g launchGroup
			var probes, calls int
			ep := Endpoint{key: "probes"}
			dial := func(context.Context, Endpoint) (net.Conn, error) {
				probes++
				if probes > len(test.dial) {
					return nil, errors.New("unexpected additional dial")
				}
				if err := test.dial[probes-1]; err != nil {
					return nil, fmt.Errorf("probe: %w", err)
				}
				return testConnection(), nil
			}
			launch := func(context.Context) error {
				calls++
				return failed
			}
			c, err := g.dialOrLaunch(context.Background(), ep, dial, launch)
			if c != nil {
				_ = c.Close()
			}
			if !errors.Is(err, test.want) || (c == nil) != (test.want != nil) || probes != len(test.dial) || calls != test.calls {
				t.Fatalf("conn = %v, err = %v, probes = %d, launches = %d", c, err, probes, calls)
			}
			if test.want == failed {
				probes = 0
				if _, err := g.dialOrLaunch(context.Background(), ep, dial, launch); !errors.Is(err, failed) || calls != 2 {
					t.Fatalf("retry = %v, launches = %d", err, calls)
				}
			}
		})
	}
}

func TestLaunchWaitsForEndpointAfterCallbackReturns(t *testing.T) {
	var group launchGroup
	ep := Endpoint{key: "readiness"}
	var ready, launched atomic.Bool
	probes := make(chan time.Time, 4)
	dial := func(ctx context.Context, ep Endpoint) (net.Conn, error) {
		if ready.Load() {
			return testConnection(), nil
		}
		if launched.Load() {
			select {
			case probes <- time.Now():
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return nil, ErrNotRunning
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := startDial(ctx, &group, ep, dial, func(context.Context) error {
		if !launched.CompareAndSwap(false, true) {
			return errors.New("launch callback repeated")
		}
		return nil
	})
	first, second := receive(t, probes), receive(t, probes)
	if wait := second.Sub(first); wait < 10*time.Millisecond {
		t.Fatalf("readiness probes did not back off: %v", wait)
	}
	ready.Store(true)
	got := receive(t, result)
	if got.err != nil || got.conn == nil {
		t.Fatalf("dial after readiness = %+v", got)
	}
	_ = got.conn.Close()
}
