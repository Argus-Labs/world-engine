package world_test

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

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

// TestEqualCollectionsBuiltDifferentlyAreUnchanged: a List or Map compares and hashes
// by its contents, whatever sequence of edits built it. Writing a row with the same contents built
// another way is no change: nothing is reported and the digest is the one of a shard that never
// made the write.
func TestEqualCollectionsBuiltDifferentlyAreUnchanged(t *testing.T) {
	t.Parallel()

	mod := world.Module("rv", world.Component[rvBag](), world.Command[rvPut](), world.System(rvPutSystem{}))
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

		res, err := wrote.Tick(rvInputs(rvPut{Target: e, Bag: other})...)
		require.NoError(t, err)
		require.Equal(t, []world.ReplyCode{world.CodeOK}, rvCodes(res))
		assert.Empty(t, res.Changes.Tables, "size %d: the same contents were reported as a change", size)

		_, err = quiet.Tick()
		require.NoError(t, err)
		assert.Equal(t, quiet.Digest(), wrote.Digest(), "size %d", size)
		assert.Equal(t, wrote.Digest(), wrote.RecomputeDigest(), "size %d", size)

		// A shard that starts from the other build has the same digest too.
		direct := rvShard(t, mod)
		rvSpawn(t, direct, "p:a", other)

		_, err = direct.Tick()
		require.NoError(t, err)
		assert.Equal(t, quiet.Digest(), direct.Digest(), "size %d: the digest depends on how the value was built", size)

		// One element different is a change.
		if size > 0 {
			other.Items.Set(size-1, -7)

			res, err = wrote.Tick(rvInputs(rvPut{Target: e, Bag: other})...)
			require.NoError(t, err)
			require.Len(t, res.Changes.Tables, 1, "size %d", size)
			assert.Len(t, res.Changes.Tables[0].Updated, 1)
		}
	}
}

func rvKey(i int) string {
	return "k" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26)) + string(rune('a'+(i/676)%26))
}

// rvRough says two values are equal when they round to the same whole number.
type rvRough struct{ F float64 }

func (r rvRough) Equal(o rvRough) bool { return math.Round(r.F) == math.Round(o.F) }

type rvRoughState struct{ F float64 }

func (r rvRoughState) Equal(o rvRoughState) bool { return math.Round(r.F) == math.Round(o.F) }

type rvNudge struct {
	Target world.Entity
	F      float64
}

type rvNudgeSystem struct {
	Cmds  world.Cmds[rvNudge]
	Rough world.Write[rvRough]
	State world.WriteSingleton[rvRoughState]
}

func (s rvNudgeSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[rvNudge]) error {
		s.Rough.Set(c.Body.Target, rvRough{F: c.Body.F})
		s.State.Set(rvRoughState{F: c.Body.F})

		return nil
	})
}

// TestChangeSetMissesWritesHiddenByUserEqual: "A row is changed if and only if its
// value at commit differs from its value at tick start", and the ChangeSet is "Accurate". A type's
// own Equal method is consulted for the ChangeSet (table.go commitShadowed, singleton.go commit)
// while the digest follows the bits, so a write the method calls "equal" changes the state and the
// digest and is in no ChangeSet. A replica that applies every ChangeSet then holds a state the
// shard does not. (TestDirtyRuleIsBitwise pins this behaviour: it is deliberate, from the M1
// brief's "prefer Equal". It contradicts plan 2.4 and 2.6.)
func TestChangeSetMissesWritesHiddenByUserEqual(t *testing.T) {
	t.Parallel()

	s := rvShard(t, world.Module("rv",
		world.Component[rvRough](),
		world.Singleton[rvRoughState](),
		world.Command[rvNudge](),
		world.System(rvNudgeSystem{}),
	))
	e := rvSpawn(t, s, "p:rv", rvRough{F: 1})
	require.NoError(t, world.SetSingleton(s, rvRoughState{F: 1}))

	// The replica: what a client that applied every ChangeSet since this baseline holds.
	replicaRow, replicaState := rvRough{F: 1}, rvRoughState{F: 1}

	res, err := s.Tick(rvInputs(rvNudge{Target: e, F: 1.25})...)
	require.NoError(t, err)
	require.Equal(t, []world.ReplyCode{world.CodeOK}, rvCodes(res))

	for _, change := range res.Changes.Tables {
		for _, row := range change.Updated {
			if row.Entity == e {
				replicaRow = *(*rvRough)(row.Ptr)
			}
		}
	}

	for _, change := range res.Changes.Singletons {
		replicaState = *(*rvRoughState)(change.Ptr)
	}

	row, _ := world.Get[rvRough](s, e)
	state, _ := world.GetSingleton[rvRoughState](s)

	require.InDelta(t, 1.25, row.F, 0, "the write happened")
	assert.Equal(t, row, replicaRow, "the shard's row changed and no ChangeSet said so")
	assert.Equal(t, state, replicaState, "the shard's singleton changed and no ChangeSet said so")
}

