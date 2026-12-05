package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/cross_caster_dot_refresh_test.go.
//
// The DoTs on a target are its child entities (dotsOn) instead of its DoTEntityList, and there is
// no DotAddSystem. Rampage names its casters by IDs that belong to no entity; here they are
// spawned, as entities that are no player and have no stats.
//
// Rampage's first two tests register only the apply path and hand the applyDoT hook straight to
// ApplyDotHookSystem. So do they here: the hook is sent as the DispatchedHookSignal the executor
// would have sent, and ApplyDotHookSystem runs alone (applyDoTAlone).
//
// Rampage's tick chain tests register ApplyDotHookSystem ahead of DoTTickSystem, so a DoT ticks in
// the tick it is applied in. They run whole ticks here, with the hook going in at the hook
// executor: in the production order DoTTickSystem comes first and a DoT first ticks the tick
// after. Every tick of those tests is therefore one later here, and the expiry test counts its
// ticks from the tick the first DoT was applied in.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// These tests pin the per-caster refresh contract of ApplyDotHookSystem: a refresh-tagged DoT is
// matched by tag AND Source, so each caster that applies the same shared-tag DoT to the same
// target tracks its own DoT entity. Before the fix the refresh matched tag alone, so the second
// caster's application hijacked and overwrote the first's DoT entity in place (the refresh rewrites
// damage/duration/tick cadence/ability ID/crit but leaves Source and the kit on the original
// owner), producing incoherent attribution downstream.

const crossCasterTag = "lightning_storm_dot"

type crossCasterDotSpec struct {
	damagePerTick float32
	duration      float32
	tickInterval  float32
	abilityID     string
	crit          combat.CritConfig
}

// newCrossCasterDoTWorld stands up the combat world for the apply path alone. Rampage's world for
// these tests registers ApplyDotHookSystem and DotAddSystem and nothing else; here the tests run
// ApplyDotHookSystem alone, so no other system touches the DoTs.
func newCrossCasterDoTWorld(t *testing.T) *cardinaltest.World {
	t.Helper()

	return newCombatWorld(t, combat.Config{})
}

// seedDoTTarget spawns the entity the DoTs land on: an ability owner that is no enemy and no
// player, with zero-valued stats.
func seedDoTTarget(w *cardinaltest.World) cardinal.Entity {
	return w.Spawn("world",
		combat.Health{HP: 100, MaxHP: 100, BaseMaxHP: 100},
		combat.Stats{},
		combat.Position{},
	)
}

// spawnCaster spawns an entity to cast as. It is no player and has no stats or wildcards, so nothing
// scales or rolls for it: Rampage's tests name their casters by IDs (42, 43, 44) that belong to no
// entity at all.
func spawnCaster(w *cardinaltest.World) cardinal.Entity {
	return w.Spawn("world", combat.Position{})
}

// emitApplyDoT drives the real production branch for the shared refresh-tagged DoT: it builds the
// HookContext an upgrade's applyDoT hook produces (Caster, Target, AbilityID, a kit carrying the
// crit config, and a HookSpec carrying the DoT shape) and sends it to the hook executor, so the
// next tick runs the refresh-or-apply exactly as in the game. The tag is the shared crossCasterTag
// the co-op scenario collides on.
func emitApplyDoT(w *cardinaltest.World, target, caster cardinal.Entity, s crossCasterDotSpec) {
	sendHook(w, applyDoTContext(target, caster, s))
}

// applyDoTAlone hands the same hook straight to ApplyDotHookSystem and runs that system alone: the
// tick of a Rampage world that registers only the apply path.
func applyDoTAlone(w *cardinaltest.World, target, caster cardinal.Entity, s crossCasterDotSpec) {
	cardinaltest.SendSignal(w, combat.DispatchedHookSignal{
		Kind: combat.HookApplyDot, Context: applyDoTContext(target, caster, s),
	})
	cardinaltest.RunSystem[combat.ApplyDotHookSystem](w)
}

