package world_test

// Independent M1 review (lane m1r): CHECKS.
//
// Every test in this file PASSES on base 31f50a61. They back the "checked and found correct" list
// in reviews/m1-review.md with workloads the author's fuzz model does not generate: zero-size
// components, Maps, several owners, tables of several pages, a pointer written after its row was
// deleted and set again, and abort, Load and Restore injected into a run that is compared tick by
// tick with a run that never saw them.

import (
	"errors"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
)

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
		world.System[rvChurnSystem](),
		world.System[rvTallySystem](),
		world.System[rvTripSystem](),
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

func rvRandomInputs(r *rand.Rand) world.TickInput {
	var bodies []any

	for range r.IntN(4) {
		bodies = append(bodies, rvChurn{Ops: uint8(r.IntN(7)), Fail: uint8(r.IntN(3))})
	}

	return rvInputs(bodies...)
}

// rvAccepted returns the commands of in that will succeed, and how many it left out.
func rvAccepted(in world.TickInput) (world.TickInput, int) {
	var bodies []any

	for _, input := range in.Inputs {
		if churn, ok := input.Body.(rvChurn); ok && churn.Fail == rvOK {
			bodies = append(bodies, churn)
		}
	}

	return rvInputs(bodies...), len(in.Inputs) - len(bodies)
}

// TestReviewCheck_AbortLoadRestoreAreInvisible runs one shard straight through and a second one
// through the same inputs with aborted ticks, a Restore of a tick that did commit, and a move to a
// fresh shard by Load(View) thrown in. After every tick the two must agree on everything: state
// read through View, digest (incremental and recomputed), replies, ChangeSet, events. A replica
// fed the straight shard's ChangeSets must equal its state, and no ChangeSet may over-report.
//
// Two shards of one implementation would agree on a bug they share, so a third shard is the
// oracle for rollback: it is never sent the commands that fail. The system's RNG and counter live
// in a singleton and roll back with a failed command, so the third shard must equal the first in
// state, ChangeSet and events after every tick.
func TestReviewCheck_AbortLoadRestoreAreInvisible(t *testing.T) {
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
					poisoned := world.TickInput{Inputs: slices.Clone(in.Inputs)}

					var body any = rvTrip{}
					if r.IntN(2) == 0 {
						body = rvChurn{Ops: 5, Fail: rvPanic}
					}

					poisoned.Inputs = append(poisoned.Inputs, world.Input{Sender: "p:rv", Seq: 99, Body: body})

					_, err := subject.Tick(poisoned)
					require.ErrorIs(t, err, world.ErrTickAborted)
					require.Equal(t, before, rvStateOf(subject), "tick %d: an aborted tick changed the state", tick)
					require.Equal(t, digest, subject.Digest())

					aborts++
				case 2: // a tick that commits, then is taken back
					checkpoint := subject.Checkpoint()

					_, err := subject.Tick(rvRandomInputs(r))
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

				resStraight, err := straight.Tick(in)
				require.NoError(t, err)

				want := rvSummaryOf(resStraight)
				replica.apply(t, resStraight.Changes)

				resSubject, err := subject.Tick(in)
				require.NoError(t, err)

				require.Equal(t, want, rvSummaryOf(resSubject), "tick %d: the two shards reported differently", tick)
				require.Equal(t, rvStateOf(straight), rvStateOf(subject), "tick %d: the two shards differ", tick)

				accepted, failed := rvAccepted(in)
				failures += failed

				resUnbothered, err := unbothered.Tick(accepted)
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

type rvOuter struct{ Target world.Entity }

type rvInner struct{}

type rvNote struct{ N int64 }

type rvSeen struct{ N int64 }

// rvNestedSystem's handler writes through every handle, then calls a nested Each, recovers the
// panic that raises, and returns an error.
type rvNestedSystem struct {
	Outer world.Cmds[rvOuter]
	Inner world.Cmds[rvInner]
	HP    world.Write[rvHP]
	Clock world.WriteSingleton[rvClock]
	Ents  world.Entities
	Notes world.Send[rvNote]
	Out   world.Emit[rvSeen]
}

func (s rvNestedSystem) Run(world.Tick) {
	s.Outer.Each(func(c world.Cmd[rvOuter]) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = errRvChurn
			}
		}()

		s.HP.Mut(c.Body.Target).V = -1
		s.HP.Urgent(c.Body.Target)
		s.Clock.Mut().Count = 99
		s.HP.Set(s.Ents.Spawn("p:new"), rvHP{V: 5})
		s.Ents.Destroy(c.Body.Target)
		s.Notes.Send(rvNote{N: 1})
		s.Out.Send(rvSeen{N: 1})

		s.Inner.Each(func(world.Cmd[rvInner]) error { return nil })

		return nil
	})
}

