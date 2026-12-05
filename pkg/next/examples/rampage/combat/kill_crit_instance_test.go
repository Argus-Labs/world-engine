package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/kill_crit_instance_test.go.
//
// In Rampage the upgraded Flame Spitter lives on an ability-instance entity, and a kill or crit
// follow-up has to name that entity or the AoE it spawns rebuilds the catalog ability, which has no
// blast hooks at all. In the port the ability travels by value: the hit's context, the damage event,
// the burn and the follow-up's context each carry the kit. So where Rampage asserts the instance
// entity, these tests assert the upgraded kit: whole on the hit, the damage event and the burn, and
// on a follow-up what Rampage's kill snapshot keeps of it (killSnapshot), which is every hook list
// the Flame Spitter has and none of its crit settings.
//
// The upgraded Flame Spitters are fixtures: their hook lists were dumped from Rampage, which built
// them from the shipped ability and upgrades (see shippedBlast and pyreAndFlashpointKit). Rampage
// calls triggerOnKillHooks and buildOnCritHookContexts directly; here the burn, the hit and the
// crit go through the systems and the follow-ups are read off the delayed queue.
//
// Two of the file's tests are not here: they test the arc request and the AoE collision code.

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// spawnAoEHookKind is Rampage's spawnAoE hook, which the port has no handler for. The blasts of Pyre
// and Flashpoint are such hooks: they ride in the kit and onto the delayed queue under this kind.
const spawnAoEHookKind combat.HookKind = "spawnAoE"

// shippedBlast returns the shipped spawnAoE hook under key as it rides in a kit. The port spawns no
// AoE, so the parameters that shape the blast are left behind, by name; the rest, the tag and the
// gates ported code reads, must translate.
func shippedBlast(t *testing.T, key string) combat.HookSpec {
	t.Helper()

	hooks := map[string]shippedHook{}
	require.NoError(t, json.Unmarshal(shippedHooksJSON, &hooks))

	hook, ok := hooks[key]
	require.True(t, ok, "testdata/shipped_hooks.json has no hook %q", key)
	require.Equal(t, "spawnAoE", hook.HookType, "shipped hook %q", key)

	blastShape := []string{
		"aoeId", "shape", "radius", "duration", "zOffset", "angleOffset", "followOwner", "spawnOnOwner",
	}
	spec := combat.HookSpec{Kind: spawnAoEHookKind}

	for name, value := range hook.Parameters {
		if slices.Contains(blastShape, name) {
			continue
		}

		require.NoError(t, setShippedParam(&spec, name, value), "shipped hook %q, parameter %q", key, name)
	}

	return spec
}

// flashpointKit is the shipped Flame Spitter with Flashpoint taken: the dumped instance named
// fixture, which has two on-hit hooks, one on-crit hook and no on-kill hook. Its burn deals
// "$ctx.SourceDamage * 0.3" a tick in Rampage; the port cannot evaluate that, so the burn deals the
// default 1.
func flashpointKit(t *testing.T, fixture string) combat.AbilityKit {
	t.Helper()

	return combat.AbilityKit{
		AbilityID: "flame_spitter",
		// The shipped flame_spitter's CriticalChance and CriticalDamageMultiplier.
		Crit: combat.CritConfig{Chance: 0.1, Multiplier: 1.5},
		OnProjectileHit: cardinal.ListOf(
			shippedSpec(t, "instance:"+fixture+"/OnProjectileHit/0"),
			shippedSpec(t, "instance:"+fixture+"/OnProjectileHit/1", "damagePerTick"),
		),
		OnCrit: cardinal.ListOf(shippedBlast(t, "instance:"+fixture+"/OnCrit/0")),
	}
}

// pyreAndFlashpointKit is the shipped Flame Spitter with Pyre and Flashpoint taken. Pyre adds the
// one on-kill hook.
func pyreAndFlashpointKit(t *testing.T) combat.AbilityKit {
	t.Helper()

	const fixture = "flame_spitter_pyre_flashpoint"

	kit := flashpointKit(t, fixture)
	kit.OnKill = cardinal.ListOf(shippedBlast(t, "instance:"+fixture+"/OnKill/0"))

	return kit
}

// pyreAndFlashpointHit is a globule hit context on kit, bound to the hook of the given kind from its
// on-hit list.
func pyreAndFlashpointHit(
	t *testing.T,
	kit combat.AbilityKit,
	kind combat.HookKind,
	caster, target cardinal.Entity,
) combat.HookContext {
	t.Helper()

	at := kit.OnProjectileHit.IndexFunc(func(hook combat.HookSpec) bool { return hook.Kind == kind })
	require.NotEqual(t, -1, at, "flame spitter has no %s on hit", kind)

	return combat.HookContext{
		Caster:       caster,
		Target:       target,
		AbilityID:    "flame_spitter",
		Kit:          kit,
		HasKit:       true,
		Spec:         kit.OnProjectileHit.At(at),
		EntityType:   combat.EntityTypeEnemy,
		SourceKind:   combat.SourceKindProjectile,
		HitsOnTarget: 1,
	}
}

