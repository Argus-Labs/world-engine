package journal_test

import (
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/internal/testgame/combat"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/journal"
	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// The test world cycles through entity generations, resets and aborts using logged inputs.
const arenaPlayers = 4

// Intend asks for a change of a player's health, a tick late: it is queued after the system that
// drains the queue has run, so the queue holds it across the tick boundary, where a snapshot
// finds it.
type Intend struct {
	Player  world.Entity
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

type Kickoff struct {
	Entities world.Entities
	Tags     world.Write[combat.PlayerTag]
	Values   world.Write[combat.Health]
}

func (s Kickoff) Run(world.Tick) {
	for i := range arenaPlayers {
		name, owner := arenaPlayer(i)
		id := s.Entities.Spawn(owner)
		s.Tags.Set(id, combat.PlayerTag{Nickname: name})
		s.Values.Set(id, combat.Health{HP: 1000, MaxHP: 1000})
		s.Entities.SpawnChild(id)
	}
}

// Rotate replaces two rows each tick and leaves free slots for restore tests.
type Rotate struct {
	Entities world.Entities
	Rows     world.Write[combat.Position]
	Removed  world.Emit[combat.EnemyDeath]
	Players  world.Read[combat.PlayerTag]
	Children world.Emit[combat.Hit]
}

func (s Rotate) Run(tick world.Tick) {
	// Make the parent links observable in every replayed tick.
	for player := range s.Players.All() {
		for child := range s.Entities.Children(player) {
			s.Children.Send(combat.Hit{Target: child})
		}
	}

	for id, pos := range s.Rows.All() {
		s.Removed.Send(combat.EnemyDeath{Enemy: id, Pos: pos})
		s.Entities.Destroy(id)
	}

	for i := range 2 {
		id := s.Entities.Spawn(world.HostIdentity)
		s.Rows.Set(id, combat.Position{X: float64(tick.Number), Y: float64(i)})
	}
}

// Gauge makes invalidating the cache observable in the digest.
type Gauge struct {
	Cache world.Res[*arenaCache]
	Age   world.WriteSingleton[CacheAge]
}

// Run implements the system.
func (s Gauge) Run(world.Tick) {
	cache := s.Cache.Get()
	if !cache.built {
		cache.built, cache.age = true, 0
	}

	cache.age++
	s.Age.Set(CacheAge{Age: cache.age})
}

// Fuse panics when it is told to.
type Fuse struct {
	Cmds world.Cmds[Detonate]
}

// Run implements the system.
func (s Fuse) Run(world.Tick) {
	s.Cmds.Each(func(world.Cmd[Detonate]) error {
		panic("arena: detonated")
	})
}

// Intents queues the health changes asked for. It runs after combat's drain of the queue.
type Intents struct {
	Asked world.Recv[Intend]
	Queue world.Push[combat.HealthIntent]
}

// Run implements the system.
func (s Intents) Run(world.Tick) {
	for ask := range s.Asked.All() {
		s.Queue.Push(combat.HealthIntent{Player: ask.Player, DeltaHP: ask.DeltaHP})
	}
}

// Umpire ends the run when the host says the match is over.
type Umpire struct {
	Over   world.Recv[MatchOver]
	Reset  world.Reset
	Played world.WriteSingleton[MatchesPlayed]
}

// Run implements the system.
func (s Umpire) Run(world.Tick) {
	if s.Over.Len() == 0 {
		return
	}

	s.Played.Mut().Count++
	s.Reset.Request()
}

func arenaModules() []world.ModuleDef {
	return []world.ModuleDef{
		world.Module("arena",
			world.Command[Detonate](),
			world.Singleton[CacheAge](),
			world.Resource(func() *arenaCache { return &arenaCache{} }),
			world.Init[Kickoff](),
			world.System[Rotate](),
			world.System[Gauge](),
			world.System[Fuse](),
		),
		combat.Module(),
		world.Module("encore",
			world.Signal[Intend](world.External),
			world.Signal[MatchOver](world.External),
			world.Singleton[MatchesPlayed](world.PerWorld),
			world.System[Intents](),
			world.System[Umpire](),
		),
	}
}

func arenaPlayer(i int) (string, world.Identity) {
	name := fmt.Sprintf("player_%d", i)

	return name, world.PlayerIdentity(name)
}

// arena is one shard running the arena, with the wire catalog every arena shares.
type arena struct {
	shard   *world.World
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
	shard, err := world.NewWithOptions(world.Options{}, arenaModules()...)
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

	shard, err := world.NewWithOptions(world.Options{}, arenaModules()...)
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

// arenaScript deterministically selects commands, resets and aborts.
type arenaScript struct {
	r      *rand.Rand
	names  []string
	owners []world.Identity
	// abortAt and resetAt are ticks that get a Detonate and a MatchOver whatever chance says.
	abortAt map[world.TickNum]bool
	resetAt map[world.TickNum]bool
}

func newArenaScript(seed uint64, ticks int) *arenaScript {
	s := &arenaScript{
		r:       rand.New(rand.NewPCG(seed, 0xa7e4a)),
		abortAt: make(map[world.TickNum]bool), resetAt: make(map[world.TickNum]bool),
	}

	for i := range arenaPlayers {
		name, owner := arenaPlayer(i)
		s.names = append(s.names, name)
		s.owners = append(s.owners, owner)
	}

	// Every run aborts and resets at least twice each, away from its first ticks.
	for range 2 {
		s.abortAt[world.TickNum(20+s.r.IntN(ticks-20))] = true
		s.resetAt[world.TickNum(ticks/4+s.r.IntN(ticks/2))] = true
	}

	return s
}

func (s *arenaScript) inputs(tb testing.TB, a *arena) []world.Input {
	tb.Helper()

	tick := a.shard.TickNum() + 1
	i := s.r.IntN(arenaPlayers)
	owner := s.owners[i]

	inputs := []world.Input{
		{Sender: owner, Seq: uint64(tick), Body: combat.AttackPlayerCommand{TargetNickname: s.names[i], Damage: 1}},
		{Sender: owner, Seq: uint64(tick) + 100000, Body: combat.AttackPlayerCommand{TargetNickname: "missing"}},
	}
	if s.abortAt[tick] && !s.resetAt[tick] {
		inputs = append(inputs, world.Input{Sender: owner, Body: Detonate{}})
	}

	if s.resetAt[tick] {
		inputs = append(inputs, world.Input{Sender: world.HostIdentity, Body: MatchOver{}})
	}

	tags, ok := a.shard.View().TableByName("combat.PlayerTag")
	require.True(tb, ok)

	for _, id := range tags.Entities() {
		inputs = append(inputs, world.Input{Sender: world.HostIdentity, Body: Intend{Player: id, DeltaHP: 1}})
		break
	}

	return inputs
}
