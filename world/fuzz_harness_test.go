package world_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

// fzHarness is two shards and the model, all fed the same inputs. The second shard's systems write
// every NaN with other bits than the first shard's do: the two must stay the same shard.
type fzHarness struct {
	first, second *world.World
	d             *fzDriver
	// families makes prefill spawn some of the population as children, and under a second owner.
	families bool
}

func newFzHarness(t *testing.T, data []byte) *fzHarness {
	t.Helper()

	return newFzHarnessWith(t, data, world.Options{})
}

// newFzHarnessWith builds the harness with the first shard under opts. The second shard always has
// the default options, so whatever opts adds must change nothing a tick computes.
func newFzHarnessWith(t *testing.T, data []byte, opts world.Options) *fzHarness {
	t.Helper()

	first, err := world.NewWithOptions(opts, fuzzModule())
	require.NoError(t, err)

	second, err := world.New(fuzzModuleFor(1))
	require.NoError(t, err)

	// A new shard has run its Init system.
	m := newModel()
	m.init()
	m.commitSetup()

	h := &fzHarness{
		first:  first,
		second: second,
		d:      &fzDriver{r: &fzReader{data: data}, m: m, known: []world.Entity{0}},
	}

	for i := range m.slots {
		h.d.known = append(h.d.known, m.entity(i))
	}

	h.check(t)

	return h
}

// prefill gives both shards and the model a starting population of count entities. Some have no
// fzA row and some no fzB row, so the two tables hold their rows in different orders.
func (h *fzHarness) prefill(t *testing.T, count int) []world.Entity {
	t.Helper()

	d := h.d
	spawned := make([]world.Entity, 0, count)

	for i := range count {
		v := int64(i)
		owner, parent := fzOwner, world.Entity(0)

		if h.families {
			switch {
			case i%4 == 3:
				parent = spawned[i-1]
			case i%7 == 6:
				parent = spawned[i/2]
			case i%6 == 5:
				owner = fzOwner2
			}
		}

		var want world.Entity
		if parent != 0 {
			want = d.m.spawnChild(parent)
		} else {
			want = d.m.spawnAs(owner, 0)
		}

		for flavour, s := range []*world.World{h.first, h.second} {
			var (
				e   world.Entity
				err error
			)

			components := []any{bValueFor(v, flavour)}
			if i%3 != 0 {
				components = []any{fzA{V: v}, bValueFor(v, flavour)}
			}

			if parent != 0 {
				e, err = s.SpawnChild(parent, components...)
			} else {
				e, err = s.Spawn(owner, components...)
			}

			require.NoError(t, err)
			require.Equal(t, want, e, "prefill spawn")

			if i%5 == 4 {
				require.NoError(t, world.Delete[fzB](s, e))
			}
		}

		d.known = append(d.known, want)
		spawned = append(spawned, want)

		if i%3 != 0 {
			d.m.setA(want, v)
		}

		d.m.setB(want, modelB(bValue(v)))
		d.m.commitSetup()

		if i%5 == 4 {
			d.m.b.del(want)
			d.m.commitSetup()
		}
	}

	h.check(t)

	return spawned
}

// setupEdits applies a few out-of-tick edits, decoded from the fuzz bytes, to both shards and the
// model.
func (h *fzHarness) setupEdits(t *testing.T) {
	t.Helper()

	d := h.d

	for range int(d.r.byte()) % 3 {
		kind, e, v := d.r.byte()%7, d.entity(), d.value()

		h.setupEdit(t, kind, e, v)
		d.m.commitSetup()
	}
}

