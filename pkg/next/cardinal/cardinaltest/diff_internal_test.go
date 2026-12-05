package cardinaltest

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

type diffCell struct{ V int64 }

type diffTotal struct{ V int64 }

type diffJob struct{ V int64 }

type diffNote struct{ V float64 }

// diffCmd bumps one cell and marks it urgent, deletes another's cell, destroys a third entity,
// and is rejected when Fail is set.
type diffCmd struct {
	Bump, Drop, Kill cardinal.Entity
	Fail             bool
}

// diffBusy does one of everything a ChangeSet can list.
type diffBusy struct {
	Cmds  cardinal.Cmds[diffCmd]
	Cells cardinal.Write[diffCell]
	Total cardinal.WriteSingleton[diffTotal]
	Jobs  cardinal.Push[diffJob]
	Notes cardinal.Emit[diffNote]
	World cardinal.Entities
}

func (s diffBusy) Run(tick cardinal.Tick) {
	s.Cells.Set(s.World.Spawn("p:a"), diffCell{V: 1})
	s.Total.Mut().V++
	s.Jobs.Push(diffJob{V: int64(tick.Number)})
	s.Jobs.Push(diffJob{V: -int64(tick.Number)})

	// An event that holds a NaN: the same event on both shards, though no NaN is == to another.
	s.Notes.Send(diffNote{V: math.NaN()})
	s.Notes.Send(diffNote{V: 2})

	s.Cmds.Each(func(c cardinal.Cmd[diffCmd]) error {
		if c.Body.Fail {
			return cardinal.Reject("no")
		}

		s.Cells.Mut(c.Body.Bump).V++
		s.Cells.Urgent(c.Body.Bump)
		s.Cells.Delete(c.Body.Drop)
		s.World.Destroy(c.Body.Kill)

		return nil
	})
}

type diffTaker struct {
	Jobs cardinal.Drain[diffJob]
}

func (s diffTaker) Run(cardinal.Tick) {
	for range s.Jobs.All() {
		return
	}
}

// diffResult runs two ticks of a busy shard and returns the second one's result. Two calls give
// two shards that did the same thing.
func diffResult(t *testing.T) cardinal.TickResult {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("diff",
		cardinal.Component[diffCell](),
		cardinal.Singleton[diffTotal](),
		cardinal.Queue[diffJob](),
		cardinal.Command[diffCmd](),
		cardinal.Event[diffNote](),
		cardinal.System[diffBusy](),
		cardinal.System[diffTaker](),
	))
	require.NoError(t, err)

	entities := make([]cardinal.Entity, 4)
	for i := range entities {
		entities[i], err = shard.Spawn("p:a", diffCell{V: int64(i)})
		require.NoError(t, err)
	}

	_, err = shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)

	res, err := shard.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: "p:a", Seq: 1, Body: diffCmd{Bump: entities[0], Drop: entities[1], Kill: entities[2]}},
		{Sender: "p:a", Seq: 2, Body: diffCmd{Fail: true}},
	}})
	require.NoError(t, err)

	// The result has one of everything diffOutputs compares.
	changes := res.Changes
	require.Len(t, res.Replies, 2)
	require.Len(t, changes.Events, 1)
	require.Equal(t, 2, changes.Events[0].Count)
	require.Len(t, changes.Spawned, 1)
	require.Len(t, changes.Destroyed, 1)
	require.Len(t, changes.Tables, 1)
	require.Len(t, changes.Tables[0].Inserted, 1)
	require.Len(t, changes.Tables[0].Updated, 1)
	require.Len(t, changes.Tables[0].Deleted, 2)
	require.Len(t, changes.Tables[0].Urgent, 1)
	require.Len(t, changes.Singletons, 1)
	require.Len(t, changes.Queues, 1)
	require.Equal(t, 1, changes.Queues[0].Popped)
	require.Equal(t, 2, changes.Queues[0].Pushed)

	return res
}

