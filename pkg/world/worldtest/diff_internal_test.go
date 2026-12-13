package worldtest

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
)

type diffCell struct{ V int64 }

type diffTotal struct{ V int64 }

type diffJob struct{ V int64 }

type diffNote struct{ V float64 }

// diffCmd bumps one cell and marks it urgent, deletes another's cell, destroys a third entity,
// and is rejected when Fail is set.
type diffCmd struct {
	Bump, Drop, Kill world.Entity
	Fail             bool
}

// diffBusy does one of everything a ChangeSet can list.
type diffBusy struct {
	Cmds  world.Cmds[diffCmd]
	Cells world.Write[diffCell]
	Total world.WriteSingleton[diffTotal]
	Jobs  world.Push[diffJob]
	Notes world.Emit[diffNote]
	World world.Entities
}

func (s diffBusy) Run(tick world.Tick) {
	s.Cells.Set(s.World.Spawn("p:a"), diffCell{V: 1})
	s.Total.Mut().V++
	s.Jobs.Push(diffJob{V: int64(tick.Number)})
	s.Jobs.Push(diffJob{V: -int64(tick.Number)})

	// An event that holds a NaN: the same event on both worlds, though no NaN is == to another.
	s.Notes.Send(diffNote{V: math.NaN()})
	s.Notes.Send(diffNote{V: 2})

	s.Cmds.Each(func(c world.Cmd[diffCmd]) error {
		if c.Body.Fail {
			return world.Reject("no")
		}

		s.Cells.Mut(c.Body.Bump).V++
		s.Cells.Urgent(c.Body.Bump)
		s.Cells.Delete(c.Body.Drop)
		s.World.Destroy(c.Body.Kill)

		return nil
	})
}

type diffTaker struct {
	Jobs world.Drain[diffJob]
}

func (s diffTaker) Run(world.Tick) {
	for range s.Jobs.All() {
		return
	}
}

