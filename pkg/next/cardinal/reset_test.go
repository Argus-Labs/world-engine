package cardinal_test

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// transplant is a state source made of two shards: the run's state comes from one, and what a
// reset keeps comes from the other. What a reset keeps is the PerShard singletons and queues, and
// the tick number, which only ever goes up.
type transplant struct {
	cardinal.StateView

	kept cardinal.StateView
	tick cardinal.TickNum
}

func (s transplant) Tick() cardinal.TickNum { return s.tick }

func (s transplant) LoadSingleton(entry *cardinal.SchemaEntry, into *cardinal.SingletonLoader) error {
	if entry.PerShard {
		return s.kept.LoadSingleton(entry, into)
	}

	return s.StateView.LoadSingleton(entry, into)
}

func (s transplant) LoadQueue(entry *cardinal.SchemaEntry, into *cardinal.QueueLoader) error {
	if entry.PerShard {
		return s.kept.LoadQueue(entry, into)
	}

	return s.StateView.LoadQueue(entry, into)
}

// TestResetEqualsFreshShard: a shard that has run a long history, reset, and run its Init systems
// again holds the state of a shard that was just built, bit for bit: the same digest. The digest
// covers every entity slot with its generation, the free list, the spawn counter, every row, every
// singleton and every queue, so nothing of the old run is left: no slot, no generation, no ID.
//
// Two things are not the run's and are carried over from the shard that reset to the new one
// before comparing: the PerShard singletons and queues, which are declared to outlive a reset, and
// the tick number, which a reset does not rewind. The control at the end shows the comparison
// would fail without them, so they are really there.
func TestResetEqualsFreshShard(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(3, 5))
	data := make([]byte, 4096)

	for i := range data {
		data[i] = byte(rng.Uint32())
	}

	// A history: a population with families under two owners, then ticks of everything the fuzz
	// driver knows, some of which abort, reject commands or reset the run.
	h := newFzHarness(t, data)
	h.families = true
	h.prefill(t, 40)

	for range 30 {
		h.setupEdits(t)
		_, _ = h.run(t, h.d.tick(), false)
	}

	// The history may itself have reset the run, so the entities the next ticks name are spawned
	// after it.
	e := h.prefill(t, 44)

	// The state a reset has to cope with: slots on the free list with their generations bumped,
	// children, a queue with a backlog that this tick takes part of, and state of the shard's own.
	_, err := h.run(t, h.d.build(fzSpec{pre: []fzOp{
		fzDestroy(e[2]), fzDestroy(e[9]), fzSpawn(), fzSpawnChild(e[0]),
		fzPush(0, 1), fzPush(0, 2), fzPush(0, 3), fzPush(1, 21), fzPush(1, 22), fzKeepSet(64),
	}}), false)
	require.NoError(t, err)

	old := h.first.View()
	require.NotEmpty(t, old.FreeList())
	require.Greater(t, old.EntitySlots(), 40)

	res, err := h.run(t, h.d.build(fzSpec{
		pre:  []fzOp{fzSpawn(), fzSetA(e[1], 5), fzPush(0, 4), fzResetRun(), fzPush(1, 23), fzStateSet(9)},
		pre2: []fzOp{fzDrain(0, 2), fzDrain(1, 1)},
	}), true)
	require.NoError(t, err)
	require.True(t, res.Changes.Reset)

	// Nothing of the run is left, and what belongs to the shard is.
	wiped := h.first.View()
	assert.True(t, wiped.InitPending())
	assert.Zero(t, wiped.EntitySlots())
	assert.Empty(t, wiped.FreeList())
	assert.Zero(t, wiped.SpawnSeq())

	for i := range wiped.Tables() {
		assert.Zero(t, wiped.Table(i).Len())
	}

	assert.Empty(t, cardinal.QueueItems[fzJob](h.first))

	shardJobs := cardinal.QueueItems[fzShardJob](h.first)
	require.GreaterOrEqual(t, len(shardJobs), 2)
	assert.Equal(t, []fzShardJob{{V: 22}, {V: 23}}, shardJobs[len(shardJobs)-2:], "the shard's queue kept its backlog")

	state, _ := cardinal.GetSingleton[fzState](h.first)
	assert.Zero(t, state.N)
	assert.Zero(t, state.Log.Len())

	keep, _ := cardinal.GetSingleton[fzKeep](h.first)
	assert.Equal(t, int64(64), keep.N)

	// The next tick starts with the Init system, in both of the harness's shards and in the model.
	res, err = h.run(t, h.d.build(fzSpec{}), true)
	require.NoError(t, err)
	require.False(t, res.Changes.Reset)
	require.False(t, h.first.View().InitPending())
	assert.Equal(t, []cardinal.Entity{ent(0, 1), ent(1, 1)}, res.Changes.Spawned, "entity IDs start again")

	h.finish(t)

	// A shard that was just built, given what the old one keeps.
	fresh := func(kept cardinal.StateView) *cardinal.Shard {
		t.Helper()

		donor, buildErr := cardinal.NewShard(cardinal.ShardOptions{}, fuzzModule())
		require.NoError(t, buildErr)

		shard, buildErr := cardinal.NewShard(cardinal.ShardOptions{}, fuzzModule())
		require.NoError(t, buildErr)
		require.NoError(t, shard.Load(transplant{StateView: donor.View(), kept: kept, tick: h.first.TickNum()}))
		require.Equal(t, shard.Digest(), shard.RecomputeDigest())

		return shard
	}

	reset, built := h.first, fresh(h.first.View())
	require.Equal(t, built.Digest(), reset.Digest(), "a reset shard is not the shard that was just built")
	require.Equal(t, snapshotOf(t, built), snapshotOf(t, reset))

	// Control: without the PerShard state the two differ, so the comparison above does include it.
	bare, err := cardinal.NewShard(cardinal.ShardOptions{}, fuzzModule())
	require.NoError(t, err)
	require.NotEqual(t, fresh(bare.View()).Digest(), reset.Digest())

	// The two run on in step: the same IDs for new entities, the same digests.
	for round := range 5 {
		for _, s := range []*cardinal.Shard{reset, built} {
			parent, spawnErr := s.Spawn(fzOwner2, fzA{V: int64(round)})
			require.NoError(t, spawnErr)

			_, spawnErr = s.SpawnChild(parent, bValue(int64(round)))
			require.NoError(t, spawnErr)

			if round%2 == 1 {
				s.Destroy(parent)
			}

			_, tickErr := s.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
				{
					Sender: cardinal.HostIdentity,
					Body:   fzPre{Ops: cardinal.ListOf(fzSetA(ent(0, 1), 3), fzSetB(ent(1, 1), 2))},
				},
				{
					Sender: cardinal.HostIdentity,
					Body:   &fzPre2{Ops: cardinal.ListOf(fzPush(0, 8), fzPush(1, 9), fzStateSet(4))},
				},
			}})
			require.NoError(t, tickErr)
		}

		require.Equal(t, built.Digest(), reset.Digest(), "round %d", round)
	}

	require.Equal(t, snapshotOf(t, built), snapshotOf(t, reset))
}

