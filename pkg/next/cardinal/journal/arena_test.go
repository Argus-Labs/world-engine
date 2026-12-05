package journal_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// The arena is the Rampage combat example made to run from inputs alone, which is what a journal
// records. The combat example leaves three things to its host: spawning mobs, answering the
// physics query of a melee swing, and ending the match. Tests of the example do them between
// ticks, on the shard directly. Here each is an input, handled by a system in a module beside
// combat, so that a replay of the inputs is a replay of the whole run.

const (
	arenaPlayers = 4
	arenaMobs    = 60
	arenaMobHP   = 220
	arenaHits    = 6
)

// SpawnMob is the host spawning a mob.
type SpawnMob struct {
	Kind  string
	Elite bool
	X     float64
	Y     float64
}

// arenaSwingReach is the reach of a melee swing: wider than the arena.
const arenaSwingReach = 1e6

// Overlap is what the physics query of this tick's melee swing answers.
type Overlap struct {
	Hits cardinal.List[cardinal.Entity]
}

// Intend asks for a change of a player's health, a tick late: it is queued after the system that
// drains the queue has run, so the queue holds it across the tick boundary, where a snapshot
// finds it.
type Intend struct {
	Player  cardinal.Entity
	DeltaHP int
}

// MatchOver is the host's word that the match has ended.
type MatchOver struct{}

// Detonate is a command whose system panics.
type Detonate struct{}

// MatchesPlayed counts the runs the shard has hosted. It outlives a reset.
type MatchesPlayed struct {
	Count uint32
}

// CacheAge is how many ticks the arena's derived resource has lived since it was last rebuilt.
type CacheAge struct {
	Age uint64
}

// arenaCache is a derived resource whose history shows in state.
type arenaCache struct {
	built bool
	age   uint64
}

func (c *arenaCache) Invalidate() {
	c.built = false
}

func (c *arenaCache) Built() bool {
	return c.built
}

// arenaPhysics answers combat's physics queries with what this tick's Overlap input said.
type arenaPhysics struct {
	hits []cardinal.Entity
}

func (p *arenaPhysics) OverlapAABB(_, _, _, _ float64) []cardinal.Entity { return p.hits }
func (p *arenaPhysics) WallBlocksLOS(_, _, _, _ float64) bool            { return false }

// Kickoff spawns what a run starts with: the players, each with two abilities as its children,
// and the boss.
type Kickoff struct {
	Entities  cardinal.Entities
	Flags     cardinal.WriteSingleton[combat.DebugFlags]
	Phase     cardinal.WriteSingleton[combat.GamePhase]
	Tags      cardinal.Write[combat.PlayerTag]
	Health    cardinal.Write[combat.Health]
	Positions cardinal.Write[combat.Position]
	Velocity  cardinal.Write[combat.Velocity]
	Metrics   cardinal.Write[combat.Metric]
	Stats     cardinal.Write[combat.Stats]
	Wildcards cardinal.Write[combat.PlayerWildcards]
	Melee     cardinal.Write[combat.MeleeHistory]
	Abilities cardinal.Write[combat.AbilityInstance]
	Runtimes  cardinal.Write[combat.AbilityRuntime]
	Enemies   cardinal.Write[combat.EnemyTag]
	Bosses    cardinal.Write[combat.BossMetadata]
}

// Run implements the Init system.
func (s Kickoff) Run(cardinal.Tick) {
	s.Flags.Set(combat.DebugFlags{EnableDebugCommands: true})
	// Melee swings resolve only in a Combat Dungeon.
	s.Phase.Set(combat.GamePhase{ManualCombat: true})

	kit := arenaKit()

	for i := range arenaPlayers {
		name, owner := arenaPlayer(i)

		// Two of the players can be brought down.
		hp := 1_000_000
		if i >= arenaPlayers-2 {
			hp = 600
		}

		p := s.Entities.Spawn(owner)
		s.Tags.Set(p, combat.PlayerTag{Owner: owner, Nickname: name})
		s.Health.Set(p, combat.Health{HP: hp, MaxHP: hp, BaseMaxHP: hp})
		s.Positions.Set(p, combat.Position{X: float64(i * 4)})
		s.Velocity.Set(p, combat.Velocity{})
		s.Metrics.Set(p, combat.Metric{})
		s.Stats.Set(p, combat.Stats{
			Power: 120, OffensivePotency: 110, SupportivePotency: 100, DamageDealtMultiplier: 1,
		})
		s.Wildcards.Set(p, combat.PlayerWildcards{
			DamageMultiplier: 1.15, ProjectileDamageMultiplier: 1.1, CritDamageBonus: 0.25,
		})
		s.Melee.Set(p, combat.MeleeHistory{})

		for slot := range 2 {
			ability := s.Entities.SpawnChild(p)
			s.Abilities.Set(ability, combat.AbilityInstance{Owner: p, Kit: kit, NumberOfCasts: 1})
			s.Runtimes.Set(ability, combat.AbilityRuntime{
				OwnerEntity: p, IsAutoCast: slot == 0, CooldownRemaining: 3, CooldownStarted: true,
			})
		}
	}

	boss := s.Entities.Spawn("world")
	s.Enemies.Set(boss, combat.EnemyTag{Type: "lava_wyrm", IsBoss: true})
	s.Bosses.Set(boss, combat.BossMetadata{BossID: "lava_wyrm", DefenseMultiplier: 15, Featured: true})
	s.Health.Set(boss, combat.Health{HP: 5_000_000, MaxHP: 5_000_000})
	s.Positions.Set(boss, combat.Position{X: 15, Y: 15})
}