func applyDoTContext(target, caster cardinal.Entity, s crossCasterDotSpec) combat.HookContext {
	return combat.HookContext{
		Caster:    caster,
		Target:    target,
		AbilityID: s.abilityID,
		Kit:       combat.AbilityKit{AbilityID: s.abilityID, Crit: s.crit},
		HasKit:    true,
		Spec: combat.HookSpec{
			Kind:            combat.HookApplyDot,
			Damage:          s.damagePerTick,
			TickIntervalSec: s.tickInterval,
			DurationSec:     s.duration,
			Tag:             crossCasterTag,
			StackBehavior:   combat.StackBehaviorRefresh,
			StatusKind:      combat.StatusKindBurning,
		},
	}
}

func loadDoT(t *testing.T, w *cardinaltest.World, dot cardinal.Entity) combat.DoT {
	t.Helper()

	loaded, ok := cardinaltest.Get[combat.DoT](w, dot)
	require.True(t, ok, "DoT entity %d must still exist", uint64(dot))

	return loaded
}

// targetDoTIDs lists the DoT entities on target, oldest first: Rampage's DoTEntityList.
func targetDoTIDs(t *testing.T, w *cardinaltest.World, target cardinal.Entity) []cardinal.Entity {
	t.Helper()
	require.True(t, w.Alive(target), "the target must still exist")

	var ids []cardinal.Entity
	for _, dot := range dotsOn(w, target) {
		ids = append(ids, dot.Entity)
	}

	return ids
}

// requireDoTOwnership asserts every identity and value field of a DoT belongs to the named caster
// and ability, so a cross-caster refresh that left Source on one caster while rewriting
// ability ID and crit to another's is caught on any field.
func requireDoTOwnership(
	t *testing.T,
	dot combat.DoT,
	caster cardinal.Entity,
	s crossCasterDotSpec,
) {
	t.Helper()
	require.Equal(t, caster, dot.Source, "Source must be the owning caster")
	require.Equal(t, s.abilityID, dot.SourceAbilityID, "SourceAbilityID must match the owning caster")
	require.Equal(t, crossCasterTag, dot.Tag, "Tag must be the shared refresh tag")
	require.Equal(t, combat.StackBehaviorRefresh, dot.StackBehavior)
	require.Equal(t, combat.CeilMagnitude(float64(s.damagePerTick)), dot.DamagePerTick,
		"DamagePerTick must be the owning caster's")
	require.Equal(t, combat.SecondsToTicks(s.duration), dot.DurationTicks, "DurationTicks must be the owning caster's")
	require.InDelta(t, s.duration, dot.DurationSec, 1e-6)
	require.Equal(t, combat.SecondsToTicks(s.tickInterval), dot.TickInterval)
	require.InDelta(t, s.crit.Chance, dot.Crit.Chance, 1e-6, "crit chance must be the owning caster's")
	require.InDelta(t, s.crit.Multiplier, dot.Crit.Multiplier, 1e-6,
		"crit multiplier must be the owning caster's")
	require.Equal(t, s.crit.DotsCanCrit, dot.Crit.DotsCanCrit)
	require.Equal(t, s.crit.HealingCanCrit, dot.Crit.HealingCanCrit)
}

func crossCasterSpecA() crossCasterDotSpec {
	return crossCasterDotSpec{
		damagePerTick: 10,
		duration:      5,
		tickInterval:  1,
		abilityID:     "lightning_arc",
		crit: combat.CritConfig{
			Chance: 0.1, Multiplier: 1.5, DotsCanCrit: true, HealingCanCrit: false,
		},
	}
}

func crossCasterSpecB() crossCasterDotSpec {
	return crossCasterDotSpec{
		damagePerTick: 25,
		duration:      9,
		tickInterval:  1,
		abilityID:     "storm_bringer_bolt",
		crit: combat.CritConfig{
			Chance: 0.9, Multiplier: 3.0, DotsCanCrit: true, HealingCanCrit: true,
		},
	}
}

// ---- end-to-end tests through ApplyDotHookSystem ----

