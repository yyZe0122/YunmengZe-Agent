package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/session"
)

type turnIPC struct {
	ctx            context.Context
	wire           *localipc.Client
	stopClose      func() bool
	stopRead       context.CancelFunc
	frames         <-chan turnRead
	subscriptionID string
	queue          []localipc.Frame
}

type turnRead struct {
	frame localipc.Frame
	err   error
}

func openTurnIPC(ctx context.Context, conn net.Conn) (*turnIPC, error) {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	wire, err := localipc.NewClient(conn, localipc.Hello{
		Major: localipc.ProtocolMajor, Minor: localipc.ProtocolMinor,
		Capabilities: []string{"tree", localipc.TurnSelection, localipc.TurnRules, localipc.HumanInteractions, localipc.LatestRoot},
	})
	if err != nil {
		stop()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if ack := wire.Negotiated(); ack.Minor != localipc.ProtocolMinor {
		stop()
		_ = wire.Close()
		return nil, fmt.Errorf("Core IPC %d.%d is required, negotiated %d.%d", localipc.ProtocolMajor, localipc.ProtocolMinor, ack.Major, ack.Minor)
	}
	readCtx, stopRead := context.WithCancel(ctx)
	frames := make(chan turnRead)
	go readTurnFrames(readCtx, wire, frames)
	return &turnIPC{ctx: ctx, wire: wire, stopClose: stop, stopRead: stopRead, frames: frames}, nil
}

// Keep one reader on the wire while the caller waits for frames or sends a
// status query. Frames are handed off in order with at most one read ahead.
func readTurnFrames(ctx context.Context, wire *localipc.Client, frames chan<- turnRead) {
	for {
		frame, err := wire.Read()
		select {
		case frames <- turnRead{frame, err}:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

func (c *turnIPC) close() {
	c.stopRead()
	c.stopClose()
	_ = c.wire.Close()
}

func (c *turnIPC) read(idle <-chan time.Time) (localipc.Frame, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case result := <-c.frames:
		if result.err != nil && c.ctx.Err() != nil {
			return nil, c.ctx.Err()
		}
		return result.frame, result.err
	case <-idle:
		return nil, nil
	case <-c.ctx.Done():
		return nil, c.ctx.Err()
	}
}

func (c *turnIPC) subscribe(treeID string, afterSeq int64) (*localipc.Cursor, error) {
	c.subscriptionID = session.NewID()
	return c.wire.Subscribe(c.subscriptionID, treeID, afterSeq)
}

func (c *turnIPC) nextStreamFrame(idle <-chan time.Time) (localipc.Frame, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	if len(c.queue) != 0 {
		frame := c.queue[0]
		c.queue[0] = nil
		c.queue = c.queue[1:]
		return frame, nil
	}
	return c.read(idle)
}

// The CLI sends one command at a time. A query during subscription may have
// stream frames ahead of its receipt, which are applied in wire order afterward.
func requestTurnIPC[T any](c *turnIPC, id, method string, params any) (T, error) {
	var zero T
	if err := c.ctx.Err(); err != nil {
		return zero, err
	}
	if err := c.wire.Send(id, method, params); err != nil {
		return zero, err
	}
	for {
		frame, err := c.read(nil)
		if err != nil {
			return zero, err
		}
		var otherID string
		switch f := frame.(type) {
		case localipc.Result:
			if value, ok := f.Value.(T); ok && f.RequestID == id {
				return value, nil
			}
			otherID = f.RequestID
		case localipc.Error:
			if f.RequestID == id {
				return zero, f
			}
			otherID = f.RequestID
		case localipc.Event:
			otherID = f.SubscriptionID
		case localipc.Snapshot:
			otherID = f.SubscriptionID
		}
		if c.subscriptionID != "" && otherID == c.subscriptionID {
			c.queue = append(c.queue, frame)
			continue
		}
		return zero, fmt.Errorf("%s receipt: %w", method, localipc.Error{Code: "protocol_error"})
	}
}

func queryTurnIPC[T any](c *turnIPC, method string, params any) (T, error) {
	return requestTurnIPC[T](c, session.NewID(), method, params)
}

func writeTurnIPC[T any](c *turnIPC, connection *coreConnection, method string, params any) (T, error) {
	id := session.NewID()
	if err := c.ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	value, err := requestTurnIPC[T](c, id, method, params)
	if !lostTurnReceipt(err) {
		return value, err
	}
	unresolved := func(reason string) error {
		return localipc.Error{Code: "run_unresolved", Detail: method + " result is unknown: " + reason}
	}
	if connection.dialAgain == nil || c.ctx.Err() != nil {
		return value, unresolved(err.Error())
	}
	instance := c.wire.Negotiated().InstanceID
	c.close()
	conn, err := connection.redial(c.ctx)
	if err != nil {
		return value, unresolved(err.Error())
	}
	next, err := openTurnIPC(c.ctx, conn)
	if err != nil {
		return value, unresolved(err.Error())
	}
	*c = *next
	if c.wire.Negotiated().InstanceID != instance {
		return value, unresolved("the Core instance changed")
	}
	value, err = requestTurnIPC[T](c, id, method, params)
	if lostTurnReceipt(err) {
		return value, unresolved(err.Error())
	}
	return value, err
}

func lostTurnReceipt(err error) bool {
	var transport net.Error
	return errors.As(err, &transport) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, io.ErrShortWrite) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, context.Canceled)
}
