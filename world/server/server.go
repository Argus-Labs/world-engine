package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/metric"

	"github.com/argus-labs/world-engine/internal/telemetry"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/journal"
	"github.com/argus-labs/world-engine/world/session"
	worldsync "github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// Only the caller that claims a freshly booted server may release it.
const (
	serverBooted uint32 = iota
	serverServing
	serverClosed
)

// Server runs one shard. It owns the world, journal, session service and tick loop.
// [New] builds the server and [Server.Serve] runs it.
type Server struct {
	opts Options
	log  zerolog.Logger

	meta    meta
	world   *world.World
	catalog *wire.Catalog
	journal *journal.Journal
	driver  *journal.Driver
	builder *worldsync.Builder
	// storage is the journal's storage until the journal is opened on it.
	storage journal.Storage
	// recovery is what the journal found at boot.
	recovery journal.Recovery
	// simVersion is the simulation version the journal records for this binary.
	simVersion [32]byte

	// memory is what the session service remembers of its clients' commands. The journal's
	// recovery rebuilds it, and from then on it is the session service's: only the tick loop's
	// goroutine touches it.
	memory *session.Memory
	// nextSpace is the lowest sequence space number not reserved yet: host.json's next_space.
	spaceMu   sync.Mutex
	nextSpace uint64 // Guarded by spaceMu.

	sessions *session.Server
	auth     *session.ArgusAuthenticator
	listener net.Listener
	server   *http.Server

	// managementServer and managementListener serve the operators' services, such as the debug
	// service, on a listener of their own. managementDone closes when managementServer has stopped
	// serving.
	managementServer   *http.Server
	managementListener net.Listener
	managementDone     chan struct{}

	metrics  *metrics
	observer *observer

	// hasDebugModule is set when the shard's manifest includes DebugModule.
	hasDebugModule bool

	lifecycle atomic.Uint32
	health    health

	loop loop
}

// Run boots a shard from opts and the game's modules, serves it until the process is told to stop
// with SIGINT or SIGTERM, and shuts it down cleanly: the sessions get their last frames, the
// journal its last snapshot. It returns nil after a clean stop, and an error when the shard could
// not start or stopped by itself, which a shard that halted on a tick that aborted twice does.
func Run(opts Options, mods ...world.ModuleDef) error {
	return runServer(opts, mods, serveOutput{})
}

func runServer(opts Options, mods []world.ModuleDef, out serveOutput) error {
	tel, err := telemetry.New(telemetry.Options{
		ServiceName: serviceName(opts),
		LogOutput:   out.logs,
		SentryTags:  map[string]string{"project": opts.Project, "shard_id": opts.ShardID},
	})
	if err != nil {
		return fmt.Errorf("host: start telemetry: %w", err)
	}

	var finalMetrics metric.Registration

	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_ = tel.Shutdown(ctx)

		if finalMetrics != nil {
			_ = finalMetrics.Unregister()
		}
	}()

	opts.Log = tel.GetLogger("host")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	h, err := New(opts, mods...)
	if err != nil {
		opts.Log.Error().Err(err).Msg("the shard did not start")
		tel.CaptureException(ctx, err)

		return fmt.Errorf("%w: %w", errUsage, err)
	}

	// The process owns the final OTLP collection. Keep the session and
	// journal observers registered through that flush. Embedded servers
	// and caller-provided meters still unregister when Serve returns.
	if opts.MeterProvider == nil {
		finalMetrics, h.metrics.registration = h.metrics.registration, nil
	}

	if err := h.serve(ctx, out); err != nil {
		opts.Log.Error().Err(err).Msg("the shard stopped")
		tel.CaptureException(context.Background(), err)

		return err
	}

	return nil
}

func serviceName(opts Options) string {
	if opts.Project == "" && opts.ShardID == "" {
		return "world"
	}

	return "world." + opts.Project + "." + opts.ShardID
}

// ErrJournalInUse is returned by New for a journal directory that another host has open, in this
// process or in another. It wraps journal.ErrLocked.
var ErrJournalInUse = errors.New("host: the journal directory is in use by another host")

// New boots a shard: it takes the journal directory, builds the world from the modules, checks
// the shard's schema against the game's wire lock, opens the journal and recovers the shard from
// it, and binds the listener. Nothing ticks and nothing is served until Serve.
//
// Close a host that is never served.
func New(opts Options, mods ...world.ModuleDef) (*Server, error) {
	if err := opts.normalize(); err != nil {
		return nil, err
	}

	h := &Server{opts: opts, log: opts.Log}
	h.loop.requests = make(chan func())
	h.loop.stopped = make(chan struct{})
	h.loop.wake = make(chan struct{}, 1)

	if err := h.boot(mods); err != nil {
		return nil, errors.Join(err, h.release())
	}

	return h, nil
}

