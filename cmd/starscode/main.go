package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/mattn/go-isatty"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/modelcatalog"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/tui"
	"github.com/yyZe0122/starscode/v2/internal/version"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var out, diagnostics io.Writer = os.Stdout, os.Stderr
	command, _ := splitCommand(os.Args[1:])
	switch command {
	case "tui", "run", "attach", "cancel":
		// Let writes to broken stdout/stderr pipes return errors on Unix.
		brokenPipe := make(chan os.Signal, 1)
		signal.Notify(brokenPipe, syscall.SIGPIPE)
		defer signal.Stop(brokenPipe)
	}
	switch command {
	case "run", "attach", "cancel":
		out = newTurnOutput(ctx, out)
		diagnostics = newTurnOutput(ctx, diagnostics)
	}
	if err := run(ctx, os.Args[1:], out, diagnostics); err != nil {
		if output, ok := diagnostics.(*turnOutput); ok {
			output.report(fmt.Sprintln("starscode:", err))
		} else {
			fmt.Fprintln(diagnostics, "starscode:", err)
		}
		os.Exit(1)
	}
}
func homeDir() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("STARSCODE_HOME")); dir != "" {
		return filepath.Abs(dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".starscode"), nil
}

const usage = `starscode — local coding agent

  starscode [tui] [--mode agent|plan] [--model provider/model] [--session ID|--continue|--ephemeral]
  starscode run [--driver native|codex|claude|acp] [--model provider/model] [--mode agent|plan] [--session T|--continue|--ephemeral] [--json] "objective"
  starscode attach [--json] T R
  starscode cancel T R
  starscode sessions
  starscode sessions check
  starscode models [refresh]
  starscode config validate
  starscode paths
  starscode version

Configuration: $STARSCODE_HOME or ~/.starscode. No daemon is required.
Agent mode executes tools directly. Plan mode is read-only. Type / in the TUI to browse commands.
`

func splitCommand(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "tui", args
}

func run(ctx context.Context, args []string, out, errOut io.Writer) error {
	command, args := splitCommand(args)
	if command == "core" {
		return runCore(ctx, args)
	}
	if command == "help" || len(args) > 0 && (args[0] == "--help" || args[0] == "-h") {
		_, err := fmt.Fprint(out, usage)
		return err
	}
	if command == "version" {
		_, err := fmt.Fprintf(out, "starscode %s (%s, %s)\n", version.Version, version.Commit, version.Date)
		return err
	}
	switch command {
	case "tui":
		return runTUI(ctx, args, out, errOut, isTerminal, defaultCoreConnector(), tui.RunCore)
	case "run", "attach", "cancel":
		return runTurnCommand(ctx, command, args, out, errOut, openCoreConnection)
	}
	dir, err := homeDir()
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	switch command {
	case "paths":
		return json.NewEncoder(out).Encode(map[string]string{"config": dir, "sessions": filepath.Join(dir, "sessions"), "workspace": cwd})
	case "config":
		if len(args) != 1 || args[0] != "validate" {
			return errors.New("usage: starscode config validate")
		}
		snapshot, err := providerconfig.PrepareSnapshot(dir)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "configuration valid for enabled features")
		for _, model := range snapshot.Models {
			if model.Unavailable != "" {
				fmt.Fprintf(errOut, "%s unavailable: %s\n", model.ID, model.Unavailable)
			}
		}
		return nil
	case "models":
		if len(args) > 1 || len(args) == 1 && args[0] != "refresh" {
			return errors.New("usage: starscode models [refresh]")
		}
		if len(args) == 1 {
			if err = modelcatalog.Refresh(ctx, dir); err != nil {
				return err
			}
		}
		_, items, err := providerconfig.ListModelRefs(dir)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(items)
	case "sessions", "db":
		if command == "db" {
			if len(args) != 1 || args[0] != "check" {
				return errors.New("usage: starscode db check")
			}
			fmt.Fprintln(errOut, `warning: "starscode db check" is deprecated; use "starscode sessions check"`)
		}
		if len(args) > 1 || len(args) == 1 && args[0] != "check" {
			return errors.New("usage: starscode sessions [check]")
		}
		store, err := session.Open(filepath.Join(dir, "sessions"))
		if err != nil {
			return err
		}
		defer store.Close()
		if len(args) == 1 {
			if err = store.Check(ctx); err != nil {
				return err
			}
			_, err := fmt.Fprintln(out, "sessions OK")
			return err
		}
		items, err := store.List(ctx, cwd)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(items)
	default:
		return fmt.Errorf("unknown command %q; use starscode help", command)
	}
}

