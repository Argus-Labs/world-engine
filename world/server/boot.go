package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/journal"
	"github.com/argus-labs/world-engine/world/session"
	worldsync "github.com/argus-labs/world-engine/world/sync"
)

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

// openSessions builds the session service.
func (h *Server) openSessions() error {
	interceptor, err := h.rpcTelemetry()
	if err != nil {
		return err
	}

	budget := h.opts.shutdownBudget()

	sessions := h.opts.Sessions
	sessions.TeardownGrace = budget.teardownGrace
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
