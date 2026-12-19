package server

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/snapshot"
	"github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// Defaults for the zero Options.
const (
	// DefaultListen is the address a shard serves on when none is configured.
	DefaultListen = ":5000"
	// DefaultSnapshotDir is the snapshot directory FromEnv uses when WORLD_SNAPSHOT_DIR is unset.
	DefaultSnapshotDir = "snapshots"
	// DefaultSnapshotRate is the periodic snapshot interval in ticks FromEnv uses when
	// WORLD_SNAPSHOT_RATE is unset (30 seconds at 20 Hz).
	DefaultSnapshotRate uint64 = 600
	// DefaultKeepSnapshots is the number of snapshots retained on disk when KeepSnapshots is zero.
	DefaultKeepSnapshots = snapshot.DefaultRetain
	// DefaultMaxHaltsPerSnapshot is the crash-loop limit when MaxHaltsPerSnapshot is zero.
	DefaultMaxHaltsPerSnapshot = snapshot.MaxHaltsPerSnapshot
	// DefaultShutdownTimeout is the default of Options.ShutdownTimeout, which bounds a clean
	// shutdown: draining sessions, writing the final snapshot, and flushing/closing links.
	DefaultShutdownTimeout = 15 * time.Second
)

// Options configures a shard's host. FromEnv fills it from the environment; a program may also
// build one in code.
type Options struct {
	// Project and ShardID name the shard, in logs and telemetry.
	Project string
	ShardID string

	// TickRate is the shard's fixed ticks per second, at most world.MaxTickRate. Zero means
	// world.DefaultTickRate.
	TickRate int
	// Genesis is the simulated time of tick 0. Zero means the time of the snapshot directory's
	// first start, which the host then keeps in host.json. A snapshot history has one genesis:
	// starting an existing directory with another is refused.
	Genesis time.Time

	// Listen is the TCP address the shard serves on. Empty means DefaultListen.
	Listen string

	// SnapshotDir is the directory holding snapshot files, host.json, halt.json and the directory
	// LOCK. One process uses it at a time. Required.
	SnapshotDir string
	// SnapshotRate is the periodic snapshot interval in ticks. Zero disables periodic snapshots
	// (durable outbox posts, durable inbound messages, ctx.RequestSnapshot and clean shutdown
	// still snapshot). FromEnv defaults WORLD_SNAPSHOT_RATE to DefaultSnapshotRate (600); explicit
	// WORLD_SNAPSHOT_RATE=0 sets 0.
	SnapshotRate uint64
	// KeepSnapshots is how many snapshot files to retain on disk. Zero means DefaultKeepSnapshots
	// (2); negative values are refused.
	KeepSnapshots int
	// AllowNewerSnapshot permits restoring a snapshot written by a newer schema revision (rollback
	// deploy). False by default, refusing newer snapshots with snapshot.ErrNewerSnapshot.
	AllowNewerSnapshot bool
	// MaxHaltsPerSnapshot is how many panics from the same snapshot tick are tolerated before boot
	// refuses with snapshot.ErrCrashLoop. Zero means DefaultMaxHaltsPerSnapshot (3); negative
	// values are refused.
	MaxHaltsPerSnapshot int

	// Outbox bounds what the shard may post to each destination, as world.Options.Outbox does:
	// PostDurable refuses a post that would pass a limit. The zero value imposes no limits.
	Outbox world.OutboxLimits

	// Lock is the text of the game's world.lock and Codecs its generated codecs: what the game's
	// generated WireLock and WireCodecs return. The host refuses to start a shard whose schema
	// they do not match or whose codecs are incomplete.
	Lock   string
	Codecs []wire.Generated
	// Catalog, when set, supplies a pre-bound wire catalog directly (for tests and tools such as
	// wire.ReflectCatalog). When nil, Lock and Codecs are bound strictly via wire.BindText.
	Catalog *wire.Catalog

	// Authenticator names the sender of every client request. When nil, AuthMode chooses one:
	// DEV trusts the X-Player-Id header, ARGUS verifies Argus ID player tokens for
	// ArgusAuthGameID against the key set at ArgusAuthURL.
	Authenticator   session.Authenticator
	AuthMode        session.AuthMode
	ArgusAuthURL    string
	ArgusAuthGameID string

	// ManagementListen is the TCP address of the management listener, which serves the operators'
	// services when the shard has one: the debug service (Debug), and the link service when a
	// link in Links is an OperableLink. With none it is not bound. The session listener, which
	// players reach, never serves them. Empty means DefaultManagementListen, on the loopback
	// interface. The host refuses to start with an address that is not a loopback one (an empty
	// host, 0.0.0.0, a host name) unless ManagementToken is set.
	ManagementListen string
	// ManagementToken, when set, is the operator's bearer token: every request to the management
	// listener, to any of its services, must carry it in an "Authorization: Bearer <token>"
	// header, on any address.
	ManagementToken string

	// Debug serves the debug service, which pauses, steps and resets the shard and reads its
	// state, on the management listener.
	Debug bool
	// DebugStateLimit bounds the bytes one GetState renders, values and their JSON: a larger state
	// is refused with CodeResourceExhausted, before the request holds the tick loop for longer.
	// Zero means DefaultDebugStateLimit.
	DebugStateLimit int

	// Links connect the tick loop to the world outside the shard, in this order: see Link.
	Links []Link
	// Interest creates a visibility filter for each session. Read the current world only
	// inside Visible, on the tick loop. Nil makes the entire shard visible.
	Interest func(*world.World) sync.Interest

	// Sessions tunes the session service: its capacity, lag policy, command rate limit, dedupe
	// window and message size limit. The host fills in the rest.
	Sessions session.Options

	// MaxCatchUp is how many ticks the loop may run back to back to make up for time it lost.
	// Lost time beyond it is not made up: the schedule slips, and the slip is counted. Zero means
	// one second of ticks.
	MaxCatchUp int
	// ShutdownTimeout bounds a clean shutdown: draining sessions, writing the final snapshot, and
	// flushing and closing links. Zero means DefaultShutdownTimeout.
	ShutdownTimeout time.Duration

	// Log receives the host's log lines and what game code writes through ctx.Log(). The zero
	// value discards them. Run replaces it with the telemetry logger.
	Log zerolog.Logger
	// MeterProvider and TracerProvider receive the host's metrics and spans. Nil means the
	// process's global providers, which telemetry.New installs.
	MeterProvider  metric.MeterProvider
	TracerProvider trace.TracerProvider

	// BeforeSnapshotWrite, when set, runs on the writer goroutine before each snapshot is written
	// to disk. Returning an error fails the writer with snapshot.ErrWriterFailed and halts the
	// shard. For tests that stall or fail snapshot persistence.
	BeforeSnapshotWrite func(tick world.TickNum, data []byte) error

	// err is what FromEnv could not parse, reported when the options are used.
	err error
	// devByDefault is set by FromEnv when WORLD_AUTH_MODE is absent and DEV was chosen for it.
	devByDefault bool
}

