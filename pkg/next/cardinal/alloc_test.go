package cardinal_test

import (
	"log/slog"
	"runtime"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

type allocPos struct{ X, Y float64 }

type allocVel struct{ DX, DY float64 }

type allocHP struct{ Current, Max int32 }

// allocTemp marks the short-lived entities the churn system replaces every tick.
type allocTemp struct{ Born uint64 }

type allocClock struct {
	Ticks uint64
	Hits  uint64
}

type allocHit struct {
	Target cardinal.Entity
	Amount int32
}

type allocDied struct{ Who cardinal.Entity }

type allocCmd struct {
	Target cardinal.Entity
	Amount int32
	Fail   bool
}

// The errors a system returns are its own; it builds them once.
var (
	errAllocMissing  = cardinal.Reject("no such target")
	errAllocRejected = cardinal.Reject("not this time")
)

// allocMove reads one table and writes another through Mut.
type allocMove struct {
	Vel cardinal.Read[allocVel]
	Pos cardinal.Write[allocPos]
}

func (s allocMove) Run(cardinal.Tick) {
	for e, v := range s.Vel.All() {
		if p := s.Pos.Mut(e); p != nil {
			p.X += v.DX
			p.Y += v.DY
		}
	}
}

// allocCombat handles commands, some of them rejected, and sends a signal for each hit.
type allocCombat struct {
	Cmds  cardinal.Cmds[allocCmd]
	HP    cardinal.Write[allocHP]
	Hits  cardinal.Send[allocHit]
	Clock cardinal.WriteSingleton[allocClock]
}

func (s allocCombat) Run(cardinal.Tick) {
	s.Clock.Mut().Ticks++

	s.Cmds.Each(func(c cardinal.Cmd[allocCmd]) error {
		hp := s.HP.Mut(c.Body.Target)
		if hp == nil {
			return errAllocMissing
		}

		hp.Current -= c.Body.Amount
		s.Hits.Send(allocHit{Target: c.Body.Target, Amount: c.Body.Amount})

		if c.Body.Fail {
			return errAllocRejected
		}

		return nil
	})
}

// allocApply receives the hits, heals the targets back with Set, emits an event, and deletes and
// re-inserts a row.
type allocApply struct {
	Hits  cardinal.Recv[allocHit]
	HP    cardinal.Write[allocHP]
	Died  cardinal.Emit[allocDied]
	Clock cardinal.WriteSingleton[allocClock]
}

func (s allocApply) Run(cardinal.Tick) {
	for hit := range s.Hits.All() {
		hp, ok := s.HP.Get(hit.Target)
		if !ok {
			continue
		}

		s.Clock.Mut().Hits++
		s.Died.Send(allocDied{Who: hit.Target})
		s.HP.Urgent(hit.Target)
		s.HP.Delete(hit.Target)
		s.HP.Set(hit.Target, allocHP{Current: hp.Max, Max: hp.Max})
	}
}

// allocChurn destroys the short-lived entities and spawns as many new ones, so entity slots and
// table rows are freed and reused every tick.
type allocChurn struct {
	Temp  cardinal.Write[allocTemp]
	Pos   cardinal.Write[allocPos]
	Vel   cardinal.Write[allocVel]
	World cardinal.Entities
}

func (s allocChurn) Run(tick cardinal.Tick) {
	n := 0

	for e := range s.Temp.All() {
		s.World.Destroy(e)

		n++
	}

	for range n {
		e := s.World.Spawn("world")
		s.Temp.Set(e, allocTemp{Born: uint64(tick.Number)})
		s.Pos.Set(e, allocPos{X: 1})
		s.Vel.Set(e, allocVel{DX: 1})
	}
}

const (
	allocLongLived  = 200
	allocShortLived = 40
)

// allocShard builds a shard of plain-data tables with every kind of work in its tick, and one
// tick's worth of inputs for it.
func allocShard(tb testing.TB) (*cardinal.Shard, cardinal.TickInput) {
	tb.Helper()

	return allocShardWith(tb, cardinal.ShardOptions{})
}

// allocShardWith is allocShard for a shard built with opts.
func allocShardWith(tb testing.TB, opts cardinal.ShardOptions) (*cardinal.Shard, cardinal.TickInput) {
	tb.Helper()

	mod := cardinal.Module("alloc",
		cardinal.Component[allocPos](cardinal.Public),
		cardinal.Component[allocVel](),
		cardinal.Component[allocHP](cardinal.Public),
		cardinal.Component[allocTemp](),
		cardinal.Singleton[allocClock](),
		cardinal.Signal[allocHit](),
		cardinal.Event[allocDied](),
		cardinal.Command[allocCmd](),
		cardinal.System[allocMove](),
		cardinal.System[allocCombat](),
		cardinal.System[allocApply](),
		cardinal.System[allocChurn](),
	)

	shard, err := cardinal.NewShard(opts, mod)
	require.NoError(tb, err)

	player := cardinal.PlayerIdentity("p")
	inputs := make([]cardinal.Input, 0, 32)

	for i := range allocLongLived {
		e, spawnErr := shard.Spawn("world", allocPos{}, allocVel{DX: 1, DY: -1}, allocHP{Current: 100, Max: 100})
		require.NoError(tb, spawnErr)

		if i%8 == 0 {
			inputs = append(inputs, cardinal.Input{
				Sender: player, Seq: uint64(i),
				Body: allocCmd{Target: e, Amount: 5, Fail: i%16 == 0},
			})
		}
	}

	// One command for an entity that does not exist.
	inputs = append(inputs, cardinal.Input{Sender: player, Seq: 999, Body: allocCmd{Target: 12345}})

	for range allocShortLived {
		_, spawnErr := shard.Spawn("world", allocTemp{}, allocPos{}, allocVel{})
		require.NoError(tb, spawnErr)
	}

	return shard, cardinal.TickInput{Inputs: inputs}
}

// TestSteadyStateTickDoesNotAllocate: once its buffers have grown to size, a tick over plain-data
// tables allocates nothing. The tick here reads and writes rows through Get, Mut, Set and Delete,
// handles accepted and rejected commands with their savepoints, sends signals, emits events,
// writes a singleton, and destroys and spawns forty entities.
func TestSteadyStateTickDoesNotAllocate(t *testing.T) {
	skipWhenInstrumented(t)

	shard, in := allocShard(t)

	tick := func() {
		if _, err := shard.Tick(in); err != nil {
			t.Fatal(err)
		}
	}

	// Let every buffer reach its size, and the free list its steady length.
	for range 8 {
		tick()
	}

	require.Zero(t, testing.AllocsPerRun(200, tick))

	// The tick did what it claims to.
	clock, _ := cardinal.GetSingleton[allocClock](shard)
	require.Equal(t, uint64(shard.TickNum()), clock.Ticks)
	require.Positive(t, clock.Hits)
	require.Equal(t, shard.Digest(), shard.RecomputeDigest())

	res, err := shard.Tick(in)
	require.NoError(t, err)
	require.Len(t, res.Changes.Spawned, allocShortLived)
	require.Len(t, res.Changes.Destroyed, allocShortLived)
	require.Len(t, cardinal.EventsOf[allocDied](res.Changes), 12)

	rejected := 0

	for _, reply := range res.Replies {
		if reply.Code == cardinal.CodeRejected {
			rejected++
		}
	}

	require.Equal(t, 14, rejected)
}

// BenchmarkSteadyStateTick times the tick TestSteadyStateTickDoesNotAllocate counts.
func BenchmarkSteadyStateTick(b *testing.B) {
	shard, in := allocShard(b)

	for range 8 {
		if _, err := shard.Tick(in); err != nil {
			b.Fatal(err)
		}
	}

	b.ReportAllocs()

	for b.Loop() {
		if _, err := shard.Tick(in); err != nil {
			b.Fatal(err)
		}
	}
}

// allocBag is a row that holds a List and a Map, each long enough to be a tree.
type allocBag struct {
	Round uint64
	Items cardinal.List[allocHit]
	Named cardinal.Map[string, cardinal.List[int32]]
}

// allocSwap gives every bag one of two prebuilt values each tick. The two hold the same contents in
// storage built apart, so the commit has to walk both to compare them and walk one to hash it.
type allocSwap struct {
	Variants [2]allocBag

	Bags cardinal.Write[allocBag]
}

func (s allocSwap) Run(tick cardinal.Tick) {
	next := s.Variants[tick.Number%2]
	for e := range s.Bags.All() {
		row := s.Bags.Mut(e)
		row.Items, row.Named = next.Items, next.Named
		row.Round = uint64(tick.Number) / 4
	}
}

func allocVariant() allocBag {
	var bag allocBag

	for i := range 1100 {
		bag.Items.Append(allocHit{Target: cardinal.Entity(i), Amount: int32(i)})
	}

	for i := range 300 {
		bag.Named.Set(string(rune('a'+i%26))+string(rune('a'+i/26)), cardinal.ListOf(int32(i), int32(-i)))
	}

	return bag
}

// TestCollectionRowsDoNotAllocate: comparing and hashing rows that hold Lists and Maps allocates
// nothing, whether or not the two values share storage.
func TestCollectionRowsDoNotAllocate(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what escapes to the heap")
	}

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("bags",
		cardinal.Component[allocBag](),
		cardinal.System(allocSwap{Variants: [2]allocBag{allocVariant(), allocVariant()}}),
	))
	require.NoError(t, err)

	for range 16 {
		_, err = shard.Spawn("", allocVariant())
		require.NoError(t, err)
	}

	changed := 0
	tick := func() {
		res, tickErr := shard.Tick(cardinal.TickInput{})
		if tickErr != nil {
			t.Fatal(tickErr)
		}

		for _, change := range res.Changes.Tables {
			changed += len(change.Updated)
		}
	}

	for range 8 {
		tick()
	}

	changed = 0

	require.Zero(t, testing.AllocsPerRun(200, tick))
	// AllocsPerRun calls tick 201 times. Round moves every fourth tick, so a quarter of the ticks
	// report every bag; in the rest the Lists and Maps only changed storage, which is no change.
	require.Equal(t, 16*50, changed)
	require.Equal(t, shard.Digest(), shard.RecomputeDigest())
}