// TestResetChangeSet pins what a tick that resets the run reports, and what the tick after it
// does.
func TestResetChangeSet(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)
	e := h.prefill(t, 6)
	born := h.nextSpawns(1)[0]

	alive := []cardinal.Entity{ent(0, 1), ent(1, 1)} // the Init system's two
	alive = append(alive, e...)

	res, err := h.run(t, h.d.build(fzSpec{
		pre: []fzOp{
			fzSetA(e[1], 50), fzSpawn(), fzSetA(born, 1), fzDestroy(e[2]), fzUrgentA(e[4]),
			fzPush(0, 1), fzPush(1, 2), fzKeepSet(3), fzEmit(e[1], 4), fzSignal(5),
		},
		cmds: []fzCmdSpec{fzAccept(fzResetRun()), fzAccept(fzSetA(e[4], 6), fzStateSet(7))},
	}), true)
	require.NoError(t, err)

	cs := res.Changes
	assert.True(t, cs.Reset)
	assert.Equal(t, alive, cs.Destroyed, "every entity that was alive when the tick started")
	assert.Empty(t, cs.Spawned, "the one spawned this tick never existed outside it")

	a := changeOf(res, "fz.fzA")
	assert.Equal(t, []cardinal.Entity{ent(0, 1), e[1], e[2], e[4], e[5]}, a.Deleted, "every row the table started with")
	assert.Empty(t, a.Inserted)
	assert.Empty(t, a.Updated)
	assert.Empty(t, a.Urgent)

	// fzState held the Init system's value and is zero again; fzSigLog was empty and is empty; the
	// shard's own singleton changed and kept the change.
	assert.Equal(t, []string{"fz.fzState", "fz.fzKeep"}, changedSingletons(res))

	require.Len(t, cs.Queues, 2)
	assert.Equal(t, "fz.fzJob", cs.Queues[0].Name)
	assert.Equal(t, 1, cs.Queues[0].Popped, "the job the Init system queued is gone")
	assert.Equal(t, 0, cs.Queues[0].Pushed)
	assert.Equal(t, "fz.fzShardJob", cs.Queues[1].Name)
	assert.Equal(t, 1, cs.Queues[1].Pushed)

	assert.Equal(t, []fzEv{{V: 4, E: e[1]}}, cardinal.EventsOf[fzEv](cs), "the tick's events still go out")
	require.Len(t, res.Replies, 3)
	assert.True(t, res.Replies[1].OK())
	assert.True(t, res.Replies[2].OK(), "the rest of the tick runs as usual")

	// An edit from outside between the two ticks does not cancel the Init run.
	h.setupEdit(t, 0, 0, 12)
	h.d.m.commitSetup()
	h.check(t)
	require.True(t, h.first.View().InitPending())

	res, err = h.run(t, h.d.build(fzSpec{}), true)
	require.NoError(t, err)

	keep, _ := cardinal.GetSingleton[fzKeep](h.first)
	assert.Equal(t, fzKeep{N: 3, Inits: 2}, keep)
	assert.Equal(t, []cardinal.Entity{ent(1, 1), ent(2, 1)}, res.Changes.Spawned, "after the one spawned from outside")
	assert.Equal(t, []string{"fz.fzState", "fz.fzKeep"}, changedSingletons(res))
	assert.Equal(t, []fzJob{{V: fzInitJob}}, cardinal.QueueItems[fzJob](h.first))

	h.finish(t)
}

