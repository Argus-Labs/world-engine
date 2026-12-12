// Package rampagesim is a fixture for the replica benchmarks and the bandwidth test: a shard
// holding the narrow public tables of Rampage as M0 experiment 2 modelled them, and a system that
// does to them what a test tells it to, tick by tick.
//
// It is a package of its own, and not part of a test file, because `world gen` writes codecs for
// packages: the benchmarks and the bandwidth test must measure the generated codecs a game ships,
// not the reflection ones. After changing a type here, run from the repository root:
//
//	go run ./cli/cmd/world gen ./pkg/world/replica/internal/rampagesim
package rampagesim

import "github.com/argus-labs/world-engine/pkg/world"

// Table names one of the fixture's tables in a Mark.
type Table uint8

// The fixture's tables.
const (
	TableTransform Table = iota + 1
	TableVelocity
	TableAltitude
	TableEnemyFacing
	TablePlayerInputAck
	TablePlayerTag
	TableEnemyTag
	TableHealth
	TableProjectile
	TableProjectileKind
	TableCoopPacing
	TableCooldowns
	TableBrain
)

// Set writes one row. Slot names the entity: see Feed.Entities.
type Set[T any] struct {
	Slot  int
	Value T
}

// Mark names one row.
type Mark struct {
	Slot  int
	Table Table
}

// Spawn creates the entity of a slot.
type Spawn struct {
	Slot  int
	Owner world.Identity
}

// Passed is an event of one of the passthrough types: Type picks the type, Body is its payload.
// Targeted says it is one of the types that go to a single viewer, Dst.
type Passed struct {
	Type     int
	Targeted bool
	Dst      uint32
	Body     []byte
}

// Feed is what the next tick does. A test fills it before Shard.Tick and clears it after; the
// shard's systems read it and write only Entities. Within a tick the order is: spawns, sets,
// deletes, urgent marks, destroys, events.
type Feed struct {
	// Entities maps a slot, the test's own name for an entity, to the entity. A spawn fills its
	// slot in; the test makes the slice long enough.
	Entities []world.Entity

	Spawns   []Spawn
	Destroys []int
	Deletes  []Mark
	Urgent   []Mark

	Transform      []Set[Transform2D]
	Velocity       []Set[Velocity2D]
	Altitude       []Set[Altitude]
	EnemyFacing    []Set[EnemyFacing]
	PlayerInputAck []Set[PlayerInputAck]
	PlayerTag      []Set[PlayerTag]
	EnemyTag       []Set[EnemyTag]
	Health         []Set[Health]
	Projectile     []Set[Projectile]
	ProjectileKind []Set[ProjectileKind]
	CoopPacing     []Set[CoopPacing]
	Cooldowns      []Set[Cooldowns]
	Brain          []Set[Brain]

	Hits    []Hit
	Notices []Notice
	Events  []Passed
}

// Clear empties the feed and keeps Entities and every list's memory.
func (f *Feed) Clear() {
	f.Spawns, f.Destroys, f.Deletes, f.Urgent = f.Spawns[:0], f.Destroys[:0], f.Deletes[:0], f.Urgent[:0]
	f.Transform, f.Velocity, f.Altitude = f.Transform[:0], f.Velocity[:0], f.Altitude[:0]
	f.EnemyFacing, f.PlayerInputAck, f.PlayerTag = f.EnemyFacing[:0], f.PlayerInputAck[:0], f.PlayerTag[:0]
	f.EnemyTag, f.Health, f.Projectile = f.EnemyTag[:0], f.Health[:0], f.Projectile[:0]
	f.ProjectileKind, f.CoopPacing = f.ProjectileKind[:0], f.CoopPacing[:0]
	f.Cooldowns, f.Brain = f.Cooldowns[:0], f.Brain[:0]
	f.Hits, f.Notices, f.Events = f.Hits[:0], f.Notices[:0], f.Events[:0]
}

// Config is how a shard of the fixture is set up.
type Config struct {
	// Feed is where the shard's systems read what each tick does.
	Feed *Feed
	// Movement is the SyncEvery of the movement tables: Transform2D, Velocity2D, Altitude and
	// EnemyFacing. Zero and one both mean every tick.
	Movement int
	// Pacing is the SyncEvery of CoopPacing.
	Pacing int
}

// Module declares the fixture.
func Module(cfg Config) world.ModuleDef {
	movement, pacing := world.SyncEvery(max(cfg.Movement, 1)), world.SyncEvery(max(cfg.Pacing, 1))

	parts := []world.Part{
		world.Component[Transform2D](world.Public, movement),
		world.Component[Velocity2D](world.Public, movement),
		world.Component[Altitude](world.Public, movement),
		world.Component[EnemyFacing](world.Public, movement),
		world.Component[PlayerInputAck](world.Public),
		world.Component[PlayerTag](world.Public),
		world.Component[EnemyTag](world.Public),
		world.Component[Health](world.Public),
		world.Component[Projectile](world.Public),
		world.Component[ProjectileKind](world.Public),
		world.Component[CoopPacing](world.Public, pacing),
		world.Component[Cooldowns](world.Owner),
		world.Component[Brain](world.Private),
		world.Event[Hit](world.About(func(e Hit) world.Entity { return e.Target })),
		world.Event[Notice](world.To(func(e Notice) world.Identity { return Viewer(e.Dst) })),
		world.Command[Move](),
		world.System(Replay{Feed: cfg.Feed}),
	}

	return world.Module("rampagesim", append(parts, passthrough(cfg.Feed)...)...)
}

