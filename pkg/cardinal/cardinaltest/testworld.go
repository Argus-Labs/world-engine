package cardinaltest

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/testhook"
	"github.com/rs/zerolog"
)

// TestWorld runs a game's systems inside a Go test, one step at a time. It embeds *World, so tests
// seed and read state with the normal API (w.Create, w.Component, w.SystemEvent, etc.).
//
//	func TestCombat(t *testing.T) {
//	    w := cardinaltest.NewTestWorld(t, game.Register)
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
	*cardinal.World

	tb testing.TB

	// Outputs of the last step.
	rec testhook.Recorder

	// Digests after init and after each step. Recorded only when non-nil, which only
	// RequireDeterministic sets.
	digests []stepDigest
}

// Sent is an event that a step delivered with Broadcast or SendTo.
type Sent[T any] struct {
	Recipient cardinal.PlayerID // "" for Broadcast
	Payload   T
}

// ShardCommand is a command that a step sent to another shard with SendToShard.
type ShardCommand[T any] struct {
	To      cardinal.OtherWorld
	Payload T
}

// NewTestWorld builds a world for testing systems. setup registers components, commands, events,
// system events and systems, as a game's main does before StartGame. NewTestWorld then runs the init
// systems, as StartGame does, and closes registration.
//
// The world reads no environment variables and starts no NATS connection, telemetry exporter or
// snapshot storage. Logs go to the test log.
func NewTestWorld(t testing.TB, setup func(w *cardinal.World)) *TestWorld {
	t.Helper()

	tw := &TestWorld{tb: t}

	w, err := hooks.NewTestWorld(zerolog.NewTestWriter(t), setup, &tw.rec)
	if err != nil {
		t.Fatal(err)
	}

	tw.World = w

	return tw
}

// SendCommand sends cmd from player the way a client does. The command is encoded, decoded by its
// queue and read by its Command[T] handle during the next step only. It fails the test if the
// command type was not registered in setup.
func (w *TestWorld) SendCommand(player cardinal.PlayerID, cmd any) {
	w.tb.Helper()

	if err := hooks.SendCommand(w.World, sender{Player: player}, cmd); err != nil {
		w.tb.Fatalf("cardinaltest: SendCommand: %v", err)
	}
}

// SendShardCommand sends cmd from another shard addressed by from, the way SendToShard does in
// production. It fails the test if the command type was not registered in setup or from.ShardID is
// empty.
func (w *TestWorld) SendShardCommand(from cardinal.OtherWorld, cmd any) {
	w.tb.Helper()

	if from.ShardID == "" {
		w.tb.Fatal("cardinaltest: SendShardCommand requires non-empty from.ShardID")
	}

	if err := hooks.SendCommand(w.World, sender{Project: from.Project, ShardID: from.ShardID}, cmd); err != nil {
		w.tb.Fatalf("cardinaltest: SendShardCommand: %v", err)
	}
}

// SendSystemEvent seeds an intra-tick system event before the next RunSystem, RunFunc, or Tick,
// mirroring SendCommand without requiring a manual SystemEvent[T] handle lookup. It fails the test
// if the event type was not registered in setup.
func (w *TestWorld) SendSystemEvent(evt any) {
	w.tb.Helper()

	if err := hooks.SendSystemEvent(w.World, evt); err != nil {
		w.tb.Fatalf("cardinaltest: SendSystemEvent: %v", err)
	}
}

// RunSystem runs exactly one system as a step. The system need not be registered; any zero-valued
// exported handle or query fields on *S are auto-wired from w before running, matching
// World.RegisterSystem. System events emitted before the step are visible to it and are cleared
// when it returns, as at the end of a tick. It runs under a span named after the system like a
// registered system, without the hook attribute.
func (w *TestWorld) RunSystem(s cardinal.System) {
	hooks.RunSystem(w.World, &w.rec, s)
	w.recordDigest()
}

// RunFunc runs a single system function as a step, mirroring RunSystem without requiring a System
// wrapper type.
func (w *TestWorld) RunFunc(fn func(*cardinal.World)) {
	hooks.RunFunc(w.World, &w.rec, fn)
	w.recordDigest()
}

