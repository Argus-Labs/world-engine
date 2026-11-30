package cardinal

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/argus-labs/world-engine/pkg/micro"
	"github.com/argus-labs/world-engine/pkg/telemetry"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"github.com/rotisserie/eris"
	"github.com/rs/zerolog"
	oteltrace "go.opentelemetry.io/otel/trace"
)

type recordedEvent struct {
	recipient string
	name      string
	data      []byte
	payload   any
}

type recordedShardCommand struct {
	address *micro.ServiceAddress
	name    string
	data    []byte
	payload any
}

type recordedSystemEvent struct {
	name    string
	payload any
}

// TestWorld runs a game's systems inside a Go test, one step at a time. It embeds *World, so tests
// seed and read state with the normal API (w.Create, w.Component, w.SystemEvent, etc.).
//
//	func TestCombat(t *testing.T) {
//	    w := cardinal.NewTestWorld(t, game.Register)
//	    health := w.Component[game.Health]()
//	    target := w.Create()
//	    health.Set(target, game.Health{HP: 100})
//	    w.SendCommand("alice", game.Attack{Target: target, Damage: 30})
//	    w.Tick()
//	    assert.Equal(t, 70, health.MustGet(target).HP)
//	}
//
// A step is RunSystem, RunFunc, or Tick. Each step drains the queued commands, dispatches events
// and shard commands, encodes the world state as a snapshot would, and increments the tick height,
// exactly as a production tick does. Events and ShardCommands return what the last step dispatched,
// which is everything sent since the step before it, including sends from Init systems and from the
// test itself. Emitted returns the system events the last step's systems emitted.
//
// Two methods shadow World's:
//   - Tick runs one production tick at the test clock. w.World.Tick(timestamp) runs one at another
//     time but is not a step: Events and ShardCommands add its outputs to the last step's, and
//     Emitted does not record its system events.
//   - StartGame fails the test. A TestWorld never connects to NATS.
//
// Everything runs on the test goroutine. A step at tick height h runs at [time.Unix](h, 0), and so
// do Init systems at height 0. The height increments at the end of each step, so between steps
// Timestamp is the last step's time, one second behind TickHeight.
type TestWorld struct {
	*World

	tb testing.TB

	// Outputs of the last step.
	events        []recordedEvent
	shardCommands []recordedShardCommand
	emitted       []recordedSystemEvent

	// Digests after init and after each step. Recorded only when non-nil, which only
	// RequireDeterministic sets.
	digests []stepDigest
}

// Sent is an event that a step delivered with Broadcast or SendTo.
type Sent[T any] struct {
	Recipient string // "" for Broadcast
	Payload   T
}

// ShardCommand is a command that a step sent to another shard with SendToShard.
type ShardCommand[T any] struct {
	To      OtherWorld
	Payload T
}

// NewTestWorld builds a world for testing systems. setup registers components, commands, events,
// system events and systems, as a game's main does before StartGame. NewTestWorld then runs the init
// systems, as StartGame does, and closes registration.
//
// The world reads no environment variables and starts no NATS connection, telemetry exporter or
// snapshot storage. Logs go to the test log.
func NewTestWorld(t testing.TB, setup func(w *World)) *TestWorld {
	t.Helper()

	tel := telemetry.Telemetry{Logger: zerolog.New(zerolog.NewTestWriter(t))}

	metrics, err := newWorldMetrics(0)
	if err != nil {
		t.Fatal(err)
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
		// stored it rather than a production snapshot. TickRate 1 matches TestWorld.now (1s/tick).
		options: WorldOptions{TickRate: 1, SnapshotRate: 1},
		tel:     tel,
		metrics: metrics,
	}
	w.state.checkAliases = true
	// RegisterCommand records the command with the service. The service is never started.
	w.service = newService(w, AuthModeDev, "")

	tw := &TestWorld{World: w, tb: t}
	// Both handlers decode the eagerly encoded MessagePack bytes into a fresh value so tests see
	// exactly what a receiver would get.
	w.events.registerHandler(eventKindDefault, func(_ context.Context, evt eventRecord) error {
		ep, ok := evt.payload.(encodedEventPayload)
		assert.That(ok, "event payload is %T, want encodedEventPayload", evt.payload)
		tw.events = append(tw.events, recordedEvent{
			recipient: evt.recipient,
			name:      ep.name,
			data:      ep.data,
			payload:   decodePayload(ep.name, ep.typ, ep.data),
		})

		return nil
	})
	w.events.registerHandler(eventKindInterShardCommand, func(_ context.Context, evt eventRecord) error {
		ep, ok := evt.payload.(encodedEventPayload)
		assert.That(ok, "inter-shard command payload is %T, want encodedEventPayload", evt.payload)

		tw.shardCommands = append(tw.shardCommands, recordedShardCommand{
			address: ep.address,
			name:    ep.name,
			data:    ep.data,
			payload: decodePayload(ep.name, ep.typ, ep.data),
		})

		return nil
	})

	setup(w)

	w.currentTick.timestamp = tw.now()
	w.init()

	return tw
}

