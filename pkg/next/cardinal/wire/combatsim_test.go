package wire_test

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/internal/testgame/combat"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

type combatShard struct {
	shard   *cardinal.Shard
	players []cardinal.Entity
}

func newCombatShard(t testing.TB, more ...cardinal.ModuleDef) *combatShard {
	t.Helper()

	mods := append([]cardinal.ModuleDef{combat.Module()}, more...)
	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, mods...)
	require.NoError(t, err)

	return &combatShard{shard: shard}
}

// A plan carries all changes made outside a tick, including setup and free-list churn.
type simPlan struct {
	seed    bool
	spawns  []combat.Position
	inputs  []cardinal.Input
	intents []combat.HealthIntent
}

func (c *combatShard) seed(t testing.TB) {
	t.Helper()

	c.players = nil

	for i := range 40 {
		name := fmt.Sprintf("p%d", i)
		id, err := c.shard.Spawn(cardinal.PlayerIdentity(name), combat.PlayerTag{Nickname: name},
			combat.Health{HP: 100, MaxHP: 100}, combat.Position{X: float64(i)}, combat.Velocity{Y: 1})
		require.NoError(t, err)

		c.players = append(c.players, id)
		_, err = c.shard.SpawnChild(id, combat.Position{Y: float64(i)})
		require.NoError(t, err)
	}
}

func (c *combatShard) apply(t testing.TB, plan simPlan) ([]cardinal.Entity, cardinal.TickResult) {
	t.Helper()

	if plan.seed {
		c.seed(t)
	}

	var spawned []cardinal.Entity

	for _, pos := range plan.spawns {
		id, err := c.shard.Spawn(cardinal.HostIdentity, pos)
		require.NoError(t, err)

		spawned = append(spawned, id)
	}

	for _, id := range spawned {
		c.shard.Destroy(id)
	}

	result, err := c.shard.Tick(cardinal.TickInput{Inputs: plan.inputs})
	require.NoError(t, err)

	for _, intent := range plan.intents {
		require.NoError(t, cardinal.PushQueue(c.shard, intent))
	}

	return spawned, result
}

type combatSim struct {
	*combatShard

	r              *rand.Rand
	endAt, leaveAt map[int]bool
	seedNext       bool
}

func newCombatSim(t testing.TB, r *rand.Rand) *combatSim {
	t.Helper()
	return newCombatSimOn(t, r, newCombatShard(t))
}

func newCombatSimOn(t testing.TB, r *rand.Rand, c *combatShard) *combatSim {
	t.Helper()
	c.seed(t)

	return &combatSim{combatShard: c, r: r}
}

func (s *combatSim) step(t testing.TB) (simPlan, cardinal.TickResult) {
	t.Helper()

	n := int(s.shard.TickNum()) + 1

	plan := simPlan{seed: s.seedNext}
	for range 2 + s.r.IntN(5) {
		plan.spawns = append(plan.spawns, combat.Position{X: s.r.Float64()})
	}

	if s.endAt[n] {
		plan.inputs = []cardinal.Input{{Sender: cardinal.HostIdentity, Body: MatchOver{}}}
	} else if !plan.seed {
		i := s.r.IntN(len(s.players))
		name := fmt.Sprintf("p%d", i)

		plan.inputs = []cardinal.Input{
			{Sender: cardinal.PlayerIdentity(name), Body: combat.AttackPlayerCommand{TargetNickname: name, Damage: 1}},
		}
		if s.leaveAt[n] {
			plan.intents = []combat.HealthIntent{{Player: s.players[i], DeltaHP: 2}}
		}
	}

	_, result := s.apply(t, plan)
	s.seedNext = result.Changes.Reset

	return plan, result
}