// setupEdit applies one out-of-tick edit to the model and to both shards.
func (h *fzHarness) setupEdit(t *testing.T, kind uint8, e world.Entity, v int64) {
	t.Helper()

	m := h.d.m
	shards := []*world.World{h.first, h.second}

	switch kind {
	case 0:
		want := h.d.born(m.spawn())
		m.setA(want, v)

		for _, s := range shards {
			got, err := s.Spawn(fzOwner, fzA{V: v})
			require.NoError(t, err)
			require.Equal(t, want, got, "setup spawn")
		}
	case 1:
		m.destroy(e)

		for _, s := range shards {
			s.Destroy(e)
		}
	case 2:
		alive := m.alive(e)
		m.setB(e, modelB(bValue(v)))

		for flavour, s := range shards {
			if err := world.Set(s, e, bValueFor(v, flavour)); alive {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, world.ErrInvalidEntity)
			}
		}
	case 3:
		m.a.del(e)

		for _, s := range shards {
			require.NoError(t, world.Delete[fzA](s, e))
		}
	case 4:
		want := m.spawnChild(e)
		if want != 0 {
			m.setA(h.d.born(want), v)
		}

		for _, s := range shards {
			got, err := s.SpawnChild(e, fzA{V: v})
			if want == 0 {
				require.ErrorIs(t, err, world.ErrInvalidEntity)
			} else {
				require.NoError(t, err)
			}

			require.Equal(t, want, got, "setup spawn child")
		}
	case 5:
		queue := int(v) & 1
		m.queues[queue] = append(m.queues[queue], v)

		for _, s := range shards {
			if queue == 0 {
				require.NoError(t, world.PushQueue(s, fzJob{V: v}))
			} else {
				require.NoError(t, world.PushQueue(s, fzShardJob{V: v}))
			}
		}
	default:
		m.keepN = v

		for _, s := range shards {
			keep, _ := world.GetSingleton[fzKeep](s)
			keep.N = v
			require.NoError(t, world.SetSingleton(s, keep))
		}
	}
}

// fzCommit is what the model knew of a tick just before it committed, which the commit consumes.
type fzCommit struct {
	urgent map[world.Entity]bool
	evs    []fzEv
	taken  [fzQueues]int
	reset  bool
}

// run ticks both shards with step and checks everything FuzzShardVsModel promises. With replay
// set it first runs the tick on the first shard, restores the checkpoint taken before it, and
// only then runs it for real: a restored shard must be the shard that never ran the tick.
func (h *fzHarness) run(t *testing.T, step fzTick, replay bool) (world.TickResult, error) {
	t.Helper()

	d := h.d
	in := step.inputs
	digestBefore, tickBefore := h.first.Digest(), h.first.TickNum()

	if replay {
		checkpoint := h.first.Checkpoint()
		_, _ = h.first.Tick(in...)

		require.NoError(t, h.first.Restore(checkpoint))
		require.Equal(t, digestBefore, h.first.Digest(), "restore did not bring the digest back")
		checkState(t, h.first, d.start)
	}

	res, err := h.first.Tick(in...)
	_, errSecond := h.second.Tick(in...)

	if step.abort {
		require.ErrorIs(t, err, world.ErrTickAborted)
		require.ErrorIs(t, errSecond, world.ErrTickAborted)

		// It aborted with the panic the model expects, not because a system read something the
		// model did not predict on the way to it.
		for _, tickErr := range []error{err, errSecond} {
			var abort *world.AbortError

			require.ErrorAs(t, tickErr, &abort)
			require.Equal(t, step.why, abort.Panic)
		}

		// An aborted tick never ran: the model goes back to where the tick started.
		d.m = d.start

		require.Equal(t, digestBefore, h.first.Digest(), "an aborted tick changed the digest")
		require.Equal(t, tickBefore, h.first.TickNum(), "an aborted tick advanced the tick number")
	} else {
		require.NoError(t, err)
		require.NoError(t, errSecond)

		commit := fzCommit{urgent: maps.Clone(d.m.urgent), evs: d.m.evs, taken: d.m.taken, reset: d.m.reset}
		d.m.commit()

		checkChanges(t, res, d.start, d.m, commit)
		checkReplies(t, res, step)
		require.Equal(t, tickBefore+1, res.Tick)
		require.Equal(t, res.Digest, h.first.Digest())
	}

	// The sender reuses the memory its pointer bodies were in. The checks below, and every later
	// tick, would show a shard that still read from it.
	for _, scribble := range step.scribble {
		scribble()
	}

	h.check(t)

	return res, err
}

