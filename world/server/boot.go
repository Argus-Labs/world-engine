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
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/snapshot"
	worldsync "github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// Recovery reports what boot found in the snapshot directory.
type Recovery struct {
	// Fresh is true when the shard started from an empty snapshot directory (tick 0).
	Fresh bool
	// Tick is the tick the world starts at (0 on a fresh shard, Snapshot otherwise).
	Tick world.TickNum
	// Snapshot is the tick of the restored snapshot, or 0 when Fresh.
	Snapshot world.TickNum
	// SameSchema is true when the restored snapshot's schema hash matches this build's lock.
	SameSchema bool
	// Newer is true when a snapshot from a newer schema revision was restored under
	// Options.AllowNewerSnapshot.
	Newer bool
	// SkippedSnapshots lists corrupt newer snapshots passed over while falling back to an older
	// valid snapshot.
	SkippedSnapshots []error
	// Halt is the matching halt record loaded from halt.json when recovering from a panic, or nil.
	Halt *snapshot.HaltRecord
}

func (h *Server) boot(factory world.Factory) error {
	if err := h.openAuth(); err != nil {
		return err
	}

	var err error

	if h.metrics, err = newMetrics(h.opts.MeterProvider, h.opts.TracerProvider); err != nil {
		return err
	}

	// Lock the snapshot directory first so nothing in it (host.json, snapshots, halt.json) is read
	// or written beside another host.
	if h.dirLock, err = lockSnapshotDir(h.opts.SnapshotDir); err != nil {
		return err
	}

	ticks, err := snapshot.Ticks(h.opts.SnapshotDir)
	if err != nil {
		return fmt.Errorf("host: inspect the snapshot directory: %w", err)
	}

	hasSnapshots := len(ticks) > 0

	// Check whether a tick-0 halt record exists (a fresh shard panicked on tick 1 before any
	// snapshot was written) so we preserve host.json's history and genesis across the recovery.
	var hasTick0Halt bool

	if !hasSnapshots {
		rec, ok, err := snapshot.ReadHalt(h.opts.SnapshotDir)
		if err != nil {
			return fmt.Errorf("host: read halt record: %w", err)
		}

		hasTick0Halt = ok && rec.SnapshotTick == 0
	}

	next, err := h.nextMeta(!hasSnapshots && !hasTick0Halt)
	if err != nil {
		return err
	}

	h.observer = newObserver(h.metrics)

	worldOpts := h.opts.worldOptions(time.Unix(0, next.Genesis).UTC())
	worldOpts.Log = shardLog(h.log)
	worldOpts.Observer = h.observer

	h.world, h.catalog, err = buildWorld(worldOpts, &h.opts, factory)
	if err != nil {
		return err
	}

	h.world.SetStreamEpoch(next.StreamEpoch)

	if err := h.recover(hasSnapshots, next.StreamEpoch); err != nil {
		return err
	}

	// Persist host.json (with bumped stream_epoch) and fsync before starting the writer or serving
	// any traffic.
	if err := writeMeta(h.opts.SnapshotDir, next); err != nil {
		return err
	}

	h.meta, h.nextSpace = next, next.NextSpace

	if err := h.openWriter(); err != nil {
		return err
	}

	if h.builder, err = worldsync.NewBuilder(h.world, h.catalog); err != nil {
		return fmt.Errorf("host: build the replication of the shard: %w", err)
	}

	if err := h.openSessions(); err != nil {
		return err
	}

	if err := h.listen(); err != nil {
		return err
	}

	h.logRecovery()

	return nil
}