// envOptions is what the environment configures.
type envOptions struct {
	Project string `env:"WORLD_PROJECT"`
	ShardID string `env:"WORLD_SHARD_ID"`
	// Ticks per second, a whole number. Unset or 0 means the default.
	TickRate uint32 `env:"WORLD_TICK_RATE"`
	// RFC 3339 time of tick 0. Unset means the time of the snapshot directory's first start.
	Genesis string `env:"WORLD_GENESIS"`
	Listen  string `env:"WORLD_LISTEN"`

	SnapshotDir string `env:"WORLD_SNAPSHOT_DIR"`
	// Ticks between periodic snapshots. Unset means 600; explicit 0 disables periodic snapshots.
	SnapshotRate       uint64 `env:"WORLD_SNAPSHOT_RATE"        envDefault:"600"`
	KeepSnapshots      int    `env:"WORLD_SNAPSHOT_KEEP"`
	AllowNewerSnapshot bool   `env:"WORLD_ALLOW_NEWER_SNAPSHOT"`
	MaxHalts           int    `env:"WORLD_MAX_HALTS"`

	// Messages, bytes of messages and bytes of one message the outboxes may hold for one
	// destination. Unset or 0 means no limit.
	OutboxMessages     int `env:"WORLD_OUTBOX_MESSAGES"`
	OutboxBytes        int `env:"WORLD_OUTBOX_BYTES"`
	OutboxMessageBytes int `env:"WORLD_OUTBOX_MESSAGE_BYTES"`

	ManagementListen string `env:"WORLD_MANAGEMENT_LISTEN"`
	ManagementToken  string `env:"WORLD_MANAGEMENT_TOKEN"`

	Debug bool `env:"WORLD_DEBUG"`
	// Bytes one GetState may render.
	DebugStateLimit int `env:"WORLD_DEBUG_STATE_LIMIT"`

	AuthMode        string `env:"WORLD_AUTH_MODE"          envDefault:"DEV"`
	ArgusAuthURL    string `env:"WORLD_ARGUS_AUTH_URL"`
	ArgusAuthGameID string `env:"WORLD_ARGUS_AUTH_GAME_ID"`

	MaxSessions     int `env:"WORLD_MAX_SESSIONS"`
	MaxPending      int `env:"WORLD_MAX_PENDING"`
	MaxMessageBytes int `env:"WORLD_MAX_MESSAGE_BYTES"`

	// Commands per second an identity may send, and how many at once.
	CommandRate  float64 `env:"WORLD_COMMAND_RATE"`
	CommandBurst int     `env:"WORLD_COMMAND_BURST"`
	// How long a frame may wait for a client, and how many bytes of frames may.
	LagLimit   time.Duration `env:"WORLD_LAG_LIMIT"`
	QueueBytes int           `env:"WORLD_QUEUE_BYTES"`

	ShutdownTimeout time.Duration `env:"WORLD_SHUTDOWN_TIMEOUT"`
}

