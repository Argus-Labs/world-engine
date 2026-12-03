// Package cardinal runs a World Engine game shard. A World holds the game's ECS state and runs its
// registered systems once per tick. It accepts commands from clients, delivers events to them,
// exchanges commands with other shards, and snapshots its state. Tests drive it with the TestWorld,
// RunDST and RunE2E harnesses in package cardinaltest.
package cardinal

import (
	"context"
	"os/signal"
	"reflect"
	"syscall"
	"time"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/argus-labs/world-engine/pkg/micro"
	"github.com/argus-labs/world-engine/pkg/telemetry"
	"github.com/argus-labs/world-engine/pkg/telemetry/trace"
	"github.com/rotisserie/eris"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"
)

const addressService = ":8080"

// ErrWorldStarted is the panic value of every Register* / AddSystem method once init has run the
// first system. Registration mutates tables that systems read (component stores, command queues,
// event and system event registries), so it must finish before StartGame and cannot happen inside
// a system. This is a plain panic, not assert.That, so it also fires in release builds.
var ErrWorldStarted = eris.New(
	"cannot register after the world has started; register before StartGame and outside systems")

// World contains the game state and is the main Cardinal API.
type World struct {
	state           *ecsState             // Entity table and component stores
	initialized     bool                  // True once Init systems have run; reset to false by resetECS
	systems         [4][]systemMetadata   // Systems for each phase (PreUpdate, Update, PostUpdate, Init)
	systemEvents    systemEventManager    // Intra-tick system event queues
	commands        commandManager        // Commands for systems
	events          eventManager          // Events and event handlers
	address         *micro.ServiceAddress // NATS address
	service         *service              // ConnectRPC client service
	snapshotStorage snapshot.Storage      // Snapshot reader
	snapshotWriter  snapshot.Writer       // Snapshot writer
	debug           *debugModule          // Debug tools and services
	currentTick     Tick                  // Current tick
	traceCtx        context.Context       // Trace context of the running system, else of the current tick or init
	options         WorldOptions          // World options
	tel             telemetry.Telemetry   // Logs and traces
	metrics         *worldMetrics         // Tick, command and event metrics; nil records nothing

	eventTypes         map[reflect.Type]registeredEventMeta // Registered events, with static names and metric attrs
	eventNames         map[string]reflect.Type              // Static event wire name -> Go type (collision guard)
	commandSenders     map[string]Senders                   // Optional sender policy per command name
	rejectEvent        Event[CommandRejected]               // Registered lazily when any command declares Senders
	idempotentCommands map[string]struct{}                  // Names of command types that embed Idempotent
	judged             commandMemory                        // Judged command IDs per player; saved in snapshots
	remoteCommands     map[reflect.Type]remoteCommandMeta   // Outgoing inter-shard commands registered for auto-wiring
	started            bool                                 // Set by init; Register* / AddSystem panic afterwards

	systemEventTap func(name string, payload any) // Sees each emitted system event; set only by TestWorld
}

// newBareWorld returns a minimal World with only ECS state and system events initialized, for
// package-internal ECS unit tests that don't need telemetry, services, or snapshots.
func newBareWorld() *World {
	return &World{
		state:        newECSState(),
		systemEvents: newSystemEventManager(),
	}
}