// Feed hands the tick's physics answer to the stub combat queries. It runs before combat does.
type Feed struct {
	Overlaps cardinal.Recv[Overlap]
	Physics  *arenaPhysics
}

// Run implements the system.
func (s Feed) Run(cardinal.Tick) {
	s.Physics.hits = s.Physics.hits[:0]

	for overlap := range s.Overlaps.All() {
		for hit := range overlap.Hits.Values() {
			s.Physics.hits = append(s.Physics.hits, hit)
		}
	}
}

// Spawner spawns the mobs the host asked for.
type Spawner struct {
	Spawns    cardinal.Recv[SpawnMob]
	Entities  cardinal.Entities
	Enemies   cardinal.Write[combat.EnemyTag]
	Stats     cardinal.Write[combat.EnemyStats]
	Health    cardinal.Write[combat.Health]
	Positions cardinal.Write[combat.Position]
}

// Run implements the system.
func (s Spawner) Run(cardinal.Tick) {
	for mob := range s.Spawns.All() {
		e := s.Entities.Spawn("world")
		s.Enemies.Set(e, combat.EnemyTag{Type: mob.Kind, IsElite: mob.Elite})
		s.Stats.Set(e, combat.EnemyStats{ContactDamage: 5, PierceValue: 1, BodyRadius: 0.5})
		s.Health.Set(e, combat.Health{HP: arenaMobHP, MaxHP: arenaMobHP, BaseMaxHP: arenaMobHP})
		s.Positions.Set(e, combat.Position{X: mob.X, Y: mob.Y})
	}
}

// Gauge writes the age of the arena's cache into state, so that every invalidation of the shard's
// resources shows in the digest.
type Gauge struct {
	Cache cardinal.Res[*arenaCache]
	Age   cardinal.WriteSingleton[CacheAge]
}

// Run implements the system.
func (s Gauge) Run(cardinal.Tick) {
	cache := s.Cache.Get()
	if !cache.built {
		cache.built, cache.age = true, 0
	}

	cache.age++
	s.Age.Set(CacheAge{Age: cache.age})
}

// Fuse panics when it is told to.
type Fuse struct {
	Cmds cardinal.Cmds[Detonate]
}

// Run implements the system.
func (s Fuse) Run(cardinal.Tick) {
	s.Cmds.Each(func(cardinal.Cmd[Detonate]) error {
		panic("arena: detonated")
	})
}

// Intents queues the health changes asked for. It runs after combat's drain of the queue.
type Intents struct {
	Asked cardinal.Recv[Intend]
	Queue cardinal.Push[combat.HealthIntent]
}

// Run implements the system.
func (s Intents) Run(cardinal.Tick) {
	for ask := range s.Asked.All() {
		s.Queue.Push(combat.HealthIntent{Player: ask.Player, DeltaHP: ask.DeltaHP})
	}
}

// Umpire ends the run when the host says the match is over.
type Umpire struct {
	Over   cardinal.Recv[MatchOver]
	Reset  cardinal.Reset
	Played cardinal.WriteSingleton[MatchesPlayed]
}

// Run implements the system.
func (s Umpire) Run(cardinal.Tick) {
	if s.Over.Len() == 0 {
		return
	}

	s.Played.Mut().Count++
	s.Reset.Request()
}

// arenaModules returns the arena's modules in run order: what feeds combat, combat, and what
// follows it.
func arenaModules(physics *arenaPhysics) []cardinal.ModuleDef {
	return []cardinal.ModuleDef{
		cardinal.Module("arena",
			cardinal.Signal[SpawnMob](cardinal.External),
			cardinal.Signal[Overlap](cardinal.External),
			cardinal.Command[Detonate](),
			cardinal.Singleton[CacheAge](),
			cardinal.Resource(func() *arenaCache { return &arenaCache{} }),
			cardinal.Init[Kickoff](),
			cardinal.System(Feed{Physics: physics}),
			cardinal.System[Spawner](),
			cardinal.System[Gauge](),
			cardinal.System[Fuse](),
		),
		combat.Module(combat.Config{Physics: physics}),
		combat.ProjectileStub(),
		cardinal.Module("encore",
			cardinal.Signal[Intend](cardinal.External),
			cardinal.Signal[MatchOver](cardinal.External),
			cardinal.Singleton[MatchesPlayed](cardinal.PerShard),
			cardinal.System[Intents](),
			cardinal.System[Umpire](),
		),
	}
}