type rvNoteSink struct {
	In world.Recv[rvNote]
	HP world.Write[rvHP]
}

func (s rvNoteSink) Run(world.Tick) {
	for range s.In.All() {
		panic("rv: a signal sent by a command that failed was delivered")
	}
}

// TestReviewCheck_ErrorAfterRecoveredNestedPanicRollsBack: a handler that recovers a panic raised
// under it (here the nested Each) and returns an error is an ordinary failed command: everything it
// wrote is undone, and Each goes on working, in this tick and the next.
func TestReviewCheck_ErrorAfterRecoveredNestedPanicRollsBack(t *testing.T) {
	t.Parallel()

	s := rvShard(t, world.Module("rv",
		world.Component[rvHP](),
		world.Singleton[rvClock](),
		world.Command[rvOuter](),
		world.Command[rvInner](),
		world.Signal[rvNote](),
		world.Event[rvSeen](),
		world.System[rvNestedSystem](),
		world.System[rvNoteSink](),
	))
	a := rvSpawn(t, s, "p:a", rvHP{V: 10})
	b := rvSpawn(t, s, "p:b", rvHP{V: 20})
	before := rvStateOf(s)

	for tick := range 2 {
		res, err := s.Tick(rvInputs(rvOuter{Target: a}, rvInner{}, rvOuter{Target: b}))
		require.NoError(t, err)
		assert.Equal(t,
			[]world.ReplyCode{world.CodeInternal, world.CodeUnhandled, world.CodeInternal},
			rvCodes(res))
		assert.Empty(t, res.Changes.Tables)
		assert.Empty(t, res.Changes.Singletons)
		assert.Empty(t, res.Changes.Events)
		assert.Empty(t, res.Changes.Spawned)
		assert.Empty(t, res.Changes.Destroyed)

		after := rvStateOf(s)
		before.Tick = world.TickNum(tick + 1)
		assert.Equal(t, before, after)
		assert.Equal(t, s.Digest(), s.RecomputeDigest())
	}
}

type rvPut struct {
	Target world.Entity
	Bag    rvBag
}

type rvPutSystem struct {
	Cmds world.Cmds[rvPut]
	Bag  world.Write[rvBag]
}

func (s rvPutSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[rvPut]) error {
		s.Bag.Set(c.Body.Target, c.Body.Bag)

		return nil
	})
}

// TestReviewCheck_EqualCollectionsBuiltDifferentlyAreUnchanged: a List or Map compares and hashes
// by its contents, whatever sequence of edits built it. Writing a row with the same contents built
// another way is no change: nothing is reported and the digest is the one of a shard that never
// made the write.
func TestReviewCheck_EqualCollectionsBuiltDifferentlyAreUnchanged(t *testing.T) {
	t.Parallel()

	mod := world.Module("rv", world.Component[rvBag](), world.Command[rvPut](), world.System[rvPutSystem]())
	r := rand.New(rand.NewPCG(11, 13))

	for _, size := range []int{0, 1, 31, 32, 33, 64, 65, 200, 1100, 3000} {
		// One way: in order.
		var one rvBag

		one.Name = "same"
		for i := range size {
			one.Items.Append(int32(i))
			one.Tags.Set(rvKey(i), int64(i)*3)
		}

		// Another way: extra elements added and removed, front and back, and keys in random order.
		other := rvBag{Name: "sa" + string([]byte{'m', 'e'})}
		other.Items.Append(-1, -2)

		for i := range size + 40 {
			other.Items.Append(int32(i))
		}

		other.Items.Delete(size+2, size+42)
		other.Items.Delete(0, 2)

		for _, i := range r.Perm(size + 25) {
			other.Tags.Set(rvKey(i), -1)
		}

		for _, i := range r.Perm(size + 25) {
			if i >= size {
				other.Tags.Delete(rvKey(i))
			} else {
				other.Tags.Set(rvKey(i), int64(i)*3)
			}
		}

		require.Equal(t, size, other.Items.Len())
		require.Equal(t, size, other.Tags.Len())

		wrote, quiet := rvShard(t, mod), rvShard(t, mod)
		e := rvSpawn(t, wrote, "p:a", one)
		require.Equal(t, e, rvSpawn(t, quiet, "p:a", one))
		require.Equal(t, wrote.Digest(), quiet.Digest())

		res, err := wrote.Tick(rvInputs(rvPut{Target: e, Bag: other}))
		require.NoError(t, err)
		require.Equal(t, []world.ReplyCode{world.CodeOK}, rvCodes(res))
		assert.Empty(t, res.Changes.Tables, "size %d: the same contents were reported as a change", size)

		_, err = quiet.Tick(world.TickInput{})
		require.NoError(t, err)
		assert.Equal(t, quiet.Digest(), wrote.Digest(), "size %d", size)
		assert.Equal(t, wrote.Digest(), wrote.RecomputeDigest(), "size %d", size)

		// A shard that starts from the other build has the same digest too.
		direct := rvShard(t, mod)
		rvSpawn(t, direct, "p:a", other)

		_, err = direct.Tick(world.TickInput{})
		require.NoError(t, err)
		assert.Equal(t, quiet.Digest(), direct.Digest(), "size %d: the digest depends on how the value was built", size)

		// One element different is a change.
		if size > 0 {
			other.Items.Set(size-1, -7)

			res, err = wrote.Tick(rvInputs(rvPut{Target: e, Bag: other}))
			require.NoError(t, err)
			require.Len(t, res.Changes.Tables, 1, "size %d", size)
			assert.Len(t, res.Changes.Tables[0].Updated, 1)
		}
	}
}