// Replay does what the feed says.
type Replay struct {
	Feed *Feed

	World          world.Entities
	Moves          world.Cmds[Move]
	Transform      world.Write[Transform2D]
	Velocity       world.Write[Velocity2D]
	Altitude       world.Write[Altitude]
	EnemyFacing    world.Write[EnemyFacing]
	PlayerInputAck world.Write[PlayerInputAck]
	PlayerTag      world.Write[PlayerTag]
	EnemyTag       world.Write[EnemyTag]
	Health         world.Write[Health]
	Projectile     world.Write[Projectile]
	ProjectileKind world.Write[ProjectileKind]
	CoopPacing     world.Write[CoopPacing]
	Cooldowns      world.Write[Cooldowns]
	Brain          world.Write[Brain]
	Hits           world.Emit[Hit]
	Notices        world.Emit[Notice]
}

// Run applies one tick of the feed.
func (s Replay) Run(world.Tick) {
	s.Moves.Each(func(world.Cmd[Move]) error { return nil })

	f := s.Feed
	if f == nil {
		return
	}

	for _, sp := range f.Spawns {
		f.Entities[sp.Slot] = s.World.Spawn(sp.Owner)
	}

	s.sets(f)

	for _, m := range f.Deletes {
		s.mark(f.Entities[m.Slot], m.Table, false)
	}

	for _, m := range f.Urgent {
		s.mark(f.Entities[m.Slot], m.Table, true)
	}

	for _, slot := range f.Destroys {
		s.World.Destroy(f.Entities[slot])
	}

	for _, hit := range f.Hits {
		s.Hits.Send(hit)
	}

	for _, notice := range f.Notices {
		s.Notices.Send(notice)
	}
}

func (s Replay) sets(f *Feed) {
	set(f, s.Transform, f.Transform)
	set(f, s.Velocity, f.Velocity)
	set(f, s.Altitude, f.Altitude)
	set(f, s.EnemyFacing, f.EnemyFacing)
	set(f, s.PlayerInputAck, f.PlayerInputAck)
	set(f, s.PlayerTag, f.PlayerTag)
	set(f, s.EnemyTag, f.EnemyTag)
	set(f, s.Health, f.Health)
	set(f, s.Projectile, f.Projectile)
	set(f, s.ProjectileKind, f.ProjectileKind)
	set(f, s.CoopPacing, f.CoopPacing)
	set(f, s.Cooldowns, f.Cooldowns)
	set(f, s.Brain, f.Brain)
}

func set[T any](f *Feed, table world.Write[T], rows []Set[T]) {
	for i := range rows {
		table.Set(f.Entities[rows[i].Slot], rows[i].Value)
	}
}

// mark deletes a row, or marks it urgent.
func (s Replay) mark(e world.Entity, table Table, urgent bool) {
	switch table {
	case TableTransform:
		mark(s.Transform, e, urgent)
	case TableVelocity:
		mark(s.Velocity, e, urgent)
	case TableAltitude:
		mark(s.Altitude, e, urgent)
	case TableEnemyFacing:
		mark(s.EnemyFacing, e, urgent)
	case TablePlayerInputAck:
		mark(s.PlayerInputAck, e, urgent)
	case TablePlayerTag:
		mark(s.PlayerTag, e, urgent)
	case TableEnemyTag:
		mark(s.EnemyTag, e, urgent)
	case TableHealth:
		mark(s.Health, e, urgent)
	case TableProjectile:
		mark(s.Projectile, e, urgent)
	case TableProjectileKind:
		mark(s.ProjectileKind, e, urgent)
	case TableCoopPacing:
		mark(s.CoopPacing, e, urgent)
	case TableCooldowns:
		mark(s.Cooldowns, e, urgent)
	case TableBrain:
		mark(s.Brain, e, urgent)
	}
}

func mark[T any](table world.Write[T], e world.Entity, urgent bool) {
	if urgent {
		table.Urgent(e)
	} else {
		table.Delete(e)
	}
}

// passed is the shape of every broadcast passthrough event type.
type passed interface {
	~struct{ Body world.List[byte] }
}

// passedTo is the shape of every targeted passthrough event type.
type passedTo interface {
	~struct {
		Dst  uint32
		Body world.List[byte]
	}
}

// relay sends the feed's events of one broadcast passthrough type.
type relay[E passed] struct {
	Feed  *Feed
	Index int
	Out   world.Emit[E]
}

func (r relay[E]) Run(world.Tick) {
	if r.Feed == nil {
		return
	}

	for i := range r.Feed.Events {
		if ev := &r.Feed.Events[i]; !ev.Targeted && ev.Type == r.Index {
			r.Out.Send(E(struct{ Body world.List[byte] }{Body: world.ListOf(ev.Body...)}))
		}
	}
}

// relayTo sends the feed's events of one targeted passthrough type.
type relayTo[E passedTo] struct {
	Feed  *Feed
	Index int
	Out   world.Emit[E]
}

func (r relayTo[E]) Run(world.Tick) {
	if r.Feed == nil {
		return
	}

	for i := range r.Feed.Events {
		if ev := &r.Feed.Events[i]; ev.Targeted && ev.Type == r.Index {
			r.Out.Send(E(struct {
				Dst  uint32
				Body world.List[byte]
			}{Dst: ev.Dst, Body: world.ListOf(ev.Body...)}))
		}
	}
}
