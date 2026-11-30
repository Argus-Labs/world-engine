// Package cardinal runs a World Engine game shard. A World holds the game's ECS state and runs its
// registered systems once per tick. It accepts commands from clients, delivers events to them,
// exchanges commands with other shards, and snapshots its state. Tests drive it with the TestWorld,
// RunDST and RunE2E harnesses in package cardinaltest.
package cardinal

import (
	"context"
	"fmt"
	"math"
	"os/signal"
	"reflect"
	"runtime"
	"syscall"
	"time"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/argus-labs/world-engine/pkg/micro"
	"github.com/argus-labs/world-engine/pkg/telemetry"
	"github.com/argus-labs/world-engine/pkg/telemetry/posthog"
	"github.com/argus-labs/world-engine/pkg/telemetry/sentry"
	"github.com/argus-labs/world-engine/pkg/telemetry/trace"
	"github.com/rotisserie/eris"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	oteltrace "go.opentelemetry.io/otel/trace"
)

const addressService = ":8080"

// labelBeforeTickZero labels a snapshot of state from before tick 0 completes, such as the state a
// debug Reset leaves. A label names the last completed tick and restore adds 1, so this label (0-1
// as a uint64) restores to height 0.
const labelBeforeTickZero uint64 = math.MaxUint64

type registeredEventMeta struct {
	name        string
	attrs       []metric.AddOption
	dynamicName bool
}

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

	eventTypes     map[reflect.Type]registeredEventMeta // Registered events, with static names and metric attrs
	eventNames     map[string]reflect.Type              // Static event wire name -> Go type (collision guard)
	commandSenders map[string]Senders                   // Optional sender policy per command name
	rejectEvent    Event[CommandRejected]               // Registered lazily when any command declares Senders
	remoteCommands map[reflect.Type]remoteCommandMeta   // Outgoing inter-shard commands registered for auto-wiring
	started        bool                                 // Set by init; Register* / AddSystem panic afterwards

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
		ServiceName: "cardinal",
		SentryOptions: sentry.Options{
			Tags: options.getSentryTags(),
		},
		PosthogOptions: posthog.Options{
			DistinctID:     options.Project,
			BaseProperties: options.getPosthogBaseProperties(),
		},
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

func (w *World) registerSystemFn(name string, phase Phase, fn func()) error {
	switch phase {
	case Init, PreUpdate, Update, PostUpdate:
		assert.That(int(phase) < len(w.systems), "invalid system phase index")
		w.systems[phase] = append(w.systems[phase], systemMetadata{name: name, fn: fn})
	default:
		return eris.Errorf("invalid system phase %d", phase)
	}

	return nil
}

func (w *World) schedules() []scheduleInfo {
	out := make([]scheduleInfo, 4)
	for phase := range 4 {
		systems := make([]systemInfo, len(w.systems[phase]))
		for i, sys := range w.systems[phase] {
			systems[i] = systemInfo{
				id:   i,
				name: sys.name,
			}
		}

		out[phase] = scheduleInfo{phase: Phase(phase), systems: systems}
	}

	return out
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
			// Capture only on normal shutdown, between ticks. A defer would also capture
			// partially mutated state while unwinding a panic and overwrite the good snapshot.
			if w.currentTick.height > 0 {
				// Label the last completed tick, matching regular snapshots and restore's +1.
				label := w.currentTick.height - 1
				w.snapshotWriter.Write(label, w.encodeSnapshot(label, time.Now()))
			}

			return ctx.Err()
		}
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

// Snapshot encodes the world's current ECS state and tick metadata into the standard snapshot
// envelope format used by snapshot storage. Pass the returned bytes to World.Restore to restore
// into the same or another world with matching registered components.
// Like Tick, it must run on the goroutine that ticks the world (or while no tick is running):
// world state is not safe for concurrent use.
func (w *World) Snapshot() ([]byte, error) {
	state, err := w.state.toProto()
	if err != nil {
		return nil, eris.Wrap(err, "failed to serialize world state")
	}

	label := labelBeforeTickZero
	if w.currentTick.height > 0 {
		label = w.currentTick.height - 1
	}

	data, err := snapshot.Encode(label, w.currentTick.timestamp, state)
	if err != nil {
		return nil, eris.Wrap(err, "failed to encode snapshot")
	}

	return data, nil
}

