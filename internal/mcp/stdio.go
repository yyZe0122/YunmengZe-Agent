package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/platform/proctree"
)

// ServerConfig launches one MCP server over stdio.
type ServerConfig struct {
	Name    string
	Command string
	Args    []string
	Env     map[string]string
	Dir     string
}

// Client is one connected MCP server process (stdio).
type Client struct {
	name          string
	process       *proctree.Process
	stdin         *os.File
	stdout        *bufio.Scanner
	output        *os.File
	slot          chan struct{}
	nextID        atomic.Int64
	closing       closeState
	stdoutPending atomic.Bool
}

// Start launches the server and completes initialize + initialized.
func Start(ctx context.Context, config ServerConfig) (*Client, error) {
	if strings.TrimSpace(config.Command) == "" {
		return nil, errors.New("mcp command is required")
	}
	name := strings.TrimSpace(config.Name)
	if name == "" {
		return nil, errors.New("mcp server name is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command(config.Command, config.Args...)
	cmd.Dir = config.Dir
	if len(config.Env) > 0 {
		cmd.Env = os.Environ()
		for k, v := range config.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	stdin, childStdin, err := proctree.InputPipe()
	if err != nil {
		return nil, err
	}
	stdout, childStdout, err := proctree.OutputPipe()
	if err != nil {
		_ = stdin.Close()
		_ = childStdin.Close()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout = childStdin, childStdout
	// Keep server diagnostics out of the UI without a stderr-copying goroutine.
	stderr, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err == nil {
		cmd.Stderr = stderr
	} else {
		cmd.Stderr = io.Discard
		cmd.WaitDelay = time.Second
	}
	var process *proctree.Process
	startErr := ctx.Err()
	if startErr == nil {
		process, startErr = proctree.Start(cmd)
	}
	_ = childStdin.Close()
	_ = childStdout.Close()
	if stderr != nil {
		_ = stderr.Close()
	}
	if startErr != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start mcp %s: %w", name, startErr)
	}
	messages := bufio.NewScanner(stdout)
	messages.Buffer(make([]byte, 4096), maxRPCMessageBytes+2)
	c := &Client{
		name: name, process: process, stdin: stdin, stdout: messages,
		output: stdout, slot: make(chan struct{}, 1),
	}
	if err := c.initialize(ctx); err != nil {
		if !c.closing.started.Load() {
			err = withStdioTeardown(err, c.CloseContext(context.WithoutCancel(ctx)))
		}
		return nil, err
	}
	return c, nil
}

// Close terminates the process.
func (c *Client) Close() error {
	return c.CloseContext(context.Background())
}

// CloseContext starts teardown and waits for the one shutdown result.
func (c *Client) CloseContext(ctx context.Context) error {
	err := c.closing.run(ctx, c.name, c.closeStdio)
	// A caller's deadline can fire before the pipe timeout is published.
	if errors.Is(err, context.DeadlineExceeded) && c.stdoutPending.Load() {
		select {
		case <-c.closing.done:
			if c.closing.err != nil {
				return c.closing.err
			}
		default:
			return fmt.Errorf("mcp %s stdout pipe still held past teardown deadline: %w", c.name, err)
		}
	}
	return err
}

func (c *Client) closeStdio(ctx context.Context) error {
	defer c.process.Release()
	defer c.output.Close()
	// Interrupt a pending RPC without sending EOF to the server before
	// the process tree has been targeted.
	if err := c.stdin.SetWriteDeadline(time.Now()); err != nil {
		_ = c.stdin.Close()
	}
	canDrain := c.output.SetReadDeadline(time.Now()) == nil
	if !canDrain {
		_ = c.output.Close()
	}
	termination := c.process.TerminateContext(ctx)
	_ = c.stdin.Close()
	_, waitErr := c.process.WaitContext(ctx)
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		waitErr = nil // Termination may have caused this exit status.
	}
	if canDrain {
		if err := c.drainStdout(ctx); err != nil {
			if termination.Scope == proctree.Tree {
				termination.Scope = proctree.RootOnly
			}
			termination.Err = errors.Join(termination.Err, err)
		}
	}
	var killErr error
	if termination.Err != nil {
		killErr = fmt.Errorf("mcp %s process cleanup (%s): %w", c.name, termination.Scope, termination.Err)
	}
	if waitErr != nil {
		waitErr = fmt.Errorf("wait for mcp %s process: %w", c.name, waitErr)
	}
	return errors.Join(killErr, waitErr)
}

func (c *Client) drainStdout(ctx context.Context) error {
	select {
	case c.slot <- struct{}{}:
		defer func() { <-c.slot }()
	case <-ctx.Done():
		return fmt.Errorf("wait for stdout reader: %w", context.Cause(ctx))
	}
	if err := c.output.SetReadDeadline(c.closing.cleanupDeadline()); err != nil {
		return fmt.Errorf("set stdout drain deadline: %w", err)
	}
	// The shared cleanup deadline can tighten while the read is in flight.
	stop := context.AfterFunc(ctx, func() { _ = c.output.SetReadDeadline(time.Now()) })
	defer stop()
	c.stdoutPending.Store(true)
	_, err := io.Copy(io.Discard, c.output)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return fmt.Errorf("stdout pipe still held past teardown deadline: %w", context.DeadlineExceeded)
	}
	c.stdoutPending.Store(false)
	if err != nil {
		return fmt.Errorf("drain stdout pipe: %w", err)
	}
	return nil
}

// ListTools calls tools/list.
func (c *Client) ListTools(ctx context.Context) ([]ToolDesc, error) {
	var result struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := c.call(ctx, "tools/list", map[string]any{}, &result); err != nil {
		return nil, err
	}
	return parseToolList(result), nil
}

// CallTool invokes tools/call and returns a JSON-friendly result payload.
func (c *Client) CallTool(ctx context.Context, name string, arguments json.RawMessage) (json.RawMessage, error) {
	if len(arguments) == 0 {
		arguments = json.RawMessage(`{}`)
	}
	var args any
	if err := json.Unmarshal(arguments, &args); err != nil {
		return nil, fmt.Errorf("invalid tool arguments: %w", err)
	}
	var result map[string]any
	if err := c.call(ctx, "tools/call", map[string]any{
		"name": name, "arguments": args,
	}, &result); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

func (c *Client) initialize(ctx context.Context) error {
	var result map[string]any
	if err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "yunmengze", "version": "0"},
	}, &result); err != nil {
		return err
	}
	return c.notify(ctx, "notifications/initialized", map[string]any{})
}