// TestResetWithdrawn: a reset requested by a command that is then rejected, or in a tick that then
// aborts, does not happen.
func TestResetWithdrawn(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)
	e := h.prefill(t, 6)

	res, err := h.run(t, h.d.build(fzSpec{
		cmds:  []fzCmdSpec{fzReject(fzSetA(e[1], 9), fzResetRun()), fzAccept(fzSetA(e[2], 8))},
		cmds2: []fzCmdSpec{fzOutcome(outcomeError, fzResetRun())},
	}), true)
	require.NoError(t, err)
	assert.False(t, res.Changes.Reset)
	assert.Empty(t, res.Changes.Destroyed)
	assert.True(t, h.first.Alive(e[0]))

	step := h.d.build(fzSpec{pre: []fzOp{fzResetRun()}, post: []fzOp{fzPanic()}})
	require.True(t, step.abort)

	_, err = h.run(t, step, false)
	require.ErrorIs(t, err, cardinal.ErrTickAborted)

	res, err = h.run(t, h.d.build(fzSpec{pre: []fzOp{fzSetA(e[3], 7)}}), false)
	require.NoError(t, err)
	assert.False(t, res.Changes.Reset, "the aborted tick's request did not carry over")
	assert.True(t, h.first.Alive(e[0]))

	// A reset in a tick that started with the Init run pending resets again.
	for range 2 {
		res, err = h.run(t, h.d.build(fzSpec{cmds2: []fzCmdSpec{fzAccept(fzResetRun())}}), true)
		require.NoError(t, err)
		assert.True(t, res.Changes.Reset)
	}

	keep, _ := cardinal.GetSingleton[fzKeep](h.first)
	assert.Equal(t, int64(2), keep.Inits, "at genesis and in the second resetting tick")

	h.finish(t)
}

type resetInit struct {
	Reset cardinal.Reset
}

func (resetInit) Run(cardinal.Tick) {}

func TestResetInTheSchedule(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, fuzzModule())
	require.NoError(t, err)

	schedule := shard.Schedule()
	i := slices.IndexFunc(schedule, func(sys cardinal.ScheduledSystem) bool { return sys.Name == "fz.fzSecond" })
	require.GreaterOrEqual(t, i, 0)
	assert.True(t, schedule[i].Reset)
	assert.Equal(t, []string{"fz.fzJob", "fz.fzShardJob"}, schedule[i].Pushes)
	assert.Equal(t, []string{"fz.fzJob", "fz.fzShardJob"}, schedule[i].Drains)
	assert.False(t, schedule[len(schedule)-1].Reset)

	// An Init system builds a run; it cannot end one.
	_, err = cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("m", cardinal.Init[resetInit]()))
	require.ErrorIs(t, err, cardinal.ErrInvalidSystem)
}