func decodePayload(name string, typ reflect.Type, data []byte) any {
	decoded := reflect.New(typ)
	if err := deserializeValue(data, decoded.Interface()); err != nil {
		panic(fmt.Sprintf("decode %s: %v", name, err))
	}

	return decoded.Elem().Interface()
}

// SendCommand sends cmd from player the way a client does. The command is encoded, decoded by its
// queue and read by its Command[T] handle during the next step only. It fails the test if the
// command type was not registered in setup.
func (w *TestWorld) SendCommand(player string, cmd any) {
	w.tb.Helper()
	w.enqueueTestCommand(playerSender(player), cmd)
}

// SendShardCommand sends cmd from another shard addressed by from, the way SendToShard does in
// production. It fails the test if the command type was not registered in setup or from.ShardID is
// empty.
func (w *TestWorld) SendShardCommand(from OtherWorld, cmd any) {
	w.tb.Helper()

	if from.ShardID == "" {
		w.tb.Fatal("cardinal: SendShardCommand requires non-empty from.ShardID")
	}

	w.enqueueTestCommand(shardSender(micro.GetAddress(from.Project, from.ShardID)), cmd)
}

func (w *TestWorld) enqueueTestCommand(sender commandSender, cmd any) {
	w.tb.Helper()

	name, err := valueName(cmd)
	if err != nil {
		w.tb.Fatalf("cardinal: invalid SendCommand %T: %v", cmd, err)
	}

	payload, err := serializeValue(cmd)
	if err != nil {
		w.tb.Fatalf("cardinal: encode SendCommand %s: %v", name, err)
	}

	err = w.commands.enqueue(context.Background(), &iscv1.Command{
		Name:    name,
		Address: w.address,
		Payload: payload,
	}, sender)
	if err != nil {
		w.tb.Fatalf("cardinal: SendCommand %s: %v", name, err)
	}
}

// SendSystemEvent seeds an intra-tick system event before the next RunSystem, RunFunc, or Tick,
// mirroring SendCommand without requiring a manual SystemEvent[T] handle lookup. It fails the test
// if the event type was not registered in setup.
func (w *TestWorld) SendSystemEvent(evt any) {
	w.tb.Helper()

	name, err := valueName(evt)
	if err != nil {
		w.tb.Fatalf("cardinal: invalid SendSystemEvent %T: %v", evt, err)
	}

	if err := w.systemEvents.emitAny(name, evt); err != nil {
		w.tb.Fatalf("cardinal: SendSystemEvent %s: %v", name, err)
	}
}