// check compares the first shard with the model and with the second shard.
func (h *fzHarness) check(t *testing.T) {
	t.Helper()

	checkState(t, h.first, h.d.m)
	require.Equal(t, h.first.Digest(), h.second.Digest(), "two shards fed the same inputs disagree")
	require.Equal(t, h.first.Digest(), h.first.RecomputeDigest(), "the incremental digest drifted")
	require.Equal(t, h.first.TickNum(), h.second.TickNum())
}

// finish checks that a fresh shard loaded from the first one's view is the same shard.
func (h *fzHarness) finish(t *testing.T) {
	t.Helper()

	third, err := world.New(fuzzModule())
	require.NoError(t, err)
	require.NoError(t, third.Load(h.first.View()))
	require.Equal(t, h.first.Digest(), third.Digest(), "Load(View) did not reproduce the digest")
	require.Equal(t, third.Digest(), third.RecomputeDigest())
	checkState(t, third, h.d.m)
}

func checkReplies(t *testing.T, res world.TickResult, step fzTick) {
	t.Helper()

	require.Len(t, res.Replies, len(step.codes))

	for i, want := range step.codes {
		reply := res.Replies[i]
		require.Equal(t, want, reply.Code, "reply %d", i)
		require.Equal(t, step.inputs[i].Seq, reply.Seq)
		require.Equal(t, step.inputs[i].Sender, reply.Sender)
		require.Equal(t, want == world.CodeOK, reply.OK())

		switch want {
		case world.CodeOK:
			require.NoError(t, reply.Err)
			require.Empty(t, reply.Message)
		case world.CodeInternal:
			require.ErrorIs(t, reply.Err, errFuzzInternal)
			require.NotContains(t, reply.Message, "fuzz", "an internal error's text must not reach the client")
		case world.CodeUnhandled:
			require.ErrorIs(t, reply.Err, world.ErrUnhandled)
		case world.CodeRejected:
			require.Equal(t, "fuzz says no", reply.Message)
			require.True(t, world.IsRejection(reply.Err))
		case world.CodeForbidden:
			require.ErrorIs(t, reply.Err, world.ErrSenderNotAllowed)
		case world.CodeUnknown:
			require.ErrorIs(t, reply.Err, world.ErrUnknownInput)
		}
	}
}

// checkState compares everything a shard's View exposes with the model: every entity slot with its
// parent and spawn number, the free list in order, every row of both tables in dense order, the
// singletons, both queues in order, and both outboxes with every message's ID and destination. It
// also checks the lists the shard derives from the slots, children and owned entities, against the
// model's reading of the same slots.
func checkState(t *testing.T, s *world.World, m *fzModel) {
	t.Helper()

	view := s.View()
	require.Equal(t, len(m.slots), view.EntitySlots())
	require.Equal(t, m.seq, view.SpawnSeq(), "spawn counter")
	require.Equal(t, m.initPending, view.InitPending(), "init pending")

	for i, want := range m.slots {
		got := view.EntitySlot(i)
		require.Equal(t, want.gen, got.Generation, "slot %d generation", i)
		require.Equal(t, want.alive, got.Alive, "slot %d alive", i)
		require.Equal(t, want.owner, got.Owner, "slot %d owner", i)
		require.Equal(t, want.parent, got.Parent, "slot %d parent", i)
		require.Equal(t, want.seq, got.Seq, "slot %d spawn number", i)
		require.False(t, got.Retired)

		if e := m.entity(i); want.alive {
			children := slices.Collect(s.Children(e))
			require.Equal(t, want.parent, s.Parent(e), "Parent(%s)", e)
			require.True(t, slices.Equal(m.children(e), children),
				"Children(%s): want %v, got %v", e, m.children(e), children)
		}
	}

	for _, owner := range fzOwners {
		owned := slices.Collect(s.OwnedBy(owner))
		require.True(t, slices.Equal(m.ownedBy(owner), owned),
			"OwnedBy(%q): want %v, got %v", owner, m.ownedBy(owner), owned)
	}

	require.True(t, slices.Equal(m.free, view.FreeList()), "free list: want %v, got %v", m.free, view.FreeList())

	tableA, ok := view.TableByName("fz.fzA")
	require.True(t, ok)
	require.True(t, slices.Equal(m.a.order, tableA.Entities()),
		"fzA rows: want %v, got %v", m.a.order, tableA.Entities())

	for i := range tableA.Len() {
		e, ptr := tableA.Row(i)
		require.Equal(t, m.a.rows[e].v, (*fzA)(ptr).V, "fzA[%s]", e)

		found, has := tableA.Lookup(e)
		require.True(t, has)
		require.Equal(t, ptr, found)
	}

	tableB, ok := view.TableByName("fz.fzB")
	require.True(t, ok)
	require.True(t, slices.Equal(m.b.order, tableB.Entities()),
		"fzB rows: want %v, got %v", m.b.order, tableB.Entities())

	for i := range tableB.Len() {
		e, ptr := tableB.Row(i)
		require.True(t, m.b.rows[e].equal(modelB(*(*fzB)(ptr))), "fzB[%s]", e)
	}

	checkSingletons(t, s, m)
	checkQueues(t, s, m)
	checkOutboxes(t, s, m)
}

