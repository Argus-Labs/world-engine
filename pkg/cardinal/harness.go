package cardinal

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/testhook"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/argus-labs/world-engine/pkg/micro"
	"github.com/argus-labs/world-engine/pkg/telemetry"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	microv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/micro/v1"
	"github.com/rotisserie/eris"
	"github.com/rs/zerolog"
	oteltrace "go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"
)

// This file is the engine side of package cardinaltest. It holds everything the harness needs from
// World's internals and never imports testing, so production binaries do not link the harness's
// test dependencies. cardinaltest reaches it only through internal/testhook.

var _ = testhook.Register(testhook.Hooks[*World, System]{
	NewTestWorld:       newHarnessTestWorld,
	RunSystem:          harnessRunSystem,
	RunFunc:            harnessRunFunc,
	Tick:               func(w *World, rec *testhook.Recorder) { harnessStep(w, rec, w.tickECS) },
	SendCommand:        harnessSendCommand,
	SendSystemEvent:    harnessSendSystemEvent,
	StateBytes:         func(w *World) []byte { return w.state.encodeState() },
	NewDSTWorld:        newHarnessDSTWorld,
	CommandTypes:       harnessCommandTypes,
	SendEncodedCommand: harnessSendEncodedCommand,
	Encode:             serializeValue,
	Check:              harnessCheck,
	CheckStructure:     func(w *World) error { return w.state.checkWorld() },
	TickAt:             func(w *World, ts time.Time) { w.Tick(ts) },
	Restart:            func(w *World) { w.reset() },
	RestoreLatest:      func(w *World) error { return w.restore(context.Background()) },
	State:              func(w *World) (*cardinalv1.WorldState, error) { return w.state.toProto() },
	CopyState:          harnessCopyState,
	StartE2E:           harnessStartE2E,
	Run:                func(ctx context.Context, w *World) error { return w.run(ctx) },
	Address:            func(w *World) *microv1.ServiceAddress { return w.address },
	DevPlayerHeader:    devPlayerIDHeader,
})

// harnessNow is the test clock: one second per tick, starting at the Unix epoch.
func harnessNow(w *World) time.Time {
	return time.Unix(int64(w.currentTick.height), 0) //nolint:gosec // tick height stays far below int64 max
}

func newHarnessTestWorld(log io.Writer, setup func(*World), rec *testhook.Recorder) (*World, error) {
	tel := telemetry.Telemetry{Logger: zerolog.New(log)}

	metrics, err := newWorldMetrics(0)
	if err != nil {
		return nil, err
	}

	storage := snapshot.NewNopStorage()
	w := &World{
		state:        newECSState(),
		systemEvents: newSystemEventManager(),
		commands:     newCommandManager(),
		events:       newEventManager(1024),
		// SendToShard stamps the sender's address on every command, so the world needs one.
		address:         micro.GetAddress("test", "test"),
		snapshotStorage: storage,
		snapshotWriter:  snapshot.NewSyncWriter(storage, tel.GetLogger("snapshot")),
		traceCtx:        context.Background(),
		// Encode the state every step, so a component that cannot be serialized fails the step that
		// stored it rather than a production snapshot. TickRate 1 matches harnessNow (1s/tick).
		options: WorldOptions{TickRate: 1, SnapshotRate: 1},
		tel:     tel,
		metrics: metrics,
	}
	w.state.checkAliases = true
	// RegisterCommand records the command with the service. The service is never started.
	w.service = newService(w, AuthModeDev, "")

	// Both handlers decode the eagerly encoded MessagePack bytes into a fresh value so tests see
	// exactly what a receiver would get.
	w.events.registerHandler(eventKindDefault, func(_ context.Context, evt eventRecord) error {
		ep := evt.payload
		rec.Events = append(rec.Events, testhook.Event{
			Recipient: evt.recipient,
			Name:      ep.name,
			Data:      ep.data,
			Payload:   decodePayload(ep.name, ep.typ, ep.data),
		})

		return nil
	})
	w.events.registerHandler(eventKindInterShardCommand, func(_ context.Context, evt eventRecord) error {
		ep := evt.payload
		rec.ShardCommands = append(rec.ShardCommands, testhook.ShardCommand{
			Project: ep.address.GetProject(),
			ShardID: ep.address.GetServiceId(),
			Address: micro.String(ep.address),
			Name:    ep.name,
			Data:    ep.data,
			Payload: decodePayload(ep.name, ep.typ, ep.data),
		})

		return nil
	})

	setup(w)

	w.currentTick.timestamp = harnessNow(w)
	w.init()

	return w, nil
}