func (h *Server) boot(mods []world.ModuleDef) error {
	if err := h.openAuth(); err != nil {
		return err
	}

	var err error

	if h.metrics, err = newMetrics(h.opts.MeterProvider, h.opts.TracerProvider); err != nil {
		return err
	}

	// The directory first: opening the storage locks it, and nothing in it, host.json included,
	// is read or written beside another host.
	empty, err := h.openStorage()
	if err != nil {
		return err
	}

	next, err := h.nextMeta(empty)
	if err != nil {
		return err
	}

	h.observer = &observer{m: h.metrics, ctx: context.Background()}

	worldOpts := h.opts.worldOptions(time.Unix(0, next.Genesis).UTC())
	worldOpts.Log = shardLog(h.log)
	worldOpts.Observer = h.observer

	h.world, h.catalog, err = buildWorld(worldOpts, &h.opts, mods)
	if err != nil {
		return err
	}

	h.observer.bind(h.world)
	h.hasDebugModule = hasDebugModule(h.world.Schema())

	// host.json is written before the journal writes anything, so that no crash leaves a log
	// without it.
	if err := writeMeta(h.opts.JournalDir, next); err != nil {
		return err
	}

	h.meta, h.nextSpace = next, next.NextSpace

	if err := h.recover(worldOpts); err != nil {
		return err
	}

	if err := h.openSessions(); err != nil {
		return err
	}

	return h.listen()
}

// openStorage opens the journal's storage and reports whether it holds nothing.
func (h *Server) openStorage() (bool, error) {
	files, err := journal.NewFileStorage(h.opts.JournalDir)
	if errors.Is(err, journal.ErrLocked) {
		return false, fmt.Errorf("%w (%s): one process serves a journal at a time: %w",
			ErrJournalInUse, h.opts.JournalDir, err)
	}

	if err != nil {
		return false, fmt.Errorf("host: open the journal directory: %w", err)
	}

	h.storage = files
	if h.opts.WrapStorage != nil {
		h.storage = h.opts.WrapStorage(h.storage)
	}

	h.storage = meteredStorage{Storage: h.storage, m: h.metrics}

	ctx, cancel := context.WithTimeout(context.Background(), journal.DefaultIOTimeout)
	defer cancel()

	segments, err := h.storage.Segments(ctx)
	if err != nil {
		return false, fmt.Errorf("host: list the journal's segments: %w", err)
	}

	snapshots, err := h.storage.Snapshots(ctx)
	if err != nil {
		return false, fmt.Errorf("host: list the journal's snapshots: %w", err)
	}

	return len(segments) == 0 && len(snapshots) == 0, nil
}

// nextMeta decides what host.json says from this start on: the genesis, the history and the
// stream epoch.
//
// A journal started from nothing is a new history with a genesis of its own, whatever host.json
// said before: the file may have outlived a journal that was wiped. A journal that has a log
// keeps the history and the genesis it has, and one whose host.json is gone is refused, because a
// history invented for it would be one its peers have never heard of.
func (h *Server) nextMeta(empty bool) (meta, error) {
	saved, hasMeta, err := readMeta(h.opts.JournalDir)
	if err != nil {
		return meta{}, err
	}

	// The stream epoch only ever grows, across wipes too: a client that kept one compares it. So
	// do the sequence space numbers, which cost nothing to keep.
	next := meta{StreamEpoch: nextStreamEpoch(saved.StreamEpoch, time.Now()), NextSpace: saved.NextSpace}
	configured := h.opts.Genesis

	switch {
	case empty:
		if next.History, err = newHistory(); err != nil {
			return meta{}, err
		}

		genesis := time.Now().UTC().Truncate(time.Millisecond)
		if !configured.IsZero() {
			genesis = configured.UTC()
		}

		next.Genesis = genesis.UnixNano()
	case !hasMeta:
		return meta{}, fmt.Errorf("%w (%s): restore the file, or start the shard on an empty directory",
			errNoMeta, h.opts.JournalDir)
	case !configured.IsZero() && configured.UnixNano() != saved.Genesis:
		return meta{}, fmt.Errorf(
			"host: the journal in %s was started with genesis %s and the configuration says %s: "+
				"a journal has one genesis for its whole life",
			h.opts.JournalDir, time.Unix(0, saved.Genesis).UTC().Format(time.RFC3339Nano),
			configured.UTC().Format(time.RFC3339Nano),
		)
	default:
		next.History, next.Genesis = saved.History, saved.Genesis
	}

	return next, nil
}