// checkOutboxes reads both outboxes through the view, and through OutboxOf, against the model.
func checkOutboxes(t *testing.T, s *world.World, m *fzModel) {
	t.Helper()

	view := s.View()
	require.Equal(t, uint64(m.tick), uint64(view.Tick()), "tick number")
	require.Equal(t, fzOutboxes, view.Outboxes())

	for i, name := range fzOutboxNames {
		box, ok := view.OutboxByName(name)
		require.True(t, ok)
		require.Equal(t, name, view.Outbox(i).Entry().Name)
		require.Equal(t, len(m.outbox[i]), box.Len(), "outbox %s: want %v", name, m.outbox[i])

		for j, want := range m.outbox[i] {
			got := box.Message(j)
			require.Equal(t, want.id, got.ID, "outbox %s message %d", name, j)
			require.Equal(t, want.to, got.To, "outbox %s message %s", name, want.id)
			requireBody(t, got, want)
		}
	}

	mail := world.OutboxOf[fzMail](s)
	require.Len(t, mail, len(m.outbox[0]))

	for j, want := range m.outbox[0] {
		require.Equal(t, world.Posted[fzMail]{ID: want.id, To: want.to, Body: fzMail{V: want.v}}, mail[j])
	}
}

// requireBody checks that a message holds the body the model derives for it.
func requireBody(t *testing.T, got world.OutboxMessage, want mPost) {
	t.Helper()

	if got.Entry.Name == fzOutboxNames[0] {
		require.Equal(t, want.v, (*fzMail)(got.Body).V, "message %s", want.id)
		return
	}

	require.True(t, sameParcel(*(*fzParcel)(got.Body), want.v), "message %s", want.id)
}

func checkSingletons(t *testing.T, s *world.World, m *fzModel) {
	t.Helper()

	state, _ := world.GetSingleton[fzState](s)
	require.Equal(t, m.stateN, state.N)
	require.True(t, slices.Equal(m.stateLog, slices.Collect(state.Log.Values())))

	sigLog, _ := world.GetSingleton[fzSigLog](s)
	require.True(t, slices.Equal(m.sigLog, slices.Collect(sigLog.Seen.Values())),
		"signals received: want %v, got %v", m.sigLog, slices.Collect(sigLog.Seen.Values()))

	keep, _ := world.GetSingleton[fzKeep](s)
	require.Equal(t, fzKeep{N: m.keepN, Inits: m.inits}, keep, "the PerWorld singleton")
}

