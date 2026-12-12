package host

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/journal"
	"github.com/argus-labs/world-engine/pkg/world/replica"
	"github.com/argus-labs/world-engine/pkg/world/transport"
	"github.com/argus-labs/world-engine/pkg/world/wire"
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
	// Stages lists the shard's stages in run order, as in world.ShardOptions.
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
	// Outbox bounds what the shard may post to each destination, as world.ShardOptions.Outbox
	// does: Post.To refuses a post that would pass a limit. The environment sets the counts
	// (WORLD_OUTBOX_MESSAGES, WORLD_OUTBOX_BYTES, WORLD_OUTBOX_MESSAGE_BYTES); Size, which
	// Bytes and MessageBytes need, is code, and the game sets it in a function registered with
	// Configure: for a shard with an inter-shard link, isc.Sizer. The limits decide what a tick
	// computes, so the host folds them into the journal's config hash, and a change of limits is a
	// change of simulation version (see the package documentation: Builds and upgrades). The zero
	// value limits nothing.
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
	Authenticator   transport.Authenticator
	AuthMode        transport.AuthMode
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
	// is durable: what its links publish and acknowledge, and the replies to the commands the game
	// declares durable (world.Durable). Without a sync a tick is durable once it is written, not
	// once it is synced, so a crash of the machine can take the tick back after another shard has
	// its messages, after a link acknowledged a delivery the shard no longer has, or after a client
	// was told the outcome of a durable command that the shard no longer ran. Without
	// UnsyncedEffects New refuses a shard on SyncNone that has links or declares a durable command.
	// It is for development and tests.
	UnsyncedEffects bool
	// Interest returns the interest of an identity's sessions. Nil means every session sees the
	// whole shard.
	Interest func(id world.Identity) replica.Interest

	// Sessions tunes the session service: its lag policy, command rate limit, dedupe window and
	// message size limit. The host fills in the rest.
	Sessions transport.Options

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

	// Commands per second an identity may send, and how many at once.
	CommandRate  float64 `env:"WORLD_COMMAND_RATE"`
	CommandBurst int     `env:"WORLD_COMMAND_BURST"`
	// How long a frame may wait for a client, and how many bytes of frames may.
	LagLimit   time.Duration `env:"WORLD_LAG_LIMIT"`
	QueueBytes int           `env:"WORLD_QUEUE_BYTES"`
	HeldBytes  int           `env:"WORLD_HELD_BYTES"`

	ShutdownTimeout time.Duration `env:"WORLD_SHUTDOWN_TIMEOUT"`
}

// FromEnv returns the options the environment configures, with what Wire and Configure
// registered applied on top. A variable that does not parse is reported by Run or New, not here,
// so that FromEnv can be passed straight to Run.
//
// The variables are listed in the package documentation.
func FromEnv() Options {
	opts, err := fromEnv()
	opts.err = err

	return opts
}