func rvKey(i int) string {
	return "k" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26)) + string(rune('a'+(i/676)%26))
}

type rvJuggle struct {
	Target world.Entity
	Fail   bool
}

// rvJuggleSystem takes a row pointer before Each and keeps writing through it while commands
// delete the row and set it again.
type rvJuggleSystem struct {
	Cmds world.Cmds[rvJuggle]
	HP   world.Write[rvHP]
}

func (s rvJuggleSystem) Run(world.Tick) {
	var held *rvHP

	s.Cmds.Each(func(c world.Cmd[rvJuggle]) error {
		if held == nil {
			held = s.HP.Mut(c.Body.Target)
		}

		if c.Body.Fail {
			held.V = 1000

			s.HP.Delete(c.Body.Target)

			held.V = 2000

			return world.Reject("rv: no")
		}

		s.HP.Delete(c.Body.Target)

		held.V = 3000 // a write to a deleted row
		s.HP.Set(c.Body.Target, rvHP{V: 5})
		held.V++ // the row is back in the same place: the pointer writes to it

		return nil
	})
}

// TestReviewCheck_PointerSurvivesDeleteAndSetInOneTick: the fuzz model stops writing through a
// pointer once its row was deleted. The implementation keeps a deleted row in place until commit,
// so a pointer taken earlier still names the row after Delete and Set. Writes through it are
// tracked, and a rejected command restores them.
func TestReviewCheck_PointerSurvivesDeleteAndSetInOneTick(t *testing.T) {
	t.Parallel()

	mod := world.Module(
		"rv",
		world.Component[rvHP](),
		world.Command[rvJuggle](),
		world.System[rvJuggleSystem](),
	)
	s := rvShard(t, mod)
	other := rvSpawn(t, s, "p:a", rvHP{V: 1})
	e := rvSpawn(t, s, "p:a", rvHP{V: 2})
	last := rvSpawn(t, s, "p:a", rvHP{V: 3})

	res, err := s.Tick(rvInputs(
		rvJuggle{Target: e, Fail: true},
		rvJuggle{Target: e},
		rvJuggle{Target: e, Fail: true},
	))
	require.NoError(t, err)
	require.Equal(t,
		[]world.ReplyCode{world.CodeRejected, world.CodeOK, world.CodeRejected},
		rvCodes(res))

	hp, ok := world.Get[rvHP](s, e)
	require.True(t, ok)
	assert.Equal(t, int64(6), hp.V)

	require.Len(t, res.Changes.Tables, 1)
	change := res.Changes.Tables[0]
	assert.Empty(t, change.Inserted)
	assert.Empty(t, change.Deleted)
	require.Len(t, change.Updated, 1)
	assert.Equal(t, e, change.Updated[0].Entity)
	assert.Equal(t, rvHP{V: 6}, *(*rvHP)(change.Updated[0].Ptr))
	assert.Equal(t, []world.Entity{other, e, last}, s.View().Table(0).Entities(), "the row kept its place")
	assert.Equal(t, s.Digest(), s.RecomputeDigest())

	// The same state reached by a plain write has the same digest.
	plain := rvShard(t, mod)
	rvSpawn(t, plain, "p:a", rvHP{V: 1})
	rvSpawn(t, plain, "p:a", rvHP{V: 6})
	rvSpawn(t, plain, "p:a", rvHP{V: 3})

	_, err = plain.Tick(world.TickInput{})
	require.NoError(t, err)
	assert.Equal(t, plain.Digest(), s.Digest())
}