// RunSystem runs exactly one system as a step. The system need not be registered; any zero-valued
// exported handle or query fields on *S are auto-wired from w before running, matching
// World.RegisterSystem. System events emitted before the step are visible to it and are cleared
// when it returns, as at the end of a tick. It runs under a span named after the system like a
// registered system, without the hook attribute.
func (w *TestWorld) RunSystem(s System) {
	if v := reflect.ValueOf(s); s == nil || (v.Kind() == reflect.Pointer && v.IsNil()) {
		panic(eris.Errorf("system %T is nil; pass a constructed instance", s))
	}

	bindSystem(w.World, s)

	w.runStep(func() {
		w.state.beginTick()
		defer w.state.endTick()
		defer w.systemEvents.clear()

		name := fmt.Sprintf("%T", s)
		w.runSystemFn(name, oteltrace.WithAttributes(attrSystemName.String(name)), s.Run)
	})
}

// RunFunc runs a single system function as a step, mirroring RunSystem without requiring a System
// wrapper type.
func (w *TestWorld) RunFunc(fn func(*World)) {
	if fn == nil {
		panic(eris.New("system function is nil"))
	}

	w.runStep(func() {
		w.state.beginTick()
		defer w.state.endTick()
		defer w.systemEvents.clear()

		name := funcName(fn)
		w.runSystemFn(name, oteltrace.WithAttributes(attrSystemName.String(name)), fn)
	})
}

// Tick runs one production tick as a step: every PreUpdate, Update and PostUpdate system in order.
func (w *TestWorld) Tick() {
	w.runStep(w.tickECS)
}

// StartGame fails the test. A TestWorld has no NATS connection or run loop; drive it with Tick,
// RunSystem, or RunFunc.
func (w *TestWorld) StartGame() {
	w.tb.Helper()
	w.tb.Fatal("cardinal: StartGame called on a TestWorld; drive it with Tick, RunSystem, or RunFunc")
}

// Events returns the events of type T that the last step dispatched, in the order they were sent.
func (w *TestWorld) Events[T any]() []Sent[T] {
	var sent []Sent[T]

	for _, evt := range w.events {
		if payload, ok := evt.payload.(T); ok {
			sent = append(sent, Sent[T]{Recipient: evt.recipient, Payload: payload})
		}
	}

	return sent
}

// Emitted returns the system events of type T that systems emitted during the last step, in order.
// Events the test emitted before the step are inputs and are not included.
func (w *TestWorld) Emitted[T any]() []T {
	var emitted []T
	for _, systemEvent := range w.emitted {
		if typed, ok := systemEvent.payload.(T); ok {
			emitted = append(emitted, typed)
		}
	}

	return emitted
}

// ShardCommands returns the commands of type T that the last step sent with SendToShard, in order.
func (w *TestWorld) ShardCommands[T any]() []ShardCommand[T] {
	var sent []ShardCommand[T]

	for _, cmd := range w.shardCommands {
		payload, ok := cmd.payload.(T)
		if !ok {
			continue
		}

		sent = append(sent, ShardCommand[T]{
			To: OtherWorld{
				Project: cmd.address.GetProject(),
				ShardID: cmd.address.GetServiceId(),
			},
			Payload: payload,
		})
	}

	return sent
}

// runStep resets the outputs and runs one step at the test clock. The system event tap is on only
// while run executes, so events the test emits between steps count as inputs, not outputs.
func (w *TestWorld) runStep(run func()) {
	w.events, w.shardCommands, w.emitted = nil, nil, nil
	w.step(w.now(), func() {
		w.systemEventTap = func(name string, payload any) {
			w.emitted = append(w.emitted, recordedSystemEvent{name: name, payload: payload})
		}
		defer func() { w.systemEventTap = nil }()

		run()
	})

	if w.digests != nil {
		w.digests = append(w.digests, w.digest())
	}
}

// now is the test clock: one second per tick, starting at the Unix epoch.
func (w *TestWorld) now() time.Time {
	return time.Unix(int64(w.currentTick.height), 0) //nolint:gosec // tick height stays far below int64 max
}

