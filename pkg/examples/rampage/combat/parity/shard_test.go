package parity_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/examples/rampage/combat"
	"github.com/argus-labs/world-engine/pkg/world"
)

// handles is every table, singleton and queue of the port. The oracle's own systems hold all of
// them: a feeder writes what a system outside combat wrote, and the sink reads everything back.
type handles struct {
	World world.Entities

	Position        world.Write[combat.Position]
	Velocity        world.Write[combat.Velocity]
	PlayerTag       world.Write[combat.PlayerTag]
	DashState       world.Write[combat.DashState]
	LevelUpMode     world.Write[combat.LevelUpMode]
	PetShield       world.Write[combat.PetShield]
	PlayerWildcards world.Write[combat.PlayerWildcards]
	DownedState     world.Write[combat.DownedState]
	LastHit         world.Write[combat.LastHit]
	Metric          world.Write[combat.Metric]
	EnemyTag        world.Write[combat.EnemyTag]
	EnemyStats      world.Write[combat.EnemyStats]
	BossMetadata    world.Write[combat.BossMetadata]
	ConstructTag    world.Write[combat.ConstructTag]
	RoomBound       world.Write[combat.RoomBound]
	MobAbilityState world.Write[combat.MobAbilityState]
	AoEZone         world.Write[combat.AoEZone]
	Health          world.Write[combat.Health]
	Stats           world.Write[combat.Stats]
	Stunned         world.Write[combat.Stunned]
	RendMark        world.Write[combat.RendMark]
	Invulnerable    world.Write[combat.Invulnerable]
	StackState      world.Write[combat.StackState]
	DoT             world.Write[combat.DoT]
	Buff            world.Write[combat.Buff]
	BuffList        world.Write[combat.BuffList]
	AbilityInstance world.Write[combat.AbilityInstance]
	AbilityRuntime  world.Write[combat.AbilityRuntime]
	MeleeHistory    world.Write[combat.MeleeHistory]

	GamePhase        world.WriteSingleton[combat.GamePhase]
	DebugFlags       world.WriteSingleton[combat.DebugFlags]
	ActiveContacts   world.WriteSingleton[combat.ActiveContacts]
	DelayedQueue     world.WriteSingleton[combat.DelayedQueue]
	ContactCooldowns world.WriteSingleton[combat.ContactCooldowns]

	HealthIntents world.Push[combat.HealthIntent]
}

// sends is every signal of the port, for a feeder to send what a system outside combat emitted.
type sends struct {
	ExecuteHook        world.Send[combat.ExecuteHookSignal]
	DispatchedHook     world.Send[combat.DispatchedHookSignal]
	ApplyDamage        world.Send[combat.ApplyDamageSignal]
	RemoveDoT          world.Send[combat.RemoveDoTSignal]
	EnemyDeath         world.Send[combat.EnemyDeathSignal]
	BossDeath          world.Send[combat.BossDeathSignal]
	DamageApplied      world.Send[combat.DamageAppliedSignal]
	ProjectileResolved world.Send[combat.ProjectileDamageResolvedSignal]
	HealthUpdate       world.Send[combat.HealthUpdateRequestSignal]
	MeleeContact       world.Send[combat.MeleeContactSignal]
}

// recvs is every signal of the port, for the sink to read the tick's whole streams.
type recvs struct {
	ExecuteHook        world.Recv[combat.ExecuteHookSignal]
	DispatchedHook     world.Recv[combat.DispatchedHookSignal]
	ApplyDamage        world.Recv[combat.ApplyDamageSignal]
	RemoveDoT          world.Recv[combat.RemoveDoTSignal]
	EnemyDeath         world.Recv[combat.EnemyDeathSignal]
	BossDeath          world.Recv[combat.BossDeathSignal]
	DamageApplied      world.Recv[combat.DamageAppliedSignal]
	ProjectileResolved world.Recv[combat.ProjectileDamageResolvedSignal]
	HealthUpdate       world.Recv[combat.HealthUpdateRequestSignal]
	MeleeContact       world.Recv[combat.MeleeContactSignal]
}

