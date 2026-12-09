package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"

	"github.com/yyZe0122/starscode/v2/internal/coreclient"
	"github.com/yyZe0122/starscode/v2/internal/localipc"
)

var turnIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func validTurnID(id string) bool { return turnIDPattern.MatchString(id) }

func runTurnCommand(ctx context.Context, command string, args []string, out, errOut io.Writer, open coreOpen) (resultErr error) {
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
	connection, err := open(ctx, configDir, options.ephemeral)
	if err != nil {
		return err
	}
	defer connection.close(&resultErr)
	client, err := openTurnIPC(ctx, connection)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	if command == "cancel" {
		next, err := client.CancelRun(ctx, target)
		if err != nil {
			return err
		}
		client = next
		_, err = fmt.Fprintf(out, "cancel request accepted for tree_id=%s run_id=%s\n", target.TreeID, target.RunID)
		return err
	}
	if command == "run" {
		target, client, err = startTurn(ctx, client, workspace, options, diagnostics)
		if err != nil {
			return err
		}
	}
	stream := turnStream{target: target, out: out, diagnostics: diagnostics}
	if options.jsonMode {
		stream.json = json.NewEncoder(out)
	}
	return stream.follow(ctx, client, command == "attach", options.ephemeral, turnStatusInterval)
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

func startTurn(ctx context.Context, client *coreclient.Client, workspace string, options agentRunOptions, diagnostics io.Writer) (localipc.RunParams, *coreclient.Client, error) {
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
		latest, err := client.LatestRoot(ctx, localipc.LatestRootParams{Workspace: workspace})
		if err != nil {
			return target, client, err
		}
		if latest.Partial {
			if _, err := fmt.Fprintln(diagnostics, "warning: damaged trees could not be ruled out; continuing healthy tree", latest.RootID); err != nil {
				return target, client, err
			}
		}
		options.sessionID = latest.RootID
	}
	if options.sessionID != "" {
		params.SessionID = &options.sessionID
	}
	started, next, err := client.StartTurn(ctx, params)
	if err != nil {
		return target, client, err
	}
	if !validTurnID(started.RunID) || params.SessionID != nil && started.TreeID != *params.SessionID {
		return target, next, fmt.Errorf("start_turn receipt: %w", localipc.Error{Code: "protocol_error"})
	}
	return localipc.RunParams{TreeID: started.TreeID, RunID: started.RunID}, next, nil
}