// TestDiffOutputsSeesEveryOutput: the twin check's comparison of what two shards told the outside
// notices a difference in each thing a tick reports, one at a time, and says nothing when the two
// agree. Most of these cannot be produced by a system without also moving the digest, so they are
// produced here by editing a copy of a real result.
func TestDiffOutputsSeesEveryOutput(t *testing.T) {
	t.Parallel()

	first, second := diffResult(t), diffResult(t)
	require.Empty(t, diffOutputs(first, second), "two shards that did the same thing")
	require.Empty(t, diffOutputs(second, first))

	stranger := cardinal.Entity(1<<40 | 77)

	for name, edit := range map[string]func(r *cardinal.TickResult){
		"a reply's code":         func(r *cardinal.TickResult) { r.Replies[1].Code = cardinal.CodeOK },
		"a reply's message":      func(r *cardinal.TickResult) { r.Replies[1].Message = "never" },
		"a reply missing":        func(r *cardinal.TickResult) { r.Replies = r.Replies[:1] },
		"an event type missing":  func(r *cardinal.TickResult) { r.Changes.Events = nil },
		"an event batch's name":  func(r *cardinal.TickResult) { r.Changes.Events[0].Name = "diff.other" },
		"an event missing":       func(r *cardinal.TickResult) { r.Changes.Events[0].Count = 1 },
		"the reset flag":         func(r *cardinal.TickResult) { r.Changes.Reset = true },
		"a spawned entity":       func(r *cardinal.TickResult) { r.Changes.Spawned[0] = stranger },
		"a destroyed entity":     func(r *cardinal.TickResult) { r.Changes.Destroyed[0] = stranger },
		"a table missing":        func(r *cardinal.TickResult) { r.Changes.Tables = nil },
		"a table's name":         func(r *cardinal.TickResult) { r.Changes.Tables[0].Name = "diff.other" },
		"an inserted row":        func(r *cardinal.TickResult) { r.Changes.Tables[0].Inserted[0].Entity = stranger },
		"an updated row":         func(r *cardinal.TickResult) { r.Changes.Tables[0].Updated[0].Entity = stranger },
		"an updated row missing": func(r *cardinal.TickResult) { r.Changes.Tables[0].Updated = nil },
		"a deleted row":          func(r *cardinal.TickResult) { r.Changes.Tables[0].Deleted[1] = stranger },
		"an urgent mark":         func(r *cardinal.TickResult) { r.Changes.Tables[0].Urgent[0] = stranger },
		"an urgent mark missing": func(r *cardinal.TickResult) { r.Changes.Tables[0].Urgent = nil },
		"a singleton missing":    func(r *cardinal.TickResult) { r.Changes.Singletons = nil },
		"a singleton's name":     func(r *cardinal.TickResult) { r.Changes.Singletons[0].Name = "diff.other" },
		"a queue missing":        func(r *cardinal.TickResult) { r.Changes.Queues = nil },
		"a queue's name":         func(r *cardinal.TickResult) { r.Changes.Queues[0].Name = "diff.other" },
		"a queue's pops":         func(r *cardinal.TickResult) { r.Changes.Queues[0].Popped++ },
		"a queue's pushes":       func(r *cardinal.TickResult) { r.Changes.Queues[0].Pushed-- },
	} {
		edited := cloneResult(second)
		edit(&edited)

		require.NotEmpty(t, diffOutputs(first, edited), name)
		require.NotEmpty(t, diffOutputs(edited, first), name)
	}

	// An event's value. The batch points into the shard, so the edit is made there and undone.
	note := (*diffNote)(second.Changes.Events[0].At(1))
	note.V = 3

	require.Contains(t, diffOutputs(first, second), "diff.diffNote event 1 differs")

	note.V = 2

	require.Empty(t, diffOutputs(first, second))

	// The first event holds a NaN on both sides, with other bits on one of them: no difference.
	note = (*diffNote)(second.Changes.Events[0].At(0))
	note.V = math.Float64frombits(0xfff8000000000001)

	require.Empty(t, diffOutputs(first, second))

	note.V = math.Inf(1)

	require.Contains(t, diffOutputs(first, second), "diff.diffNote event 0 differs")
}