type rvEcho struct{ N int64 }

type rvEchoLog struct{ Seen world.List[int64] }

type rvEchoFirst struct {
	Out world.Send[rvEcho]
}

func (s rvEchoFirst) Run(world.Tick) { s.Out.Send(rvEcho{N: 1}) }

// rvEchoMiddle both receives and sends the same signal.
type rvEchoMiddle struct {
	In  world.Recv[rvEcho]
	Out world.Send[rvEcho]
	Log world.WriteSingleton[rvEchoLog]
}

func (s rvEchoMiddle) Run(world.Tick) {
	seen := 0

	for echo := range s.In.All() {
		s.Out.Send(rvEcho{N: echo.N * 10})
		s.Log.Mut().Seen.Append(echo.N)

		seen++
	}

	// Its own sends are not visible to it, during the loop or after it.
	if seen != 2 || s.In.Len() != 2 {
		panic("rv: a system saw its own sends")
	}
}

type rvEchoLastLog struct{ Seen world.List[int64] }

type rvEchoLast struct {
	In  world.Recv[rvEcho]
	Log world.WriteSingleton[rvEchoLastLog]
}

func (s rvEchoLast) Run(world.Tick) {
	var seen world.List[int64]
	for echo := range s.In.All() {
		seen.Append(echo.N)
	}

	s.Log.Set(rvEchoLastLog{Seen: seen})
}

// TestReviewCheck_SystemThatSendsAndReceivesOneSignal: a system holding both ends of a signal sees
// what earlier systems and the host sent and never its own sends; later systems see the stream in
// schedule order and then send order, host inputs first. Holding both ends alone is refused: its
// sends would have no later reader.
func TestReviewCheck_SystemThatSendsAndReceivesOneSignal(t *testing.T) {
	t.Parallel()

	s := rvShard(t, world.Module("rv",
		world.Signal[rvEcho](world.External),
		world.Singleton[rvEchoLog](),
		world.Singleton[rvEchoLastLog](),
		world.System[rvEchoFirst](),
		world.System[rvEchoMiddle](),
		world.System[rvEchoLast](),
	))

	in := world.TickInput{Inputs: []world.Input{
		{Sender: world.HostIdentity, Seq: 1, Body: rvEcho{N: 7}},
		{Sender: "p:a", Seq: 2, Body: rvEcho{N: 8}}, // players may not inject it
	}}

	for range 2 {
		res, err := s.Tick(in)
		require.NoError(t, err)
		require.Equal(t, []world.ReplyCode{world.CodeOK, world.CodeForbidden}, rvCodes(res))

		last, _ := world.GetSingleton[rvEchoLastLog](s)
		assert.Equal(t, []int64{7, 1, 70, 10}, slices.Collect(last.Seen.Values()))
	}

	middle, _ := world.GetSingleton[rvEchoLog](s)
	assert.Equal(t, []int64{7, 1, 7, 1}, slices.Collect(middle.Seen.Values()), "signals do not cross ticks")

	_, err := world.NewWithOptions(world.Options{}, world.Module("rv",
		world.Signal[rvEcho](world.External),
		world.Singleton[rvEchoLog](),
		world.System[rvEchoMiddle](),
	))
	require.ErrorIs(t, err, world.ErrSignalNeverRead)
}

type rvNamedList world.List[int32]

type rvHoldsNamedList struct{ L rvNamedList }

type rvBox[T any] struct{ V T }

type rvHoldsBox struct{ B rvBox[*int] }

type rvHoldsUnsafe struct{ P unsafe.Pointer }

type rvHoldsPtrArray struct{ A [2]*int }