// buildWorld constructs the world, extracts its snapshotter names, binds the wire catalog strictly
// against Lock + Codecs (or validates a caller-supplied Catalog), and binds codecs onto the world.
func buildWorld(config world.Options, opts *Options, factory world.Factory) (*world.World, *wire.Catalog, error) {
	if factory == nil {
		return nil, nil, errors.New("host: build the shard: nil game factory")
	}

	sim, err := world.New(factory, config)
	if err != nil {
		return nil, nil, fmt.Errorf("host: build the shard: %w", err)
	}

	catalog, err := bindCatalog(sim, opts)
	if err != nil {
		return nil, nil, errors.Join(err, sim.Close())
	}

	if err := sim.BindCodecs(catalog.Codecs()); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("host: bind codecs: %w", err), sim.Close())
	}

	return sim, catalog, nil
}

func bindCatalog(sim *world.World, opts *Options) (*wire.Catalog, error) {
	if opts.Catalog != nil {
		for _, entry := range sim.Schema() {
			if _, ok := opts.Catalog.ByName(entry.Name); !ok {
				return nil, fmt.Errorf("host: supplied wire catalog is missing %q", entry.Name)
			}
		}

		return opts.Catalog, nil
	}

	view := sim.View()

	var snapshotters []string
	if n := view.Customs(); n > 0 {
		snapshotters = make([]string, n)
		for i := range n {
			snapshotters[i] = view.Custom(i).Name()
		}
	}

	catalog, err := wire.BindText(
		sim.Schema(),
		opts.Lock,
		wire.WithCodecs(opts.Codecs...),
		wire.WithSnapshotters(snapshotters...),
	)
	if err != nil {
		return nil, fmt.Errorf("host: the shard's schema does not match its wire lock: %w", err)
	}

	return catalog, nil
}

// nextMeta decides what host.json says from this start on: the genesis, the history and the
// stream epoch.
//
// A fresh directory (no snapshots and no tick-0 halt record) gets a new history and genesis, even
// if an older host.json outlived wiped snapshots. A directory with snapshots keeps its history
// and genesis, and refuses to start if host.json is missing.
func (h *Server) nextMeta(fresh bool) (meta, error) {
	saved, hasMeta, err := readMeta(h.opts.SnapshotDir)
	if err != nil {
		return meta{}, err
	}

	// StreamEpoch and NextSpace only ever grow, even across wipes.
	next := meta{StreamEpoch: nextStreamEpoch(saved.StreamEpoch, time.Now()), NextSpace: saved.NextSpace}
	configured := h.opts.Genesis

	switch {
	case fresh:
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
			errNoMeta, h.opts.SnapshotDir)
	case !configured.IsZero() && configured.UnixNano() != saved.Genesis:
		return meta{}, fmt.Errorf(
			"host: the snapshot directory %s was started with genesis %s and the configuration says %s: "+
				"a snapshot history has one genesis for its whole life",
			h.opts.SnapshotDir, time.Unix(0, saved.Genesis).UTC().Format(time.RFC3339Nano),
			configured.UTC().Format(time.RFC3339Nano),
		)
	default:
		next.History, next.Genesis = saved.History, saved.Genesis
	}

	return next, nil
}

// recover loads the latest valid snapshot (if any), restores session.Memory and world state,
// re-applies the new stream epoch, and checks halt.json for crash-loop protection and input
// poisoning.
func (h *Server) recover(hasSnapshots bool, streamEpoch uint64) error {
	h.memory = session.NewMemory(h.opts.Sessions.DedupeWindow)

	var snapTick world.TickNum

	if hasSnapshots {
		var err error
		if snapTick, err = h.loadSnapshot(streamEpoch); err != nil {
			return err
		}
	} else {
		h.recovery = Recovery{Fresh: true}
	}

	return h.checkHaltRecord(snapTick)
}