// Restore replaces the world's ECS state and tick height from snapshot bytes produced by Snapshot
// or snapshot storage. All component types in the snapshot must already be registered on w.
// Like Tick, it must run on the goroutine that ticks the world (or while no tick is running):
// world state is not safe for concurrent use.
func (w *World) Restore(data []byte) error {
	snap, err := snapshot.Decode(data)
	if err != nil {
		return eris.Wrap(err, "refusing to restore snapshot")
	}

	if err := w.state.fromProto(snap.GetWorldState()); err != nil {
		return eris.Wrap(err, "failed to restore world from snapshot")
	}

	w.currentTick.height = snap.GetTickHeight() + 1

	return nil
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

// encodeSnapshot encodes component payloads, then marshals the complete protobuf container once.
// Encoding completes on the tick before owned bytes are handed to the writer. Unencodable state
// fails fast, before any partial snapshot can be published or stored.
//
// tick is the label stamped into the envelope's tick_height, supplied by the caller so the same
// world state can be labeled with the pre-increment height (persistState, the final shutdown
// snapshot) rather than always reading w.currentTick.height.
func (w *World) encodeSnapshot(tick uint64, timestamp time.Time) []byte {
	state, err := w.state.toProto()
	if err != nil {
		panic(err)
	}

	data, err := snapshot.Encode(tick, timestamp, state)
	if err != nil {
		panic(err)
	}

	return data
}

func (w *World) restore(ctx context.Context) (err error) {
	ctx, span := trace.New(ctx, spanRestore)
	defer func() { span.EndWithErr(err) }()

	logger := w.tel.GetLogger("snapshot")

	logger.Debug().Msg("restoring from snapshot")

	data, err := w.snapshotStorage.Load(ctx)
	if err != nil {
		if eris.Is(err, snapshot.ErrSnapshotNotFound) {
			logger.Debug().Msg("no snapshot found")
			return nil
		}

		return eris.Wrap(err, "failed to load snapshot")
	}

	// Decode validates the bytes and refuses versions this build cannot read.
	snap, err := snapshot.Decode(data)
	if err != nil {
		return eris.Wrap(err, "refusing to restore snapshot")
	}

	if err := w.state.fromProto(snap.GetWorldState()); err != nil {
		return eris.Wrap(err, "failed to restore world from snapshot")
	}

	// Update the tick only after a successful restore. labelBeforeTickZero wraps to height 0.
	w.currentTick.height = snap.GetTickHeight() + 1

	// Publish the restored state for GetState; a no-op when the debug service is disabled. Reset
	// state is published under label 0, as reset does.
	if w.debug != nil && snap.GetTickHeight() == labelBeforeTickZero {
		data = w.encodeSnapshot(0, w.currentTick.timestamp)
	}

	w.debug.publishState(data)

	return nil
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
	// Reset the ECS world.
	w.resetECS()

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

// useSyncSnapshotStorage swaps the world's snapshot storage and installs a synchronous writer backed
// by it, so a test observes every Write immediately. It stops any writer the world already holds.
func (w *World) useSyncSnapshotStorage(store snapshot.Storage) {
	if w.snapshotWriter != nil {
		w.snapshotWriter.Stop(context.Background())
	}

	w.snapshotStorage = store
	w.snapshotWriter = snapshot.NewSyncWriter(store, w.tel.GetLogger("snapshot"))
}

type Tick struct {
	height    uint64
	timestamp time.Time
}

// -------------------------------------------------------------------------------------------------
// Plugins
// -------------------------------------------------------------------------------------------------

// RegisterPlugin registers a plugin with the world. Must be called before StartGame().
// Panics if the plugin fails to register, consistent with other registration functions.
func (w *World) RegisterPlugin(plugin Plugin) {
	if w.started {
		panic(ErrWorldStarted)
	}

	plugin.Register(w)
}

// -------------------------------------------------------------------------------------------------
// Systems
// -------------------------------------------------------------------------------------------------

// RegisterSystem registers a system for the phase in opts (Update by default). Register the
// components, commands, events, and system events a system uses before RegisterSystem.
//
// Any zero-valued exported handle or query field on *S (Component, Singleton, Command, Event,
// SystemEvent, EntityQuery, PairQuery, TripleQuery, QuadQuery) is populated automatically from w at
// registration time; already-populated fields are preserved untouched. Query fields accept the
// struct tag `cardinal:"exact"` to apply Exact(), and any field accepts `cardinal:"-"` to opt out.
func (w *World) RegisterSystem(s System, opts ...SystemOption) {
	if w.started {
		panic(ErrWorldStarted)
	}
	// Reject a nil interface or typed nil pointer. Both would register under a valid name and then
	// dereference nil inside Run on the first tick, so registration rejects them while the caller
	// can still see which system it was.
	if v := reflect.ValueOf(s); s == nil || (v.Kind() == reflect.Pointer && v.IsNil()) {
		panic(eris.Errorf("system %T is nil; register a constructed instance", s))
	}

	bindSystem(w, s)

	cfg := systemConfig{phase: Update}
	for _, opt := range opts {
		opt(&cfg)
	}

	name := cfg.name
	if name == "" {
		name = fmt.Sprintf("%T", s)
	}

	phaseName := phaseToProto(cfg.phase).String()

	// The attributes are fixed per system, so they are built once here.
	attrs := oteltrace.WithAttributes(attrSystemName.String(name), attrSystemHook.String(phaseName))
	fn := func() { w.runSystemFn(name, attrs, s.Run) }

	if err := w.registerSystemFn(name, cfg.phase, fn); err != nil {
		panic(eris.Wrapf(err, "error registering system"))
	}
}

// AddSystem registers a system function for the phase in opts (Update by default). Use closures to
// capture typed component, command, event, and system-event handles directly. Pass WithName when
// registering multiple closures from the same factory function so each gets a distinct name.
func (w *World) AddSystem(fn func(*World), opts ...SystemOption) {
	if w.started {
		panic(ErrWorldStarted)
	}

	if fn == nil {
		panic(eris.New("system function is nil"))
	}

	cfg := systemConfig{phase: Update}
	for _, opt := range opts {
		opt(&cfg)
	}

	name := cfg.name
	if name == "" {
		name = funcName(fn)
	}

	phaseName := phaseToProto(cfg.phase).String()
	attrs := oteltrace.WithAttributes(attrSystemName.String(name), attrSystemHook.String(phaseName))
	wrapped := func() { w.runSystemFn(name, attrs, fn) }

	if err := w.registerSystemFn(name, cfg.phase, wrapped); err != nil {
		panic(eris.Wrapf(err, "error registering system"))
	}
}

func funcName(fn func(*World)) string {
	if f := runtime.FuncForPC(reflect.ValueOf(fn).Pointer()); f != nil && f.Name() != "" {
		return f.Name()
	}

	return "func(*cardinal.World)"
}

// runSystemFn runs run as a child span of the current tick (or init) span, named after the system
// so trace views and per-span latency tell systems apart, and which run sees through Context while
// it runs. When the tick span is not recording (tracing disabled or the tick sampled out) the child
// would be discarded anyway, so it is skipped to keep the per-system cost minimal.
func (w *World) runSystemFn(name string, attrs oteltrace.SpanStartEventOption, run func(*World)) {
	if tickCtx := w.traceCtx; oteltrace.SpanFromContext(tickCtx).IsRecording() {
		ctx, span := trace.New(tickCtx, name, attrs)

		w.traceCtx = ctx
		defer func() { w.traceCtx = tickCtx }()
		defer span.End()
	}

	run(w)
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
// Commands
// -------------------------------------------------------------------------------------------------

// RegisterCommand registers a command type before world startup and returns its typed Command[T]
// handle. Registering the same type again returns the same handle.
//
// Pass FromPlayers or FromShards in senders to restrict who may send the command; when omitted (or
// combined as FromPlayers|FromShards), both players and shards are accepted. When a sender policy
// rejects a player command, Cardinal sends a CommandRejected event to that player before systems
// run; rejected shard commands are logged and dropped.
//
// Implementing Named is optional; when omitted, T's bare Go type name is used on the wire (so
// renaming the Go type renames the wire command unless Named is implemented). Registration panics
// if T contains unserializable fields (chan, func, [unsafe.Pointer], interfaces, invalid map keys,
// recursive mutable cycles, or broken custom codecs).
func (w *World) RegisterCommand[T any](senders ...Senders) Command[T] {
	if w.started {
		panic(ErrWorldStarted)
	}

	name, err := typeName[T]()
	if err != nil {
		panic(eris.Wrapf(err, "failed to register command %T", *new(T)))
	}

	if err := validateType(reflect.TypeFor[T]()); err != nil {
		panic(eris.Wrapf(err, "failed to register command %s", name))
	}

	var allowed Senders
	for _, s := range senders {
		allowed |= s
	}

	if allowed != 0 {
		if w.commandSenders == nil {
			w.commandSenders = make(map[string]Senders)
		}

		if prev, declared := w.commandSenders[name]; declared && prev != allowed {
			panic(eris.Errorf(
				"command %s already registered with a different Senders policy (%d, not %d)", name, prev, allowed,
			))
		}

		w.commandSenders[name] = allowed
		if w.rejectEvent.world == nil {
			w.rejectEvent = w.RegisterEvent[CommandRejected]()
		}
	}

	q, _, err := w.commands.registerTyped[T](name)
	if err != nil {
		panic(eris.Wrapf(err, "failed to register command %s", name))
	}

	var zero T
	if err := w.debug.register(introspectCommand, name, zero); err != nil {
		panic(eris.Wrapf(err, "failed to register command to debug module %s", name))
	}

	w.service.registerCommandHandler(name)
	w.metrics.registerCommand(name)

	return Command[T]{q: q}
}

func (w *World) admitCommands() {
	if len(w.commandSenders) == 0 {
		return
	}

	type rejection struct {
		cmd    commandRecord
		reason Reason
	}

	var rejected []rejection

	w.commands.retain(func(cmd commandRecord) bool {
		policy := w.commandSenders[cmd.name]
		if policy == 0 || policy == (FromPlayers|FromShards) {
			return true
		}

		_, isPlayer := cmd.sender.player()

		switch policy {
		case FromPlayers:
			if !isPlayer {
				rejected = append(rejected, rejection{cmd: cmd, reason: PlayerOnly})
				return false
			}
		case FromShards:
			if isPlayer {
				rejected = append(rejected, rejection{cmd: cmd, reason: ShardOnly})
				return false
			}
		}

		return true
	})

	for _, r := range rejected {
		if player, ok := r.cmd.sender.player(); ok {
			w.rejectEvent.SendTo(player, CommandRejected{Command: r.cmd.name, Reason: r.reason})
			continue
		}

		w.tel.Logger.Warn().Str("command", r.cmd.name).Str("sender", r.cmd.sender.id).
			Str("reason", string(r.reason)).Msg("rejected a command from another shard")
	}
}

// RegisterRemoteCommand registers an outgoing inter-shard command type T addressed to shard to and
// returns its typed RemoteCommand[T] handle. Type validation and wire-name resolution happen once
// here instead of on every Send call. When T is registered for a single destination shard,
// RemoteCommand[T] fields on System structs are auto-wired at RegisterSystem.
func (w *World) RegisterRemoteCommand[T any](to OtherWorld) RemoteCommand[T] {
	if w.started {
		panic(ErrWorldStarted)
	}

	if to.ShardID == "" {
		panic(eris.Errorf("failed to register remote command %T: target ShardID cannot be empty", *new(T)))
	}

	name, err := typeName[T]()
	if err != nil {
		panic(eris.Wrapf(err, "failed to register remote command %T", *new(T)))
	}

	typ := reflect.TypeFor[T]()
	if err := validateType(typ); err != nil {
		panic(eris.Wrapf(err, "failed to register remote command %s", name))
	}

	registerCodec[T]()

	address := micro.GetAddress(to.Project, to.ShardID)

	if w.remoteCommands == nil {
		w.remoteCommands = make(map[reflect.Type]remoteCommandMeta)
	}

	if existing, exists := w.remoteCommands[typ]; exists {
		if existing.to != to {
			existing.ambiguous = true
			w.remoteCommands[typ] = existing
		}
	} else {
		w.remoteCommands[typ] = remoteCommandMeta{
			to:      to,
			address: address,
			name:    name,
		}
	}

	return RemoteCommand[T]{
		world:   w,
		to:      to,
		address: address,
		name:    name,
		typ:     typ,
	}
}

// RemoteCommand returns the typed handle for an outgoing inter-shard command type T registered
// with RegisterRemoteCommand. It panics if T was not registered or if T was registered for more
// than one destination shard (in which case pass the explicit handle returned by
// RegisterRemoteCommand).
func (w *World) RemoteCommand[T any]() RemoteCommand[T] {
	typ := reflect.TypeFor[T]()

	meta, ok := w.remoteCommands[typ]
	if !ok {
		panic(eris.Errorf("remote command %T is not registered; call RegisterRemoteCommand before StartGame", *new(T)))
	}

	if meta.ambiguous {
		panic(eris.Errorf(
			"remote command %T is registered for multiple destination shards; "+
				"pass the handle returned by RegisterRemoteCommand explicitly",
			*new(T),
		))
	}

	return RemoteCommand[T]{
		world:   w,
		to:      meta.to,
		address: meta.address,
		name:    meta.name,
		typ:     typ,
	}
}

// Command returns the typed handle for an already-registered command type T. It panics if T was
// not registered with RegisterCommand. Prefer capturing the handle returned by RegisterCommand at
// wiring time rather than calling Command on hot paths.
func (w *World) Command[T any]() Command[T] {
	name, err := typeName[T]()
	if err != nil {
		panic(err)
	}

	q, err := w.commands.lookupTyped[T](name)
	if err != nil {
		panic(err)
	}

	return Command[T]{q: q}
}

// SendToShard sends cmd to another shard, addressed by to. cmd is eagerly encoded with MessagePack
// at this call site so subsequent mutations to slices or maps in cmd cannot affect the wire payload
// and unencodable payloads fail immediately.
func (w *World) SendToShard(to OtherWorld, cmd any) {
	name, err := valueName(cmd)
	if err != nil {
		panic(eris.Wrapf(err, "SendToShard: invalid command %T", cmd))
	}

	if to.ShardID == "" {
		w.Logger().Error().Str("command", name).Msg("SendToShard: empty target shard address, dropping command")
		return
	}

	data, err := serializeValue(cmd)
	if err != nil {
		panic(fmt.Sprintf("encode %s: %v", name, err))
	}

	serviceAddress := micro.GetAddress(to.Project, to.ShardID)
	w.events.enqueue(eventRecord{
		kind: eventKindInterShardCommand,
		payload: encodedEventPayload{
			name:    name,
			data:    data,
			typ:     reflect.TypeOf(cmd),
			address: serviceAddress,
		},
	})
}

// -------------------------------------------------------------------------------------------------
// Events
// -------------------------------------------------------------------------------------------------

// RegisterEvent registers a client-facing event type before world startup and returns its typed
// Event[T] handle. Registering the same type again returns the same handle.
// Implementing Named is optional; when omitted, T's bare Go type name is used on the wire (so
// renaming the Go type renames the wire event unless Named is implemented). Registration panics on
// wire-name collisions with a different type or if T contains unserializable fields.
func (w *World) RegisterEvent[T any]() Event[T] {
	if w.started {
		panic(ErrWorldStarted)
	}

	name, err := eventTypeName[T]()
	if err != nil {
		panic(eris.Wrapf(err, "failed to register event %T", *new(T)))
	}

	typ := reflect.TypeFor[T]()
	if err := validateType(typ); err != nil {
		panic(eris.Wrapf(err, "failed to register event %T", *new(T)))
	}

	if meta, exists := w.eventTypes[typ]; exists {
		return Event[T]{
			world:       w,
			name:        meta.name,
			typ:         typ,
			attrs:       meta.attrs,
			dynamicName: meta.dynamicName,
		}
	}

	if name != "" {
		if prev, exists := w.eventNames[name]; exists && prev != typ {
			panic(eris.Errorf("event %s already registered with a different type: %v, not %v", name, prev, typ))
		}
	}

	registerCodec[T]()

	var zero T
	if err := w.debug.register(introspectEvent, name, zero); err != nil {
		panic(eris.Wrapf(err, "failed to register event to debug module %s", name))
	}

	if w.eventTypes == nil {
		w.eventTypes = make(map[reflect.Type]registeredEventMeta)
	}

	if w.eventNames == nil {
		w.eventNames = make(map[string]reflect.Type)
	}

	_, isNamed := any(zero).(Named)
	meta := registeredEventMeta{
		name:        name,
		attrs:       addOptions(attrEventType.String(fmt.Sprintf("%T", zero))),
		dynamicName: isNamed,
	}
	w.eventTypes[typ] = meta

	if name != "" {
		w.eventNames[name] = typ
	}

	return Event[T]{
		world:       w,
		name:        meta.name,
		typ:         typ,
		attrs:       meta.attrs,
		dynamicName: meta.dynamicName,
	}
}

// Event returns the typed handle for an already-registered event type T. It panics if T was not
// registered with RegisterEvent. Prefer capturing the handle returned by RegisterEvent at wiring
// time rather than calling Event on hot paths.
func (w *World) Event[T any]() Event[T] {
	typ := reflect.TypeFor[T]()

	meta, ok := w.eventTypes[typ]
	if !ok {
		panic(eris.Errorf("event %T is not registered; call RegisterEvent before StartGame", *new(T)))
	}

	return Event[T]{
		world:       w,
		name:        meta.name,
		typ:         typ,
		attrs:       meta.attrs,
		dynamicName: meta.dynamicName,
	}
}

// -------------------------------------------------------------------------------------------------
// System Events
// -------------------------------------------------------------------------------------------------

// RegisterSystemEvent registers an intra-tick system event type before world startup and returns
// its typed SystemEvent[T] handle. Registering the same type again returns the same handle.
// Implementing Named is optional; when omitted, T's Go type name is used.
func (w *World) RegisterSystemEvent[T any]() SystemEvent[T] {
	if w.started {
		panic(ErrWorldStarted)
	}

	name, err := typeName[T]()
	if err != nil {
		panic(eris.Wrapf(err, "failed to register system event %T", *new(T)))
	}

	q, _, err := w.systemEvents.register[T](name)
	if err != nil {
		panic(eris.Wrapf(err, "failed to register system event %T", *new(T)))
	}

	return SystemEvent[T]{world: w, q: q}
}

// SystemEvent returns the typed handle for an already-registered system event type T. It panics if
// T was not registered with RegisterSystemEvent.
func (w *World) SystemEvent[T any]() SystemEvent[T] {
	name, err := typeName[T]()
	if err != nil {
		panic(eris.Wrapf(err, "system event %T is not registered; call RegisterSystemEvent before StartGame",
			*new(T)))
	}

	q, err := w.systemEvents.lookup[T](name)
	if err != nil {
		panic(eris.Wrapf(err, "system event %T is not registered; call RegisterSystemEvent before StartGame",
			*new(T)))
	}

	return SystemEvent[T]{world: w, q: q}
}

// -------------------------------------------------------------------------------------------------
// Components
// -------------------------------------------------------------------------------------------------

// RegisterComponent registers a component type before world startup and returns its typed
// Component[T] handle. Registering the same type again returns the same handle.
// Implementing Named is optional; when omitted, T's bare Go type name is used in snapshots and the
// debug UI (so renaming the Go type breaks restores of older snapshots unless Named is implemented).
//
// Plain Go slices ([]T), maps (map[K]V with string or integer keys), and pointers (*T) are allowed
// in components alongside immutable.Slice and immutable.Map, with two rules:
//   - Exclusive ownership: never share a mutable slice backing array, map, or pointer between two
//     components or entities (clone before attaching). Shared references alias live but restore as
//     independent copies; cardinaltest.TestWorld and RunDST detect aliasing automatically.
//   - Determinism: Go randomizes iteration order over plain maps. When iteration order affects
//     entity creation, events, or state transitions, sort keys with [slices.Sorted](maps.Keys(m)) or
//     use cardinal.Map (immutable.Map), which iterates in sorted key order.
//
// Nil and empty slices or maps encode differently (MessagePack nil vs an empty array or map) and
// each round-trips as itself, so compare them with len, not == nil, when state may come from a
// snapshot written by older code that never produced nil.
//
// Registration panics if T or any stored field cannot be round-tripped in a snapshot (chan, func,
// [unsafe.Pointer], interfaces, non-string/int map keys, uintptr, complex, non-empty structs with
// no exported fields, recursive mutable pointer/slice/map cycles, broken custom codecs, or
// unexported embedded non-structs).
func (w *World) RegisterComponent[T any]() Component[T] {
	if w.started {
		panic(ErrWorldStarted)
	}

	name, err := typeName[T]()
	if err != nil {
		panic(eris.Wrapf(err, "failed to register component %T", *new(T)))
	}

	store, err := registerComponentStore[T](w.state, name)
	if err != nil {
		panic(eris.Wrapf(err, "failed to register component %T", *new(T)))
	}

	var zero T
	if err := w.debug.register(introspectComponent, name, zero); err != nil {
		panic(eris.Wrapf(err, "failed to register component %T to debug module", *new(T)))
	}

	return Component[T]{s: store}
}

// Component returns the typed handle for an already-registered component type T. It panics if T was
// not registered with RegisterComponent. This performs a registry lookup (allocating once), so
// capture handles during world setup or once per system rather than per entity.
func (w *World) Component[T any]() Component[T] {
	name, err := typeName[T]()
	if err != nil {
		panic(err)
	}

	store, err := lookupComponentStore[T](w.state, name)
	if err != nil {
		panic(err)
	}

	return Component[T]{s: store}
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
