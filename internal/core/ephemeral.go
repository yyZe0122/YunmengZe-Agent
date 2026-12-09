package core

import (
	"context"
	"net"

	"github.com/yyZe0122/starscode/v2/internal/session"
)

// StartEphemeral hosts one connection over a pipe. Closing the connection or
// cancelling ctx shuts down the Core. Close also waits for bounded cleanup.
func StartEphemeral(ctx context.Context, configDir string) (*Core, net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	drivers, err := registerDrivers(nil)
	if err != nil {
		return nil, nil, err
	}
	c, err := assembleCore(configDir, drivers, startOptions{log: session.NewMemoryTreeLog()}, true)
	if err != nil {
		return nil, nil, err
	}
	server, client := net.Pipe()
	c.conns[server] = struct{}{}
	c.beginLocked()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	go func() {
		defer stop()
		c.serve(server)
	}()
	return c, client, nil
}
