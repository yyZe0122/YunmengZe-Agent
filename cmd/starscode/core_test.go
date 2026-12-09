//go:build windows || darwin || linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

func TestCoreServeSubprocess(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "starscode")
	if runtime.GOOS == "windows" {
		executable += ".exe"
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-mod=readonly", "-o", executable, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build starscode: %v\n%s", err, output)
	}

	t.Run("ConcurrentLaunchSurvivesClientExit", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		dir := coreTestConfig(t)
		cwd := filepath.Dir(dir)
		alias := filepath.Base(dir) + string(filepath.Separator)
		ep, err := endpoint.Resolve(dir)
		coreTestCheck(t, err)
		t.Setenv("STARSCODE_HOME", filepath.Join(cwd, "unused home"))
		pidFiles := []string{filepath.Join(cwd, "first.pid"), filepath.Join(cwd, "second.pid")}
		t.Cleanup(func() {
			for _, path := range pidFiles {
				data, err := os.ReadFile(path)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					t.Error(err)
					continue
				}
				pid, err := strconv.Atoi(string(data))
				if err != nil || pid <= 0 {
					t.Errorf("invalid detached Core PID in %s: %q", path, data)
					continue
				}
				if err := stopCoreTestProcess(pid, executable); err != nil {
					t.Errorf("clean up detached Core %d: %v", pid, err)
				}
			}
			cleanCoreTestEndpoint(t, ep)
		})

		first := startCoreTestClient(t, ctx, cwd, executable, dir, "launch", pidFiles[0])
		second := startCoreTestClient(t, ctx, cwd, executable, alias, "hold", pidFiles[1])
		// Both clients reached the launch callback while the endpoint was absent.
		first.expect(t, ctx, "launch")
		second.expect(t, ctx, "launch")
		first.send(t, "start")
		second.send(t, "start")
		instance := first.line(t, ctx)
		second.expect(t, ctx, instance)
		first.wait(t, ctx)
		if _, err := io.WriteString(first.input, "after exit\n"); err == nil {
			t.Fatal("detached Core kept the first client's stdin pipe open")
		}
		second.send(t, "check")
		second.expect(t, ctx, "connected")
		second.wait(t, ctx)
		if _, err := io.WriteString(second.input, "after exit\n"); err == nil {
			t.Fatal("detached Core kept the second client's stdin pipe open")
		}

		// Neither launcher's process remains. This client may only dial.
		third := startCoreTestClient(t, ctx, cwd, executable, alias, "dial", "")
		third.expect(t, ctx, instance)
		third.wait(t, ctx)

		duplicate := exec.CommandContext(ctx, executable, "core", "serve", "--config-dir", dir)
		if output, err := duplicate.CombinedOutput(); err != nil || len(output) != 0 {
			t.Fatalf("duplicate core serve = %v, output %q", err, output)
		}
		conn, err := endpoint.Dial(ctx, ep)
		coreTestCheck(t, err)
		client := coreTestHandshake(t, conn)
		if actual := client.Negotiated().InstanceID; actual != instance {
			t.Fatalf("duplicate core serve changed instance ID: got %q, want %q", actual, instance)
		}
		coreTestCheck(t, client.Close())

		entries, err := os.ReadDir(dir)
		coreTestCheck(t, err)
		if len(entries) != 1 || entries[0].Name() != providerconfig.Filename {
			t.Fatalf("core serve wrote configuration or workspace state: %v", entries)
		}
	})

	t.Run("RejectsInvalidArguments", func(t *testing.T) {
		dir := coreTestConfig(t)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		t.Setenv("STARSCODE_HOME", dir)
		serve := []string{"core", "serve"}
		for _, test := range []struct {
			name string
			args []string
			want string
		}{
			{"missing subcommand", []string{"core"}, coreServeUsage},
			{"unknown subcommand", []string{"core", "start"}, coreServeUsage},
			{"help as subcommand", []string{"core", "--help"}, coreServeUsage},
			{"missing flag", serve, coreServeUsage},
			{"missing value", append(serve, "--config-dir"), "needs an argument"},
			{"empty", append(serve, "--config-dir="), "absolute directory"},
			{"relative existing directory", append(serve, "--config-dir", filepath.Base(dir)), "absolute directory"},
			{"nonexistent directory", append(serve, "--config-dir", filepath.Join(dir, "missing")), "starscode config validate"},
			{"uninitialized directory", append(serve, "--config-dir", filepath.Dir(dir)), "starscode config validate"},
			{"ordinary file", append(serve, "--config-dir", filepath.Join(dir, providerconfig.Filename)), "agent.json"},
			{"extra position", append(serve, "--config-dir", dir, "extra"), coreServeUsage},
			{"unknown flag", append(serve, "--other", "--config-dir", dir), "flag provided but not defined"},
			{"flag as value", append(serve, "--config-dir", "--other", "--config-dir", dir), "absolute directory"},
			{"duplicate flag", append(serve, "--config-dir", dir, "--config-dir", dir), "may only be specified once"},
		} {
			t.Run(test.name, func(t *testing.T) {
				cmd := exec.CommandContext(ctx, executable, test.args...)
				cmd.Dir = filepath.Dir(dir)
				output, err := cmd.CombinedOutput()
				var exitErr *exec.ExitError
				if ctx.Err() != nil || !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !strings.Contains(string(output), test.want) {
					t.Fatalf("starscode %q = %v, output %q, want exit 1 with %q", test.args, err, output, test.want)
				}
			})
		}
		ep, err := endpoint.Resolve(dir)
		coreTestCheck(t, err)
		conn, err := endpoint.Dial(ctx, ep)
		if conn != nil {
			_ = conn.Close()
		}
		if !errors.Is(err, endpoint.ErrNotRunning) {
			t.Fatalf("invalid arguments opened an endpoint at STARSCODE_HOME: %v", err)
		}
	})
}