// feedCore is a feeder: the system that stands, in the port's schedule, where the systems outside
// combat ran in Rampage's. Feeder n runs just before the port's n-th system and replays what the
// recorded tick says those systems did. Every feeder is the same but for its place, and a schedule
// takes each system type once, so each place has a type of its own that embeds this one.
type feedCore struct {
	handles
	sends

	slot   int
	oracle *oracle
}

// Run implements the system.
func (f feedCore) Run(t world.Tick) { f.oracle.feed(f.slot, &f.handles, &f.sends, t) }

// sink is the last system of the schedule. It replays what ran after the last combat system. It
// receives every signal, which is what lets every feeder hold a Send for each: a signal no later
// system receives is a startup error. What the port sent is read after the tick, not here.
type sink struct {
	handles
	recvs

	slot   int
	oracle *oracle
}

// Run implements the system.
func (s sink) Run(t world.Tick) {
	s.oracle.feed(s.slot, &s.handles, nil, t)
}

type (
	feed00 struct{ feedCore }
	feed01 struct{ feedCore }
	feed02 struct{ feedCore }
	feed03 struct{ feedCore }
	feed04 struct{ feedCore }
	feed05 struct{ feedCore }
	feed06 struct{ feedCore }
	feed07 struct{ feedCore }
	feed08 struct{ feedCore }
	feed09 struct{ feedCore }
	feed10 struct{ feedCore }
	feed11 struct{ feedCore }
	feed12 struct{ feedCore }
	feed13 struct{ feedCore }
	feed14 struct{ feedCore }
	feed15 struct{ feedCore }
	feed16 struct{ feedCore }
	feed17 struct{ feedCore }
	feed18 struct{ feedCore }
	feed19 struct{ feedCore }
	feed20 struct{ feedCore }
	feed21 struct{ feedCore }
	feed22 struct{ feedCore }
	feed23 struct{ feedCore }
	feed24 struct{ feedCore }
	feed25 struct{ feedCore }
	feed26 struct{ feedCore }
	feed27 struct{ feedCore }
)

// portSystems are the port's systems in schedule order, by type name. The oracle's schedule is
// these with a feeder before each and the sink after the last; TestOracleShardMatchesPort holds it
// to the port's own manifest.
var portSystems = []string{
	"MeleeContactSystem", "EnemyCollisionSystem", "AttackPlayerSystem", "StunExpirySystem",
	"StackExpirySystem", "BuffManagerSystem", "InvulnerabilityExpirySystem", "DoTTickSystem",
	"AbilityCooldownSystem", "InflictStatusEffectCommandSystem", "DelayedEventQueueSystem",
	"HookExecutorSystem", "RendHookSystem", "StackHookSystem", "ApplyDamageHookSystem",
	"ApplyStunHookSystem", "RemoveStatusEffectHookSystem", "ApplyStatBoostHookSystem",
	"ApplyDotHookSystem", "RemoveDotHookSystem", "MobFuseDetonationSystem", "DamageProcessingSystem",
	"MobDeathExplosionSystem", "MetricTrackingSystem", "PlayerHealthSystem", "HealthUpdateEmitterSystem",
	"DotRemovalSystem", "EnemyCleanupSystem",
}