func isTerminal(file *os.File) bool {
	fd := file.Fd()
	return isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd)
}

type agentRunOptions struct {
	driverID     string
	mode         session.Mode
	explicitMode bool
	modelRef     string
	sessionID    string
	resume       bool
	ephemeral    bool
	jsonMode     bool
	objective    string
}

func parseAgentOptions(command string, args []string, errOut io.Writer) (agentRunOptions, error) {
	options := agentRunOptions{mode: session.Agent}
	flags := flag.NewFlagSet("starscode "+command, flag.ContinueOnError)
	flags.SetOutput(errOut)
	if command == "tui" {
		flags.Usage = func() {} // runTUI writes help to stdout before the terminal check.
	}
	var valueErr error
	rejectValue := func(err error) error {
		// Keep the validation error verbatim and let the caller report it.
		valueErr = err
		flags.SetOutput(io.Discard)
		return err
	}
	if command == "run" {
		flags.Func("driver", "native, codex, claude or acp", func(value string) error {
			switch value {
			case driver.NativeID, "codex", "claude", "acp":
				options.driverID = value
				return nil
			default:
				return rejectValue(errors.New("driver must be native, codex, claude or acp"))
			}
		})
	}
	flags.Func("mode", "agent or plan", func(value string) error {
		if command == "tui" && !driver.Mode(value).Valid() {
			return rejectValue(errors.New("mode must be plan or agent"))
		}
		mode, err := session.ParseMode(value)
		if err != nil {
			return rejectValue(err)
		}
		if strings.TrimSpace(value) == "" {
			return rejectValue(errors.New("mode must be plan or agent"))
		}
		options.mode, options.explicitMode = mode, true
		return nil
	})
	flags.Func("model", "provider/model", func(value string) error {
		if command == "run" {
			value = strings.TrimSpace(value)
		}
		_, _, valid := driver.SplitModelRef(value)
		if (command == "run" || value != "") && (!valid || strings.HasPrefix(value, "-")) {
			return rejectValue(errors.New("model must use provider/model format"))
		}
		options.modelRef = value
		return nil
	})
	var explicitSession bool
	flags.Func("session", "saved session ID", func(value string) error {
		sessionID := strings.TrimSpace(value)
		if sessionID == "" {
			return rejectValue(errors.New("--session requires a non-empty session ID"))
		}
		if strings.HasPrefix(sessionID, "-") {
			return rejectValue(errors.New("--session requires a session ID, not a flag"))
		}
		if !validTurnID(value) {
			return rejectValue(errors.New("--session requires a v2 tree ID (32 lowercase hexadecimal characters)"))
		}
		options.sessionID, explicitSession = sessionID, true
		return nil
	})
	flags.BoolVar(&options.resume, "continue", false, "continue the latest session in this workspace")
	flags.BoolVar(&options.ephemeral, "ephemeral", false, "keep sessions in memory and skip configuration and log writes")
	flags.BoolVar(&options.jsonMode, "json", false, "emit JSON events")
	if err := flags.Parse(args); err != nil {
		if valueErr != nil {
			return agentRunOptions{}, valueErr
		}
		return agentRunOptions{}, err
	}
	if options.ephemeral && (explicitSession || options.resume) {
		return agentRunOptions{}, errors.New("--ephemeral cannot be used with --session or --continue")
	}
	if explicitSession && options.resume {
		return agentRunOptions{}, errors.New("use only one of --session and --continue")
	}
	options.objective = strings.TrimSpace(strings.Join(flags.Args(), " "))
	if command == "run" && options.objective == "" {
		return agentRunOptions{}, errors.New("usage: starscode run [flags] objective")
	}
	if command == "tui" && flags.NArg() != 0 {
		return agentRunOptions{}, errors.New("usage: starscode tui [flags]\nUse starscode run for a command-line objective")
	}
	return options, nil
}
