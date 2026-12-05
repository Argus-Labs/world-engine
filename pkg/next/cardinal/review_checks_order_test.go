package cardinal_test

// Independent M1 review (lane m1r): CHECKS whose expected values were worked out by hand or come
// from another construction of the same value, so they do not depend on a second run of the
// implementation agreeing with the first. Every test here PASSES on base 31f50a61.

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

const (
	rvStepDelete uint8 = iota
	rvStepDestroy
	rvStepSpawn
)

type rvStep struct {
	Kind uint8
	E    cardinal.Entity
}

type rvScript struct{ Steps cardinal.List[rvStep] }

type rvSpawned struct{ E cardinal.Entity }

type rvScriptSystem struct {
	Cmds cardinal.Cmds[rvScript]
	HP   cardinal.Write[rvHP]
	Ents cardinal.Entities
	Out  cardinal.Emit[rvSpawned]
}

func (s rvScriptSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[rvScript]) error {
		for step := range c.Body.Steps.Values() {
			switch step.Kind {
			case rvStepDelete:
				s.HP.Delete(step.E)
			case rvStepDestroy:
				s.Ents.Destroy(step.E)
			case rvStepSpawn:
				e := s.Ents.Spawn("p:new")
				s.HP.Set(e, rvHP{V: 100})
				s.Out.Send(rvSpawned{E: e})
			}
		}

		return nil
	})
}

// TestReviewCheck_CompactionAndSlotReuseOrderByHand pins dense order and entity IDs to values
// worked out by hand from the plan, not from another run of the implementation: "Compact
// tombstoned rows by swap-remove in tombstone order", then free the slots; "An ID is never reused
// inside a tick"; a freed slot comes back one generation later. The order in which freed slots are
// reused is the one view.go documents: the last entry of the free list is the next one taken.
func TestReviewCheck_CompactionAndSlotReuseOrderByHand(t *testing.T) {
	t.Parallel()

	s := rvShard(t, cardinal.Module("rv",
		cardinal.Component[rvHP](),
		cardinal.Command[rvScript](),
		cardinal.Event[rvSpawned](),
		cardinal.System[rvScriptSystem](),
	))

	var e [6]cardinal.Entity
	for i := range e {
		e[i] = rvSpawn(t, s, "p:a", rvHP{V: int64(i)})
		require.Equal(t, rvEnt(uint32(i), 1), e[i])
	}

	run := func(steps ...rvStep) (cardinal.ChangeSet, []cardinal.Entity) {
		res, err := s.Tick(rvInputs(rvScript{Steps: cardinal.ListOf(steps...)}))
		require.NoError(t, err)
		require.Equal(t, []cardinal.ReplyCode{cardinal.CodeOK}, rvCodes(res))
		require.Equal(t, s.Digest(), s.RecomputeDigest())

		var spawned []cardinal.Entity
		for _, ev := range cardinal.EventsOf[rvSpawned](res.Changes) {
			spawned = append(spawned, ev.E)
		}

		return res.Changes, spawned
	}

	dense := func() []cardinal.Entity { return slices.Clone(s.View().Table(0).Entities()) }
	del := func(e cardinal.Entity) rvStep { return rvStep{Kind: rvStepDelete, E: e} }
	destroy := func(e cardinal.Entity) rvStep { return rvStep{Kind: rvStepDestroy, E: e} }
	spawn := rvStep{Kind: rvStepSpawn}

	// [e0 e1 e2 e3 e4 e5], delete e1, e4, e0 in that order:
	//   e1 out, last (e5) takes its place: [e0 e5 e2 e3 e4]
	//   e4 out, it is last:                [e0 e5 e2 e3]
	//   e0 out, last (e3) takes its place: [e3 e5 e2]
	cs, _ := run(del(e[1]), del(e[4]), del(e[0]))
	assert.Equal(t, []cardinal.Entity{e[3], e[5], e[2]}, dense())
	require.Len(t, cs.Tables, 1)
	assert.ElementsMatch(t, []cardinal.Entity{e[1], e[4], e[0]}, cs.Tables[0].Deleted)
	assert.Empty(t, cs.Destroyed, "deleting a row does not destroy its entity")
	assert.Empty(t, s.View().FreeList())

	// Destroy e2, e5, e3 and spawn once, all in one tick. No slot is free yet, so the spawn takes a
	// new slot, 6. During the tick the table is [e3 e5 e2 n6]; the rows go in destroy order:
	//   e2 out, last (n6) takes its place: [e3 e5 n6]
	//   e5 out, last (n6) takes its place: [e3 n6]
	//   e3 out, last (n6) takes its place: [n6]
	// and the slots are freed in destroy order: free list [2 5 3].
	cs, spawned := run(destroy(e[2]), destroy(e[5]), spawn, destroy(e[3]))
	n6 := rvEnt(6, 1)
	assert.Equal(t, []cardinal.Entity{n6}, spawned, "an ID freed in this tick is not reused in it")
	assert.Equal(t, []cardinal.Entity{n6}, dense())
	assert.Equal(t, []uint32{2, 5, 3}, s.View().FreeList())
	assert.Equal(t, []cardinal.Entity{n6}, cs.Spawned)
	assert.ElementsMatch(t, []cardinal.Entity{e[2], e[5], e[3]}, cs.Destroyed)

	for _, old := range []cardinal.Entity{e[2], e[5], e[3]} {
		assert.False(t, s.Alive(old))
		assert.Equal(t, uint32(2), s.View().EntitySlot(int(old.Index())).Generation)
	}

	// Four spawns: the free list from its end, one generation on, then a new slot.
	_, spawned = run(spawn, spawn, spawn, spawn)
	assert.Equal(t, []cardinal.Entity{rvEnt(3, 2), rvEnt(5, 2), rvEnt(2, 2), rvEnt(7, 1)}, spawned)
	assert.Empty(t, s.View().FreeList())
	assert.Equal(t, []cardinal.Entity{n6, rvEnt(3, 2), rvEnt(5, 2), rvEnt(2, 2), rvEnt(7, 1)}, dense())

	// Destroy 5v2, spawn (a new slot, 8), and destroy that one too, in one tick. The entity that
	// lived and died inside the tick is reported nowhere, and its slot still moves on a generation.
	// [n6 3v2 5v2 2v2 7v1 8v1]: 5v2 out, last (8v1) in: [n6 3v2 8v1 2v2 7v1]; 8v1 out, last (7v1) in.
	cs, spawned = run(destroy(rvEnt(5, 2)), spawn, destroy(rvEnt(8, 1)))
	assert.Equal(t, []cardinal.Entity{rvEnt(8, 1)}, spawned)
	assert.Empty(t, cs.Spawned)
	assert.Equal(t, []cardinal.Entity{rvEnt(5, 2)}, cs.Destroyed)
	assert.Equal(t, []uint32{5, 8}, s.View().FreeList())
	require.Len(t, cs.Tables, 1)
	assert.Empty(t, cs.Tables[0].Inserted)
	assert.Equal(t, []cardinal.Entity{rvEnt(5, 2)}, cs.Tables[0].Deleted)
	assert.Equal(t, []cardinal.Entity{n6, rvEnt(3, 2), rvEnt(7, 1), rvEnt(2, 2)}, dense())

	_, spawned = run(spawn, spawn)
	assert.Equal(t, []cardinal.Entity{rvEnt(8, 2), rvEnt(5, 3)}, spawned)
}