func arenaPlayer(i int) (string, cardinal.Identity) {
	name := fmt.Sprintf("player_%d", i)

	return name, cardinal.PlayerIdentity(name)
}

// arenaKit is the ability every player of the arena has.
func arenaKit() combat.AbilityKit {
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

// arena is one shard running the arena, with the wire catalog every arena shares.
type arena struct {
	shard   *cardinal.Shard
	catalog *wire.Catalog
	lock    string
}

// arenaWire is the arena's catalog and lock text. A catalog belongs to a set of types, not to one
// shard, so every arena uses the same one.
type arenaWire struct {
	catalog *wire.Catalog
	lock    string
}

var arenaWireOnce = sync.OnceValues(func() (arenaWire, error) {
	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, arenaModules(&arenaPhysics{})...)
	if err != nil {
		return arenaWire{}, err
	}

	// The checked-in combat lock, extended with the arena's types the way `world gen` extends a
	// lock: combat's types keep their numbers, and so their generated codecs.
	lock, err := wire.ParseLock(combat.WireLock())
	if err != nil {
		return arenaWire{}, err
	}

	schema, err := wire.Reflect(shard.Schema())
	if err != nil {
		return arenaWire{}, err
	}

	extended, findings := lock.Update(schema)
	if wire.Breaking(findings) {
		return arenaWire{}, fmt.Errorf("the arena breaks the combat lock: %v", findings)
	}

	catalog, err := wire.Bind(shard.Schema(), extended, combat.WireCodecs()...)
	if err != nil {
		return arenaWire{}, err
	}

	return arenaWire{catalog: catalog, lock: string(extended.Format())}, nil
})

func newArena(tb testing.TB) *arena {
	tb.Helper()

	bound, err := arenaWireOnce()
	require.NoError(tb, err)

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, arenaModules(&arenaPhysics{})...)
	require.NoError(tb, err)

	return &arena{shard: shard, catalog: bound.catalog, lock: bound.lock}
}

// arenaEvery is the snapshot interval the arena tests use.
const arenaEvery = 50

func (a *arena) options() journal.Options {
	return journal.Options{Catalog: a.catalog, Lock: a.lock, SnapshotEvery: arenaEvery, KeepSnapshots: -1}
}

func (a *arena) start(
	tb testing.TB, storage journal.Storage, opts journal.Options,
) (*journal.Journal, *journal.Driver, journal.Recovery) {
	tb.Helper()

	j, err := journal.Open(storage, opts)
	require.NoError(tb, err)

	recovery, err := j.Recover(a.shard)
	require.NoError(tb, err)

	driver, err := journal.NewDriver(j, a.shard)
	require.NoError(tb, err)

	return j, driver, recovery
}

// rows returns the entities that have a row in the named table, in the table's order.
func (a *arena) rows(tb testing.TB, table string) []cardinal.Entity {
	tb.Helper()

	view, ok := a.shard.View().TableByName(table)
	require.True(tb, ok, table)

	return slices.Clone(view.Entities())
}

// arenaScript plans a run's inputs. What it plans depends on the shard's state (it aims at the
// mobs that are alive), so a plan is made once, on the uninterrupted run, and every other run is
// fed the inputs that run recorded.
type arenaScript struct {
	r      *rand.Rand
	kit    combat.AbilityKit
	names  []string
	owners []cardinal.Identity
	// abortAt and resetAt are ticks that get a Detonate and a MatchOver whatever chance says.
	abortAt map[cardinal.TickNum]bool
	resetAt map[cardinal.TickNum]bool
}

func newArenaScript(seed uint64, ticks int) *arenaScript {
	s := &arenaScript{
		r: rand.New(rand.NewPCG(seed, 0xa7e4a)), kit: arenaKit(),
		abortAt: make(map[cardinal.TickNum]bool), resetAt: make(map[cardinal.TickNum]bool),
	}

	for i := range arenaPlayers {
		name, owner := arenaPlayer(i)
		s.names = append(s.names, name)
		s.owners = append(s.owners, owner)
	}

	// Every run aborts and resets at least twice each, away from its first ticks.
	for range 2 {
		s.abortAt[cardinal.TickNum(20+s.r.IntN(ticks-20))] = true
		s.resetAt[cardinal.TickNum(ticks/4+s.r.IntN(ticks/2))] = true
	}

	return s
}