// TestApplyDoTHookSystem_CrossCasterDoesNotHijack is the end-to-end regression: caster A applies a
// refresh-tagged DoT, then caster B applies the same shared tag to the same target. After the fix
// the target carries two independent DoTs (one per caster); before the fix it carried one DoT
// entity — A's — rewritten with B's damage, ability ID and crit while Source stayed A.
func TestApplyDoTHookSystem_CrossCasterDoesNotHijack(t *testing.T) {
	w := newCrossCasterDoTWorld(t)
	target := seedDoTTarget(w)
	casterA, casterB := spawnCaster(w), spawnCaster(w)
	specA := crossCasterSpecA()
	specB := crossCasterSpecB()

	// Caster A applies the DoT.
	applyDoTAlone(w, target, casterA, specA)

	aDots := targetDoTIDs(t, w, target)
	require.Len(t, aDots, 1, "first caster must create exactly one DoT")
	aDotID := aDots[0]
	requireDoTOwnership(t, loadDoT(t, w, aDotID), casterA, specA)

	// Caster B applies the same shared-tag DoT to the same target.
	applyDoTAlone(w, target, casterB, specB)

	allDots := targetDoTIDs(t, w, target)
	require.Len(t, allDots, 2,
		"each caster must own its own DoT entity; a cross-caster refresh must not hijack A's")

	// A's DoT survives unchanged: same entity, A's values, A's identity. The bug rewrote this
	// entity's damage/ability/crit to B's while leaving Source on A.
	require.Equal(t, aDotID, allDots[0], "A's DoT entity ID must be unchanged")
	requireDoTOwnership(t, loadDoT(t, w, allDots[0]), casterA, specA)

	// B's DoT is a fresh entity with B's values and B's Source.
	var bDotID cardinal.Entity

	for _, id := range allDots {
		if id != aDotID {
			bDotID = id
		}
	}

	require.NotEqual(t, aDotID, bDotID, "B must have its own DoT entity distinct from A's")
	requireDoTOwnership(t, loadDoT(t, w, bDotID), casterB, specB)
}

// TestApplyDoTHookSystem_SameCasterRefreshesInPlace guards the no-regression contract: when the
// SAME caster re-applies the same refresh-tagged DoT, it must refresh the existing entity in place
// (one DoT, same ID, refreshed values) rather than create a second one. Per-caster scoping must not
// fragment a single caster's refresh.
func TestApplyDoTHookSystem_SameCasterRefreshesInPlace(t *testing.T) {
	w := newCrossCasterDoTWorld(t)
	target := seedDoTTarget(w)
	casterA := spawnCaster(w)

	applyDoTAlone(w, target, casterA, crossCasterSpecA())

	before := targetDoTIDs(t, w, target)
	require.Len(t, before, 1)
	beforeID := before[0]

	// Same caster, same tag, stronger refresh.
	refreshed := crossCasterSpecA()
	refreshed.damagePerTick = 30
	refreshed.duration = 9
	refreshed.abilityID = "lightning_arc_evo"
	refreshed.crit = combat.CritConfig{Chance: 0.4, Multiplier: 2.0, DotsCanCrit: true, HealingCanCrit: true}
	applyDoTAlone(w, target, casterA, refreshed)

	after := targetDoTIDs(t, w, target)
	require.Len(t, after, 1, "same-caster refresh must not create a second DoT")
	require.Equal(t, beforeID, after[0], "same-caster refresh must reuse the existing DoT entity")

	dot := loadDoT(t, w, after[0])
	require.Equal(t, casterA, dot.Source, "Source must stay the same caster after refresh")
	require.Equal(t, refreshed.abilityID, dot.SourceAbilityID, "refresh must rewrite SourceAbilityID")
	require.Equal(t, combat.CeilMagnitude(float64(refreshed.damagePerTick)), dot.DamagePerTick)
	require.Equal(t, combat.SecondsToTicks(refreshed.duration), dot.DurationTicks)
	require.InDelta(t, refreshed.crit.Chance, dot.Crit.Chance, 1e-6)
	require.InDelta(t, refreshed.crit.Multiplier, dot.Crit.Multiplier, 1e-6)
	require.Equal(t, refreshed.crit.DotsCanCrit, dot.Crit.DotsCanCrit)
	require.Equal(t, refreshed.crit.HealingCanCrit, dot.Crit.HealingCanCrit)
}

