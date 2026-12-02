package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/yyZe0122/yunmengze-agent/internal/platform/proctree"
)

func TestShellExitStatus(t *testing.T) {
	for _, code := range []int{0, 7} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			command := fmt.Sprintf("printf output; exit %d", code)
			if runtime.GOOS == "windows" {
				command = fmt.Sprintf("[Console]::Write('output'); exit %d", code)
			}
			result, body := invokeShell(t, t.Context(), command, 5, nil)
			if result.Failed != (code != 0) || body["exit_code"] != code || body["output"] != "output" || body["status"] != nil {
				t.Fatalf("failed=%t, body=%+v", result.Failed, body)
			}
		})
	}
}

func TestShellCancellationStatuses(t *testing.T) {
	command := "printf ready; sleep 10"
	if runtime.GOOS == "windows" {
		command = "[Console]::Write('ready'); Start-Sleep -Seconds 10"
	}
	t.Run("caller cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		result, body := invokeShell(t, ctx, command, 5, func(string) { cancel() })
		if !result.Failed || body["status"] != "canceled" || body["output"] != "ready" || time.Since(start) > 4*time.Second {
			t.Fatalf("failed=%t, body=%+v after %s", result.Failed, body, time.Since(start))
		}
	})
	t.Run("caller deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		result, body := invokeShell(t, ctx, command, 5, nil)
		if !result.Failed || body["status"] != "deadline_exceeded" || body["error"] != context.DeadlineExceeded.Error() {
			t.Fatalf("failed=%t, body=%+v", result.Failed, body)
		}
	})
	t.Run("tool timeout", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		result, body := invokeShell(t, ctx, command, 1, nil)
		if !result.Failed || body["status"] != "tool_timeout" || ctx.Err() != nil || time.Since(start) > 3500*time.Millisecond {
			t.Fatalf("failed=%t, body=%+v, parent=%v after %s", result.Failed, body, ctx.Err(), time.Since(start))
		}
	})
}

func TestShellSlowProgressDoesNotDelayDrain(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "progress-started")
	type progressStart struct {
		at  time.Time
		err error
	}
	called := make(chan progressStart, 1)
	unblock := make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	defer release()
	result, body := invokeShell(t, t.Context(), shellHelperCommand("progress-output", ready), 10, func(string) {
		err := os.WriteFile(ready, []byte("ready"), 0o600)
		called <- progressStart{at: time.Now(), err: err}
		select {
		case <-unblock:
		case <-time.After(3 * time.Second):
		}
	})
	var elapsed time.Duration
	select {
	case start := <-called:
		if start.err != nil {
			t.Fatal(start.err)
		}
		elapsed = time.Since(start.at)
	default:
		t.Fatal("progress callback did not run")
	}
	if result.Failed || body["exit_code"] != 0 || body["status"] != nil || body["output"] != "first-last" || elapsed >= 3*time.Second {
		t.Fatalf("failed=%t, body=%+v after %s", result.Failed, body, elapsed)
	}
	if !shellProgressRunning(t) {
		t.Fatal("the progress callback did not stay blocked until shell returned")
	}
	release()
	deadline := time.Now().Add(time.Second)
	for shellProgressRunning(t) {
		if time.Now().After(deadline) {
			t.Fatal("the progress goroutine did not exit after releasing the callback")
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Logf("shell returned %s after the blocked callback started", elapsed.Round(time.Millisecond))
}

func shellProgressRunning(t *testing.T) bool {
	t.Helper()
	var stacks bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&stacks, 1); err != nil {
		t.Fatal(err)
	}
	return bytes.Contains(stacks.Bytes(), []byte("(*limitedOutput).reportProgress"))
}

func TestShellToolTimeoutKeepsFirstCause(t *testing.T) {
	parent, cancelParent := context.WithCancel(t.Context())
	defer cancelParent()
	ctx, cancel := shellToolContext(parent, 20*time.Millisecond)
	defer cancel()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("the tool timeout did not fire")
	}
	cancelParent()
	reader, writer, err := proctree.OutputPipe()
	if err != nil {
		t.Fatal(err)
	}
	result, err := executeShell(ctx, exec.Command(os.Args[0]), reader, writer, nil, 64000)
	if err != nil {
		t.Fatal(err)
	}
	body := result.Value.(map[string]any)
	if !result.Failed || body["status"] != "tool_timeout" || body["error"] != errShellToolTimeout.Error() {
		t.Fatalf("failed=%t, body=%+v", result.Failed, body)
	}
}