// checkQueues reads the run's queue through the view and the shard's through QueueItems.
func checkQueues(t *testing.T, s *world.World, m *fzModel) {
	t.Helper()

	view := s.View()
	require.Equal(t, fzQueues, view.Queues())

	for i, name := range fzQueueNames {
		queue, ok := view.QueueByName(name)
		require.True(t, ok)
		require.Equal(t, name, view.Queue(i).Entry().Name)
		require.Equal(t, len(m.queues[i]), queue.Len(), "queue %s: want %v", name, m.queues[i])
	}

	jobs, _ := view.QueueByName(fzQueueNames[0])
	for i, want := range m.queues[0] {
		require.Equal(t, want, (*fzJob)(jobs.Item(i)).V, "queue %s item %d", fzQueueNames[0], i)
	}

	shardJobs := world.QueueItems[fzShardJob](s)
	require.Len(t, shardJobs, len(m.queues[1]))

	for i, want := range m.queues[1] {
		require.Equal(t, want, shardJobs[i].V, "queue %s item %d", fzQueueNames[1], i)
	}
}

func sortedEntities(rows []world.Row) []world.Entity {
	out := rowEntities(rows)
	slices.Sort(out)

	return out
}

func sorted(entities []world.Entity) []world.Entity {
	out := slices.Clone(entities)
	slices.Sort(out)

	return out
}

// checkChanges compares a tick's ChangeSet with the model's diff across the tick: which rows of
// each table were inserted, updated and deleted and what the changed rows now hold, which
// singletons changed, what each queue lost at the front and gained at the back, which events were
// emitted in what order, which entities were spawned and destroyed, and whether the run was reset.
func checkChanges(t *testing.T, res world.TickResult, before, after *fzModel, commit fzCommit) {
	t.Helper()

	cs := res.Changes
	require.Equal(t, res.Tick, cs.Tick)
	require.Equal(t, commit.reset, cs.Reset, "ChangeSet.Reset")

	checkTableChanges(t, cs, before, after, commit.urgent)

	var wantSingletons []string
	if before.stateN != after.stateN || !slices.Equal(before.stateLog, after.stateLog) {
		wantSingletons = append(wantSingletons, "fz.fzState")
	}

	if !slices.Equal(before.sigLog, after.sigLog) {
		wantSingletons = append(wantSingletons, "fz.fzSigLog")
	}

	if before.keepN != after.keepN || before.inits != after.inits {
		wantSingletons = append(wantSingletons, "fz.fzKeep")
	}

	var gotSingletons []string
	for _, change := range cs.Singletons {
		gotSingletons = append(gotSingletons, change.Name)
	}

	require.Equal(t, wantSingletons, gotSingletons, "changed singletons")

	checkQueueChanges(t, cs, before, after, commit)
	checkOutboxChanges(t, cs, before, after)

	require.True(t, slices.Equal(commit.evs, world.EventsOf[fzEv](cs)),
		"events: want %v, got %v", commit.evs, world.EventsOf[fzEv](cs))

	spawned, destroyed := diffAlive(before, after, commit.reset)
	require.True(t, slices.Equal(spawned, sorted(cs.Spawned)), "spawned: want %v, got %v", spawned, cs.Spawned)
	require.True(t, slices.Equal(destroyed, sorted(cs.Destroyed)),
		"destroyed: want %v, got %v", destroyed, cs.Destroyed)
}

