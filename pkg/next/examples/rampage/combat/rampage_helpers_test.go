package combat_test

// Helpers shared by the tests ported from Rampage. Each test file is named after the Rampage test
// file it ports; testdata/manifest.tsv maps every Rampage test to its port.

import (
	"reflect"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// sendHook raises one hook for HookExecutorSystem, as a projectile, melee or AoE system would.
// Rampage's tests hand a hook straight to its handler; here the handlers take only what the
// executor dispatched, so a hook goes in at the executor and reaches its handler in the same tick.
func sendHook(w *cardinaltest.World, ctx combat.HookContext) {
	cardinaltest.SendSignal(w, combat.ExecuteHookSignal{Context: ctx})
}

// mustGet returns e's T and fails the test when e has none.
func mustGet[T any](t *testing.T, w *cardinaltest.World, e cardinal.Entity) T {
	t.Helper()

	v, ok := cardinaltest.Get[T](w, e)
	if !ok {
		t.Fatalf("entity %d has no %T", uint64(e), v)
	}

	return v
}

// child is one child entity of a parent and the component it was looked up by.
type child[T any] struct {
	Entity cardinal.Entity
	Value  T
}

// childrenWith returns the children of parent that carry a T, oldest first.
func childrenWith[T any](w *cardinaltest.World, parent cardinal.Entity) []child[T] {
	var out []child[T]

	for _, e := range w.Children(parent) {
		if v, ok := cardinaltest.Get[T](w, e); ok {
			out = append(out, child[T]{Entity: e, Value: v})
		}
	}

	return out
}

// dotsOn returns the DoTs on target, oldest first: Rampage's DoTEntityList of the target.
func dotsOn(w *cardinaltest.World, target cardinal.Entity) []child[combat.DoT] {
	return childrenWith[combat.DoT](w, target)
}

// buffsOn returns the buffs on target, oldest first: Rampage's BuffsOn.
func buffsOn(w *cardinaltest.World, target cardinal.Entity) []child[combat.Buff] {
	return childrenWith[combat.Buff](w, target)
}

// spawnBoss spawns a boss: an enemy that also carries BossMetadata.
func spawnBoss(w *cardinaltest.World, bossID string, hp int, pos combat.Position) cardinal.Entity {
	return w.Spawn("world",
		combat.EnemyTag{Type: bossID, IsBoss: true},
		combat.BossMetadata{BossID: bossID},
		combat.EnemyStats{PierceValue: 1, BodyRadius: 0.5},
		combat.Health{HP: hp, MaxHP: hp, BaseMaxHP: hp},
		pos,
	)
}

// spawnAbility spawns an ability instance owned by owner, as a child of it, with runtime's
// OwnerEntity filled in.
func spawnAbility(
	w *cardinaltest.World,
	owner cardinal.Entity,
	kit combat.AbilityKit,
	runtime combat.AbilityRuntime,
) cardinal.Entity {
	runtime.OwnerEntity = owner

	return w.SpawnChild(owner, combat.AbilityInstance{Owner: owner, Kit: kit, NumberOfCasts: 1}, runtime)
}

// scheduleHook queues ctx's hook on the delayed queue to run delay seconds from now: Rampage's
// ScheduleHook, called between ticks. Now is the last tick that ran, so a hook with no delay runs
// on the next tick, as one queued late in a tick does.
func scheduleHook(w *cardinaltest.World, delay float32, ctx combat.HookContext) {
	queue := cardinaltest.GetSingleton[combat.DelayedQueue](w)
	combat.ScheduleHook(&queue, w.TickNum(), delay, ctx)
	cardinaltest.SetSingleton(w, queue)
}

// enqueuePostDamageHook queues ctx's hook the way a kill or a crit queues its follow-ups:
// Rampage's EnqueuePostDamageHook.
func enqueuePostDamageHook(w *cardinaltest.World, ctx combat.HookContext) {
	queue := cardinaltest.GetSingleton[combat.DelayedQueue](w)
	combat.EnqueuePostDamageHook(&queue, w.TickNum(), ctx)
	cardinaltest.SetSingleton(w, queue)
}

// scheduleEnemyDeath queues an enemy's public death to be sent delay seconds from now: Rampage's
// ScheduleEnemyDeath.
func scheduleEnemyDeath(w *cardinaltest.World, delay float32, death combat.EnemyDeath) {
	queue := cardinaltest.GetSingleton[combat.DelayedQueue](w)
	combat.ScheduleEnemyDeath(&queue, w.TickNum(), delay, death)
	cardinaltest.SetSingleton(w, queue)
}

// ranHooks returns the contexts of the hooks raised for the executor in the last tick, in order.
// A hook the delayed queue released is one of them.
func ranHooks(w *cardinaltest.World) []combat.HookContext {
	var out []combat.HookContext
	for _, hook := range cardinaltest.Signals[combat.ExecuteHookSignal](w) {
		out = append(out, hook.Context)
	}

	return out
}

// sameSpec reports whether two hooks are the same hook, tags included. A HookSpec holds a list, so
// == does not apply to it.
func sameSpec(a, b combat.HookSpec) bool {
	if !slices.Equal(slices.Collect(a.Tags.Values()), slices.Collect(b.Tags.Values())) {
		return false
	}

	a.Tags, b.Tags = cardinal.List[string]{}, cardinal.List[string]{}

	return reflect.DeepEqual(a, b)
}