// queuedPostDamageHooks returns the hooks a kill or crit queued for the next tick.
func queuedPostDamageHooks(w *cardinaltest.World) []combat.HookContext {
	hooks := queuedHooks(w)

	contexts := make([]combat.HookContext, 0, hooks.Len())
	for hook := range hooks.Values() {
		contexts = append(contexts, hook.Context)
	}

	return contexts
}

// killSnapshot is what a kill or crit follow-up carries of kit. Rampage rebuilds the follow-up's
// instance from the hit's kill snapshot, which keeps the ability's hook lists but has no crit
// settings, no stack payoffs and no melee hooks; the live instance it names besides, by entity, has
// no counterpart here.
func killSnapshot(kit combat.AbilityKit) combat.AbilityKit {
	kit.Crit = combat.CritConfig{}
	kit.OnMeleeHit.Reset()
	kit.OnStackThreshold.Reset()

	return kit
}

// Pyre: the globule's burn kills, and the blast it queues must carry the upgraded kit.
func TestBurnKillBlastKeepsTheUpgradedInstance(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	kit := pyreAndFlashpointKit(t)
	caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
	// One tick of the burn kills it.
	target := spawnEnemy(w, "mob", 1, combat.Position{})

	sendHook(w, pyreAndFlashpointHit(t, kit, combat.HookApplyDot, caster, target))
	w.Tick()

	burns := dotsOn(w, target)
	require.Len(t, burns, 1)
	require.Equal(t, kit, burns[0].Value.Kit, "the burn lost the instance its kill follow-ups resolve from")

	w.Tick()
	require.False(t, w.Alive(target), "the burn's first tick kills")

	queued := queuedPostDamageHooks(w)
	require.Len(t, queued, 1, "a burn kill queues the Pyre blast and nothing else")
	require.Equal(t, "flame_spitter_pyre", queued[0].Spec.Tag)
	// The blast runs on the upgraded kit's hook lists, every one of them, and not on its crit
	// settings.
	require.Equal(t, killSnapshot(kit), queued[0].Kit)
}

// A globule kill is not a burn kill, so Pyre stays out of it.
func TestHitKillQueuesNoPyreBlast(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	kit := pyreAndFlashpointKit(t)
	caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
	// The burn's first tick leaves it alive; the hit below kills it.
	target := spawnEnemy(w, "mob", 5, combat.Position{})

	sendHook(w, pyreAndFlashpointHit(t, kit, combat.HookApplyDot, caster, target))
	w.Tick()

	burns := dotsOn(w, target)
	require.Len(t, burns, 1)

	// A hit with the kill trigger the burn carries, which is not a tick of the burn.
	cardinaltest.SendSignal(w, combat.ApplyDamageSignal{
		Caster: caster,
		Target: target,
		Damage: 10,
		Kit:    burns[0].Value.Kit,
		HasKit: true,
	})
	w.Tick()
	require.False(t, w.Alive(target), "the hit kills")
	require.Empty(t, queuedPostDamageHooks(w))
}

// Flashpoint: the globule's own damage event must carry the kit into its crit's blast.
func TestCritBlastKeepsTheUpgradedInstance(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	kit := pyreAndFlashpointKit(t)
	// Rampage marks the damage event a crit by hand; here the globule is certain to crit.
	kit.Crit.Chance = 1

	caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
	target := spawnEnemy(w, "mob", 1000, combat.Position{})

	sendHook(w, pyreAndFlashpointHit(t, kit, combat.HookApplyDamage, caster, target))
	w.Tick()

	damage := cardinaltest.Signals[combat.ApplyDamageSignal](w)
	require.Len(t, damage, 1)
	require.True(t, damage[0].HasKit)
	require.Equal(t, kit, damage[0].Kit)

	// The blast runs on the kit the crit came from, less its on-crit hooks and its crit settings.
	blastKit := killSnapshot(kit)
	blastKit.OnCrit.Reset()

	queued := queuedPostDamageHooks(w)
	require.Len(t, queued, 1)
	require.Equal(t, "flame_spitter_flashpoint", queued[0].Spec.Tag)
	require.Equal(t, blastKit, queued[0].Kit)
}

// The blast runs on the upgraded kit, so a crit from the blast itself must not burst again or one
// lucky crit would chain through the swarm.
func TestBlastCritDoesNotBurstAgain(t *testing.T) {
	w := newCombatWorld(t, combat.Config{})
	kit := flashpointKit(t, "flame_spitter_flashpoint")
	kit.Crit.Chance = 1

	caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
	target := spawnEnemy(w, "mob", 1000, combat.Position{})

	cardinaltest.SendSignal(w, combat.ApplyDamageSignal{
		Caster:     caster,
		Target:     target,
		Damage:     10,
		SourceKind: combat.SourceKindAoE,
		Kit:        kit,
		HasKit:     true,
		Crit:       kit.Crit,
	})
	w.Tick()

	applied := cardinaltest.Events[combat.DamageApplied](w)
	require.Len(t, applied, 1)
	require.True(t, applied[0].IsCrit, "the blast's hit must crit for this to prove anything")
	require.Empty(t, queuedPostDamageHooks(w))
}
