package coreclient

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

// Subscription consumes one tree in wire order. Its cursor can be read while
// a callback is running, and resumed on another subscription after it stops.
type Subscription struct {
	client      *Client
	id          string
	cursor      *localipc.Cursor
	consumeGate chan struct{}
	applied     atomic.Int64

	// Protected by client.mu.
	wake        chan struct{}
	hasBoundary bool
	boundary    frameAt
	queue       []frameAt
	err         error
}

// Subscribe registers a new stream before sending the request. Next or
// ApplyBefore validates its boundary before applying events or snapshots.
func (c *Client) Subscribe(ctx context.Context, params localipc.SubscribeParams) (*Subscription, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	id := session.NewID()
	cursor, err := localipc.NewCursor(id, params.TreeID, params.AfterSeq)
	if err != nil {
		return nil, err
	}
	s := &Subscription{client: c, id: id, cursor: cursor, consumeGate: make(chan struct{}, 1)}
	s.applied.Store(params.AfterSeq)
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return nil, err
	}
	c.subscriptions[id] = s
	c.mu.Unlock()
	if _, err := c.send(ctx, id, "subscribe", params); err != nil {
		s.retire(err)
		return nil, err
	}
	return s, nil
}

// LastApplied returns the last sequence for which the consumer succeeded.
func (s *Subscription) LastApplied() int64 { return s.applied.Load() }

// Next applies one event or snapshot, waiting for one to arrive. A tick on
// idle returns false with no error. Callbacks may issue commands on the Client.
func (s *Subscription) Next(ctx context.Context, idle <-chan time.Time, apply func(localipc.Frame) error) (bool, error) {
	return s.applyNext(ctx, idle, nil, apply)
}

// ApplyBefore applies one already queued event or snapshot received before r.
// It returns false when that prefix is exhausted and never waits for frames.
func (s *Subscription) ApplyBefore(ctx context.Context, r Receipt, apply func(localipc.Frame) error) (bool, error) {
	if r.client == nil {
		return false, nil
	}
	if r.client != s.client {
		return false, errors.New("coreclient: receipt belongs to a different connection")
	}
	return s.applyNext(ctx, nil, &r, apply)
}

func (s *Subscription) applyNext(ctx context.Context, idle <-chan time.Time, limit *Receipt, apply func(localipc.Frame) error) (bool, error) {
	c := s.client
	for {
		select {
		case s.consumeGate <- struct{}{}:
		default:
			select {
			case s.consumeGate <- struct{}{}:
			case <-ctx.Done():
				return false, ctx.Err()
			case <-c.ctx.Done():
				return false, c.ctx.Err()
			case <-c.discarded.Done():
				return false, c.err
			case <-idle:
				return false, nil
			}
		}
		applied, wake, err := s.applyQueued(ctx, limit, apply)
		if wake == nil {
			return applied, err
		}
		select {
		case <-wake:
		case <-c.done:
		case <-ctx.Done():
			return false, ctx.Err()
		case <-idle:
			return false, nil
		}
	}
}

// applyQueued owns the consumer gate until one stream frame has been applied
// or the eligible prefix is empty. A non-nil wake lets Next wait without it.
func (s *Subscription) applyQueued(ctx context.Context, limit *Receipt, apply func(localipc.Frame) error) (bool, <-chan struct{}, error) {
	defer func() { <-s.consumeGate }()
	c := s.client
	for {
		if err := ctx.Err(); err != nil {
			return false, nil, err
		}
		if err := c.ctx.Err(); err != nil {
			return false, nil, err
		}
		entry, streamFrame, wake, err := s.take(limit)
		if err != nil || entry.frame == nil {
			return false, wake, err
		}

		err = s.cursor.Apply(entry.frame, apply)
		if streamFrame || err != nil {
			c.mu.Lock()
			if streamFrame {
				c.buffered--
				s.applied.Store(s.cursor.LastApplied())
			}
			if err != nil && s.err == nil {
				s.err = err
				s.discardLocked()
				s.notifyLocked()
			}
			c.mu.Unlock()
			return err == nil, nil, err
		}
	}
}

func (s *Subscription) take(limit *Receipt) (frameAt, bool, <-chan struct{}, error) {
	c := s.client
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.err != nil {
		return frameAt{}, false, nil, s.err
	}
	if c.discarded.Err() != nil {
		return frameAt{}, false, nil, c.err
	}
	if s.boundary.frame != nil && (limit == nil || s.boundary.position <= limit.position) {
		entry := s.boundary
		s.boundary = frameAt{}
		return entry, false, nil, nil
	}
	if len(s.queue) != 0 && (limit == nil || s.queue[0].position <= limit.position) {
		entry := s.queue[0]
		s.queue[0] = frameAt{}
		s.queue = s.queue[1:]
		if len(s.queue) == 0 {
			s.queue = nil
		}
		// Keep the frame charged until its callback returns.
		return entry, true, nil, nil
	}
	if limit != nil {
		return frameAt{}, false, nil, nil
	}
	if c.err != nil {
		return frameAt{}, false, nil, c.err
	}
	if s.wake == nil {
		s.wake = make(chan struct{})
	}
	return frameAt{}, false, s.wake, nil
}

// Unsubscribe retires this stream locally and sends a separate request to the
// same connection. In-flight frames for this subscription are discarded.
func (s *Subscription) Unsubscribe(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.retire(errors.New("coreclient: subscription closed")) {
		return nil
	}
	_, _, err := query[localipc.Empty](ctx, s.client, "unsubscribe", localipc.UnsubscribeParams{SubscriptionID: s.id})
	return err
}

func (s *Subscription) retire(err error) bool {
	c := s.client
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.subscriptions[s.id] != s {
		return false
	}
	delete(c.subscriptions, s.id)
	if s.err == nil {
		s.err = err
	}
	s.discardLocked()
	s.notifyLocked()
	return true
}

func (s *Subscription) discardLocked() {
	s.client.buffered -= len(s.queue)
	s.queue = nil
	s.boundary = frameAt{}
}

func (s *Subscription) notifyLocked() {
	if s.wake != nil {
		close(s.wake)
		s.wake = nil
	}
}