func TestShellReadErrorPreservesOutputAndExitCode(t *testing.T) {
	for _, code := range []int{0, 7} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			const output = "partial"
			readErr := errors.New("injected pipe read failure")
			reader, writer, err := proctree.OutputPipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestShellProcessHelper$", "--", "partial-output", strconv.Itoa(code))
			broken := &shellReadError{ReadCloser: reader, remaining: len(output), err: readErr}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			result, err := executeShell(ctx, cmd, broken, writer, nil, 64000)
			if err != nil {
				t.Fatal(err)
			}
			body := result.Value.(map[string]any)
			if !result.Failed || result.outputDigest != sha256.Sum256([]byte(output)) ||
				body["output"] != output || body["exit_code"] != code || body["output_error"] != readErr.Error() ||
				!strings.Contains(fmt.Sprint(body["error"]), readErr.Error()) ||
				(code == 0 && body["status"] != "output_read_error") {
				t.Fatalf("failed=%t, digest=%x, body=%+v", result.Failed, result.outputDigest, body)
			}
		})
	}
}

type shellReadError struct {
	io.ReadCloser
	remaining int
	err       error
}

func (r *shellReadError) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, r.err
	}
	n, err := r.ReadCloser.Read(p[:min(len(p), r.remaining)])
	r.remaining -= n
	return n, err
}

func TestShellPipeWaitTimeoutPreservesOutcome(t *testing.T) {
	for _, code := range []int{0, 7} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			ready := filepath.Join(t.TempDir(), "listener")
			start := time.Now()
			result, body := invokeShell(t, t.Context(), shellHelperCommand("exit-with-child", ready, strconv.Itoa(code)), 8, nil)
			addr := shellChildAddress(t, ready)
			want := strings.Repeat("a", 24000) + "\n...[middle output omitted]...\n" + strings.Repeat("z", 24000)
			got, _ := body["output"].(string)
			if !result.Failed || body["status"] != "pipe_wait_timeout" || body["exit_code"] != code ||
				body["truncated"] != true || got != want || result.outputDigest != sha256.Sum256([]byte(shellSampleOutput("hidden"))) {
				t.Fatalf("failed=%t, status=%v, exit=%v, truncated=%v, output bytes=%d, digest=%x",
					result.Failed, body["status"], body["exit_code"], body["truncated"], len(got), result.outputDigest)
			}
			if time.Since(start) > 3500*time.Millisecond {
				t.Fatalf("pipe timeout took %s", time.Since(start))
			}
			t.Logf("cleanup_scope=%v cleanup_error=%v", body["cleanup_scope"], body["cleanup_error"])
			switch body["cleanup_scope"] {
			case "tree":
				assertShellChildStopped(t, addr)
			case "root_only":
				if runtime.GOOS == "linux" || runtime.GOOS == "darwin" ||
					runtime.GOOS == "windows" && !strings.Contains(fmt.Sprint(body["cleanup_error"]), "taskkill") {
					t.Fatalf("unexpected fallback: %v", body["cleanup_error"])
				}
			default:
				t.Fatalf("unexpected cleanup scope %v: %v", body["cleanup_scope"], body["cleanup_error"])
			}
		})
	}
}

func TestShellOutputDigestCoversOmittedBytes(t *testing.T) {
	first, firstBody := invokeShell(t, t.Context(), shellHelperCommand("output", "A"), 5, nil)
	next, nextBody := invokeShell(t, t.Context(), shellHelperCommand("output", "B"), 5, nil)
	if first.Failed || next.Failed || firstBody["truncated"] != true || nextBody["truncated"] != true || firstBody["output"] != nextBody["output"] {
		t.Fatal("expected successful outputs with identical truncated text")
	}
	if first.outputDigest != sha256.Sum256([]byte(shellSampleOutput("A"))) ||
		next.outputDigest != sha256.Sum256([]byte(shellSampleOutput("B"))) || first.outputDigest == next.outputDigest {
		t.Fatalf("digests=%x and %x", first.outputDigest, next.outputDigest)
	}
}