// rvTouchy has an Equal method that panics on a value a system can write.
type rvTouchy struct{ V int64 }

func (r rvTouchy) Equal(o rvTouchy) bool {
	if o.V < 0 {
		panic("rv: rvTouchy.Equal: negative")
	}

	return r.V == o.V
}

type rvPoke struct {
	Target world.Entity
	V      int64
}

type rvPokeSystem struct {
	Cmds   world.Cmds[rvPoke]
	Touchy world.Write[rvTouchy]
}

func (s rvPokeSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[rvPoke]) error {
		s.Touchy.Set(c.Body.Target, rvTouchy{V: c.Body.V})

		return nil
	})
}

// TestPanicInUserEqualTearsTheCommit: Tick's contract is "If a system panics, Tick
// returns an *AbortError ... and the shard is exactly as it was". A type's Equal method is game
// code the core calls from commit, after s.tickNum was advanced and outside runSystem's recover
// (world.go tick: s.tickNum = tick.Number; s.commit()). A panic there escapes Tick and leaves the
// shard half committed: tick number advanced, digest stale, the tables before it committed.
func TestPanicInUserEqualTearsTheCommit(t *testing.T) {
	t.Parallel()

	s := rvShard(t, world.Module("rv",
		world.Component[rvHP](),
		world.Component[rvTouchy](),
		world.Command[rvPoke](),
		world.System(rvPokeSystem{}),
	))
	e := rvSpawn(t, s, "p:rv", rvHP{V: 1}, rvTouchy{V: 1})
	before := rvStateOf(s)

	var err error

	escaped := rvPanicOf(func() { _, err = s.Tick(rvInputs(rvPoke{Target: e, V: -1})...) })

	assert.Nil(t, escaped, "a panic in game code escaped Tick instead of aborting the tick")

	if escaped != nil || err != nil {
		assert.Equal(t, before, rvStateOf(s), "the tick did not commit, yet the state moved")
	}

	assert.Equal(t, s.Digest(), s.RecomputeDigest(), "the digest no longer describes the state")
}

type rvBytes struct {
	B world.List[int8]
	W world.List[uint64]
	M world.Map[uint32, int8]
}

type rvPutBytes struct {
	Target world.Entity
	V      rvBytes
}

type rvPutBytesSystem struct {
	Cmds world.Cmds[rvPutBytes]
	T    world.Write[rvBytes]
}

func (s rvPutBytesSystem) Run(world.Tick) {
	s.Cmds.Each(func(c world.Cmd[rvPutBytes]) error {
		s.T.Set(c.Body.Target, c.Body.V)

		return nil
	})
}

func rvFreshBytes(n int) rvBytes {
	var v rvBytes

	for i := range n {
		v.B.Append(int8(i))
		v.W.Append(uint64(i) * 977)
		v.M.Set(uint32(i)*7, int8(i%5))
	}

	return v
}

// TestShrunkCollectionsAreCanonical: the core walks List and Map storage node by node
// and assumes two collections with the same contents have the same shape. A collection shrunk one
// element at a time from 2,200, across every leaf and level boundary, must compare equal to one
// built fresh at that size and have the same digest. Elements one byte wide would hash differently
// if the leaves were cut at other places.
func TestShrunkCollectionsAreCanonical(t *testing.T) {
	t.Parallel()

	mod := world.Module("rv",
		world.Component[rvBytes](), world.Command[rvPutBytes](), world.System(rvPutBytesSystem{}))

	const top = 2200

	sizes := []int{
		2112, 2081, 2080, 2049, 2048, 1057, 1056, 1025, 1024, 1023, 993, 992,
		129, 128, 97, 96, 65, 64, 33, 32, 31, 17, 16, 1, 0,
	}
	shrunk := rvFreshBytes(top)

	for n := top; n >= 0; n-- {
		if n < top {
			shrunk.B.Delete(n, n+1)
			shrunk.W.Delete(n, n+1)
			shrunk.M.Delete(uint32(n) * 7)
		}

		if !slices.Contains(sizes, n) {
			continue
		}

		require.Equal(t, n, shrunk.B.Len())
		require.Equal(t, n, shrunk.M.Len())

		fresh := rvFreshBytes(n)
		a, b := rvShard(t, mod), rvShard(t, mod)
		e := rvSpawn(t, a, "p:a", fresh)
		rvSpawn(t, b, "p:a", shrunk)

		assert.Equal(t, a.Digest(), b.Digest(), "n=%d: the digest depends on how the collections were built", n)

		res, err := a.Tick(rvInputs(rvPutBytes{Target: e, V: shrunk})...)
		require.NoError(t, err)
		assert.Empty(t, res.Changes.Tables, "n=%d: equal contents reported as a change", n)
	}
}
