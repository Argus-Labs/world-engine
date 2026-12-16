package world_test

import (
	"errors"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

// TestCheckpointRestore: a checkpoint is a copy nothing later can reach. Restoring it puts the
// shard back exactly, as often as asked.
func TestCheckpointRestore(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)
	e := h.prefill(t, 20)

	busy := func() {
		_, err := h.run(t, h.d.build(busyTick(e, h.nextSpawns(4))), false)
		require.NoError(t, err)
	}

	busy()

	checkpoint := h.first.Checkpoint()
	at := snapshotOf(t, h.first)
	model := h.d.m.clone()

	assert.Equal(t, h.first.TickNum(), checkpoint.Tick())
	assert.Equal(t, h.first.Digest(), checkpoint.Digest())

	for range 3 {
		// Move on: another tick, and an edit from outside.
		busy()
		h.first.Destroy(e[9])

		require.NotEqual(t, at, snapshotOf(t, h.first))

		require.NoError(t, h.first.Restore(checkpoint))
		require.Equal(t, at, snapshotOf(t, h.first))
		require.Equal(t, checkpoint.Digest(), h.first.Digest())
		require.Equal(t, checkpoint.Digest(), h.first.RecomputeDigest())

		// Put the harness's second shard and model back at the same point.
		require.NoError(t, h.second.Load(h.first.View()))

		h.d.m = model.clone()
		h.check(t)
	}

	// A checkpoint belongs to the shard it was taken from.
	require.ErrorIs(t, h.second.Restore(checkpoint), world.ErrInvalidState)
	require.ErrorIs(t, h.first.Restore(nil), world.ErrInvalidState)
}

type rvPos struct{ X, Y int32 }

type rvBag struct {
	Name  string
	Items world.List[int32]
	Tags  world.Map[string, int64]
}

// rvMark is a zero-size component.
type rvMark struct{}

type rvClock struct {
	RNG   world.RNG
	Count uint64
	Log   world.List[uint64]
}

type rvTally struct {
	Sum  uint64
	Seen world.List[uint64]
}

const (
	rvOK uint8 = iota
	rvReject
	rvError
	rvPanic
)

type rvChurn struct {
	Ops  uint8
	Fail uint8
}

// rvTrip makes the last system panic, after every other system has done its work.
type rvTrip struct{}

type rvChurned struct {
	E  world.Entity
	Op uint8
}

type rvPulse struct{ N uint64 }

var errRvChurn = errors.New("rv: churn failed")

// rvChurnSystem does a seeded random mix of every kind of write: before Each, inside each command,
// and after Each. It holds one row pointer and the singleton pointer across all of it.
type rvChurnSystem struct {
	Cmds  world.Cmds[rvChurn]
	Clock world.WriteSingleton[rvClock]
	Pos   world.Write[rvPos]
	Bag   world.Write[rvBag]
	Mark  world.Write[rvMark]
	Ents  world.Entities
	Out   world.Emit[rvChurned]
	Pulse world.Send[rvPulse]
}

func (s rvChurnSystem) Run(world.Tick) {
	clock := s.Clock.Mut()

	var held *rvPos
	if e, ok := s.pick(clock); ok {
		held = s.Pos.Mut(e)
	}

	s.step(clock, 3)

	s.Cmds.Each(func(c world.Cmd[rvChurn]) error {
		if held != nil {
			held.X++
		}

		s.step(clock, int(c.Body.Ops))

		switch c.Body.Fail {
		case rvReject:
			return world.Reject("rv: no")
		case rvError:
			return errRvChurn
		case rvPanic:
			panic("rv: churn")
		}

		return nil
	})

	if held != nil {
		held.Y--
	}

	s.step(clock, 2)
}

// pick returns a row of rvPos chosen by the clock's RNG, in dense order.
func (s rvChurnSystem) pick(clock *rvClock) (world.Entity, bool) {
	n := s.Pos.Len()
	if n == 0 {
		return 0, false
	}

	k := clock.RNG.IntN(n)
	for e := range s.Pos.All() {
		if k == 0 {
			return e, true
		}

		k--
	}

	return 0, false
}