func TestShellPipeWaitUsesSharedDeadline(t *testing.T) {
	rootExited := make(chan struct{})
	close(rootExited)
	start := time.Now()
	deadline := start.Add(25 * time.Millisecond)
	ctx := proctree.WithTeardownDeadline(t.Context(), deadline)
	got, err := waitForShell(ctx, rootExited, make(chan struct{}))
	if got != deadline || err != exec.ErrWaitDelay || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("pipe wait deadline=%v, error=%v, duration=%s", got, err, time.Since(start))
	}
}

func TestRegistryShellFitsEscapedOutputAndPreservesDigest(t *testing.T) {
	registry := New()
	first, firstBody := executeRegisteredShell(t, t.Context(), registry, shellHelperCommand("escaped-output", "<", "exit"), 10)
	registry.MaxOutput = 32000
	smaller, smallerBody := executeRegisteredShell(t, t.Context(), registry, shellHelperCommand("escaped-output", "<", "exit"), 10)
	next, nextBody := executeRegisteredShell(t, t.Context(), registry, shellHelperCommand("escaped-output", "B", "exit"), 10)
	for _, body := range []map[string]any{firstBody, smallerBody, nextBody} {
		if body["exit_code"] != float64(7) {
			t.Fatalf("exit_code=%v, want 7", body["exit_code"])
		}
	}
	if first.Text == smaller.Text || first.Digest != smaller.Digest {
		t.Fatal("the smaller budget must change visible JSON and preserve the digest")
	}
	if smaller.Text != next.Text || smaller.Digest == next.Digest {
		t.Fatal("changing only an omitted byte must change the digest and preserve visible JSON")
	}
}

func TestRegistryShellKeepsStatusWithinSmallBudget(t *testing.T) {
	registry := New()
	registry.MaxOutput = 84
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New(strings.Repeat("<", 1000))
	args, err := json.Marshal(map[string]any{
		"command":         shellHelperCommand("progress-output", filepath.Join(t.TempDir(), "unused")),
		"timeout_seconds": 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := registry.Execute(ctx, Env{Workspace: t.TempDir(), Progress: func(string) { cancel(cause) }}, "shell", args)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(result.Text), &body); err != nil {
		t.Fatal(err)
	}
	if !result.Failed || len(result.Text) > registry.MaxOutput || body["exit_code"] == nil ||
		body["status"] != "canceled" || body["cleanup_scope"] == nil || body["truncated"] != true {
		t.Fatalf("failed=%t, JSON bytes=%d/%d, body=%s", result.Failed, len(result.Text), registry.MaxOutput, result.Text)
	}
}

func TestRegistryShellFitsEscapedOutputOnCancellationAndTimeout(t *testing.T) {
	for _, status := range []string{"canceled", "tool_timeout"} {
		t.Run(status, func(t *testing.T) {
			registry := New()
			registry.MaxOutput = 32000
			ready := filepath.Join(t.TempDir(), "output-ready")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			timeout := 2
			if status == "canceled" {
				timeout = 10
				go func() {
					ticker := time.NewTicker(10 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-ticker.C:
							if _, err := os.Stat(ready); err == nil {
								cancel()
								return
							}
						}
					}
				}()
			}
			_, body := executeRegisteredShell(t, ctx, registry, shellHelperCommand("escaped-output", "<", ready), timeout)
			if body["status"] != status || body["error"] == nil || body["exit_code"] == nil || body["cleanup_scope"] == nil {
				t.Fatalf("status=%v error=%v exit_code=%v cleanup_scope=%v",
					body["status"], body["error"], body["exit_code"], body["cleanup_scope"])
			}
		})
	}
}

func executeRegisteredShell(t *testing.T, ctx context.Context, registry *Registry, command string, timeout int) (Result, map[string]any) {
	t.Helper()
	args, err := json.Marshal(map[string]any{"command": command, "timeout_seconds": timeout})
	if err != nil {
		t.Fatal(err)
	}
	result, err := registry.Execute(ctx, Env{Workspace: t.TempDir()}, "shell", args)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(result.Text), &body); err != nil {
		t.Fatal(err)
	}
	output, _ := body["output"].(string)
	if !result.Failed || len(result.Text) > registry.MaxOutput || body["truncated"] != true ||
		!strings.HasPrefix(output, "<") || !strings.HasSuffix(output, "<") || !strings.Contains(output, shellOutputMarker) {
		t.Fatalf("failed=%t, JSON bytes=%d/%d, truncated=%v, output bytes=%d",
			result.Failed, len(result.Text), registry.MaxOutput, body["truncated"], len(output))
	}
	return result, body
}