// Tick runs one production tick as a step: every PreUpdate, Update and PostUpdate system in order.
func (w *TestWorld) Tick() {
	hooks.Tick(w.World, &w.rec)
	w.recordDigest()
}

// StartGame fails the test. A TestWorld has no NATS connection or run loop; drive it with Tick,
// RunSystem, or RunFunc.
func (w *TestWorld) StartGame() {
	w.tb.Helper()
	w.tb.Fatal("cardinaltest: StartGame called on a TestWorld; drive it with Tick, RunSystem, or RunFunc")
}

// Events returns the events of type T that the last step dispatched, in the order they were sent.
func (w *TestWorld) Events[T any]() []Sent[T] {
	var sent []Sent[T]

	for _, evt := range w.rec.Events {
		if payload, ok := evt.Payload.(T); ok {
			sent = append(sent, Sent[T]{Recipient: evt.Recipient, Payload: payload})
		}
	}

	return sent
}

// Emitted returns the system events of type T that systems emitted during the last step, in order.
// Events the test emitted before the step are inputs and are not included.
func (w *TestWorld) Emitted[T any]() []T {
	var emitted []T

	for _, systemEvent := range w.rec.Emitted {
		if typed, ok := systemEvent.Payload.(T); ok {
			emitted = append(emitted, typed)
		}
	}

	return emitted
}

// ShardCommands returns the commands of type T that the last step sent with SendToShard, in order.
func (w *TestWorld) ShardCommands[T any]() []ShardCommand[T] {
	var sent []ShardCommand[T]

	for _, cmd := range w.rec.ShardCommands {
		payload, ok := cmd.Payload.(T)
		if !ok {
			continue
		}

		sent = append(sent, ShardCommand[T]{
			To:      cardinal.OtherWorld{Project: cmd.Project, ShardID: cmd.ShardID},
			Payload: payload,
		})
	}

	return sent
}

func (w *TestWorld) recordDigest() {
	if w.digests != nil {
		w.digests = append(w.digests, w.digest())
	}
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
func RequireDeterministic(t testing.TB, setup func(w *cardinal.World), script func(w *TestWorld)) {
	t.Helper()

	first, second := recordRun(t, setup, script), recordRun(t, setup, script)
	for step := range min(len(first.steps), len(second.steps)) {
		if diff := first.steps[step].diff(second.steps[step]); diff != "" {
			t.Fatalf("cardinaltest: RequireDeterministic: step %d differs between runs in %s", step, diff)
		}
	}

	if len(first.steps) != len(second.steps) {
		t.Fatalf("cardinaltest: RequireDeterministic: the first run made %d steps, the second %d",
			len(first.steps)-1, len(second.steps)-1)
	}

	if diff := first.end.diff(second.end); diff != "" {
		t.Fatalf("cardinaltest: RequireDeterministic: the runs differ in %s when the script returns", diff)
	}
}

// recordedRun holds one RequireDeterministic run's digests: after init and each step, and after script
// returns.
type recordedRun struct {
	steps []stepDigest
	end   stepDigest
}

// recordRun runs script on a fresh world and returns its digests.
func recordRun(t testing.TB, setup func(w *cardinal.World), script func(w *TestWorld)) recordedRun {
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
	for _, evt := range w.rec.Events {
		events = appendEncodedPayload(appendString(events, evt.Recipient), evt.Name, evt.Data)
	}

	for _, cmd := range w.rec.ShardCommands {
		shardCommands = appendEncodedPayload(appendString(shardCommands, cmd.Address), cmd.Name, cmd.Data)
	}

	for _, systemEvent := range w.rec.Emitted {
		payload, err := hooks.Encode(systemEvent.Payload)
		if err != nil {
			panic(fmt.Sprintf("encode %s: %v", systemEvent.Name, err))
		}

		emitted = appendEncodedPayload(emitted, systemEvent.Name, payload)
	}

	return stepDigest{
		state:         sha256.Sum256(hooks.StateBytes(w.World)),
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