func TestCoreConnectionDoesNotLaunchOnEndpointRejection(t *testing.T) {
	dir := coreTestConfig(t)
	ep, err := endpoint.Resolve(dir)
	coreTestCheck(t, err)
	want := rejectCoreTestEndpoint(t, ep)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var launches atomic.Int32
	connector := defaultCoreConnector()
	connector.launch = func(context.Context, string) error {
		launches.Add(1)
		return errors.New("unexpected launch on rejected endpoint")
	}
	connection, err := connector.open(ctx, dir, false)
	if connection != nil {
		connection.close(&err)
	}
	if connection != nil || !errors.Is(err, want) || launches.Load() != 0 {
		t.Fatalf("open Core = %v, %v, launches %d, want %v and no launch", connection, err, launches.Load(), want)
	}
	if runtime.GOOS == "windows" && !errors.Is(err, os.ErrPermission) {
		t.Fatalf("named pipe rejection lost permission error: %v", err)
	}
	if err := runCore(ctx, []string{"serve", "--config-dir", dir}); !errors.Is(err, want) {
		t.Fatalf("serve rejected endpoint = %v, want %v", err, want)
	}
}

func TestLaunchCoreChecksSharedCancellation(t *testing.T) {
	dir := coreTestConfig(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	process, err := launchCore(ctx, dir, func() (string, error) {
		t.Fatal("canceled launch looked up an executable")
		return "", nil
	})
	if process != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled launch = %v, %v", process, err)
	}

	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	process, err = launchCore(ctx, dir, func() (string, error) {
		cancel()
		return "missing-executable", nil
	})
	if process != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("launch canceled during executable lookup = %v, %v", process, err)
	}
}

func TestLaunchCoreRejectsUnreadableConfig(t *testing.T) {
	dir := coreTestConfig(t)
	denyReadCoreConfig(t, filepath.Join(dir, providerconfig.Filename))
	var lookups atomic.Int32
	process, err := launchCore(t.Context(), dir, func() (string, error) {
		lookups.Add(1)
		return "unexpected-executable", nil
	})
	if process != nil || !errors.Is(err, os.ErrPermission) || lookups.Load() != 0 {
		t.Fatalf("unreadable config launch = %v, %v, lookups %d, want permission error and zero lookups", process, err, lookups.Load())
	}
	if err := runCore(t.Context(), []string{"serve", "--config-dir", dir}); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("serve unreadable config = %v, want permission error", err)
	}
}