func invokeShell(t *testing.T, ctx context.Context, command string, timeout int, progress func(string)) (JSONResult, map[string]any) {
	t.Helper()
	args, err := json.Marshal(map[string]any{"command": command, "timeout_seconds": timeout})
	if err != nil {
		t.Fatal(err)
	}
	value, err := runShell(ctx, Env{Workspace: t.TempDir(), Progress: progress}, args, 64000)
	if err != nil {
		t.Fatal(err)
	}
	result := value.(JSONResult)
	return result, result.Value.(map[string]any)
}

func shellHelperCommand(args ...string) string {
	argv := append([]string{os.Args[0], "-test.run=^TestShellProcessHelper$", "--"}, args...)
	if runtime.GOOS == "windows" {
		for i, arg := range argv {
			argv[i] = "'" + strings.ReplaceAll(arg, "'", "''") + "'"
		}
		return "& " + strings.Join(argv, " ") + "; exit $LASTEXITCODE"
	}
	for i, arg := range argv {
		argv[i] = "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
	}
	return "exec " + strings.Join(argv, " ")
}

func shellSampleOutput(middle string) string {
	return strings.Repeat("a", 25000) + middle + strings.Repeat("z", 25000)
}

func TestShellProcessHelper(t *testing.T) {
	separator := slices.Index(os.Args, "--")
	if separator == -1 {
		return
	}
	args := os.Args[separator+1:]
	switch args[0] {
	case "output":
		fmt.Fprint(os.Stdout, shellSampleOutput(args[1]))
		os.Exit(0)
	case "escaped-output":
		fmt.Fprint(os.Stdout, strings.Repeat("<", 5999)+args[1]+strings.Repeat("<", 6000))
		if args[2] == "exit" {
			os.Exit(7)
		}
		if err := os.WriteFile(args[2], []byte("ready"), 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		os.Exit(0)
	case "partial-output":
		fmt.Fprint(os.Stdout, "partial")
		code, err := strconv.Atoi(args[1])
		if err != nil {
			t.Fatal(err)
		}
		os.Exit(code)
	case "progress-output":
		fmt.Fprint(os.Stdout, "first-")
		deadline := time.Now().Add(4 * time.Second)
		for {
			if _, err := os.Stat(args[1]); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("progress did not start")
			}
			time.Sleep(10 * time.Millisecond)
		}
		fmt.Fprint(os.Stdout, "last")
		os.Exit(0)
	case "exit-with-child", "wait-with-child":
		child := exec.Command(os.Args[0], "-test.run=^TestShellProcessHelper$", "--", "hold", args[1])
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		_ = child.Process.Release()
		deadline := time.Now().Add(4 * time.Second)
		for {
			ready, _ := os.ReadFile(args[1])
			if len(ready) > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("child did not start")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if args[0] == "wait-with-child" {
			fmt.Fprint(os.Stdout, "ready")
			time.Sleep(10 * time.Second)
			os.Exit(0)
		}
		fmt.Fprint(os.Stdout, shellSampleOutput("hidden"))
		code, err := strconv.Atoi(args[2])
		if err != nil {
			t.Fatal(err)
		}
		os.Exit(code)
	case "hold":
		holdShellPipe(t, args[1])
		os.Exit(0)
	default:
		t.Fatalf("unexpected helper mode %s", args[0])
	}
}

func holdShellPipe(t *testing.T, ready string) {
	if runtime.GOOS != "windows" {
		signal.Ignore(syscall.SIGTERM)
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.WriteFile(ready, []byte(listener.Addr().String()), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = listener.SetDeadline(time.Now().Add(10 * time.Second))
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		var command [1]byte
		_, _ = conn.Read(command[:])
		_ = conn.Close()
		if command[0] == 'q' {
			return
		}
	}
}

func shellChildAddress(t *testing.T, ready string) string {
	t.Helper()
	raw, err := os.ReadFile(ready)
	if err != nil {
		t.Fatal(err)
	}
	addr := string(raw)
	t.Cleanup(func() {
		if conn, err := net.DialTimeout("tcp4", addr, 100*time.Millisecond); err == nil {
			_, _ = conn.Write([]byte("q"))
			_ = conn.Close()
		}
	})
	return addr
}

func assertShellChildStopped(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		conn, err := net.DialTimeout("tcp4", addr, 100*time.Millisecond)
		if err != nil {
			return
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("descendant still holds its listener")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
