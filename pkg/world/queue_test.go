package world_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
)

type qJob struct {
	ID   int64
	Note string
}

// qTrace records, tick by tick, what the draining system took.
type qTrace struct {
	Took world.List[int64]
}

// qPlan tells the three systems what to do this tick.
type qPlan struct {
	// Early and Late are pushed by the systems scheduled before and after the drainer; Self by the
	// drainer itself, before it drains.
	Early, Self, Late world.List[int64]
	// Take is how many items the drainer takes: none without calling All, some by leaving the loop,
	// or, when negative, everything.
	Take int
	// Again makes the drainer call All a second time and take one more.
	Again bool
}

type qEarly struct {
	Plan world.Recv[qPlan]
	Jobs world.Push[qJob]
}

func (s qEarly) Run(world.Tick) {
	for plan := range s.Plan.All() {
		for id := range plan.Early.Values() {
			s.Jobs.Push(qJob{ID: id, Note: "early"})
		}
	}
}

type qWorker struct {
	Plan  world.Recv[qPlan]
	Jobs  world.Drain[qJob]
	Self  world.Push[qJob]
	Trace world.WriteSingleton[qTrace]
}

func (s qWorker) Run(world.Tick) {
	var took world.List[int64]

	for plan := range s.Plan.All() {
		for id := range plan.Self.Values() {
			s.Self.Push(qJob{ID: id, Note: "self"})
		}

		if plan.Take == 0 {
			continue
		}

		for job := range s.Jobs.All() {
			took.Append(job.ID)

			if took.Len() == plan.Take {
				break
			}
		}

		if plan.Again {
			for job := range s.Jobs.All() {
				took.Append(job.ID)
				break
			}
		}
	}

	s.Trace.Set(qTrace{Took: took})
}

type qLate struct {
	Plan world.Recv[qPlan]
	Jobs world.Push[qJob]
}

func (s qLate) Run(world.Tick) {
	for plan := range s.Plan.All() {
		for id := range plan.Late.Values() {
			s.Jobs.Push(qJob{ID: id, Note: "late"})
		}
	}
}

func queueModule(opts ...world.Option) world.ModuleDef {
	return world.Module("q",
		world.Queue[qJob](opts...),
		world.Singleton[qTrace](),
		world.Signal[qPlan](world.External),
		world.System[qEarly](),
		world.System[qWorker](),
		world.System[qLate](),
	)
}

func queuedIDs(s *world.World) []int64 {
	var out []int64
	for _, job := range world.QueueItems[qJob](s) {
		out = append(out, job.ID)
	}

	return out
}

// TestQueueOrderAndConsumption pins when a pushed item reaches the draining system, and what is
// left queued when the drainer does not take everything.
func TestQueueOrderAndConsumption(t *testing.T) {
	t.Parallel()

	shard, err := world.NewWithOptions(world.Options{}, queueModule())
	require.NoError(t, err)

	tick := func(plan qPlan) ([]int64, world.QueueChange) {
		t.Helper()

		var change world.QueueChange

		res, tickErr := shard.Tick(
			world.TickInput{Inputs: []world.Input{{Sender: world.HostIdentity, Body: plan}}},
		)
		require.NoError(t, tickErr)
		require.Equal(t, shard.Digest(), shard.RecomputeDigest())

		trace, _ := world.GetSingleton[qTrace](shard)

		if len(res.Changes.Queues) == 1 {
			change = res.Changes.Queues[0]
			require.Equal(t, "q.qJob", change.Name)
			require.Equal(t, world.KindQueue, change.Entry.Kind)
		} else {
			require.Empty(t, res.Changes.Queues)
		}

		return slices.Collect(trace.Took.Values()), change
	}

	ids := world.ListOf[int64]

	// A push by a system scheduled before the drainer is seen the same tick. One by the drainer
	// itself, or by a system scheduled after it, waits for the next tick. It is not lost.
	took, change := tick(qPlan{Early: ids(1, 2), Self: ids(3), Late: ids(4), Take: -1})
	assert.Equal(t, []int64{1, 2}, took)
	assert.Equal(t, []int64{3, 4}, queuedIDs(shard))
	assert.Equal(t, 0, change.Popped, "1 and 2 came and went inside the tick")
	require.Equal(t, 2, change.Pushed)
	assert.Equal(t, qJob{ID: 3, Note: "self"}, *(*qJob)(change.At(0)))
	assert.Equal(t, qJob{ID: 4, Note: "late"}, *(*qJob)(change.At(1)))
	assert.Panics(t, func() { change.At(2) })

	// A drainer that does not call All takes nothing: the backlog waits, in order.
	took, change = tick(qPlan{Early: ids(5)})
	assert.Empty(t, took)
	assert.Equal(t, []int64{3, 4, 5}, queuedIDs(shard))
	assert.Equal(t, 0, change.Popped)
	assert.Equal(t, 1, change.Pushed)

	// One that leaves the loop early takes what it was given and no more. A second All goes on
	// from there.
	took, change = tick(qPlan{Early: ids(6), Take: 1, Again: true})
	assert.Equal(t, []int64{3, 4}, took)
	assert.Equal(t, []int64{5, 6}, queuedIDs(shard))
	assert.Equal(t, 2, change.Popped)
	assert.Equal(t, 1, change.Pushed)

	// Taking more than the tick started with: the old items are popped, the transient one is in
	// neither count.
	took, change = tick(qPlan{Early: ids(7), Late: ids(8), Take: -1})
	assert.Equal(t, []int64{5, 6, 7}, took)
	assert.Equal(t, []int64{8}, queuedIDs(shard))
	assert.Equal(t, 2, change.Popped)
	assert.Equal(t, 1, change.Pushed)
	assert.Equal(t, int64(8), (*qJob)(change.At(0)).ID)

	// A quiet tick reports no queue.
	took, change = tick(qPlan{})
	assert.Empty(t, took)
	assert.Zero(t, change)
}

