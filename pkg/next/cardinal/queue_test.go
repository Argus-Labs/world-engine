package cardinal_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

type qJob struct {
	ID   int64
	Note string
}

// qTrace records, tick by tick, what the draining system took.
type qTrace struct {
	Took cardinal.List[int64]
}

// qPlan tells the three systems what to do this tick.
type qPlan struct {
	// Early and Late are pushed by the systems scheduled before and after the drainer; Self by the
	// drainer itself, before it drains.
	Early, Self, Late cardinal.List[int64]
	// Take is how many items the drainer takes: none without calling All, some by leaving the loop,
	// or, when negative, everything.
	Take int
	// Again makes the drainer call All a second time and take one more.
	Again bool
}

type qEarly struct {
	Plan cardinal.Recv[qPlan]
	Jobs cardinal.Push[qJob]
}

func (s qEarly) Run(cardinal.Tick) {
	for plan := range s.Plan.All() {
		for id := range plan.Early.Values() {
			s.Jobs.Push(qJob{ID: id, Note: "early"})
		}
	}
}

type qWorker struct {
	Plan  cardinal.Recv[qPlan]
	Jobs  cardinal.Drain[qJob]
	Self  cardinal.Push[qJob]
	Trace cardinal.WriteSingleton[qTrace]
}

func (s qWorker) Run(cardinal.Tick) {
	var took cardinal.List[int64]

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
	Plan cardinal.Recv[qPlan]
	Jobs cardinal.Push[qJob]
}

func (s qLate) Run(cardinal.Tick) {
	for plan := range s.Plan.All() {
		for id := range plan.Late.Values() {
			s.Jobs.Push(qJob{ID: id, Note: "late"})
		}
	}
}

func queueModule(opts ...cardinal.Option) cardinal.ModuleDef {
	return cardinal.Module("q",
		cardinal.Queue[qJob](opts...),
		cardinal.Singleton[qTrace](),
		cardinal.Signal[qPlan](cardinal.External),
		cardinal.System[qEarly](),
		cardinal.System[qWorker](),
		cardinal.System[qLate](),
	)
}

func queuedIDs(s *cardinal.Shard) []int64 {
	var out []int64
	for _, job := range cardinal.QueueItems[qJob](s) {
		out = append(out, job.ID)
	}

	return out
}

// TestQueueOrderAndConsumption pins when a pushed item reaches the draining system, and what is
// left queued when the drainer does not take everything.
func TestQueueOrderAndConsumption(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, queueModule())
	require.NoError(t, err)

	tick := func(plan qPlan) ([]int64, cardinal.QueueChange) {
		t.Helper()

		var change cardinal.QueueChange

		res, tickErr := shard.Tick(
			cardinal.TickInput{Inputs: []cardinal.Input{{Sender: cardinal.HostIdentity, Body: plan}}},
		)
		require.NoError(t, tickErr)
		require.Equal(t, shard.Digest(), shard.RecomputeDigest())

		trace, _ := cardinal.GetSingleton[qTrace](shard)

		if len(res.Changes.Queues) == 1 {
			change = res.Changes.Queues[0]
			require.Equal(t, "q.qJob", change.Name)
			require.Equal(t, cardinal.KindQueue, change.Entry.Kind)
		} else {
			require.Empty(t, res.Changes.Queues)
		}

		return slices.Collect(trace.Took.Values()), change
	}

	ids := cardinal.ListOf[int64]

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

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, queueModule(cardinal.PerShard))
	require.NoError(t, err)

	empty := shard.Digest()

	require.NoError(t, cardinal.PushQueue(shard, qJob{ID: 1, Note: "a"}))
	require.NoError(t, cardinal.PushQueue(shard, qJob{ID: 2, Note: "b"}))
	require.ErrorIs(t, cardinal.PushQueue(shard, qTrace{}), cardinal.ErrUnregisteredQueue)
	assert.Nil(t, cardinal.QueueItems[qTrace](shard))
	assert.Equal(t, []qJob{{ID: 1, Note: "a"}, {ID: 2, Note: "b"}}, cardinal.QueueItems[qJob](shard))
	assert.NotEqual(t, empty, shard.Digest())
	assert.Equal(t, shard.Digest(), shard.RecomputeDigest())

	var entry cardinal.SchemaEntry

	for _, e := range shard.Schema() {
		if e.Name == "q.qJob" {
			entry = e
		}
	}

	assert.Equal(t, cardinal.KindQueue, entry.Kind)
	assert.True(t, entry.PerShard)

	view := shard.View()
	require.Equal(t, 1, view.Queues())
	assert.Equal(t, 2, view.Queue(0).Len())
	assert.Equal(t, "b", (*qJob)(view.Queue(0).Item(1)).Note)

	_, found := view.QueueByName("q.nope")
	assert.False(t, found)

	// A queue that was filled and drained is the queue that was never filled: the digest follows
	// what is queued, not how it got there. The second tick overwrites what the drainer recorded.
	checkpoint := shard.Checkpoint()
	twin, err := cardinal.NewShard(cardinal.ShardOptions{}, queueModule(cardinal.PerShard))
	require.NoError(t, err)

	for _, s := range []*cardinal.Shard{shard, twin} {
		_, err = s.Tick(
			cardinal.TickInput{Inputs: []cardinal.Input{{Sender: cardinal.HostIdentity, Body: qPlan{Take: -1}}}},
		)
		require.NoError(t, err)

		_, err = s.Tick(cardinal.TickInput{})
		require.NoError(t, err)
	}

	assert.Empty(t, cardinal.QueueItems[qJob](shard))
	assert.Equal(t, twin.Digest(), shard.Digest())

	// A checkpoint holds the queue.
	require.NoError(t, shard.Restore(checkpoint))
	assert.Len(t, cardinal.QueueItems[qJob](shard), 2)
	assert.Equal(t, checkpoint.Digest(), shard.RecomputeDigest())
}