func (h *Server) loadSnapshot(streamEpoch uint64) (world.TickNum, error) {
	file, err := snapshot.Latest(h.opts.SnapshotDir)
	if err != nil {
		return 0, fmt.Errorf("host: read latest snapshot: %w", err)
	}

	var decodeOpts []snapshot.Option
	if h.opts.AllowNewerSnapshot {
		decodeOpts = append(decodeOpts, snapshot.AllowNewer())
	}

	snap, err := snapshot.Decode(file.Data, h.catalog, decodeOpts...)
	if err != nil {
		return 0, fmt.Errorf("host: decode snapshot at tick %d: %w", file.Tick, err)
	}

	if mem := snap.SessionMemory(); len(mem) > 0 {
		if err := h.memory.Restore(mem); err != nil {
			// Empty memory is safe: every returning client learns its sequence space is gone.
			h.log.Error().Err(err).Uint64("tick", uint64(snap.Tick())).
				Msg("the snapshot's memory of the sessions' commands could not be read: it starts empty")
		}
	}

	if err := h.world.Load(snap); err != nil {
		return 0, fmt.Errorf("host: load snapshot at tick %d: %w", snap.Tick(), err)
	}

	// World.Load restores the snapshot's stream epoch; bump back to this boot's new stream epoch
	// so post-restore durable posts mint IDs in the new epoch while restored pending entries keep
	// their original IDs.
	h.world.SetStreamEpoch(streamEpoch)

	snapTick := snap.Tick()
	h.recovery = Recovery{
		Fresh:            false,
		Tick:             snapTick,
		Snapshot:         snapTick,
		SameSchema:       snap.SameSchema(),
		Newer:            snap.Newer(),
		SkippedSnapshots: file.Skipped,
	}

	return snapTick, nil
}

func (h *Server) checkHaltRecord(snapTick world.TickNum) error {
	haltRec, hasHalt, err := snapshot.CheckHalt(h.opts.SnapshotDir, snapTick, h.opts.MaxHaltsPerSnapshot)
	if err != nil {
		if errors.Is(err, snapshot.ErrCrashLoop) {
			h.metrics.halts.Add(context.Background(), 1, h.metrics.haltCrashLoop)
			h.log.Error().Err(err).
				Uint64("snapshot_tick", uint64(haltRec.SnapshotTick)).
				Uint64("fatal_tick", uint64(haltRec.FatalTick)).
				Int("halt_count", haltRec.HaltCount).
				Msg("the shard refused to start: crash-loop breaker tripped")
		}

		return fmt.Errorf("host: check halt record: %w", err)
	}

	if hasHalt {
		rec := haltRec
		h.recovery.Halt = &rec

		for _, cmd := range rec.CommandSeqs {
			h.memory.Poison(cmd.Identity, cmd.Space, cmd.Seq)
		}

		h.poisoned = rec.LinkMsgIDs
	}

	return nil
}

// openWriter starts the async snapshot writer (wrapped with gatedWriter when BeforeSnapshotWrite
// is configured by tests).
func (h *Server) openWriter() error {
	h.snapshots = newSnapshotTracker()
	h.durableTick.Store(uint64(h.recovery.Snapshot))

	inner, err := snapshot.NewWriter(snapshot.WriterOptions{
		Dir:     h.opts.SnapshotDir,
		Retain:  h.opts.KeepSnapshots,
		Durable: h.onSnapshotDurable,
		Failed:  h.onSnapshotFailed,
	})
	if err != nil {
		return fmt.Errorf("host: start snapshot writer: %w", err)
	}

	if h.opts.BeforeSnapshotWrite != nil {
		h.writer = newGatedWriter(inner, h.opts.BeforeSnapshotWrite, h.onSnapshotFailed)
	} else {
		h.writer = inner
	}

	return nil
}

func (h *Server) onSnapshotDurable(through world.TickNum) {
	if meta, ok := h.snapshots.durable(through); ok {
		ctx := context.Background()
		h.metrics.snapshotTime.Record(ctx, time.Since(meta.submittedAt).Seconds())
		h.metrics.snapshotSize.Record(ctx, meta.size)
	}

	for {
		cur := h.durableTick.Load()
		if uint64(through) <= cur {
			break
		}

		if h.durableTick.CompareAndSwap(cur, uint64(through)) {
			break
		}
	}

	h.wakeLoop()
}

