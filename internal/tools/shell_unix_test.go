//go:build !windows

package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/platform/proctree"
)

func TestShellCancelsDescendantIgnoringSIGTERM(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := filepath.Join(t.TempDir(), "listener")
	result, body := invokeShell(t, ctx, shellHelperCommand("wait-with-child", ready), 5, func(string) { cancel() })
	addr := shellChildAddress(t, ready)
	if !result.Failed || body["status"] != "canceled" || body["output"] != "ready" {
		t.Fatalf("failed=%t, body=%+v", result.Failed, body)
	}
	switch body["cleanup_scope"] {
	case proctree.Tree:
		assertShellChildStopped(t, addr)
	case proctree.RootOnly:
		if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
			t.Fatalf("unexpected root-only cleanup: %v", body["cleanup_error"])
		}
	default:
		t.Fatalf("unexpected cleanup scope: %+v", body)
	}
}

func TestShellDrainTimeoutDowngradesCleanupScope(t *testing.T) {
	process, err := proctree.Start(exec.Command("sh", "-c", "exit 7"))
	if err != nil {
		t.Fatal(err)
	}
	defer process.Release()
	select {
	case <-process.Done():
	case <-time.After(time.Second):
		t.Fatal("shell did not exit")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	body := make(map[string]any)
	code, timedOut := stopShell(t.Context(), process, reader, make(chan struct{}), time.Now().Add(50*time.Millisecond), body)
	if code != 7 || !timedOut || body["cleanup_scope"] != "root_only" ||
		!strings.Contains(body["cleanup_error"].(string), "output drain") {
		t.Fatalf("exit=%d timeout=%v body=%+v", code, timedOut, body)
	}
}