func TestCoreDialClientProcess(t *testing.T) {
	if len(os.Args) != 7 || os.Args[2] != "--" {
		return
	}
	executable, dir, mode, pidFile := os.Args[3], os.Args[4], os.Args[5], os.Args[6]
	input := bufio.NewScanner(os.Stdin)
	connector := defaultCoreConnector()
	connector.launch = func(ctx context.Context, canonicalDir string) error {
		if mode == "dial" {
			return errors.New("existing Core required for reconnect")
		}
		process, err := launchCore(ctx, canonicalDir, func() (string, error) {
			fmt.Println("launch")
			if !input.Scan() || input.Text() != "start" {
				return "", errors.New("missing launch signal")
			}
			return executable, nil
		})
		if err != nil {
			return err
		}
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(process.Pid)), 0o600); err != nil {
			_ = process.Kill()
			return err
		}
		return nil
	}
	connection, err := connector.open(t.Context(), dir, false)
	coreTestCheck(t, err)
	defer closeTestCoreConnection(t, connection)
	client := coreTestHandshake(t, connection.conn)
	fmt.Println(client.Negotiated().InstanceID)
	if mode == "hold" {
		if !input.Scan() || input.Text() != "check" {
			t.Fatal("missing connection check signal")
		}
		cwd, err := os.Getwd()
		coreTestCheck(t, err)
		coreTestCheck(t, client.Send("check", localipc.LatestRoot, localipc.LatestRootParams{Workspace: cwd}))
		frame, err := client.Read()
		result, ok := frame.(localipc.Result)
		if err != nil || !ok || result.RequestID != "check" {
			t.Fatalf("surviving client's IPC reply = %+v, %v", frame, err)
		}
		fmt.Println("connected")
	}
}

func coreTestHandshake(t *testing.T, conn net.Conn) *localipc.Client {
	t.Helper()
	client, err := localipc.NewClient(conn, localipc.Hello{Major: 1, Minor: 6, Capabilities: []string{localipc.LatestRoot}})
	coreTestCheck(t, err)
	if ack := client.Negotiated(); ack.Major != 1 || ack.Minor != 6 || ack.InstanceID == "" {
		_ = client.Close()
		t.Fatalf("IPC 1.6 handshake = %+v", ack)
	}
	return client
}

func coreTestConfig(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "core config")
	coreTestCheck(t, os.Mkdir(dir, 0o700))
	const config = `{"model":"offline/fixture","provider":{"offline":{"type":"openai-compatible","options":{"baseURL":"http://127.0.0.1:1/v1","apiKey":"fixture"},"models":{"fixture":{"name":"Fixture"}}}}}`
	coreTestCheck(t, os.WriteFile(filepath.Join(dir, providerconfig.Filename), []byte(config), 0o600))
	return dir
}

func coreTestCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type coreTestClient struct {
	input   *os.File
	lines   chan string
	done    chan struct{}
	stderr  bytes.Buffer
	waitErr error
}

func startCoreTestClient(t *testing.T, ctx context.Context, cwd, executable, dir, mode, pidFile string) *coreTestClient {
	t.Helper()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCoreDialClientProcess$", "--", executable, dir, mode, pidFile)
	cmd.Dir = cwd
	stdin, input, err := os.Pipe()
	coreTestCheck(t, err)
	defer stdin.Close()
	stdout, output := io.Pipe()
	client := &coreTestClient{input: input, lines: make(chan string, 16), done: make(chan struct{})}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, output, &client.stderr
	// With separate stdout and stderr pipes, Wait fails if either one lacks EOF.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		_ = input.Close()
		_ = stdout.Close()
		_ = output.Close()
		t.Fatal(err)
	}
	go func() {
		defer close(client.lines)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			select {
			case client.lines <- scanner.Text():
			case <-ctx.Done():
				_ = stdout.Close()
				return
			}
		}
	}()
	go func() {
		client.waitErr = cmd.Wait()
		_ = output.Close()
		close(client.done)
	}()
	t.Cleanup(func() {
		_ = input.Close()
		_ = cmd.Process.Kill()
		<-client.done
		_ = stdout.Close()
	})
	return client
}

func (c *coreTestClient) send(t *testing.T, line string) {
	t.Helper()
	_, err := fmt.Fprintln(c.input, line)
	coreTestCheck(t, err)
}

func (c *coreTestClient) expect(t *testing.T, ctx context.Context, want string) {
	t.Helper()
	if line := c.line(t, ctx); line != want {
		t.Fatalf("client reported %q, want %q", line, want)
	}
}

func (c *coreTestClient) line(t *testing.T, ctx context.Context) string {
	t.Helper()
	select {
	case line, ok := <-c.lines:
		if !ok {
			c.wait(t, ctx)
			t.Fatal("client closed stdout before reporting the expected line")
		}
		return line
	case <-ctx.Done():
		t.Fatalf("waiting for client stdout: %v", ctx.Err())
		return ""
	}
}

func (c *coreTestClient) wait(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-c.done:
		if c.waitErr != nil {
			t.Fatalf("client exit and pipe EOF: %v, stderr %q", c.waitErr, c.stderr.String())
		}
	case <-ctx.Done():
		t.Fatalf("waiting for client exit and pipe EOF: %v", ctx.Err())
	}
}