// oracleModule is the port's module with the oracle's systems between the port's own. The port
// declares its manifest in unexported functions, so this repeats the declarations; it holds none of
// the port's logic, and TestOracleShardMatchesPort fails when the two drift apart.
func oracleModule(cfg combat.Config, o *oracle) world.ModuleDef {
	core := func(slot int) feedCore { return feedCore{slot: slot, oracle: o} }

	parts := oracleStateParts()
	parts = append(parts, oracleMessageParts()...)
	parts = append(parts,
		world.System(feed00{core(0)}), world.System(combat.MeleeContactSystem{Physics: cfg.Physics}),
		world.System(feed01{core(1)}), world.System[combat.EnemyCollisionSystem](),
		world.System(feed02{core(2)}), world.System[combat.AttackPlayerSystem](),
		world.System(feed03{core(3)}), world.System[combat.StunExpirySystem](),
		world.System(feed04{core(4)}), world.System[combat.StackExpirySystem](),
		world.System(feed05{core(5)}), world.System[combat.BuffManagerSystem](),
		world.System(feed06{core(6)}), world.System[combat.InvulnerabilityExpirySystem](),
		world.System(feed07{core(7)}), world.System[combat.DoTTickSystem](),
		world.System(feed08{core(8)}), world.System[combat.AbilityCooldownSystem](),
		world.System(feed09{core(9)}), world.System[combat.InflictStatusEffectCommandSystem](),
		world.System(feed10{core(10)}), world.System[combat.DelayedEventQueueSystem](),
		world.System(feed11{core(11)}), world.System[combat.HookExecutorSystem](),
		world.System(feed12{core(12)}), world.System[combat.RendHookSystem](),
		world.System(feed13{core(13)}), world.System[combat.StackHookSystem](),
		world.System(feed14{core(14)}), world.System[combat.ApplyDamageHookSystem](),
		world.System(feed15{core(15)}), world.System[combat.ApplyStunHookSystem](),
		world.System(feed16{core(16)}), world.System[combat.RemoveStatusEffectHookSystem](),
		world.System(feed17{core(17)}), world.System[combat.ApplyStatBoostHookSystem](),
		world.System(feed18{core(18)}), world.System[combat.ApplyDotHookSystem](),
		world.System(feed19{core(19)}), world.System[combat.RemoveDotHookSystem](),
		world.System(feed20{core(20)}),
		world.System(combat.MobFuseDetonationSystem{BlastMobTypes: cfg.BlastMobTypes}),
		world.System(feed21{core(21)}),
		world.System(combat.DamageProcessingSystem{BlastMobTypes: cfg.BlastMobTypes}),
		world.System(feed22{core(22)}),
		world.System(combat.MobDeathExplosionSystem{
			BlastMobTypes: cfg.BlastMobTypes, BlastAbilities: cfg.BlastAbilities,
		}),
		world.System(feed23{core(23)}), world.System[combat.MetricTrackingSystem](),
		world.System(feed24{core(24)}),
		world.System(combat.PlayerHealthSystem{BleedoutDurations: cfg.BleedoutDurations}),
		world.System(feed25{core(25)}), world.System[combat.HealthUpdateEmitterSystem](),
		world.System(feed26{core(26)}), world.System[combat.DotRemovalSystem](),
		world.System(feed27{core(27)}), world.System[combat.EnemyCleanupSystem](),
		world.System(sink{slot: len(portSystems), oracle: o}),
	)

	return world.Module("combat", parts...)
}

func oracleStateParts() []world.Part {
	return []world.Part{
		world.Component[combat.Position](world.Public),
		world.Component[combat.Velocity](world.Public),
		world.Component[combat.PlayerTag](world.Public),
		world.Component[combat.DashState](world.Public),
		world.Component[combat.LevelUpMode](world.Owner),
		world.Component[combat.PetShield](world.Public),
		world.Component[combat.PlayerWildcards](world.Owner),
		world.Component[combat.DownedState](world.Public),
		world.Component[combat.LastHit](world.Private),
		world.Component[combat.Metric](world.Public),
		world.Component[combat.EnemyTag](world.Public),
		world.Component[combat.EnemyStats](world.Private),
		world.Component[combat.BossMetadata](world.Public),
		world.Component[combat.ConstructTag](world.Public),
		world.Component[combat.RoomBound](world.Private),
		world.Component[combat.MobAbilityState](world.Private),
		world.Component[combat.AoEZone](world.Private),
		world.Component[combat.Health](world.Public),
		world.Component[combat.Stats](world.Private),
		world.Component[combat.Stunned](world.Public),
		world.Component[combat.RendMark](world.Public),
		world.Component[combat.Invulnerable](world.Public),
		world.Component[combat.StackState](world.Public),
		world.Component[combat.DoT](world.Private),
		world.Component[combat.Buff](world.Private),
		world.Component[combat.BuffList](world.Public),
		world.Component[combat.AbilityInstance](world.Private),
		world.Component[combat.AbilityRuntime](world.Owner),
		world.Component[combat.MeleeHistory](world.Private),
		world.Singleton[combat.GamePhase](world.Public),
		world.Singleton[combat.DebugFlags](world.Private),
		world.Singleton[combat.ActiveContacts](world.Private),
		world.Singleton[combat.DelayedQueue](world.Private),
		world.Singleton[combat.ContactCooldowns](world.Private),
		world.Queue[combat.HealthIntent](),
	}
}

