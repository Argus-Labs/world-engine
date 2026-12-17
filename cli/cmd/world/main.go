package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/alecthomas/kong"
	"github.com/getsentry/sentry-go"

	"github.com/argus-labs/world-engine/cli/commands/root"
	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/logger"
	"github.com/argus-labs/world-engine/cli/internal/telemetry"
)

const versionKey = "version"

func main() {
	args := os.Args[1:]
	delegateToProjectTool(args)
	os.Exit(run(args))
}

func run(args []string) int {
	var cli root.Cmd

	version := cli.GetVersion()

	if len(args) == 0 {
		args = []string{"--help"}
	}

	parser, err := kong.New(
		&cli,
		kong.Name("world"),
		kong.Description(
			"Build and run World Engine games.\n\n  world setup my-game && cd my-game\n  world dev --watch",
		),
		kong.ConfigureHelp(kong.HelpOptions{Compact: true, Summary: true, NoExpandSubcommands: true, FlagsLast: true}),
		kong.Vars{versionKey: version},
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return clierr.ExitFailed
	}

	if args[0] == "post-installation" {
		telemetry.PosthogInit(root.PosthogAPIKey)
		telemetry.PosthogCaptureEvent(telemetry.PostInstallationEvent, map[string]any{versionKey: version})
		telemetry.PosthogClose()

		return 0
	}

	command, err := parser.Parse(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "world: %v\nRun 'world --help' for usage.\n", err)
		return clierr.ExitUsage
	}

	logger.SetVerboseMode(cli.Verbose)

	defer logger.PrintLogs()

	telemetry.SentryInit(root.SentryDsn, cli.GetEnv(), version)

	defer telemetry.SentryFlush()

	telemetry.PosthogInit(root.PosthogAPIKey)

	defer telemetry.PosthogClose()

	telemetry.PosthogCaptureEvent(telemetry.RunningEvent, map[string]any{versionKey: version})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	command.BindTo(ctx, (*context.Context)(nil))

	err = command.Run()
	if err != nil && clierr.ShouldPrint(err) {
		sentry.CaptureException(err)
		fmt.Fprintln(os.Stderr, "world:", err)
	}

	return clierr.ExitCode(err)
}