func fromEnv() (Options, error) {
	renamed := renamedEnv(os.LookupEnv)

	var cfg envOptions
	if err := env.Parse(&cfg); err != nil {
		return registered(Options{}), errors.Join(renamed, envError(err))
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
		Sessions: transport.Options{
			CommandRate:  cfg.CommandRate,
			CommandBurst: cfg.CommandBurst,
			LagLimit:     cfg.LagLimit,
			QueueBytes:   cfg.QueueBytes,
			HeldBytes:    cfg.HeldBytes,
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
	}

	mode, err := transport.ParseAuthMode(cfg.AuthMode)
	if err != nil {
		errs = append(errs, fmt.Errorf("host: WORLD_AUTH_MODE: %w", err))
	}

	opts.AuthMode = mode
	opts.devByDefault = !authSet

	return registered(opts), errors.Join(append([]error{renamed}, errs...)...)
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
	var all env.AggregateError
	if !errors.As(err, &all) {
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
// What a game registers before Main
// -------------------------------------------------------------------------------------------------

// registry is what Wire and Configure were given. A game's main registers before it calls Main,
// which has no parameter for it: the registry is how the two meet.
type registry struct {
	mu        sync.Mutex
	lock      string
	codecs    []wire.Generated
	configure []func(*Options)
}

//nolint:gochecknoglobals // Main(mods...) is a fixed signature, and the game's lock has to reach it
var global registry

// Wire registers the game's wire lock and generated codecs, which FromEnv then puts in the
// options. Call it before Main, with what the game's generated code returns:
//
//	host.Wire(game.WireLock(), game.WireCodecs()...)
//
// A game of several packages passes the lock of the whole shard, and every package's codecs.
func Wire(lock string, codecs ...wire.Generated) {
	global.mu.Lock()
	defer global.mu.Unlock()

	global.lock = lock
	global.codecs = slices.Clone(codecs)
}

// Configure registers a function that edits the options FromEnv returns, after the environment
// was read: the stages, the links, and whatever else is decided in code. Functions run in the
// order they were registered. Call it before Main.
func Configure(edit func(*Options)) {
	global.mu.Lock()
	defer global.mu.Unlock()

	global.configure = append(global.configure, edit)
}

// registered applies what Wire and Configure registered to opts.
func registered(opts Options) Options {
	global.mu.Lock()
	lock, codecs := global.lock, global.codecs
	edits := slices.Clone(global.configure)
	global.mu.Unlock()

	if lock != "" {
		opts.Lock, opts.Codecs = lock, codecs
	}

	for _, edit := range edits {
		edit(&opts)
	}

	return opts
}

// -------------------------------------------------------------------------------------------------
// Validation
// -------------------------------------------------------------------------------------------------

// checkDevByDefault refuses the DEV auth mode the environment chose by leaving WORLD_AUTH_MODE out
// on an address that is not a loopback one: DEV trusts any caller's X-Player-Id, so a deployment
// that forgot the variable must not serve that way where others reach it. Options made in code,
// and a WORLD_AUTH_MODE=DEV that says so, are not checked.
func (o *Options) checkDevByDefault() error {
	if !o.devByDefault || o.Authenticator != nil || o.AuthMode != transport.AuthModeDev {
		return nil
	}

	if loopback, err := isLoopback(o.Listen); err == nil && loopback {
		return nil
	}

	return fmt.Errorf(
		"host: WORLD_AUTH_MODE is not set, and the DEV mode it defaults to trusts any caller's X-Player-Id: "+
			"%s is not a loopback address, so set WORLD_AUTH_MODE=DEV to serve on it that way, or ARGUS", o.Listen)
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

	switch {
	case o.JournalDir == "":
		return errors.New("host: no journal directory: set Options.JournalDir or WORLD_JOURNAL_DIR")
	case o.Sync == journal.SyncNone && len(o.Links) > 0 && !o.UnsyncedEffects:
		return errUnsyncedEffects
	case o.Lock == "":
		return errors.New(
			"host: no wire lock: call host.Wire with the game's WireLock and WireCodecs, or set Options.Lock",
		)
	}

	if o.Listen == "" {
		o.Listen = DefaultListen
	}

	if err := o.checkDevByDefault(); err != nil {
		return err
	}

	if o.MaxCatchUp <= 0 {
		o.MaxCatchUp = o.TickRate
	}

	if o.ShutdownTimeout <= 0 {
		o.ShutdownTimeout = DefaultShutdownTimeout
	}

	return o.normalizeManagement()
}

// checkDurable refuses a shard that declares a durable command on a journal that does not sync,
// unless UnsyncedEffects accepts it, as normalize refuses one with links: the reply to a durable
// command goes out once its tick is durable, which without a sync a crash of the machine can take
// back. It needs the shard's schema, so New runs it once the shard is built, before anything is
// written.
func (o *Options) checkDurable(schema []world.SchemaEntry) error {
	if o.Sync != journal.SyncNone || o.UnsyncedEffects {
		return nil
	}

	for i := range schema {
		if entry := &schema[i]; entry.Kind == world.KindCommand && entry.Durable {
			return fmt.Errorf("%w (%s is)", errUnsyncedDurable, entry.Name)
		}
	}

	return nil
}

// errUnsyncedDurable refuses a shard whose replies to durable commands would go out on ticks the
// journal has not synced.
var errUnsyncedDurable = errors.New("host: the journal does not sync (WORLD_JOURNAL_SYNC=none) " +
	"and the game declares durable commands (world.Durable), whose replies would be sent on ticks a " +
	"crash of the machine can take back: sync the journal (WORLD_JOURNAL_SYNC=batch, the default), " +
	"or accept that loss for every external effect with WORLD_UNSYNCED_EFFECTS=true " +
	"(Options.UnsyncedEffects)")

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
			"and MessageBytes) need Options.Outbox.Size, which measures a message: the game sets it in a " +
			"function registered with host.Configure, isc.Sizer for a shard with an inter-shard link")
	}

	return nil
}

// shardOptions returns the options the shard is built with, apart from its log and observer. Boot,
// replay and the other modes all build the shard with it.
func (o *Options) shardOptions(genesis time.Time) world.ShardOptions {
	return world.ShardOptions{TickRate: o.TickRate, Stages: o.Stages, Genesis: genesis, Outbox: o.Outbox}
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
	// journal is the journal's close, which writes the last snapshot.
	journal time.Duration
}

// shutdownBudget splits ShutdownTimeout between the steps of a clean shutdown, so that a step
// that runs out of time cannot take another's:
//
//   - The journal's close keeps a third, 5 s of the default 15 s, for one snapshot written and
//     synced on a disk that may be slow under load.
//   - The sessions drain in the rest, until a teardown before its end, when the ones still writing
//     are cut off. The teardown is Sessions.TeardownGrace and a second, the longest
//     transport.Server.Shutdown waits for the sessions it cut off: their writes, and their
//     streams' ends, are forced to fail after the grace. With the defaults the sessions have 8 s:
//     more than the 7 s a client that has fallen behind can take in any case, the lag limit
//     before it is ended as lagged, a teardown grace for the write of its goodbye, and another
//     for the wait for its half of the stream. A goodbye that says the shard is stopping is
//     waited for no longer than the grace (transport.Options.GoodbyeWait), so a client that
//     does not answer it holds no session for the whole of a goodbye wait. A stream that was
//     already waiting after another goodbye is cut off with the sessions.
//   - The HTTP server closes in what is left of the drain once the sessions are gone: at least
//     the second of the teardown that the grace does not take, unless the machine is so slow
//     that the forced writes take that too.
//
// A share rather than a fixed reserve or an option of its own keeps ShutdownTimeout the one bound
// on the whole: raising it for clients that need longer to drain gives the journal more too, and
// lowering it for a quick restart lowers both. Under 3 s the sessions get no drain: they are cut
// off at once.
func (o *Options) shutdownBudget() shutdownBudget {
	grace := o.Sessions.TeardownGrace
	if grace <= 0 {
		grace = transport.DefaultTeardownGrace
	}

	journal := o.ShutdownTimeout / 3

	return shutdownBudget{drain: o.ShutdownTimeout - journal, teardown: grace + time.Second, journal: journal}
}