// NewWorld creates a game world with the specified options.
func NewWorld(opts WorldOptions) (*World, error) {
	// Read and validate options.
	envs, err := loadWorldOptionsEnv()
	if err != nil {
		return nil, eris.Wrap(err, "failed to load world options env vars")
	}

	options := newDefaultWorldOptions()
	options.apply(envs.toOptions())
	options.apply(opts)
	options.apply(WorldOptions{TickRate: float64(envs.TickRate)}) // CARDINAL_TICK_RATE wins; see worldOptionsEnv

	if err := options.validate(); err != nil {
		return nil, eris.Wrap(err, "invalid world options")
	}

	// Initialize telemetry.
	tel, err := telemetry.New(telemetry.Options{
		ServiceName:           "cardinal",
		SentryTags:            options.getSentryTags(),
		PosthogDistinctID:     options.Project,
		PosthogBaseProperties: options.getPosthogBaseProperties(),
	})
	if err != nil {
		return nil, eris.Wrap(err, "failed to initialize telemetry")
	}
	defer tel.RecoverAndFlush(true)

	metrics, err := newWorldMetrics(options.tickInterval())
	if err != nil {
		return nil, err
	}

	world := &World{
		state:        newECSState(),
		systemEvents: newSystemEventManager(),
		commands:     newCommandManager(),
		events:       newEventManager(1024),
		address:      micro.GetAddress(options.Project, options.ShardID),
		currentTick:  Tick{height: 0},
		traceCtx:     context.Background(),
		options:      options,
		tel:          tel,
		metrics:      metrics,
	}

	// Create the ConnectRPC client service.
	world.service = newService(world, options.AuthMode, options.ArgusAuthURL)

	// Connect event handlers to service publishers.
	world.events.registerHandler(eventKindDefault, world.service.publishDefaultEvent)
	world.events.registerHandler(eventKindInterShardCommand, world.service.publishInterShardCommand)

	// Initialize snapshot storage.
	switch options.SnapshotStorageType {
	case snapshot.StorageTypeJetStream:
		snapshotJS, err := snapshot.NewJetStreamStorage(snapshot.JetStreamStorageOptions{
			Logger:     tel.GetLogger("snapshot"),
			Address:    world.address,
			NATSConfig: options.NATSConfig,
		})
		if err != nil {
			return nil, eris.Wrap(err, "failed to create jetstream snapshot storage")
		}

		world.snapshotStorage = snapshotJS
	case snapshot.StorageTypeS3:
		snapshotS3, err := snapshot.NewS3Storage(snapshot.S3StorageOptions{
			Logger:  tel.GetLogger("snapshot"),
			Address: world.address,
		})
		if err != nil {
			return nil, eris.Wrap(err, "failed to create S3 snapshot storage")
		}

		world.snapshotStorage = snapshotS3
	case snapshot.StorageTypeNop:
		world.snapshotStorage = snapshot.NewNopStorage()
	case snapshot.StorageTypeUndefined:
		fallthrough
	default:
		panic("unreachable")
	}

	// Write snapshots synchronously until StartGame starts the asynchronous writer.
	world.snapshotWriter = snapshot.NewSyncWriter(world.snapshotStorage, tel.GetLogger("snapshot"))

	// Create the optional debug module.
	if *options.Debug {
		world.debug = newDebugModule(world)
	}

	return world, nil
}

func (w *World) initECS() {
	assert.That(!w.initialized, "initECS called when world is already initialized")

	w.state.beginTick()
	defer w.state.endTick()

	for _, system := range w.systems[Init] {
		system.fn()
	}

	w.initialized = true
}

func (w *World) tickECS() {
	assert.That(w.initialized, "tickECS called before initialization")

	w.state.beginTick()
	defer w.state.endTick()
	defer w.systemEvents.clear()

	for _, phase := range []Phase{PreUpdate, Update, PostUpdate} {
		for _, system := range w.systems[phase] {
			system.fn()
		}
	}
}

func (w *World) resetECS() {
	w.state.reset()
	w.systemEvents.clear()
	w.initialized = false
}

// StartGame runs the game until the process receives a stop signal.
func (w *World) StartGame() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Move snapshot writes off the tick goroutine.
	w.snapshotWriter.Stop(context.Background())
	w.snapshotWriter = snapshot.NewAsyncWriter(w.snapshotStorage, &w.tel)

	defer w.shutdown()
	defer w.tel.RecoverAndFlush(true)

	// Start the NATS connection and ConnectRPC service.
	if err := w.service.init(addressService); err != nil {
		panic(eris.Wrap(err, "failed to initialize service"))
	}

	w.tel.CaptureEvent(ctx, "Start Game", nil)

	if err := w.run(ctx); err != nil {
		w.tel.CaptureException(ctx, err)
		w.tel.Logger.Error().Err(err).Msg("failed running world")
	}
}