// ---- downstream attribution + independent expiry (procedure G) ----
//
// These tests stand up the real per-tick chain (ApplyDotHookSystem -> DoTTickSystem ->
// DamageProcessingSystem -> DotRemovalSystem) and drive it with w.Tick(), so they prove the fix
// holds end-to-end past the apply path and into the tick loop, where the bug's downstream symptoms
// lived: incoherent per-tick attribution and coupled expiry. They use a real enemy as the DoT
// target so DamageProcessingSystem applies HP damage.

func newDoTTickChainWorld(t *testing.T) *cardinaltest.World {
	t.Helper()

	// DoTTickSystem no-ops while the game phase is paused; a new world is running.
	return newCombatWorld(t, combat.Config{})
}

// seedDoTTargetEnemy creates a real enemy with enough HP to survive the full DoT window and the
// components the enemy branch of DamageProcessingSystem reads. It has Health, so DoTTickSystem does
// not treat the DoT as orphaned.
func seedDoTTargetEnemy(w *cardinaltest.World) cardinal.Entity {
	return spawnEnemy(w, "test_mob", 1000, combat.Position{X: 1, Y: 1})
}

// emitChainApplyDoT sends an applyDoT hook for the shared refresh-tagged DoT with crit CHANCE 0 so
// DamageProcessingSystem's crit roll never fires (deterministic HP), while the crit MULTIPLIER and
// HealingCanCrit flag are still carried on the emitted signal for attribution assertions. The tick
// interval (0.05s = 1 tick at 20 Hz) is fixed so a DoT fires every tick; durSec maps to whole ticks
// at the 20 Hz server rate. DotsCanCrit is true for both casters.
func emitChainApplyDoT(
	w *cardinaltest.World,
	target, caster cardinal.Entity,
	abilityID string,
	damagePerTick int,
	durSec, critMult float32,
	healingCanCrit bool,
) {
	const tickIntervalSec float32 = 0.05 // 1 tick at the 20 Hz server rate

	emitApplyDoT(w, target, caster, crossCasterDotSpec{
		damagePerTick: float32(damagePerTick),
		duration:      durSec,
		tickInterval:  tickIntervalSec,
		abilityID:     abilityID,
		crit: combat.CritConfig{
			Chance:         0,
			Multiplier:     critMult,
			DotsCanCrit:    true,
			HealingCanCrit: healingCanCrit,
		},
	})
}

// tickAndCollect runs one tick and returns that tick's ApplyDamageSignal and RemoveDoTSignal
// (Signals is per tick, so only this tick's signals are returned).
func tickAndCollect(t *testing.T, w *cardinaltest.World) ([]combat.ApplyDamageSignal, []combat.RemoveDoTSignal) {
	t.Helper()
	w.Tick()

	return cardinaltest.Signals[combat.ApplyDamageSignal](w), cardinaltest.Signals[combat.RemoveDoTSignal](w)
}