func checkTableChanges(
	t *testing.T, cs world.ChangeSet, before, after *fzModel, urgent map[world.Entity]bool,
) {
	t.Helper()

	want := map[string]tableDiff{
		"fz.fzA": diffA(before, after, urgent),
		"fz.fzB": diffRows(before.b.rows, after.b.rows, mB.equal),
	}

	seen := 0

	for _, change := range cs.Tables {
		diff, known := want[change.Name]
		require.True(t, known, "unexpected table %s in the ChangeSet", change.Name)
		require.False(t, diff.empty(), "table %s is in the ChangeSet with nothing changed", change.Name)

		seen++

		require.True(t, slices.Equal(diff.inserted, sortedEntities(change.Inserted)),
			"%s inserted: want %v, got %v", change.Name, diff.inserted, sortedEntities(change.Inserted))
		require.True(t, slices.Equal(diff.updated, sortedEntities(change.Updated)),
			"%s updated: want %v, got %v", change.Name, diff.updated, sortedEntities(change.Updated))
		require.True(t, slices.Equal(diff.deleted, sorted(change.Deleted)),
			"%s deleted: want %v, got %v", change.Name, diff.deleted, sorted(change.Deleted))
		require.True(t, slices.Equal(diff.urgent, sorted(change.Urgent)),
			"%s urgent: want %v, got %v", change.Name, diff.urgent, sorted(change.Urgent))

		for _, row := range slices.Concat(change.Inserted, change.Updated) {
			if change.Name == "fz.fzA" {
				require.Equal(t, after.a.rows[row.Entity].v, (*fzA)(row.Ptr).V, "changed fzA row %s", row.Entity)
			} else {
				require.True(
					t,
					after.b.rows[row.Entity].equal(modelB(*(*fzB)(row.Ptr))),
					"changed fzB row %s",
					row.Entity,
				)
			}
		}
	}

	for _, diff := range want {
		if !diff.empty() {
			seen--
		}
	}

	require.Zero(t, seen, "a changed table is missing from the ChangeSet")
}

// checkOutboxChanges compares what a ChangeSet says was posted and acknowledged with the model:
// the tick's posts in posting order, numbered from 0 with no gap, each with its destination, type
// and body, and the IDs of the messages that left the outboxes.
func checkOutboxChanges(t *testing.T, cs world.ChangeSet, before, after *fzModel) {
	t.Helper()

	posted := postedBy(after, cs.Tick)
	require.Len(t, cs.Outbox, len(posted), "posted: the model has %v", posted)

	for i, want := range posted {
		got := cs.Outbox[i]
		require.Equal(t, world.OutboxID{Tick: cs.Tick, Seq: uint32(i)}, got.ID, "posted message %d", i)
		require.Equal(t, want.id, got.ID)
		require.Equal(t, want.to, got.To, "posted message %s", want.id)
		require.Equal(t, world.KindOutbox, got.Entry.Kind)
		require.True(t, slices.ContainsFunc(after.outbox[slices.Index(fzOutboxNames[:], got.Entry.Name)],
			func(p mPost) bool { return p.id == got.ID }), "posted message %s is of the wrong type", want.id)
		requireBody(t, got, want)
	}

	acked := ackedBetween(before, after)
	require.True(t, slices.Equal(acked, cs.OutboxAcked), "acknowledged: want %v, got %v", acked, cs.OutboxAcked)
}

func checkQueueChanges(t *testing.T, cs world.ChangeSet, before, after *fzModel, commit fzCommit) {
	t.Helper()

	reported := map[string]world.QueueChange{}
	for _, change := range cs.Queues {
		reported[change.Name] = change
	}

	require.Len(t, cs.Queues, len(reported), "a queue is in the ChangeSet twice")

	for i, name := range fzQueueNames {
		// A reset empties the run's queue and leaves the shard's alone.
		diff := diffQueue(before.queues[i], after.queues[i], commit.taken[i], commit.reset && i == 0)
		change, found := reported[name]

		require.Equal(t, diff.popped > 0 || len(diff.pushed) > 0, found,
			"queue %s: the model has %d popped and %v pushed", name, diff.popped, diff.pushed)

		if !found {
			continue
		}

		require.Equal(t, diff.popped, change.Popped, "queue %s popped", name)
		require.Equal(t, len(diff.pushed), change.Pushed, "queue %s pushed", name)

		for j, want := range diff.pushed {
			got := (*fzJob)(change.At(j)).V
			if i == 1 {
				got = (*fzShardJob)(change.At(j)).V
			}

			require.Equal(t, want, got, "queue %s pushed item %d", name, j)
		}
	}
}