// FromEnv reads a fresh set of host options. Set Lock and Codecs from the game's
// generated code, then pass the options to [Main], [Run] or [New]. Each reports
// any environment errors before starting the simulation.
func FromEnv() Options {
	opts, err := fromEnv()
	opts.err = err

	return opts
}

func fromEnv() (Options, error) {
	renamed := renamedEnv(os.LookupEnv)

	var cfg envOptions

	parseErr := env.Parse(&cfg)

	opts := Options{
		Project:             cfg.Project,
		ShardID:             cfg.ShardID,
		TickRate:            int(cfg.TickRate),
		Listen:              cfg.Listen,
		SnapshotDir:         cfg.SnapshotDir,
		SnapshotRate:        cfg.SnapshotRate,
		KeepSnapshots:       cfg.KeepSnapshots,
		AllowNewerSnapshot:  cfg.AllowNewerSnapshot,
		MaxHaltsPerSnapshot: cfg.MaxHalts,
		ManagementListen:    cfg.ManagementListen,
		ManagementToken:     cfg.ManagementToken,
		Debug:               cfg.Debug,
		DebugStateLimit:     cfg.DebugStateLimit,
		ArgusAuthURL:        cfg.ArgusAuthURL,
		ArgusAuthGameID:     cfg.ArgusAuthGameID,
		ShutdownTimeout:     cfg.ShutdownTimeout,
		Outbox: world.OutboxLimits{
			Messages: cfg.OutboxMessages, Bytes: cfg.OutboxBytes, MessageBytes: cfg.OutboxMessageBytes,
		},
		Sessions: session.Options{
			MaxSessions:     cfg.MaxSessions,
			MaxPending:      cfg.MaxPending,
			MaxMessageBytes: cfg.MaxMessageBytes,
			CommandRate:     cfg.CommandRate,
			CommandBurst:    cfg.CommandBurst,
			LagLimit:        cfg.LagLimit,
			QueueBytes:      cfg.QueueBytes,
		},
	}

	if opts.SnapshotDir == "" {
		opts.SnapshotDir = DefaultSnapshotDir
	}

	var errs []error
	if parseErr != nil {
		errs = append(errs, envError(parseErr))
	}

	if rawGenesis := os.Getenv("WORLD_GENESIS"); rawGenesis != "" {
		genesis, err := time.Parse(time.RFC3339Nano, rawGenesis)
		if err != nil {
			errs = append(errs, fmt.Errorf("host: WORLD_GENESIS is not an RFC 3339 time: %w", err))
		}

		opts.Genesis = genesis
	}

	// The parser gives an empty value the default, so a WORLD_AUTH_MODE left blank by a deployment's
	// substitution would mean DEV. It is refused instead.
	authMode, authSet := os.LookupEnv("WORLD_AUTH_MODE")
	if authSet && strings.TrimSpace(authMode) == "" {
		errs = append(errs, errors.New("host: WORLD_AUTH_MODE is set and empty: set it to DEV or ARGUS"))
	} else if authSet || parseErr == nil {
		raw := cfg.AuthMode
		if authSet {
			raw = authMode
		}

		mode, err := session.ParseAuthMode(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("host: WORLD_AUTH_MODE: %w", err))
		}

		opts.AuthMode = mode
	}

	opts.devByDefault = !authSet

	if parseErr != nil {
		return Options{}, errors.Join(append([]error{renamed}, errs...)...)
	}

	return opts, errors.Join(append([]error{renamed}, errs...)...)
}