type rvHoldsListOfFunc struct {
	L world.List[rvBox[func()]]
}

type rvHoldsBlankPtr struct {
	V int64
	_ *int
}

type rvLoop struct {
	Kids world.Map[string, rvLoopPair]
}

type rvLoopPair [2]rvLoop

// TestReviewCheck_ValueClosedCorners: shapes the value-closed walk could have let through, and
// odd shapes it must accept.
func TestReviewCheck_ValueClosedCorners(t *testing.T) {
	t.Parallel()

	for name, part := range map[string]world.Part{
		"a named type whose underlying type is List":   world.Component[rvHoldsNamedList](),
		"a generic struct instantiated with a pointer": world.Component[rvHoldsBox](),
		"unsafe.Pointer":                   world.Component[rvHoldsUnsafe](),
		"an array of pointers":             world.Singleton[rvHoldsPtrArray](),
		"a List of a generic of a func":    world.Command[rvHoldsListOfFunc](),
		"a pointer in a blank field":       world.Event[rvHoldsBlankPtr](),
		"a List registered with a pointer": world.Component[world.List[*int]](),
	} {
		_, err := world.NewWithOptions(world.Options{}, world.Module("rv", part))
		require.ErrorIs(t, err, world.ErrNotValueClosed, name)
	}

	// Accepted: a zero-size component, a type that reaches itself through a Map and an array, and
	// a bare List as a component.
	s, err := world.NewWithOptions(world.Options{}, world.Module("rv",
		world.Component[rvMark](),
		world.Component[rvLoop](),
		world.Component[rvLoopPair](),
		world.Component[world.List[int32]](),
	))
	require.NoError(t, err)

	var leaf rvLoop

	leaf.Kids.Set("x", rvLoopPair{})

	var root rvLoop

	root.Kids.Set("leaf", rvLoopPair{leaf, {}})

	e := rvSpawn(t, s, "p:a", rvMark{}, root, rvLoopPair{root, leaf}, world.ListOf[int32](1, 2, 3))
	assert.Equal(t, s.Digest(), s.RecomputeDigest())

	got, ok := world.Get[rvLoop](s, e)
	require.True(t, ok)
	assert.Equal(t, root, got)

	// The digest sees a change two levels down.
	before := s.Digest()

	leaf.Kids.Set("x", rvLoopPair{{}, leaf})
	root.Kids.Set("leaf", rvLoopPair{leaf, {}})
	require.NoError(t, world.Set(s, e, root))
	assert.NotEqual(t, before, s.Digest())
	assert.Equal(t, s.Digest(), s.RecomputeDigest())
}

type rvMarkCmd struct {
	Target world.Entity
	Fail   bool
}

type rvMarked struct{}

type rvMarkSystem struct {
	Cmds world.Cmds[rvMarkCmd]
	Mark world.Write[rvMark]
	Out  world.Emit[rvMarked]
}

func (s rvMarkSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[rvMarkCmd]) error {
		if s.Mark.Has(c.Body.Target) {
			s.Mark.Delete(c.Body.Target)
		} else {
			s.Mark.Set(c.Body.Target, rvMark{})
			*s.Mark.Mut(c.Body.Target) = rvMark{}
		}

		s.Out.Send(rvMarked{})

		if c.Body.Fail {
			return world.Reject("rv: no")
		}

		return nil
	})
}

