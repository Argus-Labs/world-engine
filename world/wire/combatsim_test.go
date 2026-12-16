package wire_test

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/tests/fixtures/combat"
	"github.com/argus-labs/world-engine/world"
)

type combatShard struct {
	shard   *world.World
	players []world.Entity
}

func newCombatShard(tb testing.TB, more ...world.ModuleDef) *combatShard {
	tb.Helper()

	mods := append([]world.ModuleDef{combat.Module()}, more...)
	shard, err := world.NewWithOptions(world.Options{}, mods...)
	require.NoError(tb, err)

	return &combatShard{shard: shard}
}

// A plan carries all changes made outside a tick, including setup and free-list churn.
type simPlan struct {
	seed    bool
	spawns  []combat.Position
	inputs  []world.Input
	intents []combat.HealthIntent
}

func (c *combatShard) seed(tb testing.TB) {
	tb.Helper()

	c.players = nil

	for i := range 40 {
		name := fmt.Sprintf("p%d", i)
		id, err := c.shard.Spawn(world.PlayerIdentity(name), combat.PlayerTag{Nickname: name},
			combat.Health{HP: 100, MaxHP: 100}, combat.Position{X: float64(i)}, combat.Velocity{Y: 1})
		require.NoError(tb, err)

		c.players = append(c.players, id)
		_, err = c.shard.SpawnChild(id, combat.Position{Y: float64(i)})
		require.NoError(tb, err)
	}
}

func (c *combatShard) apply(tb testing.TB, plan simPlan) ([]world.Entity, world.TickResult) {
	tb.Helper()

	if plan.seed {
		c.seed(tb)
	}

	var spawned []world.Entity

	for _, pos := range plan.spawns {
		id, err := c.shard.Spawn(world.HostIdentity, pos)
		require.NoError(tb, err)

		spawned = append(spawned, id)
	}

	for _, id := range spawned {
		c.shard.Destroy(id)
	}

	result, err := c.shard.Tick(plan.inputs...)
	require.NoError(tb, err)

	for _, intent := range plan.intents {
		require.NoError(tb, world.PushQueue(c.shard, intent))
	}

	return spawned, result
}

type combatSim struct {
	*combatShard

	r              *rand.Rand
	endAt, leaveAt map[int]bool
	seedNext       bool
}

func newCombatSim(tb testing.TB, r *rand.Rand) *combatSim {
	tb.Helper()
	return newCombatSimOn(tb, r, newCombatShard(tb))
}

func newCombatSimOn(tb testing.TB, r *rand.Rand, c *combatShard) *combatSim {
	tb.Helper()
	c.seed(tb)

	return &combatSim{combatShard: c, r: r}
}

func (s *combatSim) step(tb testing.TB) (simPlan, world.TickResult) {
	tb.Helper()

	n := int(s.shard.TickNum()) + 1

	plan := simPlan{seed: s.seedNext}
	for range 2 + s.r.IntN(5) {
		plan.spawns = append(plan.spawns, combat.Position{X: s.r.Float64()})
	}

	if s.endAt[n] {
		plan.inputs = []world.Input{{Sender: world.HostIdentity, Body: MatchOver{}}}
	} else if !plan.seed {
		i := s.r.IntN(len(s.players))
		name := fmt.Sprintf("p%d", i)

		plan.inputs = []world.Input{
			{Sender: world.PlayerIdentity(name), Body: combat.AttackPlayerCommand{TargetNickname: name, Damage: 1}},
		}
		if s.leaveAt[n] {
			plan.intents = []combat.HealthIntent{{Player: s.players[i], DeltaHP: 2}}
		}
	}

	_, result := s.apply(tb, plan)
	s.seedNext = result.Changes.Reset

	return plan, result
}
