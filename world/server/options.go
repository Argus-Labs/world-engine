package server

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/journal"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// Defaults for the zero Options.
const (
	// DefaultListen is the address a shard serves on when none is configured.
	DefaultListen = ":5000"
	// DefaultJournalDir is the journal directory FromEnv uses when WORLD_JOURNAL_DIR is unset.
	DefaultJournalDir = "journal"
	// DefaultShutdownTimeout is the default of Options.ShutdownTimeout, which bounds a clean
	// shutdown: the links, then the sessions' last frames and the journal's last snapshot.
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
	// Stages lists the shard's stages in run order, as in world.Options.
	Stages []world.StageName
	// Genesis is the simulated time of tick 0. Zero means the time of the journal's first start,
	// which the host then keeps beside the journal. A journal has one genesis: starting an
	// existing journal with another is refused.
	Genesis time.Time

	// Listen is the TCP address the shard serves on. Empty means DefaultListen.
	Listen string

	// JournalDir is the directory of the shard's journal: its log, its snapshots, and the host's
	// own host.json. One process uses it at a time. Required.
	JournalDir string
	// SnapshotEvery, KeepSnapshots and Sync are the journal's options of the same names.
	SnapshotEvery uint64
	KeepSnapshots int
	Sync          journal.SyncPolicy
	// ModuleConfig is the journal's option of the same name: the host's encoding of the
	// configuration the modules were built with. The host adds the outbox limits to it before
	// the journal sees it: see Outbox.
	ModuleConfig []byte
	// Outbox bounds what the shard may post to each destination, as world.Options.Outbox
	// does: Post.To refuses a post that would pass a limit. The environment sets the counts
	// (WORLD_OUTBOX_MESSAGES, WORLD_OUTBOX_BYTES, WORLD_OUTBOX_MESSAGE_BYTES); Size, which
	// Bytes and MessageBytes need, is set in code. Use intershard.Sizer for an inter-shard link.
	// The limits affect simulation results, so the host includes them in the journal's
	// config hash. The zero value imposes no limits.
	Outbox world.OutboxLimits
	// SimVersion is the journal's option of the same name: the name of the simulation this binary
	// runs, which the journal records and which decides what history a start may replay. Zero,
	// the default, derives it at boot from the SHA-256 of the running executable and of the
	// journal's config hash, so every build of a game is a version of its own. Set it to give
	// builds one version on purpose, or in a program that hosts a shard and is not one binary per
	// game. A version that is set is the whole of it: neither the executable nor the config hash,
	// the outbox limits included, changes it. WORLD_SIM_VERSION sets it from the environment,
	// as 64 hexadecimal digits, which pins a build to the version of a log it must recover when
	// the build that wrote the log is gone. See the package documentation: Builds and upgrades.
	SimVersion [32]byte

	// Lock is the text of the game's world.lock and Codecs its generated codecs: what the
	// game's generated WireLock and WireCodecs return. The host refuses to start a shard whose
	// schema they do not match.
	Lock   string
	Codecs []wire.Generated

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
	// host, 0.0.0.0, a host name) unless ManagementToken is set. See the package documentation's
	// Management and debugging section.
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
	// UnsyncedEffects lets a shard's external effects run on a journal that does not sync (Sync
	// is journal.SyncNone). An external effect is what the host lets out of the shard once a tick
	// is durable: here, what its links publish and acknowledge. Without a sync a tick is durable
	// once it is written, not once it is synced, so a crash of the machine can take the tick back
	// after another shard has its messages, or after a link acknowledged a delivery the shard no
	// longer has. Without UnsyncedEffects New refuses a shard with links and SyncNone. It is for
	// development and tests.
	UnsyncedEffects bool
	// Interest creates a visibility filter for each session. Read the current world only
	// inside Visible, on the tick loop. Nil makes the entire shard visible.
	Interest func(*world.World) sync.Interest

	// Sessions tunes the session service: its capacity, lag policy, command rate limit, dedupe window and
	// message size limit. The host fills in the rest.
	Sessions session.Options

	// MaxCatchUp is how many ticks the loop may run back to back to make up for time it lost.
	// Lost time beyond it is not made up: the schedule slips, and the slip is counted. Zero means
	// one second of ticks.
	MaxCatchUp int
	// ShutdownTimeout bounds each of the two parts of a clean shutdown: the tick loop's, which
	// syncs the journal and closes the links, and then the sessions' last frames and the
	// journal's last snapshot. The snapshot keeps a third of the second part, which the sessions
	// cannot spend. Zero means DefaultShutdownTimeout.
	ShutdownTimeout time.Duration

	// Log receives the host's log lines and what systems write through their Log handles. The
	// zero value discards them. Run replaces it with the telemetry logger.
	Log zerolog.Logger
	// MeterProvider and TracerProvider receive the host's metrics and spans. Nil means the
	// process's global providers, which telemetry.New installs.
	MeterProvider  metric.MeterProvider
	TracerProvider trace.TracerProvider

	// WrapStorage, when set, wraps the journal's file storage. It is for tests that make storage
	// slow or make it fail.
	WrapStorage func(journal.Storage) journal.Storage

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
	// RFC 3339 time of tick 0. Unset means the time of the journal's first start.
	Genesis string `env:"WORLD_GENESIS"`
	Listen  string `env:"WORLD_LISTEN"`

	JournalDir string `env:"WORLD_JOURNAL_DIR"`
	// Ticks between snapshots.
	SnapshotRate  uint64 `env:"WORLD_SNAPSHOT_RATE"`
	KeepSnapshots int    `env:"WORLD_SNAPSHOT_KEEP"`
	// "batch" (the default) or "none".
	JournalSync string `env:"WORLD_JOURNAL_SYNC"`
	// "true" lets a shard's external effects (its links) run with "none".
	UnsyncedEffects bool `env:"WORLD_UNSYNCED_EFFECTS"`
	// The simulation version, 64 hexadecimal digits. Unset means the one derived at boot.
	SimVersion string `env:"WORLD_SIM_VERSION"`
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
	if err := env.Parse(&cfg); err != nil {
		return Options{}, errors.Join(renamed, envError(err))
	}

	opts := Options{
		Project:          cfg.Project,
		ShardID:          cfg.ShardID,
		TickRate:         int(cfg.TickRate),
		Listen:           cfg.Listen,
		JournalDir:       cfg.JournalDir,
		SnapshotEvery:    cfg.SnapshotRate,
		KeepSnapshots:    cfg.KeepSnapshots,
		ManagementListen: cfg.ManagementListen,
		ManagementToken:  cfg.ManagementToken,
		Debug:            cfg.Debug,
		DebugStateLimit:  cfg.DebugStateLimit,
		ArgusAuthURL:     cfg.ArgusAuthURL,
		ArgusAuthGameID:  cfg.ArgusAuthGameID,
		ShutdownTimeout:  cfg.ShutdownTimeout,
		UnsyncedEffects:  cfg.UnsyncedEffects,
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

	if opts.JournalDir == "" {
		opts.JournalDir = DefaultJournalDir
	}

	var errs []error

	if cfg.Genesis != "" {
		genesis, err := time.Parse(time.RFC3339Nano, cfg.Genesis)
		if err != nil {
			errs = append(errs, fmt.Errorf("host: WORLD_GENESIS is not an RFC 3339 time: %w", err))
		}

		opts.Genesis = genesis
	}

	if cfg.SimVersion != "" {
		version, err := parseSimVersion(cfg.SimVersion)
		if err != nil {
			errs = append(errs, err)
		}

		opts.SimVersion = version
	}

	switch strings.ToLower(cfg.JournalSync) {
	case "", "batch":
		opts.Sync = journal.SyncBatch
	case "none":
		opts.Sync = journal.SyncNone
	default:
		errs = append(errs, fmt.Errorf("host: WORLD_JOURNAL_SYNC is %q: want batch or none", cfg.JournalSync))
	}

	// The parser gives an empty value the default, so a WORLD_AUTH_MODE left blank by a deployment's
	// substitution would mean DEV. It is refused instead.
	authMode, authSet := os.LookupEnv("WORLD_AUTH_MODE")
	if authSet && strings.TrimSpace(authMode) == "" {
		errs = append(errs, errors.New("host: WORLD_AUTH_MODE is set and empty: set it to DEV or ARGUS"))
	} else {
		mode, err := session.ParseAuthMode(cfg.AuthMode)
		if err != nil {
			errs = append(errs, fmt.Errorf("host: WORLD_AUTH_MODE: %w", err))
		}

		opts.AuthMode = mode
	}

	opts.devByDefault = !authSet

	return opts, errors.Join(append([]error{renamed}, errs...)...)
}

// renamedEnv reports each CARDINAL_* variable that is set while the WORLD_* variable the host
// reads in its place is not, or is set to something else. The host does not read the old names: a
// deployment that still sets only them would start on defaults, DEV auth in place of ARGUS among
// them, and one that sets both to different values runs on the one it did not mean to change.
// Setting both names to the same value, as world start does for a shard of either runtime,
// passes. The variables only the first Cardinal reads, such as CARDINAL_MODE, have no WORLD_*
// name and are not checked.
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

// parseSimVersion parses WORLD_SIM_VERSION: exactly 64 hexadecimal digits, the form the
// recovery's log line, the version mode and the host's refusal print a version in, with nothing
// around them. A zero version is refused: it is not a version, and Options.SimVersion takes it to
// mean the derived one, which is not what pinning one asks for.
func parseSimVersion(text string) ([32]byte, error) {
	var version [32]byte

	const digits = 2 * len(version)

	if len(text) != digits {
		return version, fmt.Errorf("host: WORLD_SIM_VERSION is %d characters long: want the %d hexadecimal "+
			"digits of a simulation version, as sim_version prints them", len(text), digits)
	}

	if _, err := hex.Decode(version[:], []byte(text)); err != nil {
		return [32]byte{}, fmt.Errorf("host: WORLD_SIM_VERSION is not %d hexadecimal digits: %w", digits, err)
	}

	if version == [32]byte{} {
		return version, errors.New("host: WORLD_SIM_VERSION is zero, which is no simulation version")
	}

	return version, nil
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
// on an address that is not a loopback one: DEV trusts any caller's X-Player-Id, so a deployment
// that forgot the variable must not serve that way where others reach it. Options made in code,
// and a WORLD_AUTH_MODE=DEV that says so, are not checked.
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

// A bad deployment setting should fail before authentication, journal
// recovery or port binding. Zero selects each transport default.
func (o *Options) checkSessionLimits() error {
	s := &o.Sessions

	switch {
	case s.MaxSessions < 0:
		return errors.New("host: WORLD_MAX_SESSIONS cannot be negative")
	case s.MaxPending < 0 || s.MaxPending >= math.MaxInt32:
		return errors.New("host: WORLD_MAX_PENDING must be between 0 and 2147483646")
	case s.MaxMessageBytes < 0 || s.MaxMessageBytes > math.MaxInt32:
		return errors.New("host: WORLD_MAX_MESSAGE_BYTES must be between 0 and 2147483647")
	case math.IsNaN(s.CommandRate) || math.IsInf(s.CommandRate, 0):
		return errors.New("host: WORLD_COMMAND_RATE must be finite")
	case s.CommandBurst < 0:
		return errors.New("host: WORLD_COMMAND_BURST cannot be negative")
	case s.QueueBytes < 0:
		return errors.New("host: WORLD_QUEUE_BYTES cannot be negative")
	case s.LagLimit < 0:
		return errors.New("host: WORLD_LAG_LIMIT cannot be negative")
	}

	return nil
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
	case o.JournalDir == "":
		return errors.New("host: no journal directory: set Options.JournalDir or WORLD_JOURNAL_DIR")
	case o.Sync == journal.SyncNone && len(o.Links) > 0 && !o.UnsyncedEffects:
		return errUnsyncedEffects
	case o.Lock == "":
		return errMissingLock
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

// errUnsyncedEffects refuses a shard whose links would publish and acknowledge on ticks the
// journal has not synced.
var errUnsyncedEffects = errors.New("host: the journal does not sync (WORLD_JOURNAL_SYNC=none) " +
	"and the shard has links, which would publish messages and acknowledge deliveries on ticks a " +
	"crash of the machine can take back: sync the journal (WORLD_JOURNAL_SYNC=batch, the " +
	"default), or accept that loss for every external effect with WORLD_UNSYNCED_EFFECTS=true " +
	"(Options.UnsyncedEffects)")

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

// checkOutbox refuses outbox limits the shard would refuse, before anything is opened, and says
// which setting to change.
func (o *Options) checkOutbox() error {
	limits := &o.Outbox

	switch {
	case limits.Messages < 0 || limits.Bytes < 0 || limits.MessageBytes < 0:
		return fmt.Errorf("host: Options.Outbox has a negative limit (messages %d, bytes %d, message bytes %d): "+
			"WORLD_OUTBOX_MESSAGES, WORLD_OUTBOX_BYTES and WORLD_OUTBOX_MESSAGE_BYTES are 0 or more",
			limits.Messages, limits.Bytes, limits.MessageBytes)
	case (limits.Bytes != 0 || limits.MessageBytes != 0) && limits.Size == nil:
		return errors.New("host: WORLD_OUTBOX_BYTES and WORLD_OUTBOX_MESSAGE_BYTES (Options.Outbox.Bytes " +
			"and MessageBytes) need Options.Outbox.Size. Use intershard.Sizer for an inter-shard link")
	}

	return nil
}

// worldOptions returns the options the world is built with, apart from its log and observer. Boot,
// replay and the other modes all build the shard with it.
func (o *Options) worldOptions(genesis time.Time) world.Options {
	return world.Options{TickRate: o.TickRate, Stages: o.Stages, Genesis: genesis, Outbox: o.Outbox}
}

// moduleConfig returns the journal's ModuleConfig: Options.ModuleConfig, and the outbox limits when
// the shard has any. The limits decide what a tick computes, as the modules' configuration does: a
// post one run refuses under them another run accepts. So they belong to the config hash, and
// through it to the simulation version, and every site that opens a journal or derives a version
// takes the module configuration from here. A shard with no limits keeps the config hash it has
// always had.
//
// Size is code, not configuration: the executable's hash in the simulation version covers it.
func (o *Options) moduleConfig() []byte {
	limits := &o.Outbox
	if limits.Messages == 0 && limits.Bytes == 0 && limits.MessageBytes == 0 {
		return o.ModuleConfig
	}

	encoded := fmt.Appendf(nil, "world outbox limits messages=%d bytes=%d message_bytes=%d module_config=%d\n",
		limits.Messages, limits.Bytes, limits.MessageBytes, len(o.ModuleConfig))

	return append(encoded, o.ModuleConfig...)
}

// shutdownBudget is what each step of a clean shutdown may take.
type shutdownBudget struct {
	// drain is the sessions' and then the HTTP server's: each session is written what is queued
	// for it, and the server closes once the sessions are gone.
	drain time.Duration
	// teardown is the end of the drain, after the sessions still writing are cut off.
	teardown time.Duration
	// teardownGrace is the effective write-teardown grace passed to session.Server, clamped to
	// leave room inside teardown for handlers and the HTTP server to close within drain.
	teardownGrace time.Duration
	// journal is the journal's close, which writes the last snapshot.
	journal time.Duration
}

// shutdownBudget splits ShutdownTimeout between the steps of a clean shutdown, so that a step
// that runs out of time cannot take another's:
//
//   - The journal's close keeps a third, 5 s of the default 15 s, for one snapshot written and
//     synced on a disk that may be slow under load.
//   - The sessions drain in the rest, until a teardown before its end, when the ones still writing
//     are cut off. The teardown is Sessions.TeardownGrace and a second (clamped to drain when
//     ShutdownTimeout is shorter), the longest session.Server.Shutdown waits for the sessions it
//     cut off: their writes, and their streams' ends, are forced to fail after the grace. When
//     drain is too short to hold Sessions.TeardownGrace plus a second, teardownGrace is clamped so
//     forced writes fail with room left inside drain for the HTTP server to close. With the
//     defaults the sessions have 8 s: more than the 7 s a client that has fallen behind can take
//     in any case, the lag limit before it is ended as lagged, a teardown grace for the write of
//     its goodbye, and another for the wait for its half of the stream. A goodbye that says the
//     shard is stopping is waited for no longer than the grace (session.Options.GoodbyeWait), so a
//     client that does not answer it holds no session for the whole of a goodbye wait. A stream
//     that was already waiting after another goodbye is cut off with the sessions.
//   - The HTTP server closes in what is left of the drain once the sessions are gone: at least
//     the cushion of the teardown that the grace does not take, unless the machine is so slow
//     that the forced writes take that too.
//
// A share rather than a fixed reserve or an option of its own keeps ShutdownTimeout the one bound
// on the whole: raising it for clients that need longer to drain gives the journal more too, and
// lowering it for a quick restart lowers both. Under 3 s the sessions get no drain: they are cut
// off at once.
func (o *Options) shutdownBudget() shutdownBudget {
	grace := o.Sessions.TeardownGrace
	if grace <= 0 {
		grace = session.DefaultTeardownGrace
	}

	journal := o.ShutdownTimeout / 3
	drain := o.ShutdownTimeout - journal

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
		journal:       journal,
	}
}