// recover opens the journal and recovers the shard from it.
func (h *Server) recover(worldOpts world.Options) error {
	var err error

	if h.simVersion, err = simVersion(&h.opts, h.world); err != nil {
		return err
	}

	storage := h.storage

	// What the session service remembered when the process before this one died is in the
	// journal: with the snapshot the recovery starts from, and in the replies of the ticks it runs
	// again. The recovery rebuilds it here, before there is a session service to give it to.
	h.memory = session.NewMemory(h.opts.Sessions.DedupeWindow)

	h.journal, err = journal.Open(storage, journal.Options{
		Catalog:       h.catalog,
		Lock:          h.opts.Lock,
		World:         worldOpts,
		ModuleConfig:  h.opts.moduleConfig(),
		SimVersion:    h.simVersion,
		SnapshotEvery: h.opts.SnapshotEvery,
		KeepSnapshots: h.opts.KeepSnapshots,
		Sync:          h.opts.Sync,
		SnapshotExtra: h.memory.AppendSnapshot,
		OnRecoveredSnapshot: func(tick world.TickNum, section []byte) {
			if err := h.memory.Restore(section); err != nil {
				// The memory is empty then, and Replay leaves it so, which is safe: every client is
				// told that its sequence space is gone.
				h.log.Error().Err(err).Uint64("tick", uint64(tick)).
					Msg("the snapshot's memory of the sessions' commands could not be read: it starts empty")
			}
		},
		OnRecoveredTick: h.memory.Replay,
		OnDurable:       h.wakeDurable,
		OnAbort: func(tick world.TickNum, err error) {
			h.metrics.tickAborts.Add(context.Background(), 1)
			h.log.Error().Err(err).Uint64("tick", uint64(tick)).Msg("a tick aborted: a system panicked")
		},
		OnError: func(err error) {
			h.log.Error().Err(err).Msg("the journal reported an error")
		},
	})
	if err != nil {
		return fmt.Errorf("host: open the journal: %w", err)
	}

	// The journal owns the storage from here, and closes it.
	h.storage = nil

	if h.recovery, err = h.journal.Recover(h.world); err != nil {
		if refused, ok := errors.AsType[*journal.SimVersionError](err); ok {
			return h.refuseHistory(refused)
		}

		return fmt.Errorf("host: recover the shard from the journal: %w", err)
	}

	h.logRecovery()

	if h.driver, err = journal.NewDriver(h.journal, h.world); err != nil {
		return fmt.Errorf("host: drive the shard: %w", err)
	}

	if h.builder, err = worldsync.NewBuilder(h.world, h.catalog); err != nil {
		return fmt.Errorf("host: build the replication of the shard: %w", err)
	}

	return nil
}

// refuseHistory is the error of a start on a journal whose history after its last snapshot
// another simulation version logged: another build, or this one under another configuration (its
// module configuration or outbox limits). It says how to go on: recover with that build and
// configuration, which a clean stop then checkpoints, and start this one; and, only when that
// build is gone, pin this one to the logged version, which is safe for that build itself or one
// whose simulation is unchanged, under the configuration that logged the history.
func (h *Server) refuseHistory(refused *journal.SimVersionError) error {
	pin := "the build that logged it did not record its simulation version, and no version can be pinned to it"
	if refused.Logged != [32]byte{} {
		pin = fmt.Sprintf("as a last resort, when that build is gone, start this one with WORLD_SIM_VERSION=%x, "+
			"the version that logged it, and the configuration that logged it: this build then replays that "+
			"history as its own, which is sound only if it is that build, or a build whose simulation is "+
			"unchanged from it (the same systems computing the same results); any other build, or other "+
			"outbox limits, serves outcomes the logged ones never had", refused.Logged)
	}

	return fmt.Errorf(
		"host: the journal in %s holds ticks another build of the game, or this build under another "+
			"configuration, logged after its last snapshot, which only that build and configuration may replay. "+
			"Recover with them: start that build on the directory and stop it with SIGINT or SIGTERM, which "+
			"writes a snapshot; then upgrade, starting this one. Otherwise, %s: %w",
		h.opts.JournalDir, pin, refused)
}