func decodePayload(name string, typ reflect.Type, data []byte) any {
	decoded := reflect.New(typ)
	if err := deserializeValue(data, decoded.Interface()); err != nil {
		panic(fmt.Sprintf("decode %s: %v", name, err))
	}

	return decoded.Elem().Interface()
}

// harnessStep resets rec and runs one step at the test clock. The system event tap is on only
// while run executes, so events the test emits between steps count as inputs, not outputs.
func harnessStep(w *World, rec *testhook.Recorder, run func()) {
	rec.Reset()
	w.step(harnessNow(w), func() {
		w.systemEventTap = func(name string, payload any) {
			rec.Emitted = append(rec.Emitted, testhook.SystemEvent{Name: name, Payload: payload})
		}
		defer func() { w.systemEventTap = nil }()

		run()
	})
}

func harnessRunSystem(w *World, rec *testhook.Recorder, s System) {
	if v := reflect.ValueOf(s); s == nil || (v.Kind() == reflect.Pointer && v.IsNil()) {
		panic(eris.Errorf("system %T is nil; pass a constructed instance", s))
	}

	bindSystem(w, s)

	harnessStep(w, rec, func() {
		w.state.beginTick()
		defer w.state.endTick()
		defer w.systemEvents.clear()

		name := fmt.Sprintf("%T", s)
		w.runSystemFn(name, oteltrace.WithAttributes(attrSystemName.String(name)), s.Run)
	})
}

func harnessRunFunc(w *World, rec *testhook.Recorder, fn func(*World)) {
	if fn == nil {
		panic(eris.New("system function is nil"))
	}

	harnessStep(w, rec, func() {
		w.state.beginTick()
		defer w.state.endTick()
		defer w.systemEvents.clear()

		name := funcName(fn)
		w.runSystemFn(name, oteltrace.WithAttributes(attrSystemName.String(name)), fn)
	})
}

func harnessSendCommand(w *World, from testhook.Sender, cmd any) error {
	name, err := valueName(cmd)
	if err != nil {
		return eris.Wrapf(err, "invalid command %T", cmd)
	}

	payload, err := serializeValue(cmd)
	if err != nil {
		return eris.Wrapf(err, "encode command %s", name)
	}

	var sender commandSender
	if from.ShardID != "" {
		sender = shardSender(micro.GetAddress(from.Project, from.ShardID))
	} else {
		sender = playerSender(from.Player)
	}

	err = w.commands.enqueue(context.Background(), &iscv1.Command{
		Name:    name,
		Address: w.address,
		Payload: payload,
	}, sender)

	return eris.Wrapf(err, "command %s", name)
}

func harnessSendSystemEvent(w *World, evt any) error {
	name, err := valueName(evt)
	if err != nil {
		return eris.Wrapf(err, "invalid system event %T", evt)
	}

	return eris.Wrapf(w.systemEvents.emitAny(name, evt), "system event %s", name)
}

func harnessCheck(w *World) error {
	if err := w.state.checkWorld(); err != nil {
		return err
	}

	return w.state.checkNoAliases()
}

