package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"

	"github.com/yyZe0122/starscode/v2/internal/core"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
	"github.com/yyZe0122/starscode/v2/internal/localipc/endpoint"
)

var turnIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func validTurnID(id string) bool { return turnIDPattern.MatchString(id) }

type turnDial func(ctx context.Context, configDir string, launch bool) (net.Conn, error)

func dialTurnCore(ctx context.Context, configDir string, launch bool) (net.Conn, error) {
	if launch {
		return dialCore(ctx, configDir)
	}
	ep, err := resolveCoreEndpoint(configDir)
	if err != nil {
		return nil, err
	}
	return endpoint.Dial(ctx, ep)
}

func runTurnCommand(ctx context.Context, command string, args []string, out, errOut io.Writer, dial turnDial) (resultErr error) {
	out = newTurnOutput(ctx, out)
	diagnostics := newTurnOutput(ctx, errOut)
	var options agentRunOptions
	var target localipc.RunParams
	var workspace string
	var err error
	if command == "run" {
		options, err = parseAgentOptions(command, args, diagnostics)
		if err != nil {
			return err
		}
		workspace, err = os.Getwd()
	} else {
		target, options.jsonMode, err = parseTurnTarget(command, args, diagnostics)
	}
	if err != nil {
		return err
	}
	configDir, err := homeDir()
	if err != nil {
		return err
	}
	var conn net.Conn
	var reconnect func() (net.Conn, error)
	if options.ephemeral {
		if err := requireCoreConfig(configDir); err != nil {
			return err
		}
		memory, pipe, err := core.StartEphemeral(ctx, configDir)
		if err != nil {
			return err
		}
		conn = pipe
		defer func() {
			if err := memory.Close(); resultErr == nil {
				resultErr = err
			}
		}()
	} else {
		conn, err = dial(ctx, configDir, true)
		if err != nil {
			return err
		}
		reconnect = func() (net.Conn, error) { return dial(ctx, configDir, false) }
	}
	client, err := openTurnIPC(ctx, conn)
	if err != nil {
		return err
	}
	defer client.close()

	if command == "cancel" {
		if _, err := writeTurnIPC[localipc.Empty](client, reconnect, "cancel_run", target); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "cancel request accepted for tree_id=%s run_id=%s\n", target.TreeID, target.RunID)
		return err
	}
	if command == "run" {
		target, err = startTurn(client, reconnect, workspace, options, diagnostics)
		if err != nil {
			return err
		}
	}
	stream := turnStream{target: target, out: out, diagnostics: diagnostics}
	if options.jsonMode {
		stream.json = json.NewEncoder(out)
	}
	return stream.follow(client, command == "attach", options.ephemeral, turnStatusInterval)
}

func parseTurnTarget(command string, args []string, errOut io.Writer) (localipc.RunParams, bool, error) {
	flags := flag.NewFlagSet("starscode "+command, flag.ContinueOnError)
	flags.SetOutput(errOut)
	var jsonMode bool
	commandUsage := "usage: starscode " + command + " T R"
	if command == "attach" {
		flags.BoolVar(&jsonMode, "json", false, "emit JSON events")
		commandUsage = "usage: starscode attach [--json] T R"
	}
	if err := flags.Parse(args); err != nil {
		return localipc.RunParams{}, false, err
	}
	if flags.NArg() != 2 {
		return localipc.RunParams{}, false, errors.New(commandUsage)
	}
	if !validTurnID(flags.Arg(0)) || !validTurnID(flags.Arg(1)) {
		return localipc.RunParams{}, false, errors.New("T and R must each be 32 lowercase hexadecimal characters")
	}
	return localipc.RunParams{TreeID: flags.Arg(0), RunID: flags.Arg(1)}, jsonMode, nil
}

func startTurn(client *turnIPC, reconnect func() (net.Conn, error), workspace string, options agentRunOptions, diagnostics io.Writer) (localipc.RunParams, error) {
	var target localipc.RunParams
	params := localipc.StartTurnParams{Workspace: workspace, Input: options.objective}
	if options.driverID != "" {
		params.Driver = &options.driverID
	}
	if options.modelRef != "" {
		params.Model = &options.modelRef
	}
	if options.explicitMode {
		params.Mode = new(string(options.mode))
	}
	if options.resume {
		latest, err := queryTurnIPC[localipc.LatestRootResult](client, localipc.LatestRoot, localipc.LatestRootParams{Workspace: workspace})
		if err != nil {
			return target, err
		}
		if latest.Partial {
			if _, err := fmt.Fprintln(diagnostics, "warning: damaged trees could not be ruled out; continuing healthy tree", latest.RootID); err != nil {
				return target, err
			}
		}
		options.sessionID = latest.RootID
	}
	if options.sessionID != "" {
		params.SessionID = &options.sessionID
	}
	started, err := writeTurnIPC[localipc.StartTurnResult](client, reconnect, "start_turn", params)
	if err != nil {
		return target, err
	}
	if !validTurnID(started.RunID) || params.SessionID != nil && started.TreeID != *params.SessionID {
		return target, fmt.Errorf("start_turn receipt: %w", localipc.Error{Code: "protocol_error"})
	}
	return localipc.RunParams{TreeID: started.TreeID, RunID: started.RunID}, nil
}
