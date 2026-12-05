// Package cardinaltest provides an in-process test harness for the spike Cardinal runtime.
package cardinaltest

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// World is an in-process shard with a manual clock.
type World struct {
	t     testing.TB
	shard *cardinal.Shard
}

// New builds a shard from modules with default options.
func New(t testing.TB, mods ...cardinal.ModuleDef) *World {
	t.Helper()

	return NewWithOptions(t, cardinal.ShardOptions{}, mods...)
}

// NewWithOptions builds a shard from modules with custom ShardOptions (e.g. Parallel or TickRate).
func NewWithOptions(t testing.TB, opts cardinal.ShardOptions, mods ...cardinal.ModuleDef) *World {
	t.Helper()

	shard, err := cardinal.NewShard(opts, mods...)
	if err != nil {
		t.Fatalf("cardinaltest.New: %v", err)
	}

	return &World{t: t, shard: shard}
}

// Shard returns the underlying Shard for advanced inspection (Schedule, Schema, etc.).
func (w *World) Shard() *cardinal.Shard {
	return w.shard
}

// Player returns a signed-in client identity.
func (*World) Player(name string) cardinal.Identity {
	return cardinal.Identity(name)
}

// Spawn creates an entity with the given components.
func (w *World) Spawn(owner cardinal.Identity, components ...any) cardinal.Entity {
	w.t.Helper()

	e, err := w.shard.Spawn(owner, components...)
	if err != nil {
		w.t.Fatalf("cardinaltest.Spawn: %v", err)
	}

	return e
}

// Destroy immediately removes e and all its component rows.
func (w *World) Destroy(e cardinal.Entity) {
	w.shard.Destroy(e)
}

// Alive reports whether e is currently live.
func (w *World) Alive(e cardinal.Entity) bool {
	return w.shard.Alive(e)
}

// Result is a pending command reply populated when the command's tick finishes.
type Result struct {
	res *cardinal.CommandResult
}

// Err returns the command's reply error, or nil if it succeeded.
func (r Result) Err() error {
	return r.res.Err()
}

// Send queues a command for the next tick.
func (w *World) Send(from cardinal.Identity, cmd any) Result {
	w.t.Helper()

	res, err := w.shard.Enqueue(from, cmd)
	if err != nil {
		w.t.Fatalf("cardinaltest.Send(%T): %v", cmd, err)
	}

	return Result{res: res}
}

// Tick runs one tick and fails the test if a system panics.
func (w *World) Tick() {
	w.t.Helper()

	if _, err := w.shard.Tick(); err != nil {
		w.t.Fatalf("cardinaltest.Tick: %v", err)
	}
}

// TickErr runs one tick and returns any tick-level error (such as ErrTickPanicked)
// without failing the test.
func (w *World) TickErr() (cardinal.TickResult, error) {
	return w.shard.Tick()
}

// TickN runs n consecutive ticks.
func (w *World) TickN(n int) {
	w.t.Helper()

	for range n {
		w.Tick()
	}
}

// TickNum returns the last committed tick number.
func (w *World) TickNum() cardinal.TickNum {
	return w.shard.TickNum()
}

// Changes returns the ChangeSet emitted by the last committed tick.
func (w *World) Changes() cardinal.ChangeSet {
	return w.shard.LastChanges()
}

// Get reads component T on entity e.
func Get[T any](w *World, e cardinal.Entity) (T, bool) {
	return cardinal.Get[T](w.shard, e)
}

// Set writes component T on entity e outside a tick.
func Set[T any](w *World, e cardinal.Entity, v T) {
	w.t.Helper()

	if err := cardinal.Set(w.shard, e, v); err != nil {
		w.t.Fatalf("cardinaltest.Set[%T]: %v", v, err)
	}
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

	if err := cardinal.SetSingleton(w.shard, v); err != nil {
		w.t.Fatalf("cardinaltest.SetSingleton[%T]: %v", v, err)
	}
}

// SendSignal stages an intra-tick signal T for the next Tick (used to drive isolated modules).
func SendSignal[T any](w *World, v T) {
	w.t.Helper()

	if err := cardinal.SendSignal(w.shard, v); err != nil {
		w.t.Fatalf("cardinaltest.SendSignal[%T]: %v", v, err)
	}
}

// Events returns events of type T emitted in the last committed tick.
func Events[T any](w *World) []T {
	return cardinal.Events[T](w.shard)
}