func (s rvChurnSystem) step(clock *rvClock, ops int) {
	owners := [...]world.Identity{"", "p:a", "s:x.y"}

	for range ops {
		clock.Count++
		n := clock.Count
		op := uint8(clock.RNG.IntN(12))
		e, picked := s.pick(clock)

		switch {
		case op <= 3 || !picked:
			e = s.Ents.Spawn(owners[n%3])
			s.Pos.Set(e, rvPos{X: int32(n), Y: 1})

			if n%2 == 0 {
				s.Bag.Set(e, rvBag{Name: "bag", Items: world.ListOf(int32(n))})
			}

			if n%3 == 0 {
				s.Mark.Set(e, rvMark{})
			}
		case op == 4:
			s.Ents.Destroy(e)
		case op == 5:
			s.Pos.Mut(e).X += 7
		case op == 6:
			bag, _ := s.Bag.Get(e)
			bag.Items.Append(int32(n))
			bag.Tags.Set(string(rune('a'+n%5)), int64(n))
			s.Bag.Set(e, bag)
		case op == 7:
			s.Bag.Delete(e)
		case op == 8:
			if s.Mark.Has(e) {
				s.Mark.Delete(e)
			} else {
				s.Mark.Set(e, rvMark{})
			}
		case op == 9:
			s.Pos.Urgent(e)
			s.Pulse.Send(rvPulse{N: n})
		case op == 10:
			// Delete and set again in one tick: the row keeps its place.
			was, _ := s.Pos.Get(e)
			s.Pos.Delete(e)
			s.Pos.Set(e, rvPos{X: was.X, Y: was.Y + int32(n%2)})
		default:
			clock.Log.Append(n)

			if clock.Log.Len() > 40 {
				clock.Log.Reset()
			}
		}

		s.Out.Send(rvChurned{E: e, Op: op})
	}
}

type rvTallySystem struct {
	In    world.Recv[rvPulse]
	Tally world.WriteSingleton[rvTally]
	Bag   world.Write[rvBag]
}

func (s rvTallySystem) Run(world.Tick) {
	if s.In.Len() == 0 {
		return
	}

	tally := s.Tally.Mut()
	for pulse := range s.In.All() {
		tally.Sum += pulse.N
		tally.Seen.Append(pulse.N)
	}

	if tally.Seen.Len() > 30 {
		tally.Seen.Delete(0, 10)
	}

	// Rename every third bag, in dense order.
	i := 0

	for e := range s.Bag.All() {
		if i%3 == 0 {
			s.Bag.Mut(e).Name = "seen"
		}

		i++
	}
}

type rvTripSystem struct {
	Cmds world.Cmds[rvTrip]
}

func (s rvTripSystem) Run(world.Tick) {
	s.Cmds.Each(func(world.Cmd[rvTrip]) error { panic("rv: trip") })
}

func rvChurnModule() world.ModuleDef {
	return world.Module("rv",
		world.Component[rvPos](),
		world.Component[rvBag](),
		world.Component[rvMark](),
		world.Singleton[rvClock](),
		world.Singleton[rvTally](),
		world.Command[rvChurn](),
		world.Command[rvTrip](),
		world.Event[rvChurned](),
		world.Signal[rvPulse](),
		world.System(rvChurnSystem{}),
		world.System(rvTallySystem{}),
		world.System(rvTripSystem{}),
	)
}

// rvReplica is what a client holds that applied every ChangeSet since a baseline.
type rvReplica struct {
	tables map[string]map[world.Entity]any
	alive  map[world.Entity]bool
}

func rvReplicaOf(s *world.World) *rvReplica {
	r := &rvReplica{tables: map[string]map[world.Entity]any{}, alive: map[world.Entity]bool{}}
	state := rvStateOf(s)

	for name, rows := range state.Tables {
		r.tables[name] = map[world.Entity]any{}
		for _, row := range rows {
			r.tables[name][row.E] = row.V
		}
	}

	for i, slot := range state.Slots {
		if slot.Alive {
			r.alive[rvEnt(uint32(i), slot.Generation)] = true
		}
	}

	return r
}

// apply folds one tick's ChangeSet into the replica, and checks on the way that the ChangeSet is
// exact: nothing inserted that was there, nothing updated to the value it had, nothing deleted
// that was not there.
func (r *rvReplica) apply(t *testing.T, cs world.ChangeSet) {
	t.Helper()

	value := func(entry *world.SchemaEntry, ptr unsafe.Pointer) any {
		return reflect.NewAt(entry.Type, ptr).Elem().Interface()
	}

	for _, change := range cs.Tables {
		rows := r.tables[change.Name]

		for _, row := range change.Inserted {
			require.NotContains(t, rows, row.Entity, "%s: inserted a row that existed", change.Name)

			rows[row.Entity] = value(change.Entry, row.Ptr)
		}

		for _, row := range change.Updated {
			now := value(change.Entry, row.Ptr)

			require.Contains(t, rows, row.Entity, "%s: updated a row that did not exist", change.Name)
			require.NotEqual(t, rows[row.Entity], now, "%s: %s reported updated with the value it had",
				change.Name, row.Entity)

			rows[row.Entity] = now
		}

		for _, e := range change.Deleted {
			require.Contains(t, rows, e, "%s: deleted a row that did not exist", change.Name)
			delete(rows, e)
		}

		for _, e := range change.Urgent {
			require.Contains(t, rows, e, "%s: urgent mark on a row that does not exist", change.Name)
		}
	}

	for _, e := range cs.Spawned {
		require.False(t, r.alive[e], "spawned %s twice", e)

		r.alive[e] = true
	}

	for _, e := range cs.Destroyed {
		require.True(t, r.alive[e], "destroyed %s, which was not alive", e)
		delete(r.alive, e)
	}
}

