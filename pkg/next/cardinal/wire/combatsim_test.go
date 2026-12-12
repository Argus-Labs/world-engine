package wire_test

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

const (
	simPlayers  = 4
	simMobs     = 60
	simMobHP    = 220
	simHitsTick = 6
)

// simSwingReach is the reach of a melee swing: wider than anything the sim spawns.
const simSwingReach = 1e6

// simPhysics stands in for the physics queries melee contact makes. What it answers is set
// before each tick, from the tick's plan.
type simPhysics struct {
	hits []cardinal.Entity
}

func (p *simPhysics) OverlapAABB(_, _, _, _ float64) []cardinal.Entity { return p.hits }
func (p *simPhysics) WallBlocksLOS(_, _, _, _ float64) bool            { return false }

// combatShard is one shard running the combat example.
type combatShard struct {
	shard *cardinal.Shard
	phys  *simPhysics
	// players are the players of the current run, as seed spawned them.
	players []cardinal.Entity
}

// newCombatShard returns a shard running the combat example, and any other modules given.
func newCombatShard(t testing.TB, more ...cardinal.ModuleDef) *combatShard {
	t.Helper()

	phys := &simPhysics{}
	mods := append([]cardinal.ModuleDef{combat.Module(combat.Config{Physics: phys}), combat.ProjectileStub()}, more...)

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, mods...)
	require.NoError(t, err)

	return &combatShard{shard: shard, phys: phys}
}

// simPlan is everything one tick of the simulation is told: whether to set up a new run and the
// mobs to spawn before it, what physics answers during it, its inputs, and the intents to leave
// queued after it. Applying the same plans in the same order to two shards in the same state
// keeps them in the same state.
type simPlan struct {
	seed    bool
	spawns  []simMob
	hits    []cardinal.Entity
	inputs  []cardinal.Input
	intents []combat.HealthIntent
}

type simMob struct {
	kind  string
	elite bool
	pos   combat.Position
}

// simKit is the ability every player of the simulation has.
func simKit() combat.AbilityKit {
	return combat.AbilityKit{
		AbilityID: "firebolt",
		Crit:      combat.CritConfig{Chance: 0.25, Multiplier: 1.5},
		OnKill: cardinal.ListOf(
			combat.HookSpec{
				Kind:           combat.HookApplyBuff,
				BuffType:       combat.BuffTypeDamage,
				ModifierAmount: 0.1,
				DurationSec:    1,
			},
		),
		OnMeleeHit: cardinal.ListOf(combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 30, Tag: "slash"}),
	}
}

func simPlayer(i int) (string, cardinal.Identity) {
	name := fmt.Sprintf("player_%d", i)

	return name, cardinal.PlayerIdentity(name)
}

// seed spawns what a run starts with: the players, each with two abilities as its children, and
// the boss.
func (c *combatShard) seed(t testing.TB) {
	t.Helper()

	require.NoError(t, cardinal.SetSingleton(c.shard, combat.DebugFlags{EnableDebugCommands: true}))
	// Melee swings resolve only in a Combat Dungeon.
	require.NoError(t, cardinal.SetSingleton(c.shard, combat.GamePhase{ManualCombat: true}))

	c.players = c.players[:0]

	for i := range simPlayers {
		name, owner := simPlayer(i)

		p, err := c.shard.Spawn(owner,
			combat.PlayerTag{Owner: owner, Nickname: name},
			combat.Health{HP: 1_000_000, MaxHP: 1_000_000, BaseMaxHP: 1_000_000},
			combat.Position{X: float64(i * 4)},
			combat.Velocity{},
			combat.Metric{},
			combat.Stats{Power: 120, OffensivePotency: 110, SupportivePotency: 100, DamageDealtMultiplier: 1},
			combat.PlayerWildcards{DamageMultiplier: 1.15, ProjectileDamageMultiplier: 1.1, CritDamageBonus: 0.25},
			combat.MeleeHistory{},
		)
		require.NoError(t, err)

		c.players = append(c.players, p)

		for slot := range 2 {
			_, err := c.shard.SpawnChild(p,
				combat.AbilityInstance{Owner: p, Kit: simKit(), NumberOfCasts: 1},
				combat.AbilityRuntime{
					OwnerEntity: p, IsAutoCast: slot == 0, CooldownRemaining: 3, CooldownStarted: true,
				},
			)
			require.NoError(t, err)
		}
	}

	_, err := c.shard.Spawn("world",
		combat.EnemyTag{Type: "lava_wyrm", IsBoss: true},
		combat.BossMetadata{BossID: "lava_wyrm", DefenseMultiplier: 15, Featured: true},
		combat.Health{HP: 5_000_000, MaxHP: 5_000_000},
		combat.Position{X: 15, Y: 15},
	)
	require.NoError(t, err)
}

