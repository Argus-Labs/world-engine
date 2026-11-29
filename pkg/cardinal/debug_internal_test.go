package cardinal

import (
	"context"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/ecs"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/event"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/introspect"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/schema"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/testutils"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
)

type introspectionSample struct{}

func (introspectionSample) Name() string { return "introspection-sample" }

func newIntrospectionTestModule() *debugModule {
	return &debugModule{
		world:   &World{world: ecs.NewWorld()},
		catalog: introspect.NewCatalog(),
	}
}

func TestIntrospectAdvertisesReflectionMetadata(t *testing.T) {
	t.Parallel()

	d := newIntrospectionTestModule()
	for _, kind := range []introspect.Kind{introspect.Command, introspect.Component, introspect.Event} {
		require.NoError(t, d.register(kind, introspectionSample{}.Name(), introspectionSample{}))
	}

	require.NoError(t, d.finalizeCatalog())

	response, err := d.Introspect(context.Background(), (*connect.Request[cardinalv1.IntrospectRequest])(nil))
	require.NoError(t, err)

	for _, schemas := range [][]*cardinalv1.TypeSchema{
		response.Msg.GetCommands(),
		response.Msg.GetComponents(),
		response.Msg.GetEvents(),
	} {
		require.Len(t, schemas, 1)
		schema := schemas[0]
		assert.Equal(t, "introspection-sample", schema.GetName())
		require.NotNil(t, schema.GetJsonSchema())
		assert.Empty(t, schema.GetProtoMessageName())
		assert.Empty(t, schema.GetArrayFields())
	}

	assert.Empty(t, response.Msg.GetProtoDescriptorSet())
}

func TestDebugRegistrationIsNilSafe(t *testing.T) {
	t.Parallel()

	var d *debugModule
	require.NoError(t, d.register(introspect.Command, introspectionSample{}.Name(), introspectionSample{}))
}

func seedSnapshotWorld(t *testing.T, w *World) {
	t.Helper()

	pos := w.Component[Position3D]()
	health := w.Component[Health2]()
	inv := w.Component[Inventory]()

	for i := range 5 {
		e := w.Create()
		pos.Set(e, Position3D{X: float64(i), Y: float64(i) * 2, Z: -1})
		health.Set(e, Health2{Current: 100 - i, Max: 100})
		inv.Set(e, Inventory{Items: immutable.SliceOf("sword", "potion"), Capacity: 10 + i})
	}

	e := w.Create()
	pos.Set(e, Position3D{X: 42})
	require.True(t, w.Destroy(e))
}

// TestDebugGetStatePublishesEveryTick checks snapshot content and ownership after each tick.
func TestDebugGetStatePublishesEveryTick(t *testing.T) {
	w := newDebugStateWorld(t)
	seedSnapshotWorld(t, w)

	pos := w.Component[Position3D]()
	health := w.Component[Health2]()
	inv := w.Component[Inventory]()

	for range 12 {
		resp, err := w.debug.GetState(
			context.Background(), connect.NewRequest(&cardinalv1.GetStateRequest{}),
		)
		require.NoError(t, err)

		held := resp.Msg.GetSnapshot()
		frozen, err := proto.MarshalOptions{Deterministic: true}.Marshal(held)
		require.NoError(t, err)

		e := w.Create()
		pos.Set(e, Position3D{X: float64(w.currentTick.height)})
		health.Set(e, Health2{})
		inv.Set(e, Inventory{})

		completed := w.currentTick.height
		w.Tick(time.Now())

		resp, err = w.debug.GetState(
			context.Background(), connect.NewRequest(&cardinalv1.GetStateRequest{}),
		)
		require.NoError(t, err)

		snap := resp.Msg.GetSnapshot()
		assert.Equal(t, completed, snap.GetTickHeight())
		assert.NotEmpty(t, snap.GetWorldState().GetEntities())

		after, err := proto.MarshalOptions{Deterministic: true}.Marshal(held)
		require.NoError(t, err)
		assert.Equal(t, frozen, after, "a tick changed a published snapshot")
	}
}