func newHarnessDSTWorld(opts testhook.DSTOptions, setup func(*World)) (*World, error) {
	const dstNamespace = "dst"

	debug := false

	w, err := NewWorld(WorldOptions{
		Project:             dstNamespace,
		ShardID:             "0",
		TickRate:            1,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        opts.SnapshotRate,
		Debug:               &debug,
	})
	if err != nil {
		return nil, err
	}

	// Register the user's components, commands, events, and systems.
	setup(w)

	// Replace NATS event handlers with local handlers that check the outputs are well formed.
	w.events.registerHandler(eventKindDefault, func(_ context.Context, evt eventRecord) error {
		if evt.payload.name == "" {
			opts.OnBadOutput("nats: received event with empty name")
		}

		return nil
	})
	w.events.registerHandler(eventKindInterShardCommand, checkShardCommandOutput(opts.OnBadOutput))

	// Replace snapshot storage with the caller's, written inline rather than through the background
	// writer: a seed must produce one run, and an upload goroutine would decide which snapshots
	// survive latest-wins by how it interleaves with the tick loop.
	w.snapshotWriter.Stop(context.Background())
	w.snapshotStorage = opts.Storage
	w.snapshotWriter = snapshot.NewSyncWriter(opts.Storage, w.tel.GetLogger("snapshot"))

	// Initialize ECS and run init systems under the init span, as run and reset do.
	w.state.checkAliases = true
	w.init()

	return w, nil
}

func checkShardCommandOutput(onBad func(string)) func(context.Context, eventRecord) error {
	return func(_ context.Context, evt eventRecord) error {
		if evt.payload.name == "" {
			onBad("nats: inter-shard command has empty name")
		}

		if evt.payload.address == nil {
			onBad("nats: inter-shard command has nil address")
		}

		return nil
	}
}

func harnessCommandTypes(w *World) ([]string, map[string]reflect.Type) {
	names := w.commands.names()

	types := make(map[string]reflect.Type, len(names))
	for _, name := range names {
		types[name] = reflect.TypeOf(w.commands.zero(name))
	}

	return names, types
}

func harnessSendEncodedCommand(w *World, name string, payload []byte, player string) error {
	return w.commands.enqueue(context.Background(), &iscv1.Command{
		Name:    name,
		Address: w.address,
		Payload: payload,
	}, playerSender(player))
}

func harnessCopyState(dst, src *World) error {
	state, err := src.state.toProto()
	if err != nil {
		return err
	}

	if err := dst.state.fromProto(proto.CloneOf(state)); err != nil {
		return err
	}

	dst.currentTick = src.currentTick
	dst.judged = commandMemoryFromProto(src.judged.toProto())

	return nil
}

func harnessStartE2E(w *World, opts testhook.E2EOptions) (testhook.E2EWorld, error) {
	if w.options.NATSConfig == nil {
		w.options.NATSConfig = &micro.NATSConfig{Name: "e2e-service", URL: opts.NATSURL}
	} else {
		w.options.NATSConfig.URL = opts.NATSURL
	}

	w.options.AuthMode = AuthModeDev
	w.service = newService(w, w.options.AuthMode, w.options.ArgusAuthURL)
	w.events.registerHandler(eventKindDefault, w.service.publishDefaultEvent)

	// The harness picks entity IDs for random commands on its own goroutine while the world ticks,
	// and the entity table is not safe for concurrent use. Publish a copy at the end of each tick.
	var live atomic.Pointer[[]uint64]

	w.AddSystem(func(w *World) {
		var ids []uint64
		for eid := range w.Entities().All() {
			ids = append(ids, uint64(eid))
		}

		live.Store(&ids)
	}, WithPhase(PostUpdate), WithName("cardinaltest.publishLiveEntities"))

	if err := w.service.init(opts.ConnectAddr); err != nil {
		return testhook.E2EWorld{}, err
	}

	// E2E runs a single world instance, so cross-shard requests would otherwise fail with
	// "no responders" and drown useful signal in log noise.
	w.events.registerHandler(eventKindInterShardCommand, checkShardCommandOutput(opts.OnBadOutput))

	return testhook.E2EWorld{
		Shutdown: w.service.shutdown,
		LiveEntities: func() []uint64 {
			if ids := live.Load(); ids != nil {
				return *ids
			}

			return nil
		},
	}, nil
}
