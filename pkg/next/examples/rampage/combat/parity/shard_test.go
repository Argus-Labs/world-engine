package parity_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// handles is every table, singleton and queue of the port. The oracle's own systems hold all of
// them: a feeder writes what a system outside combat wrote, and the sink reads everything back.
type handles struct {
	World cardinal.Entities

	Position        cardinal.Write[combat.Position]
	Velocity        cardinal.Write[combat.Velocity]
	PlayerTag       cardinal.Write[combat.PlayerTag]
	DashState       cardinal.Write[combat.DashState]
	LevelUpMode     cardinal.Write[combat.LevelUpMode]
	PetShield       cardinal.Write[combat.PetShield]
	PlayerWildcards cardinal.Write[combat.PlayerWildcards]
	DownedState     cardinal.Write[combat.DownedState]
	LastHit         cardinal.Write[combat.LastHit]
	Metric          cardinal.Write[combat.Metric]
	EnemyTag        cardinal.Write[combat.EnemyTag]
	EnemyStats      cardinal.Write[combat.EnemyStats]
	BossMetadata    cardinal.Write[combat.BossMetadata]
	ConstructTag    cardinal.Write[combat.ConstructTag]
	RoomBound       cardinal.Write[combat.RoomBound]
	MobAbilityState cardinal.Write[combat.MobAbilityState]
	AoEZone         cardinal.Write[combat.AoEZone]
	Health          cardinal.Write[combat.Health]
	Stats           cardinal.Write[combat.Stats]
	Stunned         cardinal.Write[combat.Stunned]
	RendMark        cardinal.Write[combat.RendMark]
	Invulnerable    cardinal.Write[combat.Invulnerable]
	StackState      cardinal.Write[combat.StackState]
	DoT             cardinal.Write[combat.DoT]
	Buff            cardinal.Write[combat.Buff]
	BuffList        cardinal.Write[combat.BuffList]
	AbilityInstance cardinal.Write[combat.AbilityInstance]
	AbilityRuntime  cardinal.Write[combat.AbilityRuntime]
	MeleeHistory    cardinal.Write[combat.MeleeHistory]

	GamePhase        cardinal.WriteSingleton[combat.GamePhase]
	DebugFlags       cardinal.WriteSingleton[combat.DebugFlags]
	ActiveContacts   cardinal.WriteSingleton[combat.ActiveContacts]
	DelayedQueue     cardinal.WriteSingleton[combat.DelayedQueue]
	ContactCooldowns cardinal.WriteSingleton[combat.ContactCooldowns]

	HealthIntents cardinal.Push[combat.HealthIntent]
}

// sends is every signal of the port, for a feeder to send what a system outside combat emitted.
type sends struct {
	ExecuteHook        cardinal.Send[combat.ExecuteHookSignal]
	DispatchedHook     cardinal.Send[combat.DispatchedHookSignal]
	ApplyDamage        cardinal.Send[combat.ApplyDamageSignal]
	RemoveDoT          cardinal.Send[combat.RemoveDoTSignal]
	EnemyDeath         cardinal.Send[combat.EnemyDeathSignal]
	BossDeath          cardinal.Send[combat.BossDeathSignal]
	DamageApplied      cardinal.Send[combat.DamageAppliedSignal]
	ProjectileResolved cardinal.Send[combat.ProjectileDamageResolvedSignal]
	HealthUpdate       cardinal.Send[combat.HealthUpdateRequestSignal]
	MeleeContact       cardinal.Send[combat.MeleeContactSignal]
}