// oracleMessageParts declares the port's signals, commands and events. The events carry no About
// option: it says who is sent an event, which no tick reads.
func oracleMessageParts() []world.Part {
	return []world.Part{
		world.Signal[combat.ExecuteHookSignal](world.External),
		world.Signal[combat.DispatchedHookSignal](),
		world.Signal[combat.ApplyDamageSignal](world.External),
		world.Signal[combat.RemoveDoTSignal](),
		world.Signal[combat.EnemyDeathSignal](),
		world.Signal[combat.BossDeathSignal](),
		world.Signal[combat.DamageAppliedSignal](),
		world.Signal[combat.ProjectileDamageResolvedSignal](),
		world.Signal[combat.HealthUpdateRequestSignal](),
		world.Signal[combat.MeleeContactSignal](world.External),
		world.Command[combat.AttackPlayerCommand](),
		world.Command[combat.InflictStatusEffectCommand](),
		world.Event[combat.DamageApplied](),
		world.Event[combat.EnemyHealthUpdate](),
		world.Event[combat.EnemyDeath](),
		world.Event[combat.BossHealthUpdate](),
		world.Event[combat.BossDeath](),
		world.Event[combat.ConstructHealthUpdate](),
		world.Event[combat.HealthUpdate](),
		world.Event[combat.PlayerDowned](),
		world.Event[combat.StatusEffectApplied](),
		world.Event[combat.StatusEffectRemoved](),
		world.Event[combat.SpeedBoostApplied](),
		world.Event[combat.StacksChanged](),
		world.Event[combat.ShieldStateChanged](),
		world.Event[combat.ActiveAbilityCooldownFinished](),
		world.Event[combat.AbilityCooldownReduced](),
		world.Event[combat.VFXSpawned](),
	}
}

// nullPhysics answers the two physics queries melee contact makes with nothing. The two tests below
// build shards to read their schedule and schema and never run a tick; a replay answers from the
// trace (recordedPhysics).
type nullPhysics struct{}

func (nullPhysics) OverlapAABB(_, _, _, _ float64) []world.Entity { return nil }

func (nullPhysics) WallBlocksLOS(_, _, _, _ float64) bool { return false }