func (c *Client) call(ctx context.Context, method string, params any, result any) error {
	id := c.nextID.Add(1)
	req := map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method, "params": params,
	}
	return c.exchange(ctx, func() error {
		if err := c.writeMessage(req); err != nil {
			return err
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			msg, err := c.readMessage()
			if err != nil {
				return err
			}
			rawID, hasID := msg["id"]
			if !hasID {
				continue
			}
			if !idEqual(rawID, id) {
				continue
			}
			return decodeRPCResult(c.name, method, msg, result)
		}
	})
}

func (c *Client) notify(ctx context.Context, method string, params any) error {
	req := map[string]any{
		"jsonrpc": "2.0", "method": method, "params": params,
	}
	return c.exchange(ctx, func() error { return c.writeMessage(req) })
}

// Cancellation closes this connection: stdio has no way to interrupt a blocked
// read or write while safely retaining the in-flight JSON-RPC exchange.
func (c *Client) exchange(ctx context.Context, f func() error) error {
	select {
	case c.slot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-c.slot
		return err
	}
	if c.closing.started.Load() {
		<-c.slot
		return errors.New("mcp connection is closed")
	}
	done := make(chan struct{})
	var closeErr error
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		closeErr = c.CloseContext(context.WithoutCancel(ctx))
	})
	err := f()
	stopped := stop()
	cause := ctx.Err()
	if cause != nil {
		// Reject the next exchange even if the cancellation callback has yet to run.
		c.closing.started.Store(true)
	}
	<-c.slot
	if !stopped {
		<-done
		return withStdioTeardown(cause, closeErr)
	}
	if cause != nil {
		return withStdioTeardown(cause, c.CloseContext(context.WithoutCancel(ctx)))
	}
	return err
}

func withStdioTeardown(err, closeErr error) error {
	if closeErr != nil {
		return fmt.Errorf("%w (%v)", err, closeErr)
	}
	return err
}

func (c *Client) writeMessage(msg any) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(body) > maxRPCMessageBytes {
		return errors.New("mcp message exceeds 8 MiB")
	}
	_, err = c.stdin.Write(append(body, '\n'))
	return err
}

func (c *Client) readMessage() (map[string]any, error) {
	if !c.stdout.Scan() {
		if err := c.stdout.Err(); err != nil {
			return nil, fmt.Errorf("read mcp message (maximum 8 MiB): %w", err)
		}
		return nil, io.EOF
	}
	body := c.stdout.Bytes()
	if len(body) > maxRPCMessageBytes {
		return nil, errors.New("mcp message exceeds 8 MiB")
	}
	var msg map[string]any
	if err := json.Unmarshal(body, &msg); err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, errors.New("mcp message must be a JSON object")
	}
	return msg, nil
}
