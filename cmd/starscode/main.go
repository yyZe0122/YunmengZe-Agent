package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/mattn/go-isatty"
	"github.com/yyZe0122/starscode/v2/internal/agent"
	"github.com/yyZe0122/starscode/v2/internal/driver"
	"github.com/yyZe0122/starscode/v2/internal/driver/native"
	"github.com/yyZe0122/starscode/v2/internal/modelcatalog"
	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
	"github.com/yyZe0122/starscode/v2/internal/session"
	"github.com/yyZe0122/starscode/v2/internal/tui"
	"github.com/yyZe0122/starscode/v2/internal/version"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "starscode:", err)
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
  starscode run [same flags] [--json] "objective"
  starscode sessions
  starscode sessions check
  starscode models [refresh]
  starscode config validate
  starscode paths
  starscode version

Configuration: $STARSCODE_HOME or ~/.starscode. No daemon is required.
agent executes tools directly; plan is read-only. /help lists TUI commands.
`

func run(ctx context.Context, args []string, out, errOut io.Writer) error {
	command := "tui"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command = args[0]
		args = args[1:]
	}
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
	if command == "tui" || command == "run" {
		return runAgent(ctx, command, args, out, errOut, isTerminal)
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
	var valueErr error
	rejectValue := func(err error) error {
		// Keep the validation error verbatim and let the caller report it.
		valueErr = err
		flags.SetOutput(io.Discard)
		return err
	}
	flags.Func("mode", "agent or plan", func(value string) error {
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
		value = strings.TrimSpace(value)
		if value != "" && (strings.HasPrefix(value, "-") || !providerconfig.ValidModelRef(value)) {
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
		return agentRunOptions{}, errors.New("use starscode run for a command-line objective")
	}
	return options, nil
}

func runAgent(ctx context.Context, command string, args []string, out, errOut io.Writer, isTerminal func(*os.File) bool) error {
	options, err := parseAgentOptions(command, args, errOut)
	if err != nil {
		return err
	}
	if command == "tui" {
		output, ok := out.(*os.File)
		if !ok || !isTerminal(os.Stdin) || !isTerminal(output) {
			return errors.New("TUI requires an interactive terminal; use starscode run for scripts")
		}
	}
	dir, err := homeDir()
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	engine, err := agent.Open(ctx, dir, cwd, agent.OpenOptions{Ephemeral: options.ephemeral})
	if err != nil {
		return err
	}
	defer engine.Close()
	var s session.Session
	mode, sessionID := options.mode, options.sessionID
	if options.resume {
		items, err := engine.ListSessions(ctx, cwd)
		if err != nil {
			return err
		}
		if len(items) > 0 {
			sessionID = items[0].ID
		}
	}
	if sessionID != "" {
		s, err = engine.GetSession(ctx, sessionID)
		if err != nil {
			return err
		}
		if s.ParentID != "" {
			return errors.New("child session must be resumed through task")
		}
		if !options.explicitMode {
			mode = s.Mode
		}
		model := s.Model
		if options.modelRef != "" {
			model = options.modelRef
		}
		s.Mode = mode
		if err = engine.SetModel(ctx, s, model); err != nil {
			return err
		}
		s.Model = model
	}
	ref := options.modelRef
	if ref == "" {
		ref = engine.Main
	}
	if s.ID != "" {
		ref = s.Model
	}
	if command == "tui" {
		return withTUILogging(dir, options.ephemeral, func() error {
			return tui.Run(ctx, engine, s, mode, ref)
		})
	}
	if s.ID == "" {
		s, err = engine.NewSession(ctx, mode, ref)
		if err != nil {
			return err
		}
	}

	runner, err := native.NewTurnRunner(engine)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	if options.jsonMode {
		if err = encoder.Encode(map[string]string{"type": "session", "id": s.ID}); err != nil {
			return err
		}
	}
	var writeErr error
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	request := driver.TurnRequest{SessionID: s.ID, Input: options.objective}
	_, err = runner.RunTurn(runCtx, request, driver.TurnOptions{Emit: func(event driver.Event) {
		if writeErr != nil {
			return
		}
		if options.jsonMode {
			writeErr = encoder.Encode(event)
		} else if event.Type == "delta" && event.TaskID == "" {
			_, writeErr = fmt.Fprint(out, event.Text)
		} else if event.Type == "tool_start" {
			_, writeErr = fmt.Fprintf(errOut, "[%s]\n", event.Tool)
		} else if event.Type == "info" {
			_, writeErr = fmt.Fprintln(errOut, event.Text)
		}
		if writeErr != nil {
			cancelRun()
		}
	}})
	if writeErr != nil {
		return writeErr
	}
	if !options.jsonMode {
		_, writeErr = fmt.Fprintln(out)
	} else {
		final := map[string]string{"type": "done", "session_id": s.ID}
		if err != nil {
			final["error"] = err.Error()
		}
		writeErr = encoder.Encode(final)
	}
	if writeErr != nil {
		return writeErr
	}
	return err
}

func withTUILogging(dir string, ephemeral bool, run func() error) error {
	handler := slog.DiscardHandler
	if ephemeral {
		// Bubble Tea opens trace and panic logs independently of the Go loggers.
		// Its command goroutines can outlive Run.
		for _, key := range []string{"TEA_TRACE", "TEA_DEBUG"} {
			if err := os.Unsetenv(key); err != nil {
				return err
			}
		}
	} else {
		logFile, err := os.OpenFile(filepath.Join(dir, "starscode.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer logFile.Close()
		handler = slog.NewJSONHandler(logFile, nil)
	}
	previous := slog.Default()
	prevLogOut, prevLogFlags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(handler))
	defer func() {
		slog.SetDefault(previous)
		log.SetOutput(prevLogOut)
		log.SetFlags(prevLogFlags)
	}()
	return run()
}