// requireMatches checks the replica against the shard's own state.
func (r *rvReplica) requireMatches(t *testing.T, s *world.World) {
	t.Helper()

	want := rvReplicaOf(s)
	require.Equal(t, want.alive, r.alive, "the replica's live entities")
	require.Equal(t, want.tables, r.tables, "the replica's rows")
}

// rvSummary is what one tick told the outside, in a form two shards can be compared by.
type rvSummary struct {
	Digest    uint64
	Codes     []world.ReplyCode
	Spawned   []world.Entity
	Destroyed []world.Entity
	Tables    map[string][4][]world.Entity
	Singles   []string
	Events    []rvChurned
}

func rvSummaryOf(res world.TickResult) rvSummary {
	out := rvSummary{
		Digest:    res.Digest,
		Codes:     rvCodes(res),
		Spawned:   append([]world.Entity{}, res.Changes.Spawned...),
		Destroyed: append([]world.Entity{}, res.Changes.Destroyed...),
		Tables:    map[string][4][]world.Entity{},
		Singles:   []string{},
		Events:    append([]rvChurned{}, world.EventsOf[rvChurned](res.Changes)...),
	}

	entities := func(rows []world.Row) []world.Entity {
		list := make([]world.Entity, len(rows))
		for i, row := range rows {
			list[i] = row.Entity
		}

		return list
	}

	for _, change := range res.Changes.Tables {
		out.Tables[change.Name] = [4][]world.Entity{
			entities(change.Inserted),
			entities(change.Updated),
			append([]world.Entity{}, change.Deleted...),
			append([]world.Entity{}, change.Urgent...),
		}
	}

	for _, change := range res.Changes.Singletons {
		out.Singles = append(out.Singles, change.Name)
	}

	return out
}

func rvRandomInputs(r *rand.Rand) []world.Input {
	var bodies []any

	for range r.IntN(4) {
		bodies = append(bodies, rvChurn{Ops: uint8(r.IntN(7)), Fail: uint8(r.IntN(3))})
	}

	return rvInputs(bodies...)
}

// rvAccepted returns the commands of in that will succeed, and how many it left out.
func rvAccepted(in []world.Input) ([]world.Input, int) {
	var bodies []any

	for _, input := range in {
		if churn, ok := input.Body.(rvChurn); ok && churn.Fail == rvOK {
			bodies = append(bodies, churn)
		}
	}

	return rvInputs(bodies...), len(in) - len(bodies)
}