// TestDebugGetStateConcurrentWithTicks checks concurrent reads and writes. Run it with -race.
func TestDebugGetStateConcurrentWithTicks(t *testing.T) {
	w := newDebugStateWorld(t)
	seedSnapshotWorld(t, w)

	const readers = 4

	stop := make(chan struct{})

	var wg sync.WaitGroup
	for range readers {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}

				resp, err := w.debug.GetState(
					context.Background(), connect.NewRequest(&cardinalv1.GetStateRequest{}),
				)
				if err != nil {
					t.Errorf("GetState failed: %v", err)
					return
				}

				snap := resp.Msg.GetSnapshot()
				if _, err := proto.Marshal(snap); err != nil {
					t.Errorf("failed to serialize the published snapshot: %v", err)
					return
				}
			}
		})
	}

	for range 100 {
		w.Tick(time.Now())
	}

	close(stop)
	wg.Wait()

	assert.Equal(t, uint64(100), w.currentTick.height)
}

func newDebugStateWorld(t *testing.T) *World {
	t.Helper()
	t.Setenv("LOG_LEVEL", "disabled")

	debug := true
	w, err := NewWorld(WorldOptions{
		Project:             "debug-state",
		ShardID:             "0",
		TickRate:            60,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        5,
		Debug:               &debug,
	})
	require.NoError(t, err)
	require.NotNil(t, w.debug)
	w.RegisterComponent[Position3D]()
	w.RegisterComponent[Health2]()
	w.RegisterComponent[Inventory]()
	w.world.Init()

	return w
}

// TestResetClearsSystemEventsThroughShippedPath verifies that the shipped cardinal
// reset() path — the function the resetChan branch in run() dispatches to when debug
// mode is enabled — does not leak init-emitted system events from a prior Init into
// the first post-reset Tick. The receiver runs inside the tick before Tick's deferred
// clear, so it would observe both the stale and fresh batches without the ecs-layer
// Reset clearing the buffer.
func TestResetClearsSystemEventsThroughShippedPath(t *testing.T) {
	t.Setenv("LOG_LEVEL", "disabled")

	debug := true
	w, err := NewWorld(WorldOptions{
		Project:             "reset-events",
		ShardID:             "0",
		TickRate:            60,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        5,
		Debug:               &debug,
	})
	require.NoError(t, err)
	require.NotNil(t, w.debug)

	sysEvt := w.RegisterSystemEvent[testutils.SimpleSystemEvent]()

	var observed []testutils.SimpleSystemEvent

	const emitVal = 7

	w.AddSystem(func(*World) {
		sysEvt.Emit(testutils.SimpleSystemEvent{Value: emitVal})
	}, WithPhase(Init))
	w.AddSystem(func(*World) {
		for ev := range sysEvt.All() {
			observed = append(observed, ev)
		}
	}, WithPhase(Update))

	w.world.Init()          // first Init: emits one event
	w.reset()               // shipped reset: Reset()+Init() emits again
	w.Tick(time.Unix(0, 0)) // first post-reset tick: receiver runs

	require.Len(t, observed, 1,
		"receiver should see only the fresh post-reset event; got stale+fresh: %v", observed)
	require.Equal(t, testutils.SimpleSystemEvent{Value: emitVal}, observed[0])
}

// broadcastOnInitSystem is an Init-hook system that broadcasts a client-facing event. The
// cardinal Broadcast/SendTo API has no guard against use inside an Init system, so a game may
// emit a "world initialized" event here that clients expect on the first tick.
type broadcastOnInitSystem struct {
	events Event[testutils.SimpleEvent]
	value  int
}

func (s *broadcastOnInitSystem) Run(_ *World) {
	s.events.Broadcast(testutils.SimpleEvent{Value: s.value})
}

