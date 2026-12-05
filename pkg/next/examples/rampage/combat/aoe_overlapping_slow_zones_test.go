package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/aoe_overlapping_slow_zones_test.go.
//
// What the test asserts, the player's movement-speed modifier after each tick, is decided by the
// hook executor, RemoveStatusEffectHookSystem and ApplyStatBoostHookSystem, which the port has.
// What delivers the hooks in Rampage, the AoE collision pass, it does not have: zones are the
// AoEZone stub, a list of members. The test's driver therefore does that pass's part itself: it
// diffs each zone's members against the script, writes the new membership, and sends the zone's
// shipped enter or exit hook with the context Rampage's aoeHookContext builds. As in Rampage, every
// zone's membership is written before any of the tick's hooks runs.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// TestOverlappingSlowZonesKeepTheSlow runs two wyvern_slow_zones zones with the shipped hooks through
// the hook dispatcher and apply/remove hook systems. Both zones' slows merge into one buff, so
// leaving one zone must not take the slow while the other still holds the player.
//
// Membership is hand-fed per tick: the boundary under test is what the exit hooks do, not physics
// contact generation.
func TestOverlappingSlowZonesKeepTheSlow(t *testing.T) {
	const (
		slow            = float32(-0.25)
		wyvernSlowZones = "wyvern_slow_zones"
	)

	tests := []struct {
		name string
		// inside[tick] lists the zones (0 is A, 1 is B) that hold the player on that tick.
		inside [][]int
		// want[tick] is the player's movement-speed modifier after that tick.
		want []float32
	}{
		{name: "one zone: enter then leave", inside: [][]int{{0}, {}}, want: []float32{slow, 0}},
		{name: "overlap: leave A, stay in B", inside: [][]int{{0, 1}, {1}, {1}}, want: []float32{slow, slow, slow}},
		{name: "overlap: leave A, then B", inside: [][]int{{0, 1}, {1}, {}}, want: []float32{slow, slow, 0}},
		{name: "overlap: leave both at once", inside: [][]int{{0, 1}, {}}, want: []float32{slow, 0}},
	}

	// wyvern_slow_zones must ship: its slow on enter and the removal of that slow on exit.
	enter := shippedHookOfKind(t, wyvernSlowSelector, combat.HookApplyBuff)
	exit := shippedHookOfKind(t, wyvernExitSelector, combat.HookRemoveStatus)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newCombatWorld(t, combat.Config{})
			player := spawnPlayer(w, w.Player("aoe-lum-player"), "aoe-lum-player", 100)

			// Two wyvern slow zones side by side, of one ability and owned by nobody.
			driver := &slowZoneDriver{w: w, player: player, enter: enter, exit: exit, inside: tt.inside}
			driver.zones = []cardinal.Entity{
				w.Spawn("world", combat.AoEZone{AbilityID: wyvernSlowZones}),
				w.Spawn("world", combat.AoEZone{AbilityID: wyvernSlowZones}),
			}

			for tick, want := range tt.want {
				driver.run(t, tick)
				w.Tick()
				require.True(t, cardinaltest.Has[combat.PlayerTag](w, player))

				// An entity with no buff left has no BuffList row: every sum is zero.
				sums, _ := cardinaltest.Get[combat.BuffList](w, player)
				require.InDelta(t, want, sums.MovementSpeedModifierSum, 1e-6,
					"movement-speed modifier after tick %d (zones holding the player: %v)", tick, tt.inside[tick])
			}
		})
	}
}

// slowZoneDriver stands in for the collision pass over every zone, with the player inside exactly
// the zones its script lists for the current tick.
type slowZoneDriver struct {
	w           *cardinaltest.World
	player      cardinal.Entity
	zones       []cardinal.Entity
	enter, exit combat.HookSpec
	inside      [][]int
}

// run queues, before the tick numbered tick from 0, what the collision pass does in that tick: for
// each zone the player newly stands in, the zone's enter hook; for each it has left, the exit hook;
// and the zone's new membership.
func (s *slowZoneDriver) run(t *testing.T, tick int) {
	t.Helper()

	if tick >= len(s.inside) {
		return
	}

	holds := make(map[cardinal.Entity]bool, len(s.inside[tick]))
	for _, zone := range s.inside[tick] {
		holds[s.zones[zone]] = true
	}

	for _, id := range s.zones {
		zone := mustGet[combat.AoEZone](t, s.w, id)

		switch wasInside := zone.Contains(s.player); {
		case holds[id] && !wasInside:
			s.fire(id, zone, combat.TriggerOnEnter, combat.EntityTypePlayer, s.enter)
			zone.Members = cardinal.ListOf(s.player)
		case !holds[id] && wasInside:
			// An exit names no entity type.
			s.fire(id, zone, combat.TriggerOnExit, "", s.exit)
			zone.Members = cardinal.ListOf[cardinal.Entity]()
		}

		cardinaltest.Set(s.w, id, zone)
	}
}

// fire sends one of a zone's hooks on the player, with the context a zone's enter and exit hooks
// run with: the zone's owner as caster (it has none), the zone as the aura the player crossed, and
// no distance falloff.
func (s *slowZoneDriver) fire(
	id cardinal.Entity,
	zone combat.AoEZone,
	trigger combat.TriggerType,
	entityType string,
	hook combat.HookSpec,
) {
	where, _ := cardinaltest.Get[combat.Position](s.w, s.player)

	sendHook(s.w, combat.HookContext{
		Target:     s.player,
		TargetPos:  combat.TargetPointOf(where),
		AbilityID:  zone.AbilityID,
		Kit:        combat.AbilityKit{AbilityID: zone.AbilityID},
		HasKit:     true,
		Spec:       hook,
		Trigger:    trigger,
		EntityType: entityType,
		SourceKind: combat.SourceKindAoE,
		AuraEntity: id,
		AoEFalloff: 1,
	})
}
