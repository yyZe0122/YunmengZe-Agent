// Package coreclient routes replies and subscriptions on an authenticated Core transport.
package coreclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

// Handshake specifies the offered minor, required minimum and capability policy.
type Handshake struct {
	MaxMinor             uint32
	MinMinor             uint32
	Capabilities         []string
	OptionalCapabilities []string
}

// Redial opens an authenticated transport to the existing endpoint without launching Core.
type Redial func(context.Context) (net.Conn, error)

const maxBufferedFrames = 96

// ErrSlowConsumer reports that the connection exceeded its stream frame budget.
var ErrSlowConsumer = errors.New("coreclient: slow consumer exceeded the 96-frame connection limit")

// Client owns one physical connection. Commands can be issued concurrently.
type Client struct {
	ctx       context.Context
	wire      *localipc.Client
	handshake Handshake
	redial    Redial
	done      chan struct{}
	sendGate  chan struct{}
	discarded context.Context
	discard   context.CancelFunc

	mu            sync.Mutex
	err           error // Set once before done is closed.
	position      uint64
	buffered      int
	waiters       map[string]chan frameAt
	subscriptions map[string]*Subscription
}

// Receipt identifies a point in the incoming frame order of one Client.
type Receipt struct {
	client   *Client
	position uint64
}

type frameAt struct {
	frame    localipc.Frame
	position uint64
}

// Open takes ownership of conn, including when negotiation fails. Cancelling
// ctx closes the connection and wakes its waiters.
func Open(ctx context.Context, conn net.Conn, handshake Handshake, redial Redial) (*Client, error) {
	handshake.Capabilities = slices.Clone(handshake.Capabilities)
	handshake.OptionalCapabilities = slices.Clone(handshake.OptionalCapabilities)
	return open(ctx, ctx, conn, handshake, redial)
}

// Reconnect uses a dial-only transport and the original handshake policy.
// ctx bounds the dial and handshake. The new client inherits the old lifetime.
func (c *Client) Reconnect(ctx context.Context, redial Redial) (*Client, error) {
	conn, err := redial(ctx)
	if err != nil {
		return nil, err
	}
	return open(c.ctx, ctx, conn, c.handshake, redial)
}

type ownedConn struct {
	net.Conn
	reader    io.Reader
	closeOnce func() error
}

func (c *ownedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
func (c *ownedConn) Close() error               { return c.closeOnce() }

func open(ctx, handshakeCtx context.Context, conn net.Conn, handshake Handshake, redial Redial) (*Client, error) {
	// Keep the reply until NewClient returns so a mismatched ack can be reported
	// as version_mismatch, just like a peer's explicit handshake rejection.
	var handshakeReply bytes.Buffer
	transport := &ownedConn{Conn: conn, reader: io.TeeReader(conn, &handshakeReply), closeOnce: sync.OnceValue(conn.Close)}
	if err := handshakeCtx.Err(); err != nil {
		_ = transport.Close()
		return nil, err
	}
	stopHandshake := context.AfterFunc(handshakeCtx, func() { _ = transport.Close() })
	wire, err := localipc.NewClient(transport, localipc.Hello{
		Major: localipc.ProtocolMajor, Minor: handshake.MaxMinor,
		// The IPC encoder sorts and deduplicates the offered union.
		Capabilities: slices.Concat(handshake.Capabilities, handshake.OptionalCapabilities),
	})
	stopHandshake()
	transport.reader = conn
	if ctxErr := handshakeCtx.Err(); ctxErr != nil {
		_ = transport.Close()
		return nil, ctxErr
	}
	if err != nil {
		if frame, decodeErr := localipc.ReadFrame(&handshakeReply); decodeErr == nil {
			if ack, ok := frame.(localipc.HelloAck); ok && ack.Major != localipc.ProtocolMajor {
				return nil, localipc.Error{Code: "version_mismatch", SupportedMajor: &ack.Major}
			}
		}
		return nil, err
	}
	ack := wire.Negotiated()
	// NewClient has checked the major, the offered maximum and the capability subset.
	if err := requireHandshake(ack, handshake); err != nil {
		_ = wire.Close()
		return nil, err
	}
	discarded, discard := context.WithCancel(context.Background())
	c := &Client{
		ctx: ctx, wire: wire, handshake: handshake, redial: redial,
		done: make(chan struct{}), sendGate: make(chan struct{}, 1), discarded: discarded, discard: discard,
		waiters: make(map[string]chan frameAt), subscriptions: make(map[string]*Subscription),
	}
	stop := context.AfterFunc(ctx, func() { _ = c.shutdown(ctx.Err(), true) })
	go c.readLoop(stop)
	return c, nil
}

func requireHandshake(ack localipc.HelloAck, handshake Handshake) error {
	if ack.Minor < handshake.MinMinor {
		return localipc.Error{Code: "unsupported_command", Detail: fmt.Sprintf("Core IPC %d.%d is required, negotiated %d.%d",
			localipc.ProtocolMajor, handshake.MinMinor, ack.Major, ack.Minor)}
	}
	for _, capability := range handshake.Capabilities {
		if !slices.Contains(ack.Capabilities, capability) {
			return localipc.Error{Code: "unsupported_command", Detail: "Core IPC is missing required capability " + capability}
		}
	}
	return nil
}

// Negotiated returns the acknowledged protocol and Core instance identity.
func (c *Client) Negotiated() localipc.HelloAck { return c.wire.Negotiated() }

// Close releases the connection and its subscriptions. It is safe to repeat.
func (c *Client) Close() error { return c.shutdown(net.ErrClosed, true) }

func (c *Client) shutdown(err error, discard bool) error {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
		clear(c.waiters)
		close(c.done)
	}
	if discard && c.discarded.Err() == nil {
		for _, sub := range c.subscriptions {
			sub.discardLocked()
		}
		clear(c.subscriptions)
		// A passive disconnect leaves received frames and receipt recovery available.
		c.discard()
	}
	c.mu.Unlock()
	return c.wire.Close()
}