func (w *World) run(ctx context.Context) error {
	// Initialize the world and run initialization systems.
	w.init()
	w.commands.setClosed(false)

	if err := w.restore(ctx); err != nil {
		return eris.Wrap(err, "failed to restore state from snapshot")
	}

	logger := w.tel.GetLogger("shard")
	logger.Info().Msg("starting core shard loop")

	ticker := time.NewTicker(w.options.tickInterval())
	defer ticker.Stop()

	// A single select listens on every control channel regardless of pause state. This
	// prevents a handler send from becoming unreachable after a state transition (which
	// caused uncancellable hangs and late out-of-band Step/Reset fulfillment). The isPaused
	// guards inside the step/reset/ticker arms ensure stale requests that arrive while the
	// world is running are NACKed (reply channel closed) instead of mutating state.
	for {
		select {
		case <-ticker.C:
			if !w.debug.isPaused() {
				w.Tick(time.Now())
			}
		case replyCh := <-w.debug.pauseChan():
			w.debug.setPaused(true)

			replyCh <- w.currentTick.height
		case <-w.debug.resumeChan():
			if w.debug.isPaused() {
				w.debug.setPaused(false)
			}
		case replyCh := <-w.debug.stepChan():
			if !w.debug.isPaused() {
				close(replyCh)
				continue
			}

			w.Tick(time.Now())

			replyCh <- w.currentTick.height
		case replyCh := <-w.debug.resetChan():
			if !w.debug.isPaused() {
				close(replyCh)
				continue
			}

			w.reset()

			// Persist the reset state now. Shutdown writes nothing at height 0, so a world stopped
			// before its next tick would otherwise restart from the pre-reset snapshot.
			data := w.encodeSnapshot(labelBeforeTickZero, w.currentTick.timestamp)
			w.snapshotWriter.Write(labelBeforeTickZero, data)

			replyCh <- struct{}{}
		case <-ctx.Done():
			w.stop()

			return ctx.Err()
		}
	}
}

// stop ends the run loop on shutdown: it stops taking commands, runs the ones already acknowledged,
// and writes the final snapshot.
func (w *World) stop() {
	// Stop taking commands, then tick once more if any are queued, so every command the
	// shard acknowledged runs and lands in the final snapshot. A paused world stays paused;
	// its queued commands are dropped, as on a crash.
	w.commands.setClosed(true)

	if !w.debug.isPaused() && w.commands.pending() > 0 {
		w.Tick(time.Now())
	}

	// Capture only on normal shutdown, between ticks. A defer would also capture
	// partially mutated state while unwinding a panic and overwrite the good snapshot.
	if w.currentTick.height > 0 {
		// Label the last completed tick, matching regular snapshots and restore's +1.
		label := w.currentTick.height - 1
		w.snapshotWriter.Write(label, w.encodeSnapshot(label, time.Now()))
	}
}

// Init runs Init-phase systems once and closes registration, enabling headless Tick calls without
// StartGame (no NATS connection or ConnectRPC server). Call at most once before Tick.
// Like Tick, it must run on the goroutine that ticks the world (or while no tick is running):
// world state is not safe for concurrent use.
func (w *World) Init() {
	w.init()
}

// init runs the init systems under a root span so their child spans have a parent. traceCtx is
// restored by defer, as in Tick, so a recovered init panic or a nested run does not leave it on an
// ended span.
func (w *World) init() {
	ctx, span := trace.New(context.Background(), spanInit)
	defer span.End()

	prevCtx := w.traceCtx

	w.traceCtx = ctx
	defer func() { w.traceCtx = prevCtx }()

	w.started = true // Closes registration before the first system runs; never reopened by reset.
	w.initECS()
}

// Tick advances the world by one step, running every PreUpdate, Update and PostUpdate system.
func (w *World) Tick(timestamp time.Time) {
	w.step(timestamp, w.tickECS)
}

