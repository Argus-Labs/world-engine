// Command world is the Slim v4 CLI for World Engine: code generation, local dev loop, and
// HTTP/JSON shard debugging.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

const version = "v4-dev"

var errUsage = errors.New("usage error")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)

	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)

	stop()

	if err != nil {
		if !errors.Is(err, errUsage) {
			fmt.Fprintf(os.Stderr, "world: %v\n", err)
		}

		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return errUsage
	}

	switch args[0] {
	case "gen":
		return runGen(ctx, args[1:], stdout, stderr)
	case "dev":
		return runDev(ctx, args[1:], stdout, stderr)
	case "debug":
		return runDebug(ctx, args[1:], stdout, stderr)
	case "version", "-v", "--version":
		fmt.Fprintln(stdout, version)
		return nil
	case "help", "-h", "--help":
		printUsage(stdout)
		return nil
	default:
		fmt.Fprintf(stderr, "world: unknown command %q\n\n", args[0])
		printUsage(stderr)

		return errUsage
	}
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `world — World Engine Slim v4 CLI

Usage:
  world gen   [flags]   Sync schema.json and generate zero-dep TypeScript / C# bindings
  world dev   [flags]   Watch Go files, rebuild & run shard (--dev), auto-regen bindings
  world debug [flags]   Inspect a running shard over its admin HTTP/JSON API
  world version         Print CLI version

Run "world <command> -h" for command-specific flags.
`)
}
