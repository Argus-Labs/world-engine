package server

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
)

// Main is the batteries-included entry point for a Slim v4 shard binary.
//
// It parses flags/environment variables, supports --dump-schema (printing canonical schema.json
// to stdout and exiting 0 without starting listeners), boots [Server], and handles SIGINT/SIGTERM
// gracefully. Mid-tick panics exit non-zero for supervisor/pod restart.
func Main[G world.Game](factory func(reg *world.Registry) G, opts ...Option) {
	if err := RunArgs(world.MakeFactory(factory), os.Args[1:], opts...); err != nil {
		fmt.Fprintf(os.Stderr, "world: %v\n", err)
		os.Exit(1)
	}
}

// RunArgs runs a shard with explicit CLI arguments (testable entry point behind [Main]).
func RunArgs(factory world.Factory, args []string, opts ...Option) error {
	var cfg cliFlags

	fs := flag.NewFlagSet("world", flag.ContinueOnError)
	cfg.bind(fs)

	if err := fs.Parse(args); err != nil {
		return err
	}

	if cfg.dumpSchema {
		return DumpSchema(factory, os.Stdout)
	}

	log := zerolog.New(os.Stderr).With().Timestamp().Logger()

	merged, err := cfg.toOptions(opts, log)
	if err != nil {
		return err
	}

	srv, err := New(factory, merged...)
	if err != nil {
		return err
	}

	log.Info().
		Str("addr", srv.Addr()).
		Str("admin_addr", srv.AdminAddr()).
		Str("schema_hash", srv.SchemaHash()).
		Msg("shard serving")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return srv.Serve(ctx)
}

type cliFlags struct {
	dumpSchema   bool
	addr         string
	adminAddr    string
	devMode      bool
	authURL      string
	gameID       string
	snapDir      string
	snapInterval time.Duration
	tickRate     int
	buildStamp   string
	schemaFile   string
}

func (f *cliFlags) bind(fs *flag.FlagSet) {
	fs.BoolVar(&f.dumpSchema, "dump-schema", false, "print canonical schema.json to stdout and exit")
	fs.StringVar(&f.addr, "addr", os.Getenv("WORLD_ADDR"), "public listener (/ws, /livez, /readyz)")
	fs.StringVar(&f.adminAddr, "admin-addr", os.Getenv("WORLD_ADMIN_ADDR"), "admin listener (/debug/*, /schema)")
	fs.BoolVar(&f.devMode, "dev", os.Getenv("WORLD_AUTH_MODE") == "DEV", "dev mode (DevAuthenticator, localhost admin)")
	fs.StringVar(&f.authURL, "auth-url", os.Getenv("WORLD_ARGUS_AUTH_URL"), "Argus Auth base URL")
	fs.StringVar(&f.gameID, "game-id", os.Getenv("WORLD_GAME_ID"), "Argus Auth game ID (<owner>/<name>)")
	fs.StringVar(&f.snapDir, "snapshots", os.Getenv("WORLD_SNAPSHOT_DIR"), "snapshot directory (opt-in)")
	fs.DurationVar(&f.snapInterval, "snapshot-interval", 0, "snapshot interval")
	fs.IntVar(&f.tickRate, "tick-rate", envInt("WORLD_TICK_RATE", 0), "tick rate in Hz")
	fs.StringVar(&f.buildStamp, "build-stamp", os.Getenv("WORLD_BUILD_STAMP"), "build stamp for snapshot validation")
	fs.StringVar(&f.schemaFile, "schema", os.Getenv("WORLD_SCHEMA_FILE"), "checked-in schema.json path")
}

func (f *cliFlags) toOptions(base []Option, log zerolog.Logger) ([]Option, error) {
	merged := make([]Option, 0, len(base)+10)
	merged = append(merged, base...)
	merged = append(merged, WithLogger(log))

	if f.addr != "" {
		merged = append(merged, WithAddr(f.addr))
	}

	if f.adminAddr != "" {
		merged = append(merged, WithAdminAddr(f.adminAddr))
	}

	if f.devMode {
		merged = append(merged, WithDevMode(true))
	}

	if f.snapDir != "" {
		merged = append(merged, WithSnapshotDir(f.snapDir))
	}

	if f.snapInterval > 0 {
		merged = append(merged, WithSnapshotInterval(f.snapInterval))
	}

	if f.tickRate > 0 {
		merged = append(merged, WithTickRate(f.tickRate))
	}

	if f.buildStamp != "" {
		merged = append(merged, WithBuildStamp(f.buildStamp))
	}

	if f.schemaFile != "" {
		raw, err := os.ReadFile(f.schemaFile)
		if err != nil {
			return nil, fmt.Errorf("read schema %s: %w", f.schemaFile, err)
		}

		merged = append(merged, WithSchemaJSON(raw))
	}

	if !f.devMode {
		if (f.authURL != "") != (f.gameID != "") {
			return nil, fmt.Errorf("both --auth-url and --game-id are required when configuring Argus auth")
		}

		if f.authURL != "" && f.gameID != "" {
			auth, err := session.NewArgusAuthenticator(f.authURL, f.gameID, log)
			if err != nil {
				return nil, fmt.Errorf("init argus auth: %w", err)
			}

			merged = append(merged, WithAuth(auth))
		}
	}

	return merged, nil
}

// DumpSchema builds a temporary [world.World] in memory and writes its canonical schema.json to out.
func DumpSchema(factory world.Factory, out io.Writer) error {
	w, err := world.New(factory)
	if err != nil {
		return err
	}

	defer func() { _ = w.Close() }()

	raw, err := w.Schema().MarshalJSONIndent()
	if err != nil {
		return err
	}

	_, err = out.Write(raw)

	return err
}

func envInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}

	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}

	return n
}