type qTwin struct {
	Jobs cardinal.Drain[qJob]
}

func (qTwin) Run(cardinal.Tick) {}

type qOther struct {
	Jobs cardinal.Drain[qJob]
}

func (qOther) Run(cardinal.Tick) {}

type qPushOnly struct {
	Jobs cardinal.Push[qJob]
}

func (qPushOnly) Run(cardinal.Tick) {}

// TestQueueStartupChecks: a queue has exactly one draining system, known when the shard is built.
func TestQueueStartupChecks(t *testing.T) {
	t.Parallel()

	build := func(parts ...cardinal.Part) error {
		_, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("q", parts...))
		return err
	}

	require.NoError(t, build(cardinal.Queue[qJob](), cardinal.System[qPushOnly](), cardinal.System[qTwin]()))

	err := build(cardinal.Queue[qJob](), cardinal.System[qPushOnly]())
	require.ErrorIs(t, err, cardinal.ErrQueueWithoutDrainer)
	require.ErrorContains(t, err, "q.qJob")

	err = build(cardinal.Queue[qJob](), cardinal.System[qTwin](), cardinal.System[qOther]())
	require.ErrorIs(t, err, cardinal.ErrDuplicateQueueDrainer)
	require.ErrorContains(t, err, "q.qOther")

	require.ErrorIs(t, build(cardinal.System[qPushOnly]()), cardinal.ErrUndeclaredType)
	require.ErrorIs(t, build(cardinal.System[qTwin]()), cardinal.ErrUndeclaredType)
	require.ErrorIs(t, build(cardinal.Queue[qJob](), cardinal.Queue[qJob](), cardinal.System[qTwin]()),
		cardinal.ErrDuplicateType)

	// An Init system may fill a queue. It may not drain one: nothing would run it again.
	require.NoError(t, build(cardinal.Queue[qJob](), cardinal.Init[qPushOnly](), cardinal.System[qTwin]()))
	require.ErrorIs(t, build(cardinal.Queue[qJob](), cardinal.Init[qTwin]()), cardinal.ErrInvalidSystem)

	// Options that mean nothing for a queue are refused.
	require.ErrorIs(
		t,
		build(cardinal.Queue[qJob](cardinal.Public), cardinal.System[qTwin]()),
		cardinal.ErrInvalidOption,
	)
	require.ErrorIs(t, build(cardinal.Queue[*qJob](), cardinal.System[qTwin]()), cardinal.ErrInvalidType)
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

	jobs := func() []fzJob { return cardinal.QueueItems[fzJob](h.first) }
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
	assert.Equal(t, []fzShardJob{{V: 10}, {V: 11}}, cardinal.QueueItems[fzShardJob](h.first))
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
	require.ErrorIs(t, err, cardinal.ErrTickAborted)
	assert.Equal(t, []fzJob{{V: 2}, {V: 3}, {V: 5}}, jobs())

	h.finish(t)
}