// apply sets up a new run if the plan says so, spawns the plan's mobs, runs one tick, leaves the
// plan's intents queued, and returns the mobs it spawned.
func (c *combatShard) apply(t testing.TB, plan simPlan) ([]cardinal.Entity, cardinal.TickResult) {
	t.Helper()

	if plan.seed {
		c.seed(t)
	}

	spawned := make([]cardinal.Entity, 0, len(plan.spawns))

	for _, mob := range plan.spawns {
		e, err := c.shard.Spawn("world",
			combat.EnemyTag{Type: mob.kind, IsElite: mob.elite},
			combat.EnemyStats{ContactDamage: 5, PierceValue: 1, BodyRadius: 0.5},
			combat.Health{HP: simMobHP, MaxHP: simMobHP, BaseMaxHP: simMobHP},
			mob.pos,
		)
		require.NoError(t, err)

		spawned = append(spawned, e)
	}

	c.phys.hits = plan.hits

	result, err := c.shard.Tick(cardinal.TickInput{Inputs: plan.inputs})
	require.NoError(t, err)

	// Pushed between ticks, these are still queued when a snapshot is taken.
	for _, intent := range plan.intents {
		require.NoError(t, cardinal.PushQueue(c.shard, intent))
	}

	return spawned, result
}

// combatSim drives a combat shard with random, repeatable activity: ability hits that damage,
// burn, slow, stun and stack mobs until they die, melee swings, player commands, intents left in
// the queue, and new mobs spawned into the slots the dead ones freed. On a shard with the referee
// it also ends the match on the steps it is told to, and sets up a new run on the step after.
type combatSim struct {
	*combatShard

	r      *rand.Rand
	owners []cardinal.Identity
	names  []string
	mobs   []cardinal.Entity
	kit    combat.AbilityKit

	// endAt holds the steps on which the host says the match is over. It needs the referee.
	endAt map[int]bool
	// leaveAt holds steps that always leave intents queued, where chance would do so one time in
	// three.
	leaveAt map[int]bool
	steps   int
	// seedNext is set after a match ended: the next plan sets up a new run.
	seedNext bool
}

// newCombatSim returns a simulation of one run on a shard with the combat example alone.
func newCombatSim(t testing.TB, r *rand.Rand) *combatSim {
	t.Helper()

	return newCombatSimOn(t, r, newCombatShard(t))
}

// newCombatSimOn returns a simulation on the given shard, with its first run set up.
func newCombatSimOn(t testing.TB, r *rand.Rand, shard *combatShard) *combatSim {
	t.Helper()

	sim := &combatSim{combatShard: shard, r: r, kit: simKit()}

	for i := range simPlayers {
		name, owner := simPlayer(i)
		sim.owners = append(sim.owners, owner)
		sim.names = append(sim.names, name)
	}

	sim.seed(t)

	return sim
}

// step plans one tick from the shard's current state, applies it, and returns the plan so that
// another shard can be told the same.
func (s *combatSim) step(t testing.TB) (simPlan, cardinal.TickResult) {
	t.Helper()

	plan := s.plan()
	spawned, result := s.apply(t, plan)
	s.mobs = append(s.mobs, spawned...)

	return plan, result
}

func (s *combatSim) plan() simPlan {
	s.steps++

	// The match ended on the last step and the run was wiped: this step starts the next one.
	if s.seedNext {
		s.seedNext = false
		s.mobs = s.mobs[:0]

		return simPlan{seed: true}
	}

	plan := s.activity()

	if s.endAt[s.steps] {
		plan.inputs = append(plan.inputs, cardinal.Input{Sender: cardinal.HostIdentity, Body: MatchOver{}})
		plan.intents = nil
		s.seedNext = true
	}

	return plan
}