// diffResult runs two ticks of a busy world and returns the second one's result. Two calls give
// two worlds that did the same thing.
func diffResult(t *testing.T) world.TickResult {
	t.Helper()

	primary, err := world.NewWithOptions(world.Options{}, world.Module("diff",
		world.Component[diffCell](),
		world.Singleton[diffTotal](),
		world.Queue[diffJob](),
		world.Command[diffCmd](),
		world.Event[diffNote](),
		world.System[diffBusy](),
		world.System[diffTaker](),
	))
	require.NoError(t, err)

	entities := make([]world.Entity, 4)
	for i := range entities {
		entities[i], err = primary.Spawn("p:a", diffCell{V: int64(i)})
		require.NoError(t, err)
	}

	_, err = primary.Tick(world.TickInput{})
	require.NoError(t, err)

	res, err := primary.Tick(world.TickInput{Inputs: []world.Input{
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

// TestDiffOutputsSeesEveryOutput: the twin check's comparison of what two worlds told the outside
// notices a difference in each thing a tick reports, one at a time, and says nothing when the two
// agree. Most of these cannot be produced by a system without also moving the digest, so they are
// produced here by editing a copy of a real result.
func TestDiffOutputsSeesEveryOutput(t *testing.T) {
	t.Parallel()

	first, second := diffResult(t), diffResult(t)
	require.Empty(t, diffOutputs(first, second), "two worlds that did the same thing")
	require.Empty(t, diffOutputs(second, first))

	stranger := world.Entity(1<<40 | 77)

	for name, edit := range map[string]func(r *world.TickResult){
		"a reply's code":         func(r *world.TickResult) { r.Replies[1].Code = world.CodeOK },
		"a reply's message":      func(r *world.TickResult) { r.Replies[1].Message = "never" },
		"a reply missing":        func(r *world.TickResult) { r.Replies = r.Replies[:1] },
		"an event type missing":  func(r *world.TickResult) { r.Changes.Events = nil },
		"an event batch's name":  func(r *world.TickResult) { r.Changes.Events[0].Name = "diff.other" },
		"an event missing":       func(r *world.TickResult) { r.Changes.Events[0].Count = 1 },
		"the reset flag":         func(r *world.TickResult) { r.Changes.Reset = true },
		"a spawned entity":       func(r *world.TickResult) { r.Changes.Spawned[0] = stranger },
		"a destroyed entity":     func(r *world.TickResult) { r.Changes.Destroyed[0] = stranger },
		"a table missing":        func(r *world.TickResult) { r.Changes.Tables = nil },
		"a table's name":         func(r *world.TickResult) { r.Changes.Tables[0].Name = "diff.other" },
		"an inserted row":        func(r *world.TickResult) { r.Changes.Tables[0].Inserted[0].Entity = stranger },
		"an updated row":         func(r *world.TickResult) { r.Changes.Tables[0].Updated[0].Entity = stranger },
		"an updated row missing": func(r *world.TickResult) { r.Changes.Tables[0].Updated = nil },
		"a deleted row":          func(r *world.TickResult) { r.Changes.Tables[0].Deleted[1] = stranger },
		"an urgent mark":         func(r *world.TickResult) { r.Changes.Tables[0].Urgent[0] = stranger },
		"an urgent mark missing": func(r *world.TickResult) { r.Changes.Tables[0].Urgent = nil },
		"a singleton missing":    func(r *world.TickResult) { r.Changes.Singletons = nil },
		"a singleton's name":     func(r *world.TickResult) { r.Changes.Singletons[0].Name = "diff.other" },
		"a queue missing":        func(r *world.TickResult) { r.Changes.Queues = nil },
		"a queue's name":         func(r *world.TickResult) { r.Changes.Queues[0].Name = "diff.other" },
		"a queue's pops":         func(r *world.TickResult) { r.Changes.Queues[0].Popped++ },
		"a queue's pushes":       func(r *world.TickResult) { r.Changes.Queues[0].Pushed-- },
	} {
		edited := cloneResult(second)
		edit(&edited)

		require.NotEmpty(t, diffOutputs(first, edited), name)
		require.NotEmpty(t, diffOutputs(edited, first), name)
	}

	// An event's value. The batch points into the world, so the edit is made there and undone.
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
func cloneResult(r world.TickResult) world.TickResult {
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
	Mail world.Post[diffMail]
}

func (s diffPoster) Run(tick world.Tick) {
	s.Mail.To("diff.far", diffMail{V: float64(tick.Number)})
	s.Mail.To("diff.near", diffMail{V: math.NaN()})
}

// diffPostResult runs two ticks of a world that posts, the second of which acknowledges what the
// first posted, and returns the second one's result.
func diffPostResult(t *testing.T) world.TickResult {
	t.Helper()

	primary, err := world.NewWithOptions(world.Options{}, world.Module("diff",
		world.Outbox[diffMail](),
		world.System[diffPoster](),
	))
	require.NoError(t, err)

	_, err = primary.Tick(world.TickInput{})
	require.NoError(t, err)

	res, err := primary.Tick(world.TickInput{Inputs: []world.Input{
		{Sender: world.HostIdentity, Body: world.OutboxAck{ID: world.OutboxID{Tick: 1, Seq: 0}}},
		{Sender: world.HostIdentity, Body: world.OutboxAck{ID: world.OutboxID{Tick: 1, Seq: 1}}},
	}})
	require.NoError(t, err)
	require.Len(t, res.Changes.Outbox, 2)
	require.Len(t, res.Changes.OutboxAcked, 2)

	return res
}

// TestDiffOutputsSeesTheOutbox: the twin check notices a difference in what two worlds posted to
// other shards, one field at a time, and in what they acknowledged, and says nothing when the two
// agree.
func TestDiffOutputsSeesTheOutbox(t *testing.T) {
	t.Parallel()

	first, second := diffPostResult(t), diffPostResult(t)
	require.Empty(t, diffOutputs(first, second), "two worlds that did the same thing")
	require.Empty(t, diffOutputs(second, first))

	other := diffResult(t).Changes.Events[0].Entry

	for name, edit := range map[string]func(r *world.TickResult){
		"a message missing":          func(r *world.TickResult) { r.Changes.Outbox = r.Changes.Outbox[:1] },
		"a message's ID":             func(r *world.TickResult) { r.Changes.Outbox[1].ID.Seq = 7 },
		"a message's destination":    func(r *world.TickResult) { r.Changes.Outbox[0].To = "diff.elsewhere" },
		"a message's type":           func(r *world.TickResult) { r.Changes.Outbox[0].Entry = other },
		"an acknowledgement":         func(r *world.TickResult) { r.Changes.OutboxAcked[1].Seq = 9 },
		"an acknowledgement missing": func(r *world.TickResult) { r.Changes.OutboxAcked = nil },
	} {
		edited := second
		edited.Changes.Outbox = slices.Clone(second.Changes.Outbox)
		edited.Changes.OutboxAcked = slices.Clone(second.Changes.OutboxAcked)
		edit(&edited)

		require.NotEmpty(t, diffOutputs(first, edited), name)
		require.NotEmpty(t, diffOutputs(edited, first), name)
	}

	// A message's body. The ChangeSet points into the world, so the edit is made there and undone.
	mail := (*diffMail)(second.Changes.Outbox[0].Body)
	mail.V = 99

	require.Contains(t, diffOutputs(first, second), "posted message 2/0 differs")

	mail.V = 2

	require.Empty(t, diffOutputs(first, second))

	// The second message holds a NaN on both sides, with other bits on one of them: no difference.
	(*diffMail)(second.Changes.Outbox[1].Body).V = math.Float64frombits(0xfff8000000000001)

	require.Empty(t, diffOutputs(first, second))
}