// allocNest marks the entities that keep a brood of children.
type allocNest struct{ Laid uint64 }

// allocEgg is the row a nest's child holds, and its own child too.
type allocEgg struct{ Laid uint64 }

type allocJob struct {
	Nest cardinal.Entity
	Eggs uint32
}

type allocTally struct {
	Removed, Jobs, Eggs uint64
}

const (
	allocNests   = 50
	allocVisitor = cardinal.Identity("p:visitor")
)

// allocBrood works every relation handle: for each nest it walks the children through Of and
// through Children, destroys the eggs laid two ticks ago with the chick under each, lays two more
// with a chick each, and queues a job. It also keeps one owner whose only entity comes and goes
// every tick, so that owner's list is created and dropped each time.
type allocBrood struct {
	Nests cardinal.Write[allocNest]
	Eggs  cardinal.Write[allocEgg]
	Jobs  cardinal.Push[allocJob]
	World cardinal.Entities
	Log   cardinal.Log
}

func (s allocBrood) Run(tick cardinal.Tick) {
	now := uint64(tick.Number)

	for nest := range s.Nests.All() {
		eggs := uint32(0)

		for egg, row := range s.Eggs.Of(nest) {
			if row.Laid+2 <= now {
				s.World.Destroy(egg)
			}
		}

		for egg := range s.World.Children(nest) {
			if s.World.Parent(egg) == nest {
				eggs++
			}
		}

		for range 2 {
			egg := s.World.SpawnChild(nest)
			s.Eggs.Set(egg, allocEgg{Laid: now})
			s.Eggs.Set(s.World.SpawnChild(egg), allocEgg{Laid: now})
		}

		s.Nests.Mut(nest).Laid = now
		s.Jobs.Push(allocJob{Nest: nest, Eggs: eggs})
		s.Log.Info("brooded", slog.Uint64("eggs", uint64(eggs)))
	}

	for visitor := range s.World.OwnedBy(allocVisitor) {
		s.World.Destroy(visitor)
	}

	s.World.Spawn(allocVisitor)
}