// logRecovery reports what the journal found: an operator reads a start that lost or reran
// something here.
func (h *Server) logRecovery() {
	rec := &h.recovery

	h.log.Info().
		Bool("fresh", rec.Fresh).
		Uint64("tick", uint64(rec.Tick)).
		Uint64("snapshot", uint64(rec.Snapshot)).
		Int("replayed", rec.Replayed).
		Int("verified", rec.Verified).
		Int("reconstructed", rec.Reconstructed).
		Int("unverified", rec.Unverified).
		Bool("rerun", rec.Rerun).
		Int("torn_bytes", rec.TornBytes).
		Bool("migrated", rec.Migrated).
		Hex("sim_version", h.simVersion[:]).
		Hex("snapshot_sim_version", rec.SnapshotVersion[:]).
		Int("skipped_snapshots", len(rec.SkippedSnapshots)).
		Int("remembered_identities", h.memory.Identities()).
		Uint64("history", h.meta.History).
		Uint64("stream_epoch", h.meta.StreamEpoch).
		Time("genesis", time.Unix(0, h.meta.Genesis).UTC()).
		Msg("the shard was recovered from its journal")

	for _, skipped := range rec.SkippedSnapshots {
		h.log.Warn().Err(skipped.Err).Uint64("tick", uint64(skipped.Tick)).Msg("a snapshot could not be used")
	}

	if rec.Unverified > 0 {
		h.log.Warn().Int("ticks", rec.Unverified).
			Msg("ticks written by another build were replayed without checking their digests")
	}

	if rec.Halt != nil {
		// The tick that could not run is skipped, with its inputs: the shard goes on from the tick
		// before it.
		h.metrics.halts.Add(context.Background(), 1, h.metrics.haltRecovery)
		h.log.Error().Uint64("tick", uint64(rec.Halt.Tick)).Int("inputs", len(rec.Halt.Inputs)).
			Msg("the last tick in the journal aborted twice: its inputs are dropped and the shard goes on")
	}
}

// openSessions builds the session service.
// openAuth resolves the player identity provider before the journal is touched.
// Only a provider constructed here belongs to this server.
func (h *Server) openAuth() error {
	if h.opts.Authenticator != nil {
		return nil
	}

	switch h.opts.AuthMode {
	case session.AuthModeDev:
		h.opts.Authenticator = session.DevAuthenticator{}
	case session.AuthModeArgus:
		argus, err := session.NewArgusAuthenticator(h.opts.ArgusAuthURL, h.opts.ArgusAuthGameID, h.log)
		if err != nil {
			return fmt.Errorf("host: %w", err)
		}

		h.auth, h.opts.Authenticator = argus, argus
	case session.AuthModeUndefined:
		fallthrough
	default:
		return errors.New("host: no authenticator: set Options.Authenticator or Options.AuthMode")
	}

	return nil
}

func (h *Server) openSessions() error {
	interceptor, err := h.rpcTelemetry()
	if err != nil {
		return err
	}

	sessions := h.opts.Sessions
	sessions.Catalog = h.catalog
	sessions.Builder = h.builder
	sessions.Authenticator = h.opts.Authenticator
	sessions.StreamEpoch = h.meta.StreamEpoch
	sessions.History = h.meta.History
	sessions.Memory = h.memory
	sessions.ReserveSpaces = h.reserveSpaces
	sessions.TickRate = h.opts.TickRate

	sessions.Notices = session.HasModule(h.world.Schema())
	if h.opts.Interest != nil {
		sessions.Interest = func(world.Identity) worldsync.Interest { return h.opts.Interest(h.world) }
	}

	sessions.Interceptors = append([]connect.Interceptor{interceptor}, sessions.Interceptors...)
	sessions.Log = h.log

	if h.sessions, err = session.New(sessions); err != nil {
		return fmt.Errorf("host: %w", err)
	}

	if err := h.metrics.observe(h.opts.MeterProvider, h.sessions, h.journal); err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.Handle(h.sessions.Handler())
	mux.HandleFunc("GET /livez", h.health.probe)
	mux.HandleFunc("GET /readyz", h.health.probe)

	h.server = session.NewHTTPServer(mux)
	h.openManagement(interceptor)

	return nil
}