// TestAbortLoadRestoreAreInvisible runs one shard straight through and a second one
// through the same inputs with aborted ticks, a Restore of a tick that did commit, and a move to a
// fresh shard by Load(View) thrown in. After every tick the two must agree on everything: state
// read through View, digest (incremental and recomputed), replies, ChangeSet, events. A replica
// fed the straight shard's ChangeSets must equal its state, and no ChangeSet may over-report.
//
// Two shards of one implementation would agree on a bug they share, so a third shard is the
// oracle for rollback: it is never sent the commands that fail. The system's RNG and counter live
// in a singleton and roll back with a failed command, so the third shard must equal the first in
// state, ChangeSet and events after every tick.
func TestAbortLoadRestoreAreInvisible(t *testing.T) {
	t.Parallel()

	for seed := range uint64(6) {
		t.Run("seed "+string(rune('0'+seed)), func(t *testing.T) {
			t.Parallel()

			r := rand.New(rand.NewPCG(seed, 0x6d3172))
			straight := rvShard(t, rvChurnModule())
			subject := rvShard(t, rvChurnModule())
			// unbothered is never sent the commands that fail. A failed command leaves no trace,
			// so it must stay equal to the shard that ran and rolled back every one of them.
			unbothered := rvShard(t, rvChurnModule())

			for _, s := range []*world.World{straight, subject, unbothered} {
				require.NoError(t, world.SetSingleton(s, rvClock{RNG: world.NewRNG(seed, 7)}))

				for i := range 70 {
					rvSpawn(t, s, "p:seed", rvPos{X: int32(i)}, rvBag{Name: "seed"})
				}
			}

			replica := rvReplicaOf(straight)
			aborts, restores, loads, failures := 0, 0, 0, 0

			for tick := 1; tick <= 120; tick++ {
				in := rvRandomInputs(r)
				before := rvStateOf(subject)
				digest := subject.Digest()

				switch r.IntN(8) {
				case 0, 1: // an aborted tick: a panic inside a command, or in the last system
					poisoned := slices.Clone(in)

					var body any = rvTrip{}
					if r.IntN(2) == 0 {
						body = rvChurn{Ops: 5, Fail: rvPanic}
					}

					poisoned = append(poisoned, world.Input{Sender: "p:rv", Seq: 99, Body: body})

					_, err := subject.Tick(poisoned...)
					require.ErrorIs(t, err, world.ErrTickAborted)
					require.Equal(t, before, rvStateOf(subject), "tick %d: an aborted tick changed the state", tick)
					require.Equal(t, digest, subject.Digest())

					aborts++
				case 2: // a tick that commits, then is taken back
					checkpoint := subject.Checkpoint()

					_, err := subject.Tick(rvRandomInputs(r)...)
					require.NoError(t, err)
					require.NoError(t, subject.Restore(checkpoint))
					require.Equal(t, before, rvStateOf(subject), "tick %d: Restore did not bring the state back", tick)
					require.Equal(t, digest, subject.Digest())

					restores++
				case 3: // carry on in a fresh shard
					fresh := rvShard(t, rvChurnModule())
					require.NoError(t, fresh.Load(subject.View()))
					require.Equal(t, before, rvStateOf(fresh), "tick %d: Load(View) did not copy the state", tick)
					require.Equal(t, digest, fresh.Digest())

					subject = fresh
					loads++
				}

				resStraight, err := straight.Tick(in...)
				require.NoError(t, err)

				want := rvSummaryOf(resStraight)
				replica.apply(t, resStraight.Changes)

				resSubject, err := subject.Tick(in...)
				require.NoError(t, err)

				require.Equal(t, want, rvSummaryOf(resSubject), "tick %d: the two shards reported differently", tick)
				require.Equal(t, rvStateOf(straight), rvStateOf(subject), "tick %d: the two shards differ", tick)

				accepted, failed := rvAccepted(in)
				failures += failed

				resUnbothered, err := unbothered.Tick(accepted...)
				require.NoError(t, err)

				wantQuiet, gotQuiet := want, rvSummaryOf(resUnbothered)
				wantQuiet.Codes, gotQuiet.Codes = nil, nil

				require.Equal(
					t,
					wantQuiet,
					gotQuiet,
					"tick %d: failed commands left a trace in what the tick reported",
					tick,
				)
				require.Equal(
					t,
					rvStateOf(straight),
					rvStateOf(unbothered),
					"tick %d: failed commands left a trace",
					tick,
				)
				require.Equal(t, straight.Digest(), straight.RecomputeDigest(), "tick %d", tick)
				require.Equal(t, subject.Digest(), subject.RecomputeDigest(), "tick %d", tick)
				replica.requireMatches(t, straight)

				// An edit from outside a tick now and then, on both.
				if r.IntN(10) == 0 {
					rows := rvStateOf(straight).Tables["rv.rvPos"]
					if len(rows) > 0 {
						victim := rows[r.IntN(len(rows))].E
						straight.Destroy(victim)
						subject.Destroy(victim)
						unbothered.Destroy(victim)
					}

					replica = rvReplicaOf(straight)
				}
			}

			// The run was not trivial.
			final := rvStateOf(straight)
			assert.Greater(t, len(final.Tables["rv.rvPos"]), 64, "the table spans more than one page")
			assert.NotEmpty(t, final.Tables["rv.rvMark"])
			assert.Positive(t, aborts)
			assert.Positive(t, restores)
			assert.Positive(t, loads)
			assert.Greater(t, failures, 20, "commands that fail and are rolled back")
			t.Logf(
				"rows: pos %d, bag %d, mark %d; slots %d, free %d; aborts %d, restores %d, loads %d, failed commands %d",
				len(final.Tables["rv.rvPos"]),
				len(final.Tables["rv.rvBag"]),
				len(final.Tables["rv.rvMark"]),
				len(final.Slots),
				len(final.Free),
				aborts,
				restores,
				loads,
				failures,
			)
		})
	}
}