// allocReaper reads what the brood system removed and drains what it queued.
type allocReaper struct {
	Gone  cardinal.Removed[allocEgg]
	Jobs  cardinal.Drain[allocJob]
	Tally cardinal.WriteSingleton[allocTally]
}

func (s allocReaper) Run(cardinal.Tick) {
	tally := s.Tally.Mut()

	for range s.Gone.All() {
		tally.Removed++
	}

	for job := range s.Jobs.All() {
		tally.Jobs++
		tally.Eggs += uint64(job.Eggs)
	}
}

// TestRelationsAndQueuesDoNotAllocate: once its buffers have grown to size, a tick that spawns
// children, destroys subtrees, walks Children, Of, OwnedBy and Removed, pushes to a queue and
// drains it, and logs to a shard with no handler, allocates nothing.
func TestRelationsAndQueuesDoNotAllocate(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what escapes to the heap")
	}

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("alloc",
		cardinal.Component[allocNest](),
		cardinal.Component[allocEgg](cardinal.Public),
		cardinal.Singleton[allocTally](),
		cardinal.Queue[allocJob](),
		cardinal.System[allocBrood](),
		cardinal.System[allocReaper](),
	))
	require.NoError(t, err)

	nests := make([]cardinal.Entity, allocNests)
	for i := range nests {
		nests[i], err = shard.Spawn("world", allocNest{})
		require.NoError(t, err)
	}

	tick := func() {
		if _, tickErr := shard.Tick(cardinal.TickInput{}); tickErr != nil {
			t.Fatal(tickErr)
		}
	}

	for range 12 {
		tick()
	}

	require.Zero(t, testing.AllocsPerRun(200, tick))

	// The queue is drained as fast as it is filled, so it keeps one buffer: what it allocates does
	// not grow with the number of ticks. A buffer that only ever grew would take megabytes here.
	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)

	for range 4000 {
		tick()
	}

	runtime.ReadMemStats(&after)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64<<10))

	// The tick did what it claims to: each nest has the eggs of the last two ticks, each egg has a
	// chick, and every tick removed the rows of two eggs and two chicks per nest.
	res, err := shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)
	require.Len(t, res.Changes.Spawned, allocNests*4+1)
	require.Len(t, res.Changes.Destroyed, allocNests*4+1)
	require.Len(t, slices.Collect(shard.Children(nests[7])), 4)
	require.Len(t, slices.Collect(shard.OwnedBy(allocVisitor)), 1)
	require.Empty(t, cardinal.QueueItems[allocJob](shard))

	tally, _ := cardinal.GetSingleton[allocTally](shard)
	ticks := uint64(shard.TickNum())
	require.Equal(t, ticks*allocNests, tally.Jobs)
	require.Equal(t, (ticks-2)*allocNests*4, tally.Removed)
	require.Equal(t, shard.Digest(), shard.RecomputeDigest())
}
