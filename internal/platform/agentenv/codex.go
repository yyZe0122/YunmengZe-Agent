package agentenv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/yyZe0122/starscode/v2/internal/platform/proctree"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

const CodexVersion = "0.171.0"

// ProbeCodex runs the already validated installation with its isolated environment.
func ProbeCodex(ctx context.Context, launch Launch) error {
	cmd := exec.Command(launch.Path, "--version")
	cmd.Dir, cmd.Env = launch.Dir, launch.Env
	output, err := runLocalProbe(ctx, cmd, "Codex version probe", 512)
	if err != nil {
		return fmt.Errorf("%w: Codex version probe: %w", providerconfig.ConfigError, err)
	}
	actual := strings.TrimSuffix(strings.TrimSuffix(string(output), "\n"), "\r")
	if actual != "codex-cli "+CodexVersion {
		return fmt.Errorf("%w: expected codex-cli %s", providerconfig.ConfigError, CodexVersion)
	}
	return nil
}

func runLocalProbe(ctx context.Context, cmd *exec.Cmd, name string, limit int64) (output []byte, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := proctree.StartInteractive(cmd)
	if err != nil {
		return nil, errors.New("unable to start the managed probe")
	}
	stderr := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, p.Stderr)
		stderr <- err
	}()
	defer func() {
		cleanup, cancel := proctree.TeardownContext(ctx, proctree.TeardownDeadline(ctx))
		defer cancel()
		result := p.ShutdownContext(cleanup)
		if drainErr := probeDrainError(cleanup, stderr); drainErr != nil {
			result.Err = errors.Join(result.Err, fmt.Errorf("drain probe stderr: %w", drainErr))
		}
		if result.Err != nil {
			err = errors.Join(err, &proctree.CleanupError{Process: name, Result: result})
		}
	}()
	type stdout struct {
		data []byte
		err  error
	}
	out := make(chan stdout, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(p.Stdout, limit+1))
		out <- stdout{data, err}
		if int64(len(data)) > limit {
			_, _ = io.Copy(io.Discard, p.Stdout)
		}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case read := <-out:
		if read.err != nil || int64(len(read.data)) > limit {
			return nil, errors.New("invalid or oversized probe output")
		}
		if _, err := p.WaitContext(ctx); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("probe exited unsuccessfully")
		}
		return read.data, nil
	}
}

func probeDrainError(ctx context.Context, stderr <-chan error) error {
	select {
	case err := <-stderr:
		return err
	case <-ctx.Done():
		select {
		case err := <-stderr:
			return err
		default:
			return context.Cause(ctx)
		}
	}
}

const maxPolicyBytes = 1 << 20

type policyFile struct {
	name     string
	path     string
	required bool
}

// CheckCodexCredentialPolicy checks sources that can impose managed credentials
// settings before app-server creates its auth managers.
func CheckCodexCredentialPolicy(ctx context.Context) error {
	if err := checkCodexPolicyFiles(ctx, codexPolicyFiles); err != nil {
		return err
	}
	if err := checkCodexManagedPreferences(ctx); err != nil {
		return fmt.Errorf("%w: Codex managed preferences: %w", providerconfig.ConfigError, err)
	}
	return ctx.Err()
}

// CheckCodexPolicyFile checks a required managed policy from an explicit source.
func CheckCodexPolicyFile(ctx context.Context, resolve func() (string, error)) error {
	return checkCodexPolicyFiles(ctx, func() ([]policyFile, error) {
		path, err := resolve()
		return []policyFile{{name: "managed policy", path: path, required: true}}, err
	})
}

func checkCodexPolicyFiles(ctx context.Context, resolve func() ([]policyFile, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Filesystem probes can block inside the OS. Only this worker waits for
	// them, and the buffered result allows it to finish after cancellation.
	done := make(chan error, 1)
	go func() { done <- inspectCodexPolicyFiles(ctx, resolve) }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		if cancelled := ctx.Err(); cancelled != nil {
			return cancelled
		}
		return err
	}
}

func inspectCodexPolicyFiles(ctx context.Context, resolve func() ([]policyFile, error)) error {
	files, err := resolve()
	if err != nil {
		return fmt.Errorf("%w: cannot determine the Codex system policy: %w", providerconfig.ConfigError, err)
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := readPolicyFile(file)
		if err == nil {
			err = verifyPolicy(data)
		}
		if err != nil {
			return fmt.Errorf("%w: Codex %s: %w", providerconfig.ConfigError, file.name, err)
		}
	}
	return ctx.Err()
}

func readPolicyFile(file policyFile) ([]byte, error) {
	info, err := os.Stat(file.path)
	if errors.Is(err, os.ErrNotExist) && !file.required {
		// A missing optional file is normal. A link with a missing target is
		// an existing entry whose policy could not be inspected.
		if _, err := os.Lstat(file.path); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxPolicyBytes {
		return nil, errors.New("cannot read a regular policy file of at most 1 MiB")
	}
	input, err := os.Open(file.path)
	if err != nil {
		return nil, errors.New("cannot open policy file")
	}
	defer input.Close()
	data, err := io.ReadAll(io.LimitReader(input, maxPolicyBytes+1))
	if err != nil || len(data) > maxPolicyBytes {
		return nil, errors.New("cannot read policy file")
	}
	return data, nil
}
