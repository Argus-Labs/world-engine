package cardinal_test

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

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

type rvPos struct{ X, Y int32 }

type rvBag struct {
	Name  string
	Items cardinal.List[int32]
	Tags  cardinal.Map[string, int64]
}

// rvMark is a zero-size component.
type rvMark struct{}

type rvClock struct {
	RNG   cardinal.RNG
	Count uint64
	Log   cardinal.List[uint64]
}

type rvTally struct {
	Sum  uint64
	Seen cardinal.List[uint64]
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
	E  cardinal.Entity
	Op uint8
}

type rvPulse struct{ N uint64 }

var errRvChurn = errors.New("rv: churn failed")

// rvChurnSystem does a seeded random mix of every kind of write: before Each, inside each command,
// and after Each. It holds one row pointer and the singleton pointer across all of it.
type rvChurnSystem struct {
	Cmds  cardinal.Cmds[rvChurn]
	Clock cardinal.WriteSingleton[rvClock]
	Pos   cardinal.Write[rvPos]
	Bag   cardinal.Write[rvBag]
	Mark  cardinal.Write[rvMark]
	Ents  cardinal.Entities
	Out   cardinal.Emit[rvChurned]
	Pulse cardinal.Send[rvPulse]
}

func (s rvChurnSystem) Run(cardinal.Tick) {
	clock := s.Clock.Mut()

	var held *rvPos
	if e, ok := s.pick(clock); ok {
		held = s.Pos.Mut(e)
	}

	s.step(clock, 3)

	s.Cmds.Each(func(c cardinal.Cmd[rvChurn]) error {
		if held != nil {
			held.X++
		}

		s.step(clock, int(c.Body.Ops))

		switch c.Body.Fail {
		case rvReject:
			return cardinal.Reject("rv: no")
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
func (s rvChurnSystem) pick(clock *rvClock) (cardinal.Entity, bool) {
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
	owners := [...]cardinal.Identity{"", "p:a", "s:x.y"}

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
				s.Bag.Set(e, rvBag{Name: "bag", Items: cardinal.ListOf(int32(n))})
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
	In    cardinal.Recv[rvPulse]
	Tally cardinal.WriteSingleton[rvTally]
	Bag   cardinal.Write[rvBag]
}

func (s rvTallySystem) Run(cardinal.Tick) {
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
	Cmds cardinal.Cmds[rvTrip]
}

func (s rvTripSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(cardinal.Cmd[rvTrip]) error { panic("rv: trip") })
}

func rvChurnModule() cardinal.ModuleDef {
	return cardinal.Module("rv",
		cardinal.Component[rvPos](),
		cardinal.Component[rvBag](),
		cardinal.Component[rvMark](),
		cardinal.Singleton[rvClock](),
		cardinal.Singleton[rvTally](),
		cardinal.Command[rvChurn](),
		cardinal.Command[rvTrip](),
		cardinal.Event[rvChurned](),
		cardinal.Signal[rvPulse](),
		cardinal.System[rvChurnSystem](),
		cardinal.System[rvTallySystem](),
		cardinal.System[rvTripSystem](),
	)
}

// rvReplica is what a client holds that applied every ChangeSet since a baseline.
type rvReplica struct {
	tables map[string]map[cardinal.Entity]any
	alive  map[cardinal.Entity]bool
}

func rvReplicaOf(s *cardinal.Shard) *rvReplica {
	r := &rvReplica{tables: map[string]map[cardinal.Entity]any{}, alive: map[cardinal.Entity]bool{}}
	state := rvStateOf(s)

	for name, rows := range state.Tables {
		r.tables[name] = map[cardinal.Entity]any{}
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
func (r *rvReplica) apply(t *testing.T, cs cardinal.ChangeSet) {
	t.Helper()

	value := func(entry *cardinal.SchemaEntry, ptr unsafe.Pointer) any {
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
func (r *rvReplica) requireMatches(t *testing.T, s *cardinal.Shard) {
	t.Helper()

	want := rvReplicaOf(s)
	require.Equal(t, want.alive, r.alive, "the replica's live entities")
	require.Equal(t, want.tables, r.tables, "the replica's rows")
}

// rvSummary is what one tick told the outside, in a form two shards can be compared by.
type rvSummary struct {
	Digest    uint64
	Codes     []cardinal.ReplyCode
	Spawned   []cardinal.Entity
	Destroyed []cardinal.Entity
	Tables    map[string][4][]cardinal.Entity
	Singles   []string
	Events    []rvChurned
}

func rvSummaryOf(res cardinal.TickResult) rvSummary {
	out := rvSummary{
		Digest:    res.Digest,
		Codes:     rvCodes(res),
		Spawned:   append([]cardinal.Entity{}, res.Changes.Spawned...),
		Destroyed: append([]cardinal.Entity{}, res.Changes.Destroyed...),
		Tables:    map[string][4][]cardinal.Entity{},
		Singles:   []string{},
		Events:    append([]rvChurned{}, cardinal.EventsOf[rvChurned](res.Changes)...),
	}

	entities := func(rows []cardinal.Row) []cardinal.Entity {
		list := make([]cardinal.Entity, len(rows))
		for i, row := range rows {
			list[i] = row.Entity
		}

		return list
	}

	for _, change := range res.Changes.Tables {
		out.Tables[change.Name] = [4][]cardinal.Entity{
			entities(change.Inserted),
			entities(change.Updated),
			append([]cardinal.Entity{}, change.Deleted...),
			append([]cardinal.Entity{}, change.Urgent...),
		}
	}

	for _, change := range res.Changes.Singletons {
		out.Singles = append(out.Singles, change.Name)
	}

	return out
}

func rvRandomInputs(r *rand.Rand) cardinal.TickInput {
	var bodies []any

	for range r.IntN(4) {
		bodies = append(bodies, rvChurn{Ops: uint8(r.IntN(7)), Fail: uint8(r.IntN(3))})
	}

	return rvInputs(bodies...)
}

// rvAccepted returns the commands of in that will succeed, and how many it left out.
func rvAccepted(in cardinal.TickInput) (cardinal.TickInput, int) {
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

			for _, s := range []*cardinal.Shard{straight, subject, unbothered} {
				require.NoError(t, cardinal.SetSingleton(s, rvClock{RNG: cardinal.NewRNG(seed, 7)}))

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
					poisoned := cardinal.TickInput{Inputs: slices.Clone(in.Inputs)}

					var body any = rvTrip{}
					if r.IntN(2) == 0 {
						body = rvChurn{Ops: 5, Fail: rvPanic}
					}

					poisoned.Inputs = append(poisoned.Inputs, cardinal.Input{Sender: "p:rv", Seq: 99, Body: body})

					_, err := subject.Tick(poisoned)
					require.ErrorIs(t, err, cardinal.ErrTickAborted)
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

type rvOuter struct{ Target cardinal.Entity }

type rvInner struct{}

type rvNote struct{ N int64 }

type rvSeen struct{ N int64 }

// rvNestedSystem's handler writes through every handle, then calls a nested Each, recovers the
// panic that raises, and returns an error.
type rvNestedSystem struct {
	Outer cardinal.Cmds[rvOuter]
	Inner cardinal.Cmds[rvInner]
	HP    cardinal.Write[rvHP]
	Clock cardinal.WriteSingleton[rvClock]
	Ents  cardinal.Entities
	Notes cardinal.Send[rvNote]
	Out   cardinal.Emit[rvSeen]
}

func (s rvNestedSystem) Run(cardinal.Tick) {
	s.Outer.Each(func(c cardinal.Cmd[rvOuter]) (err error) {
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

		s.Inner.Each(func(cardinal.Cmd[rvInner]) error { return nil })

		return nil
	})
}

type rvNoteSink struct {
	In cardinal.Recv[rvNote]
	HP cardinal.Write[rvHP]
}

func (s rvNoteSink) Run(cardinal.Tick) {
	for range s.In.All() {
		panic("rv: a signal sent by a command that failed was delivered")
	}
}

// TestReviewCheck_ErrorAfterRecoveredNestedPanicRollsBack: a handler that recovers a panic raised
// under it (here the nested Each) and returns an error is an ordinary failed command: everything it
// wrote is undone, and Each goes on working, in this tick and the next.
func TestReviewCheck_ErrorAfterRecoveredNestedPanicRollsBack(t *testing.T) {
	t.Parallel()

	s := rvShard(t, cardinal.Module("rv",
		cardinal.Component[rvHP](),
		cardinal.Singleton[rvClock](),
		cardinal.Command[rvOuter](),
		cardinal.Command[rvInner](),
		cardinal.Signal[rvNote](),
		cardinal.Event[rvSeen](),
		cardinal.System[rvNestedSystem](),
		cardinal.System[rvNoteSink](),
	))
	a := rvSpawn(t, s, "p:a", rvHP{V: 10})
	b := rvSpawn(t, s, "p:b", rvHP{V: 20})
	before := rvStateOf(s)

	for tick := range 2 {
		res, err := s.Tick(rvInputs(rvOuter{Target: a}, rvInner{}, rvOuter{Target: b}))
		require.NoError(t, err)
		assert.Equal(t,
			[]cardinal.ReplyCode{cardinal.CodeInternal, cardinal.CodeUnhandled, cardinal.CodeInternal},
			rvCodes(res))
		assert.Empty(t, res.Changes.Tables)
		assert.Empty(t, res.Changes.Singletons)
		assert.Empty(t, res.Changes.Events)
		assert.Empty(t, res.Changes.Spawned)
		assert.Empty(t, res.Changes.Destroyed)

		after := rvStateOf(s)
		before.Tick = cardinal.TickNum(tick + 1)
		assert.Equal(t, before, after)
		assert.Equal(t, s.Digest(), s.RecomputeDigest())
	}
}

type rvPut struct {
	Target cardinal.Entity
	Bag    rvBag
}

type rvPutSystem struct {
	Cmds cardinal.Cmds[rvPut]
	Bag  cardinal.Write[rvBag]
}

func (s rvPutSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[rvPut]) error {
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

	mod := cardinal.Module("rv", cardinal.Component[rvBag](), cardinal.Command[rvPut](), cardinal.System[rvPutSystem]())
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
		require.Equal(t, []cardinal.ReplyCode{cardinal.CodeOK}, rvCodes(res))
		assert.Empty(t, res.Changes.Tables, "size %d: the same contents were reported as a change", size)

		_, err = quiet.Tick(cardinal.TickInput{})
		require.NoError(t, err)
		assert.Equal(t, quiet.Digest(), wrote.Digest(), "size %d", size)
		assert.Equal(t, wrote.Digest(), wrote.RecomputeDigest(), "size %d", size)

		// A shard that starts from the other build has the same digest too.
		direct := rvShard(t, mod)
		rvSpawn(t, direct, "p:a", other)

		_, err = direct.Tick(cardinal.TickInput{})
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
	Target cardinal.Entity
	Fail   bool
}

// rvJuggleSystem takes a row pointer before Each and keeps writing through it while commands
// delete the row and set it again.
type rvJuggleSystem struct {
	Cmds cardinal.Cmds[rvJuggle]
	HP   cardinal.Write[rvHP]
}

func (s rvJuggleSystem) Run(cardinal.Tick) {
	var held *rvHP

	s.Cmds.Each(func(c cardinal.Cmd[rvJuggle]) error {
		if held == nil {
			held = s.HP.Mut(c.Body.Target)
		}

		if c.Body.Fail {
			held.V = 1000

			s.HP.Delete(c.Body.Target)

			held.V = 2000

			return cardinal.Reject("rv: no")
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

	mod := cardinal.Module(
		"rv",
		cardinal.Component[rvHP](),
		cardinal.Command[rvJuggle](),
		cardinal.System[rvJuggleSystem](),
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
		[]cardinal.ReplyCode{cardinal.CodeRejected, cardinal.CodeOK, cardinal.CodeRejected},
		rvCodes(res))

	hp, ok := cardinal.Get[rvHP](s, e)
	require.True(t, ok)
	assert.Equal(t, int64(6), hp.V)

	require.Len(t, res.Changes.Tables, 1)
	change := res.Changes.Tables[0]
	assert.Empty(t, change.Inserted)
	assert.Empty(t, change.Deleted)
	require.Len(t, change.Updated, 1)
	assert.Equal(t, e, change.Updated[0].Entity)
	assert.Equal(t, rvHP{V: 6}, *(*rvHP)(change.Updated[0].Ptr))
	assert.Equal(t, []cardinal.Entity{other, e, last}, s.View().Table(0).Entities(), "the row kept its place")
	assert.Equal(t, s.Digest(), s.RecomputeDigest())

	// The same state reached by a plain write has the same digest.
	plain := rvShard(t, mod)
	rvSpawn(t, plain, "p:a", rvHP{V: 1})
	rvSpawn(t, plain, "p:a", rvHP{V: 6})
	rvSpawn(t, plain, "p:a", rvHP{V: 3})

	_, err = plain.Tick(cardinal.TickInput{})
	require.NoError(t, err)
	assert.Equal(t, plain.Digest(), s.Digest())
}

type rvEcho struct{ N int64 }

type rvEchoLog struct{ Seen cardinal.List[int64] }

type rvEchoFirst struct {
	Out cardinal.Send[rvEcho]
}

func (s rvEchoFirst) Run(cardinal.Tick) { s.Out.Send(rvEcho{N: 1}) }

// rvEchoMiddle both receives and sends the same signal.
type rvEchoMiddle struct {
	In  cardinal.Recv[rvEcho]
	Out cardinal.Send[rvEcho]
	Log cardinal.WriteSingleton[rvEchoLog]
}

func (s rvEchoMiddle) Run(cardinal.Tick) {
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

type rvEchoLastLog struct{ Seen cardinal.List[int64] }

type rvEchoLast struct {
	In  cardinal.Recv[rvEcho]
	Log cardinal.WriteSingleton[rvEchoLastLog]
}

func (s rvEchoLast) Run(cardinal.Tick) {
	var seen cardinal.List[int64]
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

	s := rvShard(t, cardinal.Module("rv",
		cardinal.Signal[rvEcho](cardinal.External),
		cardinal.Singleton[rvEchoLog](),
		cardinal.Singleton[rvEchoLastLog](),
		cardinal.System[rvEchoFirst](),
		cardinal.System[rvEchoMiddle](),
		cardinal.System[rvEchoLast](),
	))

	in := cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: cardinal.HostIdentity, Seq: 1, Body: rvEcho{N: 7}},
		{Sender: "p:a", Seq: 2, Body: rvEcho{N: 8}}, // players may not inject it
	}}

	for range 2 {
		res, err := s.Tick(in)
		require.NoError(t, err)
		require.Equal(t, []cardinal.ReplyCode{cardinal.CodeOK, cardinal.CodeForbidden}, rvCodes(res))

		last, _ := cardinal.GetSingleton[rvEchoLastLog](s)
		assert.Equal(t, []int64{7, 1, 70, 10}, slices.Collect(last.Seen.Values()))
	}

	middle, _ := cardinal.GetSingleton[rvEchoLog](s)
	assert.Equal(t, []int64{7, 1, 7, 1}, slices.Collect(middle.Seen.Values()), "signals do not cross ticks")

	_, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("rv",
		cardinal.Signal[rvEcho](cardinal.External),
		cardinal.Singleton[rvEchoLog](),
		cardinal.System[rvEchoMiddle](),
	))
	require.ErrorIs(t, err, cardinal.ErrSignalNeverRead)
}

type rvNamedList cardinal.List[int32]

type rvHoldsNamedList struct{ L rvNamedList }

type rvBox[T any] struct{ V T }

type rvHoldsBox struct{ B rvBox[*int] }

type rvHoldsUnsafe struct{ P unsafe.Pointer }

type rvHoldsPtrArray struct{ A [2]*int }

type rvHoldsListOfFunc struct {
	L cardinal.List[rvBox[func()]]
}

type rvHoldsBlankPtr struct {
	V int64
	_ *int
}

type rvLoop struct {
	Kids cardinal.Map[string, rvLoopPair]
}

type rvLoopPair [2]rvLoop

// TestReviewCheck_ValueClosedCorners: shapes the value-closed walk could have let through, and
// odd shapes it must accept.
func TestReviewCheck_ValueClosedCorners(t *testing.T) {
	t.Parallel()

	for name, part := range map[string]cardinal.Part{
		"a named type whose underlying type is List":   cardinal.Component[rvHoldsNamedList](),
		"a generic struct instantiated with a pointer": cardinal.Component[rvHoldsBox](),
		"unsafe.Pointer":                   cardinal.Component[rvHoldsUnsafe](),
		"an array of pointers":             cardinal.Singleton[rvHoldsPtrArray](),
		"a List of a generic of a func":    cardinal.Command[rvHoldsListOfFunc](),
		"a pointer in a blank field":       cardinal.Event[rvHoldsBlankPtr](),
		"a List registered with a pointer": cardinal.Component[cardinal.List[*int]](),
	} {
		_, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("rv", part))
		require.ErrorIs(t, err, cardinal.ErrNotValueClosed, name)
	}

	// Accepted: a zero-size component, a type that reaches itself through a Map and an array, and
	// a bare List as a component.
	s, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("rv",
		cardinal.Component[rvMark](),
		cardinal.Component[rvLoop](),
		cardinal.Component[rvLoopPair](),
		cardinal.Component[cardinal.List[int32]](),
	))
	require.NoError(t, err)

	var leaf rvLoop

	leaf.Kids.Set("x", rvLoopPair{})

	var root rvLoop

	root.Kids.Set("leaf", rvLoopPair{leaf, {}})

	e := rvSpawn(t, s, "p:a", rvMark{}, root, rvLoopPair{root, leaf}, cardinal.ListOf[int32](1, 2, 3))
	assert.Equal(t, s.Digest(), s.RecomputeDigest())

	got, ok := cardinal.Get[rvLoop](s, e)
	require.True(t, ok)
	assert.Equal(t, root, got)

	// The digest sees a change two levels down.
	before := s.Digest()

	leaf.Kids.Set("x", rvLoopPair{{}, leaf})
	root.Kids.Set("leaf", rvLoopPair{leaf, {}})
	require.NoError(t, cardinal.Set(s, e, root))
	assert.NotEqual(t, before, s.Digest())
	assert.Equal(t, s.Digest(), s.RecomputeDigest())
}

type rvMarkCmd struct {
	Target cardinal.Entity
	Fail   bool
}

type rvMarked struct{}

type rvMarkSystem struct {
	Cmds cardinal.Cmds[rvMarkCmd]
	Mark cardinal.Write[rvMark]
	Out  cardinal.Emit[rvMarked]
}

func (s rvMarkSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[rvMarkCmd]) error {
		if s.Mark.Has(c.Body.Target) {
			s.Mark.Delete(c.Body.Target)
		} else {
			s.Mark.Set(c.Body.Target, rvMark{})
			*s.Mark.Mut(c.Body.Target) = rvMark{}
		}

		s.Out.Send(rvMarked{})

		if c.Body.Fail {
			return cardinal.Reject("rv: no")
		}

		return nil
	})
}

// TestReviewCheck_ZeroSizeComponentAndEvent: a component and an event with no fields work as
// presence flags through every path: insert, delete, rollback, ChangeSet, digest, checkpoint, Load.
func TestReviewCheck_ZeroSizeComponentAndEvent(t *testing.T) {
	t.Parallel()

	mod := cardinal.Module("rv",
		cardinal.Component[rvMark](),
		cardinal.Command[rvMarkCmd](),
		cardinal.Event[rvMarked](),
		cardinal.System[rvMarkSystem](),
	)
	s := rvShard(t, mod)

	var ents []cardinal.Entity
	for range 130 {
		ents = append(ents, rvSpawn(t, s, "p:a"))
	}

	in := cardinal.TickInput{}
	for i, e := range ents {
		in.Inputs = append(in.Inputs,
			cardinal.Input{Sender: "p:a", Seq: uint64(i), Body: rvMarkCmd{Target: e, Fail: i%5 == 0}})
	}

	res, err := s.Tick(in)
	require.NoError(t, err)
	require.Len(t, res.Changes.Tables, 1)
	assert.Len(t, res.Changes.Tables[0].Inserted, 104)
	assert.Len(t, cardinal.EventsOf[rvMarked](res.Changes), 104)
	assert.Equal(t, 104, s.View().Table(0).Len())
	assert.True(t, cardinal.Has[rvMark](s, ents[1]))
	assert.False(t, cardinal.Has[rvMark](s, ents[0]))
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
func rvLocalShard(t *testing.T, text bool) *cardinal.Shard {
	t.Helper()

	if text {
		type rvLocal struct{ V string }

		s := rvShard(t, cardinal.Module("rv", cardinal.Component[rvLocal]()))
		rvSpawn(t, s, "p:text", rvLocal{V: "kept"})

		return s
	}

	type rvLocal struct{ V int64 }

	s := rvShard(t, cardinal.Module("rv", cardinal.Component[rvLocal]()))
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

	src := rvShard(t, cardinal.Module("rv",
		cardinal.Component[rvHP](),
		cardinal.Component[rvWide](),
		cardinal.Singleton[rvTally](),
	))
	e := rvSpawn(t, src, "p:a", rvHP{V: 4}, rvWide{W: 9})
	require.NoError(t, cardinal.SetSingleton(src, rvTally{Sum: 3}))

	dst := rvShard(t, cardinal.Module("rv",
		cardinal.Component[rvPos](),
		cardinal.Component[rvHP](),
		cardinal.Singleton[rvClock](),
	))
	rvSpawn(t, dst, "p:old", rvPos{X: 1}, rvHP{V: 1})
	require.NoError(t, cardinal.SetSingleton(dst, rvClock{Count: 5}))

	require.NoError(t, dst.Load(src.View()))

	state := rvStateOf(dst)
	assert.Equal(t, []rvRow{{E: e, V: rvHP{V: 4}}}, state.Tables["rv.rvHP"])
	assert.Empty(t, state.Tables["rv.rvPos"], "a table the source lacks is empty")
	assert.NotContains(t, state.Tables, "rv.rvWide", "a table the destination lacks is dropped")
	assert.Equal(t, rvClock{}, state.Singles["rv.rvClock"], "a singleton the source lacks is zero")
	assert.Equal(t, cardinal.Identity("p:a"), dst.Owner(e))
	assert.Equal(t, dst.Digest(), dst.RecomputeDigest())
	assert.NotEqual(t, src.Digest(), dst.Digest(), "the digest depends on the registered types")

	// The same wire name for another Go type: refused, and nothing changes.
	number, text := rvLocalShard(t, false), rvLocalShard(t, true)
	before := rvStateOf(text)

	require.ErrorIs(t, text.Load(number.View()), cardinal.ErrInvalidState)
	assert.Equal(t, before, rvStateOf(text))
	assert.Equal(t, text.Digest(), text.RecomputeDigest())
}