// TestOracleShardMatchesPort pins the oracle's copy of the manifest to the port's: the same types
// with the same options, and the same systems in the same order with the same access, once the
// oracle's own systems are taken out. A system or a type the port adds, removes or reorders fails
// here, before a replay can run on a schedule the port does not have.
func TestOracleShardMatchesPort(t *testing.T) {
	cfg := combat.Config{
		Physics:           nullPhysics{},
		BlastMobTypes:     map[string]string{"exploding_mob": "exploding_mob_blast"},
		BlastAbilities:    map[string]combat.AbilityKit{},
		BleedoutDurations: []float64{30},
	}

	port, err := world.NewShard(world.ShardOptions{}, combat.Module(cfg), combat.ProjectileStub())
	require.NoError(t, err)

	mirror, err := world.NewShard(world.ShardOptions{}, oracleModule(cfg, newOracle(t, nil)))
	require.NoError(t, err)

	type entry struct {
		Name       string
		Kind       world.Kind
		Type       string
		Visibility world.Visibility
		SyncEvery  int
		PerShard   bool
		External   bool
		From       world.Senders
	}

	schema := func(s *world.Shard) []entry {
		var out []entry

		for _, e := range s.Schema() {
			out = append(out, entry{
				Name: e.Name, Kind: e.Kind, Type: e.Type.String(), Visibility: e.Visibility,
				SyncEvery: e.SyncEvery, PerShard: e.PerShard, External: e.External, From: e.From,
			})
		}

		return out
	}
	assert.Equal(t, schema(port), schema(mirror), "the oracle's manifest declares other types than the port's")

	type system struct {
		Name                                   string
		Reads, Writes, Sends, Recvs            []string
		Commands, Emits, Pushes, Drains, Posts []string
		Resources                              []string
		Entities, Reset                        bool
	}

	schedule := func(s *world.Shard, keep func(world.ScheduledSystem) bool) []system {
		var out []system

		for _, sys := range s.Schedule() {
			if !keep(sys) {
				continue
			}

			out = append(out, system{
				Name: sys.Name, Reads: sys.Reads, Writes: sys.Writes, Sends: sys.Sends, Recvs: sys.Recvs,
				Commands: sys.Commands, Emits: sys.Emits, Pushes: sys.Pushes, Drains: sys.Drains, Posts: sys.Posts,
				Resources: sys.Resources, Entities: sys.Entities, Reset: sys.Reset,
			})
		}

		return out
	}
	portSchedule := schedule(port, func(sys world.ScheduledSystem) bool { return sys.Module == "combat" })
	mirrorSchedule := schedule(mirror, func(sys world.ScheduledSystem) bool {
		return sys.Type.PkgPath() == "github.com/argus-labs/world-engine/pkg/examples/rampage/combat"
	})
	assert.Equal(t, portSchedule, mirrorSchedule, "the oracle's schedule is not the port's with feeders between")

	names := make([]string, 0, len(portSchedule))
	for _, sys := range portSchedule {
		names = append(names, strings.TrimPrefix(sys.Name, "combat."))
	}

	assert.Equal(t, portSystems, names, "portSystems is not the port's schedule")

	// A feeder stands before each of the port's systems, and the sink after the last.
	var kinds []string

	for _, sys := range mirror.Schedule() {
		kinds = append(kinds, strings.TrimPrefix(sys.Name, "combat."))
	}

	for i, name := range portSystems {
		at := slices.Index(kinds, name)
		require.Positive(t, at, name)
		assert.Regexp(t, `^feed\d\d$`, kinds[at-1], "the system before %s (slot %d)", name, i)
	}

	assert.Equal(t, "sink", kinds[len(kinds)-1])
}

// TestBridgeCoversSchema holds the oracle's registries to the port's schema: every table,
// singleton, signal and event the port declares is one the oracle compares, and the oracle knows
// of none the port does not have. A type the port adds fails here until it has a bridge or a line
// in BOUNDARY.md.
func TestBridgeCoversSchema(t *testing.T) {
	port, err := world.NewShard(world.ShardOptions{}, combat.Module(combat.Config{Physics: nullPhysics{}}),
		combat.ProjectileStub())
	require.NoError(t, err)

	declared := make(map[world.Kind][]string)
	for _, e := range port.Schema() {
		declared[e.Kind] = append(declared[e.Kind], e.Type.Name())
	}

	names := func(n int, name func(int) string) []string {
		out := make([]string, n)
		for i := range n {
			out[i] = name(i)
		}

		return out
	}

	assert.ElementsMatch(t, declared[world.KindComponent],
		names(len(portTables), func(i int) string { return portTables[i].name }))
	assert.ElementsMatch(t, declared[world.KindSingleton],
		names(len(portSingles), func(i int) string { return portSingles[i].name }))
	assert.ElementsMatch(t, declared[world.KindSignal],
		names(len(portSignals), func(i int) string { return portSignals[i].name }))
	assert.ElementsMatch(t, declared[world.KindEvent],
		names(len(portEvents), func(i int) string { return portEvents[i].name }))
	assert.Equal(t, []string{"HealthIntent"}, declared[world.KindQueue])
	assert.ElementsMatch(t, []string{"AttackPlayerCommand", "InflictStatusEffectCommand"},
		declared[world.KindCommand], "the commands (*oracle).command bridges")
}