// reserveSpaces reserves the next block of sequence space numbers for the session service: it
// records in host.json that they are taken, durably, and only then returns them. A number a
// client was told is therefore never handed out again, whenever the process dies. The session
// service calls it from a handler's goroutine, never from the tick loop.
//
// The block starts at from when the file's record is below it: from is above every number the
// recovered memory holds, and a file that an older build rewrote, or that was put back from a
// copy, may say less than the journal does.
func (h *Server) reserveSpaces(from uint32) (uint32, uint32, error) {
	h.spaceMu.Lock()
	defer h.spaceMu.Unlock()

	first := max(h.nextSpace, uint64(from), 1)
	if first+spaceBlock > session.MaxSpace+1 {
		return 0, 0, errors.New("host: the journal has handed out every sequence space number there is")
	}

	// Everything else in the file is what this start wrote, and never changes while it runs.
	next := h.meta
	next.NextSpace = first + spaceBlock

	if err := writeMeta(h.opts.JournalDir, next); err != nil {
		return 0, 0, err
	}

	h.nextSpace = next.NextSpace

	return uint32(first), spaceBlock, nil
}

// rpcTelemetry returns the interceptor that records the RPCs' spans and metrics, with the host's
// providers. The peer's address and port stay out of them, which is the interceptor's default: a
// shard's clients come and go, and a metric series for each of their ports would be a series for
// every connection there has been.
func (h *Server) rpcTelemetry() (connect.Interceptor, error) {
	var options []otelconnect.Option

	if h.opts.MeterProvider != nil {
		options = append(options, otelconnect.WithMeterProvider(h.opts.MeterProvider))
	}

	if h.opts.TracerProvider != nil {
		options = append(options, otelconnect.WithTracerProvider(h.opts.TracerProvider))
	}

	interceptor, err := otelconnect.NewInterceptor(options...)
	if err != nil {
		return nil, fmt.Errorf("host: create the telemetry interceptor: %w", err)
	}

	return interceptor, nil
}

func (h *Server) listen() error {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", h.opts.Listen)
	if err != nil {
		return fmt.Errorf("host: listen on %s: %w", h.opts.Listen, err)
	}

	h.listener = listener

	return h.listenManagement()
}

// Addr returns the address the shard listens on, which is how a caller that asked for port 0
// learns the port.
func (h *Server) Addr() net.Addr {
	return h.listener.Addr()
}

// Catalog returns the shard's bound wire catalog. It is immutable.
func (h *Server) Catalog() *wire.Catalog {
	return h.catalog
}

// SessionStats returns the session service's counters since this start.
func (h *Server) SessionStats() session.Stats {
	return h.sessions.Stats()
}

// Goodbyes returns what became of the goodbyes the session service said since this start: see
// session.GoodbyeStats.
func (h *Server) Goodbyes() session.GoodbyeStats {
	return h.sessions.Goodbyes()
}

// StreamEpoch returns the stream epoch of this start.
func (h *Server) StreamEpoch() uint64 {
	return h.meta.StreamEpoch
}

// History returns the name of the journal's history: see Link.
func (h *Server) History() uint64 {
	return h.meta.History
}

// Recovery returns what the journal found when the shard was booted.
func (h *Server) Recovery() journal.Recovery {
	return h.recovery
}

// SimVersion returns the simulation version the journal records for this binary: Options.SimVersion,
// or the one derived from the executable.
func (h *Server) SimVersion() [32]byte {
	return h.simVersion
}

// Serve serves the shard and ticks it until ctx ends, then shuts it down cleanly. It returns nil
// after a clean stop. It returns the error that stopped the shard otherwise: a tick that aborted
// twice, which matches world.ErrShardHalted, a journal that failed, a link that could not
// recover. A host is served once.
func (h *Server) Serve(ctx context.Context) error {
	return h.serve(ctx, serveOutput{})
}