// activity plans one tick of a run in progress.
func (s *combatSim) activity() simPlan {
	// Forget the mobs that died: their slots are free, and new mobs will take them.
	live := s.mobs[:0]
	for _, mob := range s.mobs {
		if s.shard.Alive(mob) {
			live = append(live, mob)
		}
	}

	s.mobs = live

	var plan simPlan

	for n := min(simMobs-len(s.mobs), 1+s.r.IntN(4)); n > 0; n-- {
		kind := "fodder"
		if s.r.IntN(6) == 0 {
			kind = "exploding_mob"
		}

		plan.spawns = append(plan.spawns, simMob{
			kind: kind, elite: s.r.IntN(15) == 0,
			pos: combat.Position{X: s.r.Float64() * 30, Y: s.r.Float64() * 30},
		})
	}

	if s.leaveAt[s.steps] || s.r.IntN(3) == 0 {
		for range 1 + s.r.IntN(3) {
			plan.intents = append(
				plan.intents,
				combat.HealthIntent{Player: pick(s.r, s.players), DeltaHP: -s.r.IntN(40)},
			)
		}
	}

	if len(s.mobs) == 0 {
		return plan
	}

	for range simHitsTick {
		plan.inputs = append(plan.inputs, cardinal.Input{
			Sender: cardinal.HostIdentity,
			Body: combat.ExecuteHookSignal{Context: combat.HookContext{
				Caster: pick(s.r, s.players), Target: pick(s.r, s.mobs),
				AbilityID: s.kit.AbilityID, Kit: s.kit, HasKit: true, Spec: s.spec(),
				EntityType: combat.EntityTypeEnemy, SourceKind: combat.SourceKindProjectile,
				IsReturning: s.r.IntN(4) == 0,
			}},
		})
	}

	if s.r.IntN(3) == 0 {
		plan.hits = []cardinal.Entity{pick(s.r, s.mobs), pick(s.r, s.mobs)}
		plan.inputs = append(plan.inputs, cardinal.Input{
			Sender: cardinal.HostIdentity,
			// A full circle wide enough to hold every mob: whatever physics answers is in reach.
			Body: combat.MeleeContactSignal{
				Owner: pick(s.r, s.players), Sequence: s.r.Uint32N(1000), Reach: simSwingReach, Kit: s.kit,
				Direction: combat.Vec2{X: 1}, Pattern: combat.MeleePatternArc, ArcDegrees: 360,
				SourceKind: combat.SourceKindArc,
			},
		})
	}

	if s.r.IntN(2) == 0 {
		i := s.r.IntN(simPlayers)
		plan.inputs = append(plan.inputs, cardinal.Input{
			Sender: s.owners[i], Seq: s.r.Uint64(),
			Body: combat.AttackPlayerCommand{TargetNickname: pick(s.r, s.names), Damage: 1 + s.r.Uint32N(5)},
		})
	}

	if s.r.IntN(5) == 0 {
		plan.inputs = append(plan.inputs, cardinal.Input{
			Sender: pick(s.r, s.owners), Seq: s.r.Uint64(),
			Body: combat.InflictStatusEffectCommand{
				Target: pick(s.r, s.mobs), StatusKind: combat.StatusKindBurning,
				DurationSeconds: 1.5, DPS: 8, StackBehavior: combat.StackBehaviorStack,
			},
		})
	}

	return plan
}

// spec picks one of the hook effects a hit can carry.
func (s *combatSim) spec() combat.HookSpec {
	switch s.r.IntN(9) {
	case 0:
		return combat.HookSpec{
			Kind: combat.HookApplyDot, Damage: 10, DurationSec: 1.5, TickIntervalSec: 0.2, Tag: "burn",
			StackBehavior: pick(s.r, []string{combat.StackBehaviorRefresh, combat.StackBehaviorStack}),
		}
	case 1:
		return combat.HookSpec{
			Kind: combat.HookApplyBuff, BuffType: combat.BuffTypeMovementSpeed,
			ModifierAmount: -0.3, DurationSec: 0.5 + s.r.Float32(), Tag: "chill",
		}
	case 2:
		return combat.HookSpec{Kind: combat.HookApplyStun, DurationSec: 0.5, EffectID: "stun"}
	case 3:
		return combat.HookSpec{
			Kind: combat.HookApplyStacks, StackKey: "sliced", StackCount: 1 + s.r.IntN(3), MaxStacks: 10,
			DurationSec: 2, StackThreshold: 4, ConsumeOnThreshold: s.r.IntN(2) == 0,
			SlowPerStep: 0.15, SlowStepSize: 2, PrivateStack: s.r.IntN(2) == 0,
		}
	case 4:
		return combat.HookSpec{Kind: combat.HookRend, DurationSec: 2, ReturnMarkAmplifier: 2}
	case 5:
		return combat.HookSpec{Kind: combat.HookRemoveStatus, StatusKind: combat.StatusKindSlowed}
	default:
		return combat.HookSpec{
			Kind: combat.HookApplyDamage, Damage: 20 + float32(s.r.IntN(60)), ModifierAmount: 10,
			Tag: "firebolt", PreExecuteDelaySec: float32(s.r.IntN(3)) * 0.05,
		}
	}
}
