// Package cardinaltest is an in-process test harness for cardinal shards.
//
// A World wraps a shard with a manual clock. Tests seed state with Spawn and Set, queue commands
// with Send, step with Tick, and read back with Get, Events and Changes.
//
// Every World also runs a second shard built from the same modules and fed the same edits and
// inputs. After every tick the two digests must match, and each shard's incremental digest must
// equal one computed from scratch; otherwise the test fails. Go randomises map iteration, so most
// ordering bugs in a system show up on the first run. A system that touches anything outside the
// shard runs twice per tick under this check: call DisableShadow for such tests.
package cardinaltest

import (
	"reflect"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// World is an in-process shard with a manual clock.
type World struct {
	t      testing.TB
	shard  *cardinal.Shard
	shadow *cardinal.Shard
	schema map[reflect.Type]cardinal.SchemaEntry

	pending []cardinal.Input
	results []*outcome
	seq     uint64
	last    cardinal.TickResult
}

// outcome is where a queued input's reply lands once its tick has run.
type outcome struct {
	err    error
	signal bool
}

// New builds a shard from modules with default options. Determinism checks run on every Tick.
func New(t testing.TB, mods ...cardinal.ModuleDef) *World {
	t.Helper()

	return NewWithOptions(t, cardinal.ShardOptions{}, mods...)
}

// NewWithOptions builds a shard from modules with the given ShardOptions.
func NewWithOptions(t testing.TB, opts cardinal.ShardOptions, mods ...cardinal.ModuleDef) *World {
	t.Helper()

	shard, err := cardinal.NewShard(opts, mods...)
	if err != nil {
		t.Fatalf("cardinaltest.New: %v", err)
	}

	shadow, err := cardinal.NewShard(opts, mods...)
	if err != nil {
		t.Fatalf("cardinaltest.New: second shard: %v", err)
	}

	w := &World{t: t, shard: shard, shadow: shadow, schema: make(map[reflect.Type]cardinal.SchemaEntry)}
	for _, entry := range shard.Schema() {
		w.schema[entry.Type] = entry
	}

	return w
}

// DisableShadow turns off the second shard. Use it when a system has effects outside the shard,
// such as a counter in the test, that must happen once per tick.
func (w *World) DisableShadow() {
	w.shadow = nil
}

// Shard returns the underlying Shard, for Schedule, Schema, View and the like.
func (w *World) Shard() *cardinal.Shard {
	return w.shard
}

// Player returns a signed-in client identity.
func (*World) Player(name string) cardinal.Identity {
	return cardinal.PlayerIdentity(name)
}

// each runs edit on the shard and on its shadow.
func (w *World) each(edit func(s *cardinal.Shard)) {
	edit(w.shard)

	if w.shadow != nil {
		edit(w.shadow)
	}
}

// Spawn creates an entity with the given components.
func (w *World) Spawn(owner cardinal.Identity, components ...any) cardinal.Entity {
	w.t.Helper()

	var spawned cardinal.Entity

	w.each(func(s *cardinal.Shard) {
		e, err := s.Spawn(owner, components...)
		if err != nil {
			w.t.Fatalf("cardinaltest.Spawn: %v", err)
		}

		if s != w.shard && e != spawned {
			w.t.Fatalf("cardinaltest.Spawn: the two shards disagree on the new entity: %s and %s", spawned, e)
		}

		spawned = e
	})

	return spawned
}

// Destroy removes e and all its component rows at once.
func (w *World) Destroy(e cardinal.Entity) {
	w.each(func(s *cardinal.Shard) { s.Destroy(e) })
}

// Alive reports whether e is currently live.
func (w *World) Alive(e cardinal.Entity) bool {
	return w.shard.Alive(e)
}

// Result is a pending command reply, filled in when the command's tick has run.
type Result struct {
	out *outcome
}

// Err returns the command's reply error, or nil if it succeeded. A rejection satisfies
// cardinal.IsRejection; a command its system never reached is cardinal.ErrUnhandled; a command
// whose tick aborted wraps cardinal.ErrTickAborted.
func (r Result) Err() error {
	return r.out.err
}

// Send queues a command for the next tick.
func (w *World) Send(from cardinal.Identity, cmd any) Result {
	w.t.Helper()

	if entry, ok := w.schema[reflect.TypeOf(cmd)]; !ok || entry.Kind != cardinal.KindCommand {
		w.t.Fatalf("cardinaltest.Send(%T): not a registered command", cmd)
	}

	return Result{out: w.queue(from, cmd, false)}
}

func (w *World) queue(from cardinal.Identity, body any, signal bool) *outcome {
	w.seq++
	out := &outcome{signal: signal}

	w.pending = append(w.pending, cardinal.Input{Sender: from, Seq: w.seq, Body: body})
	w.results = append(w.results, out)

	return out
}

// Tick runs one tick. It fails the test if a system panics, naming the system.
func (w *World) Tick() {
	w.t.Helper()

	if _, err := w.step(""); err != nil {
		w.t.Fatalf("cardinaltest.Tick: %v", err)
	}
}

// TickErr runs one tick and returns the error of an aborted tick instead of failing the test.
func (w *World) TickErr() (cardinal.TickResult, error) {
	w.t.Helper()

	return w.step("")
}

// TickN runs n consecutive ticks.
func (w *World) TickN(n int) {
	w.t.Helper()

	for range n {
		w.Tick()
	}
}

// step runs one tick on the shard and its shadow, running only the named system when one is
// given, and applies the determinism checks.
func (w *World) step(system string) (cardinal.TickResult, error) {
	w.t.Helper()

	in := cardinal.TickInput{Inputs: w.pending}
	before := w.shard.Digest()

	res, err := run(w.shard, system, in)
	if w.shadow != nil {
		_, shadowErr := run(w.shadow, system, in)
		if (err == nil) != (shadowErr == nil) {
			w.t.Fatalf("cardinaltest: determinism check failed: one shard aborted (%v) and the other did not (%v)",
				err, shadowErr)
		}

		if a, b := w.shard.Digest(), w.shadow.Digest(); a != b {
			w.t.Fatalf("cardinaltest: determinism check failed at tick %d: digests %016x and %016x differ",
				w.shard.TickNum(), a, b)
		}
	}

	if inc, scratch := w.shard.Digest(), w.shard.RecomputeDigest(); inc != scratch {
		w.t.Fatalf("cardinaltest: incremental digest %016x differs from the recomputed %016x at tick %d",
			inc, scratch, w.shard.TickNum())
	}

	if err != nil && w.shard.Digest() != before {
		w.t.Fatalf("cardinaltest: an aborted tick changed the digest")
	}

	w.settle(res, err)

	return res, err
}

func run(s *cardinal.Shard, system string, in cardinal.TickInput) (cardinal.TickResult, error) {
	if system == "" {
		return s.Tick(in)
	}

	return s.TickSystem(system, in)
}

// settle hands each queued input its reply and remembers the tick's result.
func (w *World) settle(res cardinal.TickResult, err error) {
	w.t.Helper()

	for i, out := range w.results {
		switch {
		case err != nil:
			out.err = err
		case out.signal && !res.Replies[i].OK():
			w.t.Fatalf("cardinaltest.SendSignal(%T): %v", w.pending[i].Body, res.Replies[i].Err)
		default:
			out.err = res.Replies[i].Err
		}
	}

	w.pending = w.pending[:0]
	w.results = w.results[:0]
	w.last = res
}

// TickNum returns the last committed tick number.
func (w *World) TickNum() cardinal.TickNum {
	return w.shard.TickNum()
}

// Digest returns the shard's state digest.
func (w *World) Digest() uint64 {
	return w.shard.Digest()
}

// Changes returns the ChangeSet of the last tick, or an empty one if that tick aborted. Its
// contents are valid until the next tick.
func (w *World) Changes() cardinal.ChangeSet {
	return w.last.Changes
}

// Snapshot is a copy of a World's state taken by World.Snapshot.
type Snapshot struct {
	main   *cardinal.Checkpoint
	shadow *cardinal.Checkpoint
}

// Snapshot copies the world's whole state.
func (w *World) Snapshot() *Snapshot {
	snap := &Snapshot{main: w.shard.Checkpoint()}
	if w.shadow != nil {
		snap.shadow = w.shadow.Checkpoint()
	}

	return snap
}

// Restore puts the world back to a snapshot taken from it. Inputs still queued stay queued.
func (w *World) Restore(snap *Snapshot) {
	w.t.Helper()

	if err := w.shard.Restore(snap.main); err != nil {
		w.t.Fatalf("cardinaltest.Restore: %v", err)
	}

	if w.shadow != nil {
		if err := w.shadow.Restore(snap.shadow); err != nil {
			w.t.Fatalf("cardinaltest.Restore: second shard: %v", err)
		}
	}

	w.last = cardinal.TickResult{}
}

// Get reads component T on entity e.
func Get[T any](w *World, e cardinal.Entity) (T, bool) {
	return cardinal.Get[T](w.shard, e)
}

// Has reports whether entity e has component T.
func Has[T any](w *World, e cardinal.Entity) bool {
	return cardinal.Has[T](w.shard, e)
}

// Set writes component T on entity e outside a tick.
func Set[T any](w *World, e cardinal.Entity, v T) {
	w.t.Helper()

	w.each(func(s *cardinal.Shard) {
		if err := cardinal.Set(s, e, v); err != nil {
			w.t.Fatalf("cardinaltest.Set[%T]: %v", v, err)
		}
	})
}

// Delete removes component T from entity e outside a tick.
func Delete[T any](w *World, e cardinal.Entity) {
	w.t.Helper()

	w.each(func(s *cardinal.Shard) {
		if err := cardinal.Delete[T](s, e); err != nil {
			w.t.Fatalf("cardinaltest.Delete: %v", err)
		}
	})
}

// GetSingleton reads singleton T.
func GetSingleton[T any](w *World) T {
	w.t.Helper()

	v, ok := cardinal.GetSingleton[T](w.shard)
	if !ok {
		w.t.Fatalf("cardinaltest.GetSingleton[%T]: not registered", v)
	}

	return v
}

// SetSingleton replaces singleton T outside a tick.
func SetSingleton[T any](w *World, v T) {
	w.t.Helper()

	w.each(func(s *cardinal.Shard) {
		if err := cardinal.SetSingleton(s, v); err != nil {
			w.t.Fatalf("cardinaltest.SetSingleton[%T]: %v", v, err)
		}
	})
}

// SendSignal queues a value of an External signal for the next tick, as the host would inject it.
// It is how a test drives one module in place of the modules that would feed it.
func SendSignal[T any](w *World, v T) {
	w.t.Helper()

	if entry, ok := w.schema[reflect.TypeFor[T]()]; !ok || entry.Kind != cardinal.KindSignal || !entry.External {
		w.t.Fatalf("cardinaltest.SendSignal[%T]: not a signal declared External", v)
	}

	w.queue(cardinal.HostIdentity, v, true)
}

// Signals returns the signals of type T sent during the last tick, in stream order. With
// RunSystem it shows what one system sent.
func Signals[T any](w *World) []T {
	return cardinal.SignalsOf[T](w.shard)
}

// Events returns the events of type T emitted by the last tick, or none if that tick aborted.
func Events[T any](w *World) []T {
	events := cardinal.EventsOf[T](w.last.Changes)
	if len(events) == 0 {
		return nil
	}

	return append([]T(nil), events...)
}

// RunSystem runs one tick in which only system S runs, against the state the test prepared.
// Queued commands and signals are delivered to it; read what it did with Get, Events and Signals.
// It fails the test if S is not in the shard's schedule or if it panics.
func RunSystem[S interface{ Run(cardinal.Tick) }](w *World) {
	w.t.Helper()

	want := reflect.TypeFor[S]()

	for _, sys := range w.shard.Schedule() {
		if sys.Type != want {
			continue
		}

		if _, err := w.step(sys.Name); err != nil {
			w.t.Fatalf("cardinaltest.RunSystem[%s]: %v", want.String(), err)
		}

		return
	}

	w.t.Fatalf("cardinaltest.RunSystem[%s]: no such system in the schedule", want.String())
}

// RequireDeterministic runs a scenario twice, in two worlds built by build, and fails the test at
// the first tick whose digests differ. step is called before each tick, with the tick's index
// from 0, to queue that tick's inputs; it may be nil.
func RequireDeterministic(t testing.TB, ticks int, build func() *World, step func(w *World, tick int)) {
	t.Helper()

	a, b := build(), build()
	if a.Digest() != b.Digest() {
		t.Fatalf("cardinaltest.RequireDeterministic: digests differ before the first tick")
	}

	for i := range ticks {
		if step != nil {
			step(a, i)
			step(b, i)
		}

		a.Tick()
		b.Tick()

		if a.Digest() != b.Digest() {
			t.Fatalf("cardinaltest.RequireDeterministic: digests %016x and %016x differ at tick %d",
				a.Digest(), b.Digest(), a.TickNum())
		}
	}
}