// TestDoTTickChain_CrossCasterAttributionIsCoherent is the downstream attribution proof (guarantee
// 7). It staggers the two applies (A one tick before B) so A's DoT is already on the target when B
// applies — the exact ordering the bug needs to hijack. With the fix, B gets its own DoT and the
// tick after emits two damage events, one per caster, each carrying that caster's SourceAbilityID,
// crit multiplier and DoT flags with Caster == the DoT's owner. With the bug (tag-only match), B
// hijacks A's DoT in place, so only one DoT exists and that tick emits a single damage event
// attributed to A's Source but carrying B's ability/crit — mixed attribution.
func TestDoTTickChain_CrossCasterAttributionIsCoherent(t *testing.T) {
	w := newDoTTickChainWorld(t)
	target := seedDoTTargetEnemy(w)
	casterA, casterB := spawnCaster(w), spawnCaster(w)

	// Caster A: 11 dmg/tick, 3-tick duration (fires on the next two ticks, expires on the third).
	emitChainApplyDoT(w, target, casterA, "lightning_arc", 11, 0.15, 1.5, false)
	w.Tick() // A's DoT is created after DoTTickSystem ran: it first ticks on the next tick.

	// Caster B applies AFTER A's DoT is already on the target. This is the ordering the bug needs:
	// B's refresh now sees A's DoT. B's hook runs in the tick A's DoT first ticks in.
	emitChainApplyDoT(w, target, casterB, "storm_bringer_bolt", 13, 0.40, 3.0, true)

	damage1, removal1 := tickAndCollect(t, w)
	require.Empty(t, removal1, "no DoT expires on the first tick")
	require.Len(t, damage1, 1, "only A has applied so far")
	require.Equal(t, casterA, damage1[0].Caster)

	damage2, removal2 := tickAndCollect(t, w)
	require.Empty(t, removal2, "neither DoT expires on tick 2")
	require.Len(t, damage2, 2,
		"each caster's DoT must tick once on tick 2 (the bug would collapse them to one)")

	byCaster := make(map[cardinal.Entity]combat.ApplyDamageSignal, 2)

	for _, ev := range damage2 {
		require.True(t, ev.IsDoT, "DoT-tick damage events must be marked IsDoT")
		require.Equal(t, target, ev.Target, "damage targets the shared enemy")
		require.NotContains(t, byCaster, ev.Caster, "each damage event must come from a distinct caster")
		byCaster[ev.Caster] = ev
	}

	aEv, okA := byCaster[casterA]
	require.True(t, okA, "caster A's DoT must still emit its own damage tick (not hijacked by B)")
	require.Equal(t, "lightning_arc", aEv.SourceAbilityID,
		"A's tick carries A's SourceAbilityID, not B's (no mixed attribution)")
	require.InDelta(t, 11.0, aEv.Damage, 1e-6, "A's tick damage matches A's DamagePerTick")
	require.InDelta(t, 1.5, aEv.Crit.Multiplier, 1e-6, "A's crit multiplier is carried")
	require.True(t, aEv.Crit.DotsCanCrit)
	require.False(t, aEv.Crit.HealingCanCrit, "A's HealingCanCrit flag is carried")

	bEv, okB := byCaster[casterB]
	require.True(t, okB, "caster B's DoT must emit its own damage tick (a distinct entity, not a hijack)")
	require.Equal(t, "storm_bringer_bolt", bEv.SourceAbilityID,
		"B's tick carries B's SourceAbilityID, not A's (no mixed attribution)")
	require.InDelta(t, 13.0, bEv.Damage, 1e-6, "B's tick damage matches B's DamagePerTick")
	require.InDelta(t, 3.0, bEv.Crit.Multiplier, 1e-6, "B's crit multiplier is carried")
	require.True(t, bEv.Crit.DotsCanCrit)
	require.True(t, bEv.Crit.HealingCanCrit, "B's HealingCanCrit flag is carried")

	// The target now holds two distinct DoT entities, one per caster (not the bug's single shared
	// entity). Each is owned by its caster.
	dots := targetDoTIDs(t, w, target)
	require.Len(t, dots, 2, "two casters with staggered applies must own two distinct DoT entities")

	sources := make(map[cardinal.Entity]struct{}, 2)
	for _, id := range dots {
		sources[loadDoT(t, w, id).Source] = struct{}{}
	}

	require.Contains(t, sources, casterA)
	require.Contains(t, sources, casterB)

	// DamageProcessingSystem applied all three ticks (A alone, then A+B) to the shared enemy: crit
	// chance 0 and non-player casters mean no wildcards/crit, so HP dropped by exactly 11+11+13.
	require.True(t, cardinaltest.Has[combat.EnemyTag](w, target))
	require.InDelta(t, 1000.0-11.0-11.0-13.0, float64(mustGet[combat.Health](t, w, target).HP), 1e-6,
		"both casters' ticks applied to the enemy through DamageProcessingSystem")
}

