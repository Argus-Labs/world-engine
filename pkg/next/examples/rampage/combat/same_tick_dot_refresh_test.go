package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/same_tick_dot_refresh_test.go.
//
// The burn is read from testdata/shipped_hooks.json, where it was dumped from the modifications of
// Rampage's Caustic Cloud upgrade. Rampage hands it straight to ApplyDotHookSystem; here it goes in
// at the hook executor, which also runs the burn's onlyAoETag gate, so the hook carries the tag of
// the cloud that raises it. In the production order the port runs, DoTTickSystem comes before the
// hook handlers, so a burn first ticks the tick after it lands: the test lands the burns with one
// tick and counts the damage of the next.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// causticCloudBurn returns the shipped Caustic Cloud burn: a refresh-tagged applyDoT that fires on
// AoE enter, so two overlapping clouds from one caster can apply it to one enemy in the same tick.
func causticCloudBurn(t *testing.T) combat.HookSpec {
	t.Helper()

	// The burn authors its damage per tick as "$ctx.SourceDamage * 0.6", which only
	// hook_context_resolver.go can evaluate. The test raises it with a source damage of 10, so the
	// value it resolves to is written in.
	const sourceDamage = 10

	burn := shippedSpec(t, "instance:caustic_cloud_upgrade/OnAoEEnter/0", "damagePerTick")
	require.Equal(t, combat.HookApplyDot, burn.Kind, "Caustic Cloud must carry an applyDoT hook")
	require.Equal(t, combat.StackBehaviorRefresh, burn.StackBehavior)

	burn.Damage = sourceDamage * 0.6

	return burn
}

// TestApplyDoTHookSystem_SameTickRefreshKeepsOneBurn applies the Caustic Cloud burn once per listed
// caster, in one tick or one tick apart, then checks the next tick. Each caster must own exactly one
// burn that ticks once. Before the fix, two same-tick applications by one caster created two burns
// that both ticked, doubling the damage, because the second could not see the first in the
// target's DoTEntityList until DotAddSystem ran.
func TestApplyDoTHookSystem_SameTickRefreshKeepsOneBurn(t *testing.T) {
	burn := causticCloudBurn(t)

	// The casters are named by their place in the list the test spawns: 0 is A, 1 is B.
	const casterA, casterB = 0, 1

	for _, tc := range []struct {
		name      string
		casters   []int
		sameTick  bool
		wantBurns int
	}{
		{"one application", []int{casterA}, true, 1},
		{"same caster in separate ticks", []int{casterA, casterA}, false, 1},
		{"same caster in one tick", []int{casterA, casterA}, true, 1},
		{"two casters in one tick", []int{casterA, casterB}, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newDoTTickChainWorld(t)

			target := seedDoTTargetEnemy(w)
			spawned := []cardinal.Entity{spawnCaster(w), spawnCaster(w)}

			for i, caster := range tc.casters {
				sendHook(w, combat.HookContext{
					Caster:    spawned[caster],
					Target:    target,
					AbilityID: "flame_spitter",
					AoETag:    burn.OnlyAoETag,
					Spec:      burn,
				})

				if !tc.sameTick && i < len(tc.casters)-1 {
					w.Tick()
				}
			}

			// The last application lands in this tick, after DoTTickSystem ran.
			w.Tick()

			damage, _ := tickAndCollect(t, w)

			require.Len(t, targetDoTIDs(t, w, target), tc.wantBurns, "each caster must own one burn")
			require.Len(t, damage, tc.wantBurns, "each burn must tick once")
		})
	}
}