// TestResetPreservesInitEmittedClientEvents verifies that the shipped cardinal reset() path
// preserves init-emitted client-facing events for delivery on the next tick, matching
// cold-start behavior. It is the client-event (event.Manager) analogue of
// TestResetClearsSystemEventsThroughShippedPath (which covers ECS system events). reset() must
// clear stale pre-reset events before re-running init, so the next tick delivers exactly the
// fresh init-emitted event — neither the stale one from the first Init nor zero (the bug, where
// w.events.Clear() ran after w.init() and dropped the fresh event).
func TestResetPreservesInitEmittedClientEvents(t *testing.T) {
	t.Setenv("LOG_LEVEL", "disabled")

	debug := true
	w, err := NewWorld(WorldOptions{
		Project:             "reset-client-events",
		ShardID:             "0",
		TickRate:            60,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        5,
		Debug:               &debug,
	})
	require.NoError(t, err)
	require.NotNil(t, w.debug)

	simpleEvents := w.RegisterEvent[testutils.SimpleEvent]()

	const emitVal = 42

	require.NotPanics(t, func() {
		w.RegisterSystem(&broadcastOnInitSystem{events: simpleEvents, value: emitVal}, WithPhase(Init))
	})

	var observed []testutils.SimpleEvent

	w.events.RegisterHandler(event.KindDefault, func(_ context.Context, e event.Event) error {
		if ep, ok := e.Payload.(event.EncodedPayload); ok && ep.Name == (testutils.SimpleEvent{}).Name() {
			var decoded testutils.SimpleEvent
			require.NoError(t, schema.Deserialize(ep.Data, &decoded))

			observed = append(observed, decoded)
		}

		return nil
	})

	// First Init emits one event into the event manager channel (the "stale" pre-reset event).
	w.world.Init()

	// Shipped reset: Reset() -> Clear() -> init(). Init re-emits; the clears ran before init so
	// the fresh event survives and the stale one does not.
	w.reset()

	// First post-reset tick: dispatchEvents delivers only the surviving fresh event.
	w.Tick(time.Unix(0, 0))

	require.Len(t, observed, 1,
		"init-emitted client event should survive reset and be delivered on the next tick, "+
			"matching cold-start behavior; got %v", observed)
	require.Equal(t, emitVal, observed[0].Value)
}

// initClock is the tick clock an Init system observes.
type initClock struct {
	height    uint64
	timestamp time.Time
}

// clockOnInitSystem is an Init-hook system that records the tick clock on each run, as a game reads
// it to schedule a deadline such as TickHeight()+10.
type clockOnInitSystem struct {
	observed []initClock
}

func (s *clockOnInitSystem) Run(w *World) {
	s.observed = append(s.observed, initClock{height: w.TickHeight(), timestamp: w.Timestamp()})
}

// TestResetRunsInitOnColdStartClock verifies that the shipped cardinal reset() path runs Init
// systems on the cold-start clock, not on the clock of the last tick before the reset. Otherwise a
// deadline Init schedules at TickHeight()+10 lands at 13 after three ticks, while the world itself
// restarts at tick 0.
func TestResetRunsInitOnColdStartClock(t *testing.T) {
	t.Setenv("LOG_LEVEL", "disabled")

	debug := true
	w, err := NewWorld(WorldOptions{
		Project:             "reset-clock",
		ShardID:             "0",
		TickRate:            60,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        5,
		Debug:               &debug,
	})
	require.NoError(t, err)
	require.NotNil(t, w.debug)

	clock := &clockOnInitSystem{}
	w.RegisterSystem(clock, WithPhase(Init))

	w.init() // cold start

	for i := range 3 {
		w.Tick(time.Unix(int64(i+1), 0))
	}

	w.reset()

	require.Len(t, clock.observed, 2)
	assert.Equal(t, clock.observed[0], clock.observed[1],
		"Init after reset should observe the cold-start clock")
	assert.Equal(t, uint64(0), w.TickHeight())
}
