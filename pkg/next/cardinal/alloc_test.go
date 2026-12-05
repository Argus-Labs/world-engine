package cardinal_test

import (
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

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, mod)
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
	if raceEnabled {
		t.Skip("the race detector changes what escapes to the heap")
	}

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