// TestDoTTickChain_DoTsExpireIndependently proves the second downstream symptom is gone: when two
// casters own the same refresh-tagged DoT (applied staggered so both exist), one expiring does NOT
// remove the other's. Before the fix there was a single shared DoT entity, so the one expiry
// removed both players' burns at once. With the fix, A's short DoT expires (and is removed) while
// B's long DoT keeps ticking, and B later expires on its own schedule. Both RemoveDoTSignals
// fire, for distinct DoT IDs, and the ticks between the two expiries still emit exactly one damage
// event (B's).
func TestDoTTickChain_DoTsExpireIndependently(t *testing.T) {
	w := newDoTTickChainWorld(t)
	target := seedDoTTargetEnemy(w)
	casterA, casterB := spawnCaster(w), spawnCaster(w)

	emitChainApplyDoT(w, target, casterA, "lightning_arc", 11, 0.15, 1.5, false)
	w.Tick() // A created; it first ticks on the next tick.

	// The ticks below are counted from here, as Rampage's test counts them from its first.
	applied := w.TickNum()

	emitChainApplyDoT(w, target, casterB, "storm_bringer_bolt", 13, 0.40, 3.0, true)
	w.Tick() // tick 1: A ticks, B created.
	w.Tick() // tick 2: both tick.

	// Map each DoT entity to its caster so a RemoveDoTSignal can be attributed.
	dotByCaster := make(map[cardinal.Entity]cardinal.Entity, 2)
	for _, id := range targetDoTIDs(t, w, target) {
		dotByCaster[loadDoT(t, w, id).Source] = id
	}

	require.Len(t, dotByCaster, 2, "two casters with staggered applies must own two distinct DoT entities")
	aDotID := dotByCaster[casterA]
	bDotID := dotByCaster[casterB]

	var aExpiryTick, bExpiryTick int
	// A (3-tick duration) expires at tick 3; B (8-tick duration) expires at tick 9. Ticks 4..8
	// carry only B's damage; tick 9 carries only B's removal.
	for tick := 3; tick <= 9; tick++ {
		damage, removal := tickAndCollect(t, w)
		require.Equal(t, applied+cardinal.TickNum(tick), w.TickNum())

		for _, ev := range removal {
			switch ev.DoT {
			case aDotID:
				require.Zero(t, aExpiryTick, "A's DoT must be removed exactly once")

				aExpiryTick = tick
			case bDotID:
				require.Zero(t, bExpiryTick, "B's DoT must be removed exactly once")

				bExpiryTick = tick
			default:
				t.Fatalf("remove event for unknown DoT %d at tick %d", uint64(ev.DoT), tick)
			}
		}

		switch {
		case tick == 3:
			// A expires (remove, no damage); B still ticks -> exactly one damage event from B.
			require.Len(t, damage, 1, "A's expiry tick still has B's damage tick")
			require.Equal(t, casterB, damage[0].Caster, "the lone tick is B's, not A's ghost")
		case tick >= 4 && tick <= 8:
			require.Len(t, damage, 1, "after A expires only B's DoT keeps ticking")
			require.Equal(t, casterB, damage[0].Caster)
		case tick == 9:
			require.Empty(t, damage, "B expires at tick 9 with no damage that tick")
		}
	}

	require.Equal(t, 3, aExpiryTick, "A's 3-tick DoT expires at tick 3")
	require.Equal(t, 9, bExpiryTick, "B's 8-tick DoT expires at tick 9")
	require.NotEqual(t, aExpiryTick, bExpiryTick,
		"the two casters' DoTs expire at different ticks (no coupled expiry)")

	// After both expiries the target carries no DoT: neither lingers as the pre-fix shared entity
	// would have, and no extra DoT was created.
	require.Empty(t, targetDoTIDs(t, w, target),
		"target DoT list is empty after both DoTs expired and were removed")
}
