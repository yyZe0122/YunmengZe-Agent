package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/mcp"
	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/tools"
)

type mcpConnection struct {
	session mcp.Session
	cancel  context.CancelFunc
}

func (c *mcpConnection) close(ctx context.Context) error {
	c.cancel()
	if session, ok := c.session.(interface{ CloseContext(context.Context) error }); ok {
		return session.CloseContext(ctx)
	}
	return c.session.Close()
}

func (c *mcpConnection) closeForRun(ctx context.Context) error {
	if run := lifetimeOf(ctx); run != nil {
		if cleanup := run.cancellationContext(); cleanup != nil {
			return c.close(cleanup)
		}
	}
	return c.close(context.WithoutCancel(ctx))
}

func closeMCPConnections(ctx context.Context, clients map[string]*mcpConnection) error {
	results := make(chan error, len(clients))
	for _, client := range clients {
		go func() { results <- client.close(ctx) }()
	}
	var err error
	for range clients {
		select {
		case closeErr := <-results:
			err = errors.Join(err, closeErr)
		case <-ctx.Done():
			return errors.Join(err, fmt.Errorf("engine MCP teardown: %w", ctx.Err()))
		}
	}
	return err
}

func (e *Engine) mcpClient(ctx context.Context, id, name string, server providerconfig.MCPServer, workspace string) (*mcpConnection, error) {
	key := id + "/" + name
	e.mu.Lock()
	if e.closeDone != nil {
		e.mu.Unlock()
		return nil, errEngineClosed
	}
	client, ok := e.mcpClients[key]
	e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ok {
		return client, nil
	}
	kind, err := server.ResolvedType()
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancel(e.life)
	stop := context.AfterFunc(ctx, cancel)
	if ctx.Err() != nil {
		cancel()
	}
	timer := time.AfterFunc(15*time.Second, cancel)
	var connectCtx context.Context
	if run := lifetimeOf(ctx); run != nil {
		connectCtx = proctree.WithTeardownContextSource(life, run.cleanupContext)
	} else {
		connectCtx = proctree.WithTeardownDeadlineSource(life, func() time.Time {
			return proctree.TeardownDeadline(ctx)
		})
	}
	var connected mcp.Session
	if kind == providerconfig.MCPTypeStdio {
		connected, err = mcp.Start(connectCtx, mcp.ServerConfig{Name: name, Command: server.Command, Args: server.Args, Env: server.Env, Dir: workspace})
	} else {
		connected, err = mcp.Dial(connectCtx, mcp.RemoteConfig{Name: name, URL: server.URL, Headers: server.Headers, Mode: kind})
	}
	timer.Stop()
	stop()
	if err != nil {
		cancel()
		return nil, err
	}
	// The session lease serializes calls for this key; other sessions may connect independently.
	client = &mcpConnection{session: connected, cancel: cancel}
	e.mu.Lock()
	switch {
	case e.closeDone != nil:
		err = errEngineClosed
	case ctx.Err() != nil:
		err = ctx.Err()
	case life.Err() != nil:
		err = life.Err()
	default:
		e.mcpClients[key] = client
	}
	e.mu.Unlock()
	if err != nil {
		return nil, errors.Join(err, client.closeForRun(ctx))
	}
	return client, nil
}
func (e *Engine) dropMCP(ctx context.Context, id, name string, client *mcpConnection) error {
	e.mu.Lock()
	key := id + "/" + name
	if e.mcpClients[key] == client {
		delete(e.mcpClients, key)
	}
	e.mu.Unlock()
	// Close may already have detached the cache. The connection still needs
	// this run's deadline, which can be earlier than the engine's.
	return client.closeForRun(ctx)
}

func (e *Engine) registerMCP(r *tools.Registry) {
	if !e.mcp.IsEnabled() {
		return
	}
	for name, server := range e.mcp.Servers {
		r.Register(tools.Tool{Name: "mcp_" + name, Effects: driver.MCP, Description: "MCP server " + name + ". Omit tool to list its tools and schemas; otherwise call tool with arguments. Available only in agent mode.", Schema: tools.Schema(`{"tool":{"type":"string"},"arguments":{"type":"object"}}`), Handler: func(ctx context.Context, env tools.Env, raw json.RawMessage) (any, error) {
			var a struct {
				Tool      string          `json:"tool"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := tools.Decode(raw, &a); err != nil {
				return nil, err
			}
			client, err := e.mcpClient(ctx, env.SessionID, name, server, env.Workspace)
			if err != nil {
				return nil, err
			}

			if a.Tool == "" {
				result, err := client.session.ListTools(ctx)
				if err != nil {
					err = errors.Join(err, e.dropMCP(ctx, env.SessionID, name, client))
				}
				return result, err
			}
			if len(a.Arguments) == 0 {
				a.Arguments = json.RawMessage(`{}`)
			}
			result, err := client.session.CallTool(ctx, a.Tool, a.Arguments)
			if err != nil {
				return nil, errors.Join(err, e.dropMCP(ctx, env.SessionID, name, client))
			}
			var status struct {
				IsError bool `json:"isError"`
			}
			_ = json.Unmarshal(result, &status)
			return tools.JSONResult{Value: result, Failed: status.IsError}, nil
		}})
	}
}