func pick[T any](r *rand.Rand, from []T) T {
	return from[r.IntN(len(from))]
}

// inputs plans the inputs of the tick after the one the arena is at.
func (s *arenaScript) inputs(tb testing.TB, a *arena) []cardinal.Input {
	tb.Helper()

	tick := a.shard.TickNum() + 1
	players := a.rows(tb, "combat.PlayerTag")
	mobs := a.rows(tb, "combat.EnemyTag")

	var inputs []cardinal.Input

	host := func(body any) {
		inputs = append(inputs, cardinal.Input{Sender: cardinal.HostIdentity, Body: body})
	}

	for n := min(arenaMobs-len(mobs), 1+s.r.IntN(4)); n > 0; n-- {
		kind := "fodder"
		if s.r.IntN(6) == 0 {
			kind = "exploding_mob"
		}

		host(SpawnMob{Kind: kind, Elite: s.r.IntN(15) == 0, X: s.r.Float64() * 30, Y: s.r.Float64() * 30})
	}

	if s.resetAt[tick] || s.r.IntN(400) == 0 {
		host(MatchOver{})
	}

	if s.abortAt[tick] || s.r.IntN(250) == 0 {
		inputs = append(inputs, cardinal.Input{Sender: pick(s.r, s.owners), Seq: s.r.Uint64(), Body: Detonate{}})
	}

	// The tick after a reset has no players until its Init systems have run.
	if len(players) == 0 || len(mobs) == 0 {
		return inputs
	}

	if s.r.IntN(3) == 0 {
		for range 1 + s.r.IntN(3) {
			host(Intend{Player: pick(s.r, players), DeltaHP: -s.r.IntN(40)})
		}
	}

	for range arenaHits {
		host(&combat.ExecuteHookSignal{Context: combat.HookContext{
			Caster: pick(s.r, players), Target: pick(s.r, mobs),
			AbilityID: s.kit.AbilityID, Kit: s.kit, HasKit: true, Spec: s.spec(),
			EntityType: combat.EntityTypeEnemy, SourceKind: combat.SourceKindProjectile,
			IsReturning: s.r.IntN(4) == 0,
		}})
	}

	if s.r.IntN(3) == 0 {
		host(Overlap{Hits: cardinal.ListOf(pick(s.r, mobs), pick(s.r, mobs))})
		// A full circle wide enough to hold the arena: whatever the overlap answers is in reach.
		host(combat.MeleeContactSignal{
			Owner: pick(s.r, players), Sequence: s.r.Uint32N(1000), Reach: arenaSwingReach, Kit: s.kit,
			Direction: combat.Vec2{X: 1}, Pattern: combat.MeleePatternArc, ArcDegrees: 360,
			SourceKind: combat.SourceKindArc,
		})
	}

	return append(inputs, s.commands(mobs)...)
}

// commands plans what the players send: attacks, of which those aimed at somebody else's player
// are rejected, status effects, and now and then something the shard refuses outright.
func (s *arenaScript) commands(mobs []cardinal.Entity) []cardinal.Input {
	var inputs []cardinal.Input

	if s.r.IntN(2) == 0 {
		i := s.r.IntN(arenaPlayers)
		inputs = append(inputs, cardinal.Input{
			Sender: s.owners[i], Seq: s.r.Uint64(),
			Body: combat.AttackPlayerCommand{TargetNickname: pick(s.r, s.names), Damage: 1 + s.r.Uint32N(5)},
		})
	}

	if s.r.IntN(5) == 0 {
		cmd := combat.InflictStatusEffectCommand{
			Target: pick(s.r, mobs), StatusKind: combat.StatusKindBurning,
			DurationSeconds: 1.5, DPS: 8, StackBehavior: combat.StackBehaviorStack,
		}

		switch s.r.IntN(6) {
		case 0:
			cmd.Target, cmd.TargetSelector = 0, "all_mobs"
		case 1:
			cmd.StatusKind = "no such status"
		}

		inputs = append(inputs, cardinal.Input{Sender: pick(s.r, s.owners), Seq: s.r.Uint64(), Body: cmd})
	}

	if s.r.IntN(25) == 0 {
		// A player may not send a host signal.
		inputs = append(inputs, cardinal.Input{Sender: pick(s.r, s.owners), Seq: s.r.Uint64(), Body: MatchOver{}})
	}

	if s.r.IntN(25) == 0 {
		inputs = append(inputs, cardinal.Input{Sender: pick(s.r, s.owners), Seq: s.r.Uint64(), Body: "what is this"})
	}

	return inputs
}

// spec picks one of the hook effects a hit can carry.
func (s *arenaScript) spec() combat.HookSpec {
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