// TestReviewCheck_ZeroSizeComponentAndEvent: a component and an event with no fields work as
// presence flags through every path: insert, delete, rollback, ChangeSet, digest, checkpoint, Load.
func TestReviewCheck_ZeroSizeComponentAndEvent(t *testing.T) {
	t.Parallel()

	mod := world.Module("rv",
		world.Component[rvMark](),
		world.Command[rvMarkCmd](),
		world.Event[rvMarked](),
		world.System[rvMarkSystem](),
	)
	s := rvShard(t, mod)

	var ents []world.Entity
	for range 130 {
		ents = append(ents, rvSpawn(t, s, "p:a"))
	}

	in := world.TickInput{}
	for i, e := range ents {
		in.Inputs = append(in.Inputs,
			world.Input{Sender: "p:a", Seq: uint64(i), Body: rvMarkCmd{Target: e, Fail: i%5 == 0}})
	}

	res, err := s.Tick(in)
	require.NoError(t, err)
	require.Len(t, res.Changes.Tables, 1)
	assert.Len(t, res.Changes.Tables[0].Inserted, 104)
	assert.Len(t, world.EventsOf[rvMarked](res.Changes), 104)
	assert.Equal(t, 104, s.View().Table(0).Len())
	assert.True(t, world.Has[rvMark](s, ents[1]))
	assert.False(t, world.Has[rvMark](s, ents[0]))
	assert.Equal(t, s.Digest(), s.RecomputeDigest())

	checkpoint := s.Checkpoint()
	marked := rvStateOf(s)

	// The same commands again: the marked ones are unmarked, the failing ones stay unmarked.
	res, err = s.Tick(in)
	require.NoError(t, err)
	require.Len(t, res.Changes.Tables, 1)
	assert.Len(t, res.Changes.Tables[0].Deleted, 104)
	assert.Zero(t, s.View().Table(0).Len())
	assert.Equal(t, s.Digest(), s.RecomputeDigest())

	require.NoError(t, s.Restore(checkpoint))
	assert.Equal(t, marked, rvStateOf(s))

	twin := rvShard(t, mod)
	require.NoError(t, twin.Load(s.View()))
	assert.Equal(t, marked, rvStateOf(twin))
	assert.Equal(t, s.Digest(), twin.Digest())
}

type rvWide struct{ W int64 }

// rvLocalShard builds a shard whose one table has the wire name "rv.rvLocal". A type declared in
// a function has the name of every other type so declared, so the two shards this returns give
// one wire name to two Go types.
func rvLocalShard(t *testing.T, text bool) *world.World {
	t.Helper()

	if text {
		type rvLocal struct{ V string }

		s := rvShard(t, world.Module("rv", world.Component[rvLocal]()))
		rvSpawn(t, s, "p:text", rvLocal{V: "kept"})

		return s
	}

	type rvLocal struct{ V int64 }

	s := rvShard(t, world.Module("rv", world.Component[rvLocal]()))
	rvSpawn(t, s, "p:number", rvLocal{V: 7})

	return s
}

// TestReviewCheck_LoadFromShardWithOtherTypes records what Load(View) does when the two shards do
// not register the same types. A table or singleton only the destination has is left empty or
// zero. One only the source has is dropped without an error: StateSource is asked for the
// destination's types and has no way to say it holds more, so telling a migration that drops a
// table from a load into the wrong shard is left to the caller. The same wire name with another
// Go type is refused and the shard keeps its state.
func TestReviewCheck_LoadFromShardWithOtherTypes(t *testing.T) {
	t.Parallel()

	src := rvShard(t, world.Module("rv",
		world.Component[rvHP](),
		world.Component[rvWide](),
		world.Singleton[rvTally](),
	))
	e := rvSpawn(t, src, "p:a", rvHP{V: 4}, rvWide{W: 9})
	require.NoError(t, world.SetSingleton(src, rvTally{Sum: 3}))

	dst := rvShard(t, world.Module("rv",
		world.Component[rvPos](),
		world.Component[rvHP](),
		world.Singleton[rvClock](),
	))
	rvSpawn(t, dst, "p:old", rvPos{X: 1}, rvHP{V: 1})
	require.NoError(t, world.SetSingleton(dst, rvClock{Count: 5}))

	require.NoError(t, dst.Load(src.View()))

	state := rvStateOf(dst)
	assert.Equal(t, []rvRow{{E: e, V: rvHP{V: 4}}}, state.Tables["rv.rvHP"])
	assert.Empty(t, state.Tables["rv.rvPos"], "a table the source lacks is empty")
	assert.NotContains(t, state.Tables, "rv.rvWide", "a table the destination lacks is dropped")
	assert.Equal(t, rvClock{}, state.Singles["rv.rvClock"], "a singleton the source lacks is zero")
	assert.Equal(t, world.Identity("p:a"), dst.Owner(e))
	assert.Equal(t, dst.Digest(), dst.RecomputeDigest())
	assert.NotEqual(t, src.Digest(), dst.Digest(), "the digest depends on the registered types")

	// The same wire name for another Go type: refused, and nothing changes.
	number, text := rvLocalShard(t, false), rvLocalShard(t, true)
	before := rvStateOf(text)

	require.ErrorIs(t, text.Load(number.View()), world.ErrInvalidState)
	assert.Equal(t, before, rvStateOf(text))
	assert.Equal(t, text.Digest(), text.RecomputeDigest())
}
