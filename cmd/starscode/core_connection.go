package main

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"

	"github.com/yyZe0122/starscode/v2/internal/core"
	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
)

type coreOpen func(ctx context.Context, configDir string, ephemeral bool) (*coreConnection, error)

// coreConnection owns the current transport and, in ephemeral mode, its Core.
type coreConnection struct {
	conn          net.Conn
	dialAgain     func(context.Context) (net.Conn, error)
	stopEphemeral func() error
	closeErr      error
}

type coreConnector struct {
	resolve      func(string) (endpoint.Endpoint, error)
	dialOrLaunch func(context.Context, endpoint.Endpoint, func(context.Context) error) (net.Conn, error)
	dial         func(context.Context, endpoint.Endpoint) (net.Conn, error)
	launch       func(context.Context, string) error
}

func defaultCoreConnector() coreConnector {
	return coreConnector{
		resolve:      resolveCoreEndpoint,
		dialOrLaunch: endpoint.DialOrLaunch,
		dial:         endpoint.Dial,
		launch: func(ctx context.Context, configDir string) error {
			_, err := launchCore(ctx, configDir, os.Executable)
			return err
		},
	}
}

func openCoreConnection(ctx context.Context, configDir string, ephemeral bool) (*coreConnection, error) {
	return defaultCoreConnector().open(ctx, configDir, ephemeral)
}

func (o coreConnector) open(ctx context.Context, configDir string, ephemeral bool) (*coreConnection, error) {
	return o.openCoreConnection(ctx, configDir, ephemeral, core.EphemeralOptions{})
}

func (o coreConnector) openCoreConnection(ctx context.Context, configDir string, ephemeral bool, options core.EphemeralOptions) (*coreConnection, error) {
	if ephemeral {
		if err := requireCoreConfig(configDir); err != nil {
			return nil, err
		}
		memory, conn, err := core.StartEphemeralWithOptions(ctx, configDir, options)
		if err != nil {
			return nil, err
		}
		return &coreConnection{conn: newCoreTransport(conn), stopEphemeral: memory.Close}, nil
	}

	ep, err := o.resolve(configDir)
	if err != nil {
		return nil, err
	}
	conn, err := o.dialOrLaunch(ctx, ep, func(ctx context.Context) error {
		return o.launch(ctx, ep.ConfigDir())
	})
	if err != nil {
		return nil, err
	}
	dial := o.dial
	return &coreConnection{
		conn:      newCoreTransport(conn),
		dialAgain: func(ctx context.Context) (net.Conn, error) { return dial(ctx, ep) },
	}, nil
}

func (c *coreConnection) redial(ctx context.Context) (net.Conn, error) {
	if c.dialAgain == nil {
		return nil, errors.New("ephemeral Core connections cannot be reconnected")
	}
	c.closeTransport()
	conn, err := c.dialAgain(ctx)
	if err != nil {
		return nil, err
	}
	c.conn = newCoreTransport(conn)
	return c.conn, nil
}

// close is deferred with the caller's result so cleanup cannot mask it.
func (c *coreConnection) close(resultErr *error) {
	c.closeTransport()
	if c.stopEphemeral != nil {
		if err := c.stopEphemeral(); c.closeErr == nil {
			c.closeErr = err
		}
	}
	if *resultErr == nil {
		*resultErr = c.closeErr
	}
}

func (c *coreConnection) closeTransport() {
	if err := c.conn.Close(); c.closeErr == nil {
		c.closeErr = err
	}
}

// IPC and context cancellation may close the wire before its owner releases it.
// Keep the first transport close result for the owner's cleanup.
type coreTransport struct {
	net.Conn
	closeOnce func() error
}

func newCoreTransport(conn net.Conn) net.Conn {
	return &coreTransport{Conn: conn, closeOnce: sync.OnceValue(conn.Close)}
}

func (c *coreTransport) Close() error { return c.closeOnce() }