// renamedEnv reports each CARDINAL_* variable that is set while the WORLD_* variable the host
// reads in its place is not, or is set to something else.
func renamedEnv(lookup func(string) (string, bool)) error {
	var errs []error

	for field := range reflect.TypeFor[envOptions]().Fields() {
		key := field.Tag.Get("env")
		old := "CARDINAL_" + strings.TrimPrefix(key, "WORLD_")

		was, set := lookup(old)
		if !set {
			continue
		}

		is, set := lookup(key)

		switch {
		case !set:
			errs = append(errs, fmt.Errorf(
				"host: %s is set and %s is not: the host reads %s; rename the variable", old, key, key))
		case is != was:
			errs = append(errs, fmt.Errorf(
				"host: %s and %s are set to different values: the host reads %s; remove %s or give both the same value",
				old, key, key, old))
		}
	}

	return errors.Join(errs...)
}

// envError names the variables that did not parse: the library names the struct's fields, which
// mean nothing to whoever set the environment.
func envError(err error) error {
	all, isAgg := errors.AsType[env.AggregateError](err)
	if !isAgg {
		return fmt.Errorf("host: read the environment: %w", err)
	}

	errs := make([]error, 0, len(all.Errors))

	for _, one := range all.Errors {
		if parse, ok := errors.AsType[env.ParseError](one); ok {
			if field, known := reflect.TypeFor[envOptions]().FieldByName(parse.Name); known {
				errs = append(errs, fmt.Errorf("host: %s does not parse: %w", field.Tag.Get("env"), parse.Err))

				continue
			}
		}

		errs = append(errs, fmt.Errorf("host: read the environment: %w", one))
	}

	return errors.Join(errs...)
}

// -------------------------------------------------------------------------------------------------
// Validation
// -------------------------------------------------------------------------------------------------

// checkDevByDefault refuses the DEV auth mode the environment chose by leaving WORLD_AUTH_MODE out
// on an address that is not a loopback one.
func (o *Options) checkDevByDefault() error {
	if !o.devByDefault || o.Authenticator != nil || o.AuthMode != session.AuthModeDev {
		return nil
	}

	if loopback, err := isLoopback(o.Listen); err == nil && loopback {
		return nil
	}

	return fmt.Errorf(
		"host: WORLD_AUTH_MODE is not set, and the DEV mode it defaults to trusts any caller's X-Player-Id: "+
			"%s is not a loopback address, so set WORLD_AUTH_MODE=DEV to serve on it that way, or ARGUS", o.Listen)
}

// A bad deployment setting should fail before authentication, snapshot
// recovery or port binding. Zero selects each transport default.
func (o *Options) checkSessionLimits() error {
	err := o.Sessions.ValidateLimits()
	if err == nil {
		return nil
	}

	msg := err.Error()
	for _, pair := range [][2]string{
		{"MaxSessions", "WORLD_MAX_SESSIONS"},
		{"QueueBytes", "WORLD_QUEUE_BYTES"},
		{"LagLimit", "WORLD_LAG_LIMIT"},
		{"CommandRate", "WORLD_COMMAND_RATE"},
		{"CommandBurst", "WORLD_COMMAND_BURST"},
		{"MaxPending", "WORLD_MAX_PENDING"},
		{"MaxMessageBytes", "WORLD_MAX_MESSAGE_BYTES"},
	} {
		if rest, ok := strings.CutPrefix(msg, pair[0]); ok {
			return fmt.Errorf("host: %s (%s)%s", pair[0], pair[1], rest)
		}
	}

	return fmt.Errorf("host: %w", err)
}