// step is the frame around one tick. It drains commands, opens the tick span, calls run to advance
// the ECS, then dispatches events, persists state and increments the height. Tick passes the full
// schedule; TestWorld.RunSystem passes one system.
//
// Each tick is a root trace: ticks are driven by the clock, not by a request, so command spans from
// the ConnectRPC service are not their parents.
func (w *World) step(timestamp time.Time, run func()) {
	start := time.Now()

	// Drain before starting the span: links must be passed at start for a sampler to see them.
	commands := w.commands.drain()

	// Link each drained command whose enqueuing request was sampled, up to maxCommandLinks. The
	// cap is the tracer provider's resolved span link limit (OTEL_SPAN_LINK_COUNT_LIMIT, default
	// 128), threaded in from telemetry.New, so the cap and the provider share one source of truth:
	// links are never built only to be dropped by the SDK, under any supported configuration. Links,
	// not children: that request finished before this tick. A request the sampler dropped was never
	// exported, so a link to it would dangle; skipping it also skips the zero SpanContext of an
	// untraced caller. Nil when no command qualifies, so an untraced tick pays no allocation here.
	maxCommandLinks := w.tel.MaxCommandLinks()

	var links []oteltrace.Link

	for _, cmd := range commands {
		if !cmd.span.IsSampled() {
			continue
		}

		if len(links) == maxCommandLinks {
			break
		}

		links = append(links, oteltrace.Link{SpanContext: cmd.span, Attributes: []attribute.KeyValue{
			attrCommandName.String(cmd.name), attrCommandSender.String(cmd.sender.id)}})
	}

	ctx, span := trace.New(context.Background(), spanTick,
		oteltrace.WithAttributes(
			attrTickHeight.Int64(int64(w.currentTick.height)), //nolint:gosec // tick height stays far below int64 max
			attrTickCommands.Int(len(commands))),
		oteltrace.WithLinks(links...))
	defer span.End()

	prevCtx := w.traceCtx

	w.traceCtx = ctx
	defer func() { w.traceCtx = prevCtx }()

	for _, cmd := range commands {
		w.metrics.countCommand(ctx, cmd.name)
	}

	w.currentTick.timestamp = timestamp

	// Enforce command sender policies before any system sees drained commands.
	w.admitCommands()

	// Advance the ECS world.
	run()

	w.dispatchEvents(ctx)
	w.failUnrepliedCommands()

	// Serialize the world for snapshots and the debug service. Encoding cannot fail (a value that
	// cannot be encoded panics inside the ECS), so there is no retry path.
	snapshotDue := w.currentTick.height%uint64(w.options.SnapshotRate) == 0
	if snapshotDue || w.debug != nil {
		_, persistSpan := trace.New(ctx, spanPersistState,
			oteltrace.WithAttributes(attrSnapshotDue.Bool(snapshotDue)))
		defer persistSpan.End()

		data := w.encodeSnapshot(w.currentTick.height, timestamp)

		// Hand the debug service the same frozen bytes. Nobody writes to them, so sharing with the
		// writer below is safe.
		w.debug.publishState(data)

		if snapshotDue {
			w.snapshotWriter.Write(w.currentTick.height, data)
		}
	}

	// Increase the tick height.
	w.currentTick.height++

	w.metrics.recordTick(ctx, time.Since(start))
}

// dispatchEvents runs the tick's event handlers under their own span. The span is ended by a
// direct defer so a panicking handler (encoding panics on unencodable payloads) still closes
// it with the panic recorded.
func (w *World) dispatchEvents(ctx context.Context) {
	ctx, span := trace.New(ctx, spanEventDispatch)
	defer span.End()

	if err := w.events.dispatch(ctx); err != nil {
		span.SetError(err)
		w.tel.Logger.Warn().Err(err).Msg("errors encountered dispatching events")
	}

	w.service.drainInterShardCommands()
}