// TestQueueOutOfTick covers PushQueue, QueueItems and a queue's place in the schema and the view.
func TestQueueOutOfTick(t *testing.T) {
	t.Parallel()

	shard, err := world.NewWithOptions(world.Options{}, queueModule(world.PerWorld))
	require.NoError(t, err)

	empty := shard.Digest()

	require.NoError(t, world.PushQueue(shard, qJob{ID: 1, Note: "a"}))
	require.NoError(t, world.PushQueue(shard, qJob{ID: 2, Note: "b"}))
	require.ErrorIs(t, world.PushQueue(shard, qTrace{}), world.ErrUnregisteredQueue)
	assert.Nil(t, world.QueueItems[qTrace](shard))
	assert.Equal(t, []qJob{{ID: 1, Note: "a"}, {ID: 2, Note: "b"}}, world.QueueItems[qJob](shard))
	assert.NotEqual(t, empty, shard.Digest())
	assert.Equal(t, shard.Digest(), shard.RecomputeDigest())

	var entry world.SchemaEntry

	for _, e := range shard.Schema() {
		if e.Name == "q.qJob" {
			entry = e
		}
	}

	assert.Equal(t, world.KindQueue, entry.Kind)
	assert.True(t, entry.PerWorld)

	view := shard.View()
	require.Equal(t, 1, view.Queues())
	assert.Equal(t, 2, view.Queue(0).Len())
	assert.Equal(t, "b", (*qJob)(view.Queue(0).Item(1)).Note)

	_, found := view.QueueByName("q.nope")
	assert.False(t, found)

	// A queue that was filled and drained is the queue that was never filled: the digest follows
	// what is queued, not how it got there. The second tick overwrites what the drainer recorded.
	checkpoint := shard.Checkpoint()
	twin, err := world.NewWithOptions(world.Options{}, queueModule(world.PerWorld))
	require.NoError(t, err)

	for _, s := range []*world.World{shard, twin} {
		_, err = s.Tick(
			world.TickInput{Inputs: []world.Input{{Sender: world.HostIdentity, Body: qPlan{Take: -1}}}},
		)
		require.NoError(t, err)

		_, err = s.Tick(world.TickInput{})
		require.NoError(t, err)
	}

	assert.Empty(t, world.QueueItems[qJob](shard))
	assert.Equal(t, twin.Digest(), shard.Digest())

	// A checkpoint holds the queue.
	require.NoError(t, shard.Restore(checkpoint))
	assert.Len(t, world.QueueItems[qJob](shard), 2)
	assert.Equal(t, checkpoint.Digest(), shard.RecomputeDigest())
}

type qTwin struct {
	Jobs world.Drain[qJob]
}

func (qTwin) Run(world.Tick) {}

type qOther struct {
	Jobs world.Drain[qJob]
}