// normalize fills the defaults in and reports what is missing.
func (o *Options) normalize() error {
	if o.err != nil {
		return o.err
	}

	// Before anything is opened: a rate with no interval would stop the loop at its first tick.
	if err := o.checkTickRate(); err != nil {
		return err
	}

	if err := o.checkOutbox(); err != nil {
		return err
	}

	if err := o.checkSessionLimits(); err != nil {
		return err
	}

	switch {
	case o.SnapshotDir == "":
		return errors.New("host: no snapshot directory: set Options.SnapshotDir or WORLD_SNAPSHOT_DIR")
	case o.KeepSnapshots < 0:
		return errors.New("host: Options.KeepSnapshots (WORLD_SNAPSHOT_KEEP) cannot be negative")
	case o.MaxHaltsPerSnapshot < 0:
		return errors.New("host: Options.MaxHaltsPerSnapshot (WORLD_MAX_HALTS) cannot be negative")
	case o.Catalog == nil && o.Lock == "":
		return errMissingLock
	}

	if o.KeepSnapshots == 0 {
		o.KeepSnapshots = DefaultKeepSnapshots
	}

	if o.MaxHaltsPerSnapshot == 0 {
		o.MaxHaltsPerSnapshot = DefaultMaxHaltsPerSnapshot
	}

	if o.Listen == "" {
		o.Listen = DefaultListen
	}

	if err := o.checkDevByDefault(); err != nil {
		return err
	}

	switch {
	case o.MaxCatchUp < 0:
		return errors.New("host: Options.MaxCatchUp cannot be negative")
	case o.ShutdownTimeout < 0:
		return errors.New("host: Options.ShutdownTimeout cannot be negative")
	}

	if o.MaxCatchUp == 0 {
		o.MaxCatchUp = o.TickRate
	}

	if o.ShutdownTimeout == 0 {
		o.ShutdownTimeout = DefaultShutdownTimeout
	}

	return o.normalizeManagement()
}

var errMissingLock = errors.New("host: no wire lock: set Options.Lock and Options.Codecs from WireLock and WireCodecs")

// checkTickRate refuses a tick rate whose tick has no interval, as the shard would, and fills
// the default in.
func (o *Options) checkTickRate() error {
	if _, err := world.TickInterval(o.TickRate); err != nil {
		return fmt.Errorf("host: Options.TickRate (WORLD_TICK_RATE): %w", err)
	}

	if o.TickRate == 0 {
		o.TickRate = world.DefaultTickRate
	}

	return nil
}

// checkOutbox refuses negative outbox limits before anything is opened.
func (o *Options) checkOutbox() error {
	limits := &o.Outbox

	if limits.Messages < 0 || limits.Bytes < 0 || limits.MessageBytes < 0 {
		return fmt.Errorf("host: Options.Outbox has a negative limit (messages %d, bytes %d, message bytes %d): "+
			"WORLD_OUTBOX_MESSAGES, WORLD_OUTBOX_BYTES and WORLD_OUTBOX_MESSAGE_BYTES are 0 or more",
			limits.Messages, limits.Bytes, limits.MessageBytes)
	}

	return nil
}

// worldOptions returns the options the world is built with, apart from its log and observer.
func (o *Options) worldOptions(genesis time.Time) world.Options {
	return world.Options{TickRate: o.TickRate, Genesis: genesis, Outbox: o.Outbox}
}

// shutdownBudget is what each step of a clean shutdown may take.
type shutdownBudget struct {
	// drain is the sessions' and then the HTTP server's: each session is written what is queued
	// for it, and the server closes once the sessions are gone.
	drain time.Duration
	// teardown is the end of the drain, after the sessions still writing are cut off.
	teardown time.Duration
	// teardownGrace is the shutdown-only write-teardown grace passed to
	// session.Server.ShutdownWithGrace, clamped to leave room inside teardown for handlers and the
	// HTTP server to close within drain without shortening normal-operation Sessions.TeardownGrace.
	teardownGrace time.Duration
	// persist is reserved for the final snapshot and flushing/closing links.
	persist time.Duration
}

// shutdownBudget splits ShutdownTimeout between draining sessions and persisting the final
// snapshot + flushing links so a slow client cannot starve the final snapshot or link flush.
func (o *Options) shutdownBudget() shutdownBudget {
	grace := o.Sessions.TeardownGrace
	if grace <= 0 {
		grace = session.DefaultTeardownGrace
	}

	persist := o.ShutdownTimeout / 3
	drain := o.ShutdownTimeout - persist

	teardown := drain
	if grace < drain-time.Second {
		teardown = grace + time.Second
	}

	cushion := min(time.Second, teardown/2)
	teardownGrace := max(min(grace, teardown-cushion), time.Nanosecond)

	return shutdownBudget{
		drain:         drain,
		teardown:      teardown,
		teardownGrace: teardownGrace,
		persist:       persist,
	}
}