// shutdown writes the final state and stops world services.
func (w *World) shutdown() {
	// Give all shutdown steps one shared timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	w.tel.Logger.Info().Msg("Shutting down world")

	// Finish all snapshot writes before the service stops.
	if err := w.snapshotWriter.Drain(ctx); err != nil {
		w.tel.Logger.Error().Err(err).
			Msg("snapshot writes did not finish before shutdown; the last snapshot of this run may be lost")
	}

	w.snapshotWriter.Stop(ctx)

	// Drain queued commands and events.
	if err := w.service.shutdown(ctx); err != nil {
		w.tel.Logger.Error().Err(err).Msg("service shutdown error")
		w.tel.CaptureException(ctx, err)
	}

	// Stop telemetry last so it can send all shutdown logs.
	if err := w.tel.Shutdown(ctx); err != nil {
		w.tel.Logger.Error().Err(err).Msg("telemetry shutdown error")
	}

	w.tel.Logger.Info().Msg("World shutdown complete")
}

func (w *World) reset() {
	// Reset the ECS world, and the command-ID memory judged against it.
	w.resetECS()
	w.judged = nil

	// Reset the tick before init so Init systems see the same clock as on a cold start.
	w.currentTick.height = 0
	w.currentTick.timestamp = time.Time{}

	// Clear pending commands and events from before the reset. Init systems may
	// Broadcast/SendTo client-facing events that must survive reset and be delivered
	// on the next tick, matching cold-start behavior, so the clears run before init.
	w.commands.clear()
	w.events.clear()

	// Run initialization systems again.
	w.init()

	// Publish the reset state when the debug service is enabled.
	if w.debug != nil {
		w.debug.publishState(w.encodeSnapshot(0, w.currentTick.timestamp))
	}
}

type Tick struct {
	height    uint64
	timestamp time.Time
}

// -------------------------------------------------------------------------------------------------
// Tick
// -------------------------------------------------------------------------------------------------

// TickHeight returns the height of the tick currently running.
func (w *World) TickHeight() uint64 {
	return w.currentTick.height
}

// Timestamp returns the timestamp of the tick currently running.
func (w *World) Timestamp() time.Time {
	return w.currentTick.timestamp
}

// TickInterval returns the configured duration between ticks (1 / TickRate).
func (w *World) TickInterval() time.Duration {
	return w.options.tickInterval()
}

// DeltaTime returns the configured tick interval in seconds (1 / TickRate).
// Use DeltaTime instead of wall-clock deltas so simulation physics and cooldowns stay deterministic.
func (w *World) DeltaTime() float64 {
	return w.options.tickInterval().Seconds()
}

// Context returns the trace context of the running system. Spans started from it nest under the
// system's span in the tick's trace:
//
//	ctx, span := otel.Tracer("mygame").Start(w.Context(), "pathfind")
//	defer span.End()
//
// Pass it to instrumented clients (HTTP, SQL) so their spans join the tick's trace too. It carries
// trace context only: it is never cancelled and has no deadline. When tracing is disabled or the
// tick is sampled out, spans started from it are no-ops.
func (w *World) Context() context.Context {
	return w.traceCtx
}

// Logger returns the logger for systems in this world. In a traced system its entries carry the
// system span's trace_id and span_id, so a log line leads to the tick that wrote it.
func (w *World) Logger() *zerolog.Logger {
	logger := w.tel.GetLoggerWithTrace(w.traceCtx, "system")
	return &logger
}

// -------------------------------------------------------------------------------------------------
// Entities
// -------------------------------------------------------------------------------------------------

// Create allocates a new live entity with no components and returns its generational EntityID.
// Attach components with each Component[T].Set(eid, value) handle.
func (w *World) Create() EntityID {
	return w.state.newEntity()
}

// Alive reports whether eid currently refers to a live entity in this world. An ID kept past its
// entity's destruction stays absent even if a later entity reuses the same index.
func (w *World) Alive(eid EntityID) bool {
	return w.state.alive(eid)
}

// Destroy removes eid and all of its components from the world. It returns false if eid is already
// absent.
func (w *World) Destroy(eid EntityID) bool {
	return w.state.removeEntity(eid)
}

// Entities returns an EntityQuery matching every live entity in this world. Chain With, Without,
// or Exact to narrow the match.
func (w *World) Entities() EntityQuery {
	return EntityQuery{
		ws:    w.state,
		spec:  mustQuerySpec(w.state, nil, nil, false),
		valid: true,
	}
}