func (h *Server) serve(ctx context.Context, out serveOutput) error {
	if !h.lifecycle.CompareAndSwap(serverBooted, serverServing) {
		if h.lifecycle.Load() == serverClosed {
			return errors.New("host: the shard is closed")
		}

		return errors.New("host: the shard is already served")
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	h.health.start, h.health.done = time.Now(), ctx.Done()
	serverDone := make(chan error, 1)

	go func() { serverDone <- h.server.Serve(h.listener) }()

	h.serveManagement()

	loopDone := make(chan error, 1)

	first := make(chan struct{})
	go func() { loopDone <- h.run(ctx, first) }()

	var err error

	for {
		select {
		case <-first:
			// Output belongs to the serving goroutine. A slow log or pipe
			// must never hold the simulation between two ticks.
			first = nil

			if ctx.Err() != nil {
				continue
			}

			if err = h.announce(out); err == nil {
				continue
			}

			cancel()

			err = errors.Join(err, <-loopDone)
		case err = <-loopDone:
		case serverErr := <-serverDone:
			// Nothing has closed the HTTP server yet.
			cancel()

			err = errors.Join(fmt.Errorf("host: the HTTP server stopped: %w", serverErr), <-loopDone)
		}

		break
	}

	if err != nil {
		h.log.Error().Err(err).Msg("the tick loop stopped")
	}

	return errors.Join(err, h.shutdown())
}

func (h *Server) announce(out serveOutput) error {
	if out.ready != nil {
		if err := h.reportReady(out); err != nil {
			return err
		}
	}

	line := h.log.Info().Str("address", h.Addr().String())
	if management := h.ManagementAddr(); management != nil {
		line.Str("management_address", management.String())
	}

	line.Int("tick_rate", h.opts.TickRate).Uint64("tick", uint64(h.recovery.Tick)).Msg("the shard is serving")

	return nil
}

// shutdown ends the sessions, the server and the journal, once the tick loop has stopped.
//
// Options.ShutdownTimeout is split so that no step can spend another's time: see
// shutdownBudget.
func (h *Server) shutdown() error {
	budget := h.opts.shutdownBudget()

	// The sessions and the HTTP server share the drain. The sessions are cut off a teardown
	// before its end, which leaves the server time to close their connections.
	drain, cancelDrain := context.WithTimeout(context.Background(), budget.drain)
	defer cancelDrain()

	sessions, cancelSessions := context.WithTimeout(drain, budget.drain-budget.teardown)
	defer cancelSessions()

	var errs []error

	// The operators' services have nothing left to do once the loop has stopped. The management
	// listener stops beside the rest, within a teardown, and takes none of the sessions' time.
	managementStopped := h.stopManagement(budget.teardown)

	// The sessions first: each gets the frames still queued for it, and then the end of its
	// stream. The server can only shut down once they are gone.
	if err := h.sessions.Shutdown(sessions); err != nil {
		errs = append(errs, err)
	}

	// Keep a brief grace window for closing HTTP connections even when session teardown
	// consumed the drain budget under a short ShutdownTimeout.
	httpCtx := drain
	if drain.Err() != nil {
		var cancelHTTP context.CancelFunc

		httpCtx, cancelHTTP = context.WithTimeout(context.Background(), min(budget.teardown, time.Second))
		defer cancelHTTP()
	}

	if err := h.server.Shutdown(httpCtx); err != nil {
		errs = append(errs, fmt.Errorf("host: shut the HTTP server down: %w", err), h.server.Close())
	}

	// The last snapshot, so that the next start has nothing to replay. Its context starts now:
	// however long the drain took, the journal has the whole of its own budget.
	closing, cancelClosing := context.WithTimeout(context.Background(), budget.journal)
	defer cancelClosing()

	if err := h.driver.Close(closing); err != nil && !errors.Is(err, world.ErrShardHalted) {
		errs = append(errs, fmt.Errorf("host: close the journal: %w", err))
	}

	h.driver, h.journal = nil, nil

	managementStopped()

	errs = append(errs, h.release())

	if err := errors.Join(errs...); err != nil {
		return err
	}

	h.log.Info().Uint64("tick", uint64(h.world.TickNum())).Msg("the shard stopped cleanly")

	return nil
}

// Close releases what a host that was booted and never served holds. Serve does the same when it
// returns.
func (h *Server) Close() error {
	if !h.lifecycle.CompareAndSwap(serverBooted, serverClosed) {
		if h.lifecycle.Load() == serverClosed {
			return nil
		}

		return errors.New("host: the shard is served: end Serve's context instead")
	}

	return h.release()
}

// release gives up everything boot acquired and shutdown has not already closed.
func (h *Server) release() error {
	h.lifecycle.Store(serverClosed)

	var errs []error

	if h.listener != nil {
		// Closing a listener the server has already closed is the usual case after Serve.
		if err := h.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}

	if h.managementListener != nil {
		if err := h.managementListener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}

	if h.auth != nil {
		h.auth.Close()
	}

	if h.metrics != nil {
		h.metrics.close()
	}

	if h.journal != nil {
		ctx, cancel := context.WithTimeout(context.Background(), h.opts.ShutdownTimeout)
		errs = append(errs, h.journal.Close(ctx))

		cancel()
	}

	if h.storage != nil {
		errs = append(errs, h.storage.Close())
	}

	return errors.Join(errs...)
}