func (qOther) Run(world.Tick) {}

type qPushOnly struct {
	Jobs world.Push[qJob]
}

func (qPushOnly) Run(world.Tick) {}

// TestQueueStartupChecks: a queue has exactly one draining system, known when the shard is built.
func TestQueueStartupChecks(t *testing.T) {
	t.Parallel()

	build := func(parts ...world.Part) error {
		_, err := world.NewWithOptions(world.Options{}, world.Module("q", parts...))
		return err
	}

	require.NoError(t, build(world.Queue[qJob](), world.System[qPushOnly](), world.System[qTwin]()))

	err := build(world.Queue[qJob](), world.System[qPushOnly]())
	require.ErrorIs(t, err, world.ErrQueueWithoutDrainer)
	require.ErrorContains(t, err, "q.qJob")

	err = build(world.Queue[qJob](), world.System[qTwin](), world.System[qOther]())
	require.ErrorIs(t, err, world.ErrDuplicateQueueDrainer)
	require.ErrorContains(t, err, "q.qOther")

	require.ErrorIs(t, build(world.System[qPushOnly]()), world.ErrUndeclaredType)
	require.ErrorIs(t, build(world.System[qTwin]()), world.ErrUndeclaredType)
	require.ErrorIs(t, build(world.Queue[qJob](), world.Queue[qJob](), world.System[qTwin]()),
		world.ErrDuplicateType)

	// An Init system may fill a queue. It may not drain one: nothing would run it again.
	require.NoError(t, build(world.Queue[qJob](), world.Init[qPushOnly](), world.System[qTwin]()))
	require.ErrorIs(t, build(world.Queue[qJob](), world.Init[qTwin]()), world.ErrInvalidSystem)

	// Options that mean nothing for a queue are refused.
	require.ErrorIs(
		t,
		build(world.Queue[qJob](world.Public), world.System[qTwin]()),
		world.ErrInvalidOption,
	)
	require.ErrorIs(t, build(world.Queue[*qJob](), world.System[qTwin]()), world.ErrInvalidType)
}

// TestQueueRollback: a rejected command puts back what it drained and loses what it pushed, and so
// does a tick that aborts. The harness checks each step against the model.
func TestQueueRollback(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)

	// The Init system queued one job. Three more, and two in the shard's own queue.
	_, err := h.run(t, h.d.build(fzSpec{pre: []fzOp{
		fzPush(0, 1), fzPush(0, 2), fzPush(0, 3), fzPush(1, 10), fzPush(1, 11),
	}}), true)
	require.NoError(t, err)

	jobs := func() []fzJob { return world.QueueItems[fzJob](h.first) }
	require.Equal(t, []fzJob{{V: fzInitJob}, {V: 1}, {V: 2}, {V: 3}}, jobs())

	res, err := h.run(t, h.d.build(fzSpec{
		pre2: []fzOp{fzDrain(0, 1)},
		cmds2: []fzCmdSpec{
			fzReject(fzDrain(0, 2), fzPush(0, 4), fzDrain(1, 9)),
			fzAccept(fzDrain(0, 1), fzPush(0, 5), fzDrain(1, 0)),
			fzOutcome(outcomeError, fzDrain(0, 9), fzDrain(1, 1)),
		},
	}), true)
	require.NoError(t, err)

	assert.Equal(t, []fzJob{{V: 2}, {V: 3}, {V: 5}}, jobs())
	assert.Equal(t, []fzShardJob{{V: 10}, {V: 11}}, world.QueueItems[fzShardJob](h.first))
	require.Len(t, res.Changes.Queues, 1, "the shard's queue ended the tick as it started")
	assert.Equal(t, 2, res.Changes.Queues[0].Popped)
	assert.Equal(t, 1, res.Changes.Queues[0].Pushed)

	step := h.d.build(fzSpec{
		pre:   []fzOp{fzPush(0, 6)},
		pre2:  []fzOp{fzDrain(0, 2), fzDrain(1, 1)},
		cmds2: []fzCmdSpec{fzAccept(fzDrain(0, 9), fzPanic())},
	})
	require.True(t, step.abort)

	_, err = h.run(t, step, false)
	require.ErrorIs(t, err, world.ErrTickAborted)
	assert.Equal(t, []fzJob{{V: 2}, {V: 3}, {V: 5}}, jobs())

	h.finish(t)
}
