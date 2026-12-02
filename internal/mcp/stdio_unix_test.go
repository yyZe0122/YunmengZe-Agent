//go:build linux || darwin

package mcp

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/platform/proctree"
)

func TestStdioShorterCloseDeadlineStopsSentinelWait(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "listener")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := Start(ctx, ServerConfig{
		Name: "detached", Command: os.Args[0],
		Args: []string{"-test.run=^TestStdioDetachedProcessHelper$", "--", ready},
	})
	if err != nil {
		t.Fatal(err)
	}
	addr := awaitStdioChild(t, ready)
	t.Cleanup(func() { _ = client.Close() })
	first := make(chan error, 1)
	go func() { first <- client.Close() }()
	select {
	case <-client.process.Done():
	case <-time.After(time.Second):
		t.Fatal("the initial close did not stop the root")
	}
	select {
	case err := <-first:
		t.Fatalf("cleanup finished while a descendant held the sentinel: %v", err)
	default:
	}

	start := time.Now()
	short := proctree.WithTeardownDeadline(t.Context(), start.Add(100*time.Millisecond))
	if err := client.CloseContext(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short close = %v", err)
	}
	select {
	case err := <-first:
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "root_only") || !strings.Contains(err.Error(), "sentinel") {
			t.Fatalf("initial close = %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("the initial close stayed blocked")
	}
	conn, err := net.DialTimeout("tcp4", addr, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("the detached descendant did not retain the sentinel: %v", err)
	}
	_ = conn.Close()
	t.Logf("sentinel wait stopped in %s", time.Since(start).Round(time.Millisecond))
}

func TestStdioCloseDetectsDetachedStdoutWithoutSentinel(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "listener")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := Start(ctx, ServerConfig{
		Name: "detached", Command: os.Args[0],
		Args: []string{"-test.run=^TestStdioDetachedProcessHelper$", "--", ready, "stdout"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	addr := awaitStdioChild(t, ready)
	start := time.Now()
	closeCtx, cancelClose := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancelClose()
	err = client.CloseContext(closeCtx)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "stdout pipe still held") || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("close = %v after %s", err, time.Since(start))
	}
	if err := client.Close(); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "root_only") ||
		!strings.Contains(err.Error(), "stdout pipe still held") || strings.Contains(err.Error(), "sentinel") {
		t.Fatalf("cached process cleanup = %v", err)
	}
	if _, err := client.output.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("stdout reader was not closed: %v", err)
	}
	conn, err := net.DialTimeout("tcp4", addr, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("the detached descendant exited before stdout was checked: %v", err)
	}
	_, writeErr := conn.Write([]byte("q"))
	_ = conn.Close()
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	assertStdioChildStopped(t, addr)
}

func TestStdioDetachedProcessHelper(t *testing.T) {
	separator := slices.Index(os.Args, "--")
	if separator == -1 {
		return
	}
	ready := os.Args[separator+1]
	config := stdioHelperConfig("hold", ready)
	child := exec.Command(config.Command, config.Args...)
	sentinel := os.NewFile(3, "process sentinel")
	stdoutOnly := len(os.Args) > separator+2 && os.Args[separator+2] == "stdout"
	if stdoutOnly {
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		child.Stdout = os.Stdout
		if err := sentinel.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		child.ExtraFiles = []*os.File{sentinel}
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	if !stdoutOnly {
		_ = sentinel.Close()
	}
	_ = child.Process.Release()
	serveStdioTestRequests(t, "detached", ready)
}
