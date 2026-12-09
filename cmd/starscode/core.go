package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/yyZe0122/starscode/v2/internal/core"
	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

const coreServeUsage = "usage: starscode core serve --config-dir <absolute directory>"
const coreConfigHint = "Run starscode config validate with STARSCODE_HOME set to the configuration directory"

func runCore(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "serve" {
		return errors.New(coreServeUsage)
	}
	flags := flag.NewFlagSet("core serve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var configDir string
	flags.Func("config-dir", "absolute configuration directory", func(value string) error {
		if configDir != "" {
			return errors.New("--config-dir may only be specified once")
		}
		if !filepath.IsAbs(value) {
			return errors.New("--config-dir requires an absolute directory")
		}
		configDir = value
		return nil
	})
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if configDir == "" || flags.NArg() != 0 {
		return errors.New(coreServeUsage)
	}
	ep, err := resolveCoreEndpoint(configDir)
	if err != nil {
		return err
	}
	if err := requireCoreConfig(ep.ConfigDir()); err != nil {
		return err
	}
	c, err := core.Start(ctx, ep.ConfigDir())
	if errors.Is(err, endpoint.ErrAlreadyRunning) {
		return nil
	}
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	return c.Wait()
}

func dialCore(ctx context.Context, configDir string) (net.Conn, error) {
	return dialCoreWithLauncher(ctx, configDir, func(ctx context.Context, canonicalDir string) error {
		_, err := launchCore(ctx, canonicalDir, os.Executable)
		return err
	})
}

func dialCoreWithLauncher(ctx context.Context, configDir string, launch func(context.Context, string) error) (net.Conn, error) {
	ep, err := resolveCoreEndpoint(configDir)
	if err != nil {
		return nil, err
	}
	return endpoint.DialOrLaunch(ctx, ep, func(ctx context.Context) error {
		return launch(ctx, ep.ConfigDir())
	})
}

func launchCore(ctx context.Context, configDir string, executable func() (string, error)) (*os.Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := requireCoreConfig(configDir); err != nil {
		return nil, err
	}
	path, err := executable()
	if err != nil {
		return nil, err
	}
	// The shared dial context ends once Core is reachable. The child owns its
	// lifetime and all three standard streams use the null device.
	cmd := exec.Command(path, "core", "serve", "--config-dir", configDir)
	cmd.SysProcAttr = detachedCoreProcess()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() { _ = cmd.Wait() }()
	return cmd.Process, nil
}

func resolveCoreEndpoint(configDir string) (endpoint.Endpoint, error) {
	ep, err := endpoint.Resolve(configDir)
	if errors.Is(err, os.ErrNotExist) {
		return endpoint.Endpoint{}, fmt.Errorf("%w. %s", err, coreConfigHint)
	}
	return ep, err
}

// The Core loads provider settings lazily. Verify that the selected config
// file exists, is a regular file, and is readable before publishing an
// endpoint or spawning a detached process whose output is discarded.
func requireCoreConfig(configDir string) error {
	for _, name := range []string{providerconfig.LocalFilename, providerconfig.Filename} {
		path := filepath.Join(configDir, name)
		file, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		info, statErr := file.Stat()
		closeErr := file.Close()
		if statErr != nil {
			return statErr
		}
		if closeErr != nil {
			return closeErr
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("provider config is not a regular file: %s", path)
		}
		return nil
	}
	return fmt.Errorf("provider config not found in %q. %s", configDir, coreConfigHint)
}