func (c *Client) readLoop(stop func() bool) {
	defer stop()
	for {
		frame, err := c.wire.Read()
		if err != nil {
			// Frames already read still precede a transport failure.
			_ = c.shutdown(err, false)
			return
		}
		if err := c.route(frame); err != nil {
			_ = c.shutdown(err, true)
			return
		}
	}
}

func (c *Client) route(frame localipc.Frame) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	c.position++
	entry := frameAt{frame: frame, position: c.position}
	switch f := frame.(type) {
	case localipc.Result:
		c.routeReply(f.RequestID, entry)
	case localipc.Error:
		c.routeReply(f.RequestID, entry)
	case localipc.Event:
		return c.routeStream(f.SubscriptionID, entry)
	case localipc.Snapshot:
		return c.routeStream(f.SubscriptionID, entry)
	}
	return nil
}

func (c *Client) routeReply(id string, entry frameAt) {
	if waiter := c.waiters[id]; waiter != nil {
		delete(c.waiters, id)
		waiter <- entry
	} else if sub := c.subscriptions[id]; sub != nil && sub.err == nil && !sub.hasBoundary {
		sub.hasBoundary = true
		sub.boundary = entry
		sub.notifyLocked()
	}
}

func (c *Client) routeStream(id string, entry frameAt) error {
	sub := c.subscriptions[id]
	if sub == nil || sub.err != nil {
		return nil // A retired subscription may still have frames on the wire.
	}
	if !sub.hasBoundary {
		return localipc.Error{RequestID: id, Code: "protocol_error", Detail: "stream frame before subscription boundary"}
	}
	if c.buffered == maxBufferedFrames {
		return ErrSlowConsumer
	}
	c.buffered++
	sub.queue = append(sub.queue, entry)
	sub.notifyLocked()
	return nil
}

type commandReply struct {
	frame   localipc.Frame
	at      Receipt
	err     error
	unknown bool
}

// send serializes entry to the wire so callers can cancel while queued.
// The boolean reports whether the request entered wire.Send.
func (c *Client) send(ctx context.Context, id, method string, params any) (bool, error) {
	select {
	case c.sendGate <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	case <-c.done:
		return false, c.err
	}
	defer func() { <-c.sendGate }()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := c.ctx.Err(); err != nil {
		return false, err
	}
	select {
	case <-c.done:
		return false, c.err
	default:
	}
	return true, c.wire.Send(id, method, params)
}

func (c *Client) exchange(ctx context.Context, id, method string, params any) commandReply {
	if err := ctx.Err(); err != nil {
		return commandReply{err: err}
	}
	if err := c.ctx.Err(); err != nil {
		return commandReply{err: err}
	}
	waiter := make(chan frameAt, 1)
	c.mu.Lock()
	if c.err != nil {
		reply := commandReply{at: Receipt{c, c.position}, err: c.err}
		c.mu.Unlock()
		return reply
	}
	c.waiters[id] = waiter
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.waiters, id)
		c.mu.Unlock()
	}()

	sent, interrupted := c.send(ctx, id, method, params)
	if sent && interrupted != nil && !transportError(interrupted) {
		return commandReply{err: interrupted}
	}
	if interrupted == nil {
		select {
		case entry := <-waiter:
			return commandReply{frame: entry.frame, at: Receipt{c, entry.position}}
		case <-ctx.Done():
			interrupted = ctx.Err()
		case <-c.done:
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// Preserve a reply that was routed before a concurrent shutdown.
	select {
	case entry := <-waiter:
		return commandReply{frame: entry.frame, at: Receipt{c, entry.position}}
	default:
	}
	if sent && c.err != nil {
		interrupted = c.err
	}
	return commandReply{at: Receipt{c, c.position}, err: interrupted, unknown: sent}
}

func transportError(err error) bool {
	var transport net.Error
	return errors.As(err, &transport) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, io.ErrShortWrite) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