func (h *Server) onSnapshotFailed(err error) {
	h.log.Error().Err(err).Msg("the snapshot writer failed")

	h.writerErrMu.Lock()
	if h.writerErr == nil {
		h.writerErr = err
	}
	h.writerErrMu.Unlock()

	h.wakeLoop()
}

func (h *Server) writerError() error {
	h.writerErrMu.Lock()
	err := h.writerErr
	h.writerErrMu.Unlock()

	return err
}

// logRecovery reports what boot found in the snapshot directory.
func (h *Server) logRecovery() {
	rec := &h.recovery

	h.log.Info().
		Bool("fresh", rec.Fresh).
		Uint64("tick", uint64(rec.Tick)).
		Uint64("snapshot", uint64(rec.Snapshot)).
		Bool("same_schema", rec.SameSchema).
		Bool("newer_snapshot", rec.Newer).
		Int("skipped_snapshots", len(rec.SkippedSnapshots)).
		Int("remembered_identities", h.memory.Identities()).
		Uint64("history", h.meta.History).
		Uint64("stream_epoch", h.meta.StreamEpoch).
		Time("genesis", time.Unix(0, h.meta.Genesis).UTC()).
		Msg("the shard was recovered from snapshots")

	for _, skipped := range rec.SkippedSnapshots {
		h.log.Warn().Err(skipped).Msg("a corrupt snapshot was skipped")
	}

	if rec.Halt != nil {
		h.log.Warn().
			Uint64("snapshot_tick", uint64(rec.Halt.SnapshotTick)).
			Uint64("fatal_tick", uint64(rec.Halt.FatalTick)).
			Int("halt_count", rec.Halt.HaltCount).
			Int("poisoned_commands", len(rec.Halt.CommandSeqs)).
			Int("poisoned_link_messages", len(rec.Halt.LinkMsgIDs)).
			Str("phase", rec.Halt.Phase).
			Msg("recovering after a panic: poisoning fatal inputs from halt.json")
	}
}

// openAuth resolves the player identity provider before the snapshot directory is touched.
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

	sessions := h.opts.Sessions
	sessions.Catalog = h.catalog
	sessions.Builder = h.builder
	sessions.Authenticator = h.opts.Authenticator
	sessions.StreamEpoch = h.meta.StreamEpoch
	sessions.History = h.meta.History
	sessions.Memory = h.memory
	sessions.ReserveSpaces = h.reserveSpaces
	sessions.TickRate = h.opts.TickRate

	sessions.Notices = session.HasSignals(h.world.Schema())
	if h.opts.Interest != nil {
		sessions.Interest = func(world.Identity) worldsync.Interest { return h.opts.Interest(h.world) }
	}

	sessions.Interceptors = append([]connect.Interceptor{interceptor}, sessions.Interceptors...)
	sessions.Log = h.log

	if h.sessions, err = session.New(sessions); err != nil {
		return fmt.Errorf("host: %w", err)
	}

	if err := h.metrics.observe(h.opts.MeterProvider, h.sessions); err != nil {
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
func (h *Server) reserveSpaces(from uint32) (uint32, uint32, error) {
	h.spaceMu.Lock()
	defer h.spaceMu.Unlock()

	first := max(h.nextSpace, uint64(from), 1)
	if first+spaceBlock > session.MaxSpace+1 {
		return 0, 0, errors.New("host: the shard has handed out every sequence space number there is")
	}

	next := h.meta
	next.NextSpace = first + spaceBlock

	if err := writeMeta(h.opts.SnapshotDir, next); err != nil {
		return 0, 0, err
	}

	h.nextSpace = next.NextSpace

	return uint32(first), spaceBlock, nil
}

// rpcTelemetry returns the interceptor that records the RPCs' spans and metrics, with the host's
// providers.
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
	h.addr = listener.Addr()

	return h.listenManagement()
}
