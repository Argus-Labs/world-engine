package server

import (
	"context"
	"errors"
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
	"github.com/argus-labs/world-engine/world/msgpack"
	"github.com/argus-labs/world-engine/world/session"
)

// Main is the batteries-included entry point for a Slim v4 shard binary.
//
// It parses flags/environment variables, supports --dump-schema (printing canonical schema.json
// to stdout and exiting 0 without starting listeners or running [WithSetup] callbacks), boots
// [Server], and handles SIGINT/SIGTERM gracefully. Mid-tick panics exit non-zero for
// supervisor/pod restart.
func Main[G world.Game](factory func(reg *world.Registry) G, opts ...Option) {
	if err := RunArgs(world.MakeFactory(factory), os.Args[1:], opts...); err != nil {
		fmt.Fprintf(os.Stderr, "world: %v\n", err)
		os.Exit(1)
	}
}

// RunArgs runs a shard with explicit CLI arguments (testable entry point behind [Main]).
// When --dump-schema is set in args, it writes canonical schema.json to stdout and returns nil
// before invoking any [WithSetup] callbacks.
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

	fs.Visit(func(fl *flag.Flag) {
		if fl.Name == "auth-url" || fl.Name == "game-id" {
			cfg.authFlagSet = true
		}
	})

	log := zerolog.New(os.Stderr).With().Timestamp().Logger()

	merged, err := cfg.toOptions(opts, log)
	if err != nil {
		return err
	}

	srv, err := New(factory, merged...)
	if err != nil {
		return err
	}

	srv.opts.Log.Info().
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
	authFlagSet  bool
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
	merged = append(merged, WithLogger(log))
	merged = append(merged, base...)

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

	if !f.devMode && (f.authURL != "" || f.gameID != "") {
		merged = append(merged, f.argusAuthOption())
	}

	return merged, nil
}

func (f *cliFlags) argusAuthOption() Option {
	authURL := f.authURL
	gameID := f.gameID
	forceAuth := f.authFlagSet

	return func(o *Options) {
		if (o.Auth != nil || o.DevMode) && !forceAuth {
			return
		}

		o.pendingSetups = append(o.pendingSetups, func() ([]Option, error) {
			if (authURL != "") != (gameID != "") {
				return nil, errors.New("both --auth-url and --game-id are required when configuring Argus auth")
			}

			auth, err := session.NewArgusAuthenticator(authURL, gameID, o.Log)
			if err != nil {
				return nil, fmt.Errorf("init argus auth: %w", err)
			}

			return []Option{WithAuth(auth)}, nil
		})
	}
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

// AcceptedSchemaHashes parses checked-in schema.json bytes and returns all schema hashes this
// shard accepts: SchemaHash at index 0 followed by deduplicated rolling and released ancestor
// hashes from [msgpack.Schema.AllAcceptedHashes].
func AcceptedSchemaHashes(schemaJSON []byte) ([]string, error) {
	parsed, err := msgpack.ParseSchema(schemaJSON)
	if err != nil {
		return nil, fmt.Errorf("server: parse schema.json: %w", err)
	}

	if parsed.SchemaHash == "" {
		return nil, errors.New("server: schema.json missing schemaHash")
	}

	return schemaAcceptedHashes(parsed), nil
}

func schemaAcceptedHashes(schema *msgpack.Schema) []string {
	extra := schema.AllAcceptedHashes()
	out := make([]string, 0, 1+len(extra))

	if schema.SchemaHash != "" {
		out = append(out, schema.SchemaHash)
	}

	return append(out, extra...)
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