type rvOrphan struct{ N int }

// TestReviewCheck_ExternalSignalWithNoReaderIsAccepted records current behaviour the review lists
// as an observation, not a defect: the startup checks look at Send and Recv handles only, so an
// External signal that no system receives passes NewShard, and a host input of it is replied to
// with "ok" and dropped.
func TestReviewCheck_ExternalSignalWithNoReaderIsAccepted(t *testing.T) {
	t.Parallel()

	s, err := cardinal.NewShard(cardinal.ShardOptions{},
		cardinal.Module("rv", cardinal.Signal[rvOrphan](cardinal.External)))
	require.NoError(t, err)

	res, err := s.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: cardinal.HostIdentity, Seq: 1, Body: rvOrphan{N: 1}},
	}})
	require.NoError(t, err)
	assert.Equal(t, []cardinal.ReplyCode{cardinal.CodeOK}, rvCodes(res))
}

type rvBytes struct {
	B cardinal.List[int8]
	W cardinal.List[uint64]
	M cardinal.Map[uint32, int8]
}

type rvPutBytes struct {
	Target cardinal.Entity
	V      rvBytes
}

type rvPutBytesSystem struct {
	Cmds cardinal.Cmds[rvPutBytes]
	T    cardinal.Write[rvBytes]
}

func (s rvPutBytesSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[rvPutBytes]) error {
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

// TestReviewCheck_ShrunkCollectionsAreCanonical: the core walks List and Map storage node by node
// and assumes two collections with the same contents have the same shape. A collection shrunk one
// element at a time from 2,200, across every leaf and level boundary, must compare equal to one
// built fresh at that size and have the same digest. Elements one byte wide would hash differently
// if the leaves were cut at other places.
func TestReviewCheck_ShrunkCollectionsAreCanonical(t *testing.T) {
	t.Parallel()

	mod := cardinal.Module("rv",
		cardinal.Component[rvBytes](), cardinal.Command[rvPutBytes](), cardinal.System[rvPutBytesSystem]())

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

		res, err := a.Tick(rvInputs(rvPutBytes{Target: e, V: shrunk}))
		require.NoError(t, err)
		assert.Empty(t, res.Changes.Tables, "n=%d: equal contents reported as a change", n)
	}
}