// cloneResult copies every list of a TickResult that the test edits, so an edit does not reach the
// result it was copied from.
func cloneResult(r cardinal.TickResult) cardinal.TickResult {
	r.Replies = slices.Clone(r.Replies)
	r.Changes.Events = slices.Clone(r.Changes.Events)
	r.Changes.Spawned = slices.Clone(r.Changes.Spawned)
	r.Changes.Destroyed = slices.Clone(r.Changes.Destroyed)
	r.Changes.Singletons = slices.Clone(r.Changes.Singletons)
	r.Changes.Queues = slices.Clone(r.Changes.Queues)
	r.Changes.Tables = slices.Clone(r.Changes.Tables)

	for i := range r.Changes.Tables {
		table := &r.Changes.Tables[i]
		table.Inserted = slices.Clone(table.Inserted)
		table.Updated = slices.Clone(table.Updated)
		table.Deleted = slices.Clone(table.Deleted)
		table.Urgent = slices.Clone(table.Urgent)
	}

	return r
}

type diffMail struct{ V float64 }

// diffPoster posts two messages every tick.
type diffPoster struct {
	Mail cardinal.Post[diffMail]
}

func (s diffPoster) Run(tick cardinal.Tick) {
	s.Mail.To("diff.far", diffMail{V: float64(tick.Number)})
	s.Mail.To("diff.near", diffMail{V: math.NaN()})
}

// diffPostResult runs two ticks of a shard that posts, the second of which acknowledges what the
// first posted, and returns the second one's result.
func diffPostResult(t *testing.T) cardinal.TickResult {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("diff",
		cardinal.Outbox[diffMail](),
		cardinal.System[diffPoster](),
	))
	require.NoError(t, err)

	_, err = shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)

	res, err := shard.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: cardinal.HostIdentity, Body: cardinal.OutboxAck{ID: cardinal.OutboxID{Tick: 1, Seq: 0}}},
		{Sender: cardinal.HostIdentity, Body: cardinal.OutboxAck{ID: cardinal.OutboxID{Tick: 1, Seq: 1}}},
	}})
	require.NoError(t, err)
	require.Len(t, res.Changes.Outbox, 2)
	require.Len(t, res.Changes.OutboxAcked, 2)

	return res
}

// TestDiffOutputsSeesTheOutbox: the twin check notices a difference in what two shards posted to
// other shards, one field at a time, and in what they acknowledged, and says nothing when the two
// agree.
func TestDiffOutputsSeesTheOutbox(t *testing.T) {
	t.Parallel()

	first, second := diffPostResult(t), diffPostResult(t)
	require.Empty(t, diffOutputs(first, second), "two shards that did the same thing")
	require.Empty(t, diffOutputs(second, first))

	other := diffResult(t).Changes.Events[0].Entry

	for name, edit := range map[string]func(r *cardinal.TickResult){
		"a message missing":          func(r *cardinal.TickResult) { r.Changes.Outbox = r.Changes.Outbox[:1] },
		"a message's ID":             func(r *cardinal.TickResult) { r.Changes.Outbox[1].ID.Seq = 7 },
		"a message's destination":    func(r *cardinal.TickResult) { r.Changes.Outbox[0].To = "diff.elsewhere" },
		"a message's type":           func(r *cardinal.TickResult) { r.Changes.Outbox[0].Entry = other },
		"an acknowledgement":         func(r *cardinal.TickResult) { r.Changes.OutboxAcked[1].Seq = 9 },
		"an acknowledgement missing": func(r *cardinal.TickResult) { r.Changes.OutboxAcked = nil },
	} {
		edited := second
		edited.Changes.Outbox = slices.Clone(second.Changes.Outbox)
		edited.Changes.OutboxAcked = slices.Clone(second.Changes.OutboxAcked)
		edit(&edited)

		require.NotEmpty(t, diffOutputs(first, edited), name)
		require.NotEmpty(t, diffOutputs(edited, first), name)
	}

	// A message's body. The ChangeSet points into the shard, so the edit is made there and undone.
	mail := (*diffMail)(second.Changes.Outbox[0].Body)
	mail.V = 99

	require.Contains(t, diffOutputs(first, second), "posted message 2/0 differs")

	mail.V = 2

	require.Empty(t, diffOutputs(first, second))

	// The second message holds a NaN on both sides, with other bits on one of them: no difference.
	(*diffMail)(second.Changes.Outbox[1].Body).V = math.Float64frombits(0xfff8000000000001)

	require.Empty(t, diffOutputs(first, second))
}