// RequireDeterministic runs script on two fresh worlds built by setup and fails the test at the
// first step after which they differ in world state, events, shard commands or emitted system
// events, or when they differ after script returns.
//
// Step 0 is the world after init. Step n is the nth RunSystem, RunFunc, or Tick the script makes.
// Ticks the script runs with w.World.Tick(timestamp) are not steps, so their effect is compared
// only when script returns.
//
// The check compares two runs in one process, so it catches nondeterminism only when those runs
// differ. Package state, unseeded randomness and nanosecond clock reads almost always do. Iteration
// over a map of a few keys, or a clock read at second granularity, often does not: range over
// [slices.Sorted]([maps.Keys](m)) and read w.Timestamp() instead of [time.Now].
func RequireDeterministic(t testing.TB, setup func(w *World), script func(w *TestWorld)) {
	t.Helper()

	first, second := recordRun(t, setup, script), recordRun(t, setup, script)
	for step := range min(len(first.steps), len(second.steps)) {
		if diff := first.steps[step].diff(second.steps[step]); diff != "" {
			t.Fatalf("cardinal: RequireDeterministic: step %d differs between runs in %s", step, diff)
		}
	}

	if len(first.steps) != len(second.steps) {
		t.Fatalf("cardinal: RequireDeterministic: the first run made %d steps, the second %d",
			len(first.steps)-1, len(second.steps)-1)
	}

	if diff := first.end.diff(second.end); diff != "" {
		t.Fatalf("cardinal: RequireDeterministic: the runs differ in %s when the script returns", diff)
	}
}

// recordedRun holds one RequireDeterministic run's digests: after init and each step, and after script
// returns.
type recordedRun struct {
	steps []stepDigest
	end   stepDigest
}

// recordRun runs script on a fresh world and returns its digests.
func recordRun(t testing.TB, setup func(w *World), script func(w *TestWorld)) recordedRun {
	t.Helper()
	w := NewTestWorld(t, setup)
	w.digests = []stepDigest{w.digest()}
	script(w)

	return recordedRun{steps: w.digests, end: w.digest()}
}

// stepDigest fingerprints the world after one step: its encoded state and each kind of output.
type stepDigest struct {
	state, events, shardCommands, emitted [sha256.Size]byte
}

func (w *TestWorld) digest() stepDigest {
	var events, shardCommands, emitted []byte
	for _, evt := range w.events {
		events = appendEncodedPayload(appendString(events, evt.recipient), evt.name, evt.data)
	}

	for _, cmd := range w.shardCommands {
		shardCommands = appendEncodedPayload(appendString(shardCommands, micro.String(cmd.address)), cmd.name, cmd.data)
	}

	for _, systemEvent := range w.emitted {
		payload, err := serializeValue(systemEvent.payload)
		if err != nil {
			panic(fmt.Sprintf("encode %s: %v", systemEvent.name, err))
		}

		emitted = appendEncodedPayload(emitted, systemEvent.name, payload)
	}

	return stepDigest{
		state:         sha256.Sum256(w.state.encodeState()),
		events:        sha256.Sum256(events),
		shardCommands: sha256.Sum256(shardCommands),
		emitted:       sha256.Sum256(emitted),
	}
}

// diff names the parts of d that differ from other, or returns "" when none do.
func (d stepDigest) diff(other stepDigest) string {
	var parts []string
	if d.state != other.state {
		parts = append(parts, "world state")
	}

	if d.events != other.events {
		parts = append(parts, "events")
	}

	if d.shardCommands != other.shardCommands {
		parts = append(parts, "shard commands")
	}

	if d.emitted != other.emitted {
		parts = append(parts, "emitted system events")
	}

	return strings.Join(parts, ", ")
}

// appendString and appendEncodedPayload length-prefix every value, so adjacent values cannot run together.
func appendString(b []byte, s string) []byte {
	return append(binary.AppendUvarint(b, uint64(len(s))), s...)
}

func appendEncodedPayload(b []byte, name string, payload []byte) []byte {
	b = appendString(b, name)
	b = binary.AppendUvarint(b, uint64(len(payload)))

	return append(b, payload...)
}
