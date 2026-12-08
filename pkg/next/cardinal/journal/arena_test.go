package journal_test

import (
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/internal/testgame/combat"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// The test world cycles through entity generations, resets and aborts using logged inputs.
const arenaPlayers = 4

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

type Kickoff struct {
	Entities cardinal.Entities
	Tags     cardinal.Write[combat.PlayerTag]
	Values   cardinal.Write[combat.Health]
}

func (s Kickoff) Run(cardinal.Tick) {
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
	Entities cardinal.Entities
	Rows     cardinal.Write[combat.Position]
	Removed  cardinal.Emit[combat.EnemyDeath]
	Players  cardinal.Read[combat.PlayerTag]
	Children cardinal.Emit[combat.Hit]
}

func (s Rotate) Run(tick cardinal.Tick) {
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
		id := s.Entities.Spawn(cardinal.HostIdentity)
		s.Rows.Set(id, combat.Position{X: float64(tick.Number), Y: float64(i)})
	}
}

// Gauge makes invalidating the cache observable in the digest.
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

func arenaModules() []cardinal.ModuleDef {
	return []cardinal.ModuleDef{
		cardinal.Module("arena",
			cardinal.Command[Detonate](),
			cardinal.Singleton[CacheAge](),
			cardinal.Resource(func() *arenaCache { return &arenaCache{} }),
			cardinal.Init[Kickoff](),
			cardinal.System[Rotate](),
			cardinal.System[Gauge](),
			cardinal.System[Fuse](),
		),
		combat.Module(),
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
	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, arenaModules()...)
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

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, arenaModules()...)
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
	owners []cardinal.Identity
	// abortAt and resetAt are ticks that get a Detonate and a MatchOver whatever chance says.
	abortAt map[cardinal.TickNum]bool
	resetAt map[cardinal.TickNum]bool
}

func newArenaScript(seed uint64, ticks int) *arenaScript {
	s := &arenaScript{
		r:       rand.New(rand.NewPCG(seed, 0xa7e4a)),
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

func (s *arenaScript) inputs(tb testing.TB, a *arena) []cardinal.Input {
	tb.Helper()

	tick := a.shard.TickNum() + 1
	i := s.r.IntN(arenaPlayers)
	owner := s.owners[i]

	inputs := []cardinal.Input{
		{Sender: owner, Seq: uint64(tick), Body: combat.AttackPlayerCommand{TargetNickname: s.names[i], Damage: 1}},
		{Sender: owner, Seq: uint64(tick) + 100000, Body: combat.AttackPlayerCommand{TargetNickname: "missing"}},
	}
	if s.abortAt[tick] && !s.resetAt[tick] {
		inputs = append(inputs, cardinal.Input{Sender: owner, Body: Detonate{}})
	}

	if s.resetAt[tick] {
		inputs = append(inputs, cardinal.Input{Sender: cardinal.HostIdentity, Body: MatchOver{}})
	}

	tags, ok := a.shard.View().TableByName("combat.PlayerTag")
	require.True(tb, ok)

	for _, id := range tags.Entities() {
		inputs = append(inputs, cardinal.Input{Sender: cardinal.HostIdentity, Body: Intend{Player: id, DeltaHP: 1}})
		break
	}

	return inputs
}