// recvs is every signal of the port, for the sink to read the tick's whole streams.
type recvs struct {
	ExecuteHook        cardinal.Recv[combat.ExecuteHookSignal]
	DispatchedHook     cardinal.Recv[combat.DispatchedHookSignal]
	ApplyDamage        cardinal.Recv[combat.ApplyDamageSignal]
	RemoveDoT          cardinal.Recv[combat.RemoveDoTSignal]
	EnemyDeath         cardinal.Recv[combat.EnemyDeathSignal]
	BossDeath          cardinal.Recv[combat.BossDeathSignal]
	DamageApplied      cardinal.Recv[combat.DamageAppliedSignal]
	ProjectileResolved cardinal.Recv[combat.ProjectileDamageResolvedSignal]
	HealthUpdate       cardinal.Recv[combat.HealthUpdateRequestSignal]
	MeleeContact       cardinal.Recv[combat.MeleeContactSignal]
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
func (f feedCore) Run(t cardinal.Tick) { f.oracle.feed(f.slot, &f.handles, &f.sends, t) }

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
func (s sink) Run(t cardinal.Tick) {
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
func oracleModule(cfg combat.Config, o *oracle) cardinal.ModuleDef {
	core := func(slot int) feedCore { return feedCore{slot: slot, oracle: o} }

	parts := oracleStateParts()
	parts = append(parts, oracleMessageParts()...)
	parts = append(parts,
		cardinal.System(feed00{core(0)}), cardinal.System(combat.MeleeContactSystem{Physics: cfg.Physics}),
		cardinal.System(feed01{core(1)}), cardinal.System[combat.EnemyCollisionSystem](),
		cardinal.System(feed02{core(2)}), cardinal.System[combat.AttackPlayerSystem](),
		cardinal.System(feed03{core(3)}), cardinal.System[combat.StunExpirySystem](),
		cardinal.System(feed04{core(4)}), cardinal.System[combat.StackExpirySystem](),
		cardinal.System(feed05{core(5)}), cardinal.System[combat.BuffManagerSystem](),
		cardinal.System(feed06{core(6)}), cardinal.System[combat.InvulnerabilityExpirySystem](),
		cardinal.System(feed07{core(7)}), cardinal.System[combat.DoTTickSystem](),
		cardinal.System(feed08{core(8)}), cardinal.System[combat.AbilityCooldownSystem](),
		cardinal.System(feed09{core(9)}), cardinal.System[combat.InflictStatusEffectCommandSystem](),
		cardinal.System(feed10{core(10)}), cardinal.System[combat.DelayedEventQueueSystem](),
		cardinal.System(feed11{core(11)}), cardinal.System[combat.HookExecutorSystem](),
		cardinal.System(feed12{core(12)}), cardinal.System[combat.RendHookSystem](),
		cardinal.System(feed13{core(13)}), cardinal.System[combat.StackHookSystem](),
		cardinal.System(feed14{core(14)}), cardinal.System[combat.ApplyDamageHookSystem](),
		cardinal.System(feed15{core(15)}), cardinal.System[combat.ApplyStunHookSystem](),
		cardinal.System(feed16{core(16)}), cardinal.System[combat.RemoveStatusEffectHookSystem](),
		cardinal.System(feed17{core(17)}), cardinal.System[combat.ApplyStatBoostHookSystem](),
		cardinal.System(feed18{core(18)}), cardinal.System[combat.ApplyDotHookSystem](),
		cardinal.System(feed19{core(19)}), cardinal.System[combat.RemoveDotHookSystem](),
		cardinal.System(feed20{core(20)}),
		cardinal.System(combat.MobFuseDetonationSystem{BlastMobTypes: cfg.BlastMobTypes}),
		cardinal.System(feed21{core(21)}),
		cardinal.System(combat.DamageProcessingSystem{BlastMobTypes: cfg.BlastMobTypes}),
		cardinal.System(feed22{core(22)}),
		cardinal.System(combat.MobDeathExplosionSystem{
			BlastMobTypes: cfg.BlastMobTypes, BlastAbilities: cfg.BlastAbilities,
		}),
		cardinal.System(feed23{core(23)}), cardinal.System[combat.MetricTrackingSystem](),
		cardinal.System(feed24{core(24)}),
		cardinal.System(combat.PlayerHealthSystem{BleedoutDurations: cfg.BleedoutDurations}),
		cardinal.System(feed25{core(25)}), cardinal.System[combat.HealthUpdateEmitterSystem](),
		cardinal.System(feed26{core(26)}), cardinal.System[combat.DotRemovalSystem](),
		cardinal.System(feed27{core(27)}), cardinal.System[combat.EnemyCleanupSystem](),
		cardinal.System(sink{slot: len(portSystems), oracle: o}),
	)

	return cardinal.Module("combat", parts...)
}

func oracleStateParts() []cardinal.Part {
	return []cardinal.Part{
		cardinal.Component[combat.Position](cardinal.Public),
		cardinal.Component[combat.Velocity](cardinal.Public),
		cardinal.Component[combat.PlayerTag](cardinal.Public),
		cardinal.Component[combat.DashState](cardinal.Public),
		cardinal.Component[combat.LevelUpMode](cardinal.Owner),
		cardinal.Component[combat.PetShield](cardinal.Public),
		cardinal.Component[combat.PlayerWildcards](cardinal.Owner),
		cardinal.Component[combat.DownedState](cardinal.Public),
		cardinal.Component[combat.LastHit](cardinal.Private),
		cardinal.Component[combat.Metric](cardinal.Public),
		cardinal.Component[combat.EnemyTag](cardinal.Public),
		cardinal.Component[combat.EnemyStats](cardinal.Private),
		cardinal.Component[combat.BossMetadata](cardinal.Public),
		cardinal.Component[combat.ConstructTag](cardinal.Public),
		cardinal.Component[combat.RoomBound](cardinal.Private),
		cardinal.Component[combat.MobAbilityState](cardinal.Private),
		cardinal.Component[combat.AoEZone](cardinal.Private),
		cardinal.Component[combat.Health](cardinal.Public),
		cardinal.Component[combat.Stats](cardinal.Private),
		cardinal.Component[combat.Stunned](cardinal.Public),
		cardinal.Component[combat.RendMark](cardinal.Public),
		cardinal.Component[combat.Invulnerable](cardinal.Public),
		cardinal.Component[combat.StackState](cardinal.Public),
		cardinal.Component[combat.DoT](cardinal.Private),
		cardinal.Component[combat.Buff](cardinal.Private),
		cardinal.Component[combat.BuffList](cardinal.Public),
		cardinal.Component[combat.AbilityInstance](cardinal.Private),
		cardinal.Component[combat.AbilityRuntime](cardinal.Owner),
		cardinal.Component[combat.MeleeHistory](cardinal.Private),
		cardinal.Singleton[combat.GamePhase](cardinal.Public),
		cardinal.Singleton[combat.DebugFlags](cardinal.Private),
		cardinal.Singleton[combat.ActiveContacts](cardinal.Private),
		cardinal.Singleton[combat.DelayedQueue](cardinal.Private),
		cardinal.Singleton[combat.ContactCooldowns](cardinal.Private),
		cardinal.Queue[combat.HealthIntent](),
	}
}

// oracleMessageParts declares the port's signals, commands and events. The events carry no About
// option: it says who is sent an event, which no tick reads.
func oracleMessageParts() []cardinal.Part {
	return []cardinal.Part{
		cardinal.Signal[combat.ExecuteHookSignal](cardinal.External),
		cardinal.Signal[combat.DispatchedHookSignal](),
		cardinal.Signal[combat.ApplyDamageSignal](cardinal.External),
		cardinal.Signal[combat.RemoveDoTSignal](),
		cardinal.Signal[combat.EnemyDeathSignal](),
		cardinal.Signal[combat.BossDeathSignal](),
		cardinal.Signal[combat.DamageAppliedSignal](),
		cardinal.Signal[combat.ProjectileDamageResolvedSignal](),
		cardinal.Signal[combat.HealthUpdateRequestSignal](),
		cardinal.Signal[combat.MeleeContactSignal](cardinal.External),
		cardinal.Command[combat.AttackPlayerCommand](),
		cardinal.Command[combat.InflictStatusEffectCommand](),
		cardinal.Event[combat.DamageApplied](),
		cardinal.Event[combat.EnemyHealthUpdate](),
		cardinal.Event[combat.EnemyDeath](),
		cardinal.Event[combat.BossHealthUpdate](),
		cardinal.Event[combat.BossDeath](),
		cardinal.Event[combat.ConstructHealthUpdate](),
		cardinal.Event[combat.HealthUpdate](),
		cardinal.Event[combat.PlayerDowned](),
		cardinal.Event[combat.StatusEffectApplied](),
		cardinal.Event[combat.StatusEffectRemoved](),
		cardinal.Event[combat.SpeedBoostApplied](),
		cardinal.Event[combat.StacksChanged](),
		cardinal.Event[combat.ShieldStateChanged](),
		cardinal.Event[combat.ActiveAbilityCooldownFinished](),
		cardinal.Event[combat.AbilityCooldownReduced](),
		cardinal.Event[combat.VFXSpawned](),
	}
}

// nullPhysics answers the two physics queries melee contact makes with nothing. The two tests below
// build shards to read their schedule and schema and never run a tick; a replay answers from the
// trace (recordedPhysics).
type nullPhysics struct{}

func (nullPhysics) OverlapAABB(_, _, _, _ float64) []cardinal.Entity { return nil }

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

	port, err := cardinal.NewShard(cardinal.ShardOptions{}, combat.Module(cfg), combat.ProjectileStub())
	require.NoError(t, err)

	mirror, err := cardinal.NewShard(cardinal.ShardOptions{}, oracleModule(cfg, newOracle(t, nil)))
	require.NoError(t, err)

	type entry struct {
		Name       string
		Kind       cardinal.Kind
		Type       string
		Visibility cardinal.Visibility
		SyncEvery  int
		PerShard   bool
		External   bool
		From       cardinal.Senders
	}

	schema := func(s *cardinal.Shard) []entry {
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

	schedule := func(s *cardinal.Shard, keep func(cardinal.ScheduledSystem) bool) []system {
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
	portSchedule := schedule(port, func(sys cardinal.ScheduledSystem) bool { return sys.Module == "combat" })
	mirrorSchedule := schedule(mirror, func(sys cardinal.ScheduledSystem) bool {
		return sys.Type.PkgPath() == "github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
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
	port, err := cardinal.NewShard(cardinal.ShardOptions{}, combat.Module(combat.Config{Physics: nullPhysics{}}),
		combat.ProjectileStub())
	require.NoError(t, err)

	declared := make(map[cardinal.Kind][]string)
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

	assert.ElementsMatch(t, declared[cardinal.KindComponent],
		names(len(portTables), func(i int) string { return portTables[i].name }))
	assert.ElementsMatch(t, declared[cardinal.KindSingleton],
		names(len(portSingles), func(i int) string { return portSingles[i].name }))
	assert.ElementsMatch(t, declared[cardinal.KindSignal],
		names(len(portSignals), func(i int) string { return portSignals[i].name }))
	assert.ElementsMatch(t, declared[cardinal.KindEvent],
		names(len(portEvents), func(i int) string { return portEvents[i].name }))
	assert.Equal(t, []string{"HealthIntent"}, declared[cardinal.KindQueue])
	assert.ElementsMatch(t, []string{"AttackPlayerCommand", "InflictStatusEffectCommand"},
		declared[cardinal.KindCommand], "the commands (*oracle).command bridges")
}
