package hosttest_test

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestHostMeetsTheLinksContract runs one of the two shards in a host in this process, built with
// server.New and served with Host.Serve, with players on both shards, and holds every call the host
// makes to the link against what the link needs (see checked). Every shard of every other test in
// this package is held to the same, in a process of its own under server.Main; here the test can
// also read the host.
//
// What is checked, and where:
//
//   - Recovered first and once, with the journal's history, which is not zero, and a durable tick
//     the shard has reached (checked.Recovered; the history against Host.History here);
//   - Admit, the tick, Committed, one tick apart (checked.Admit, checked.Committed);
//   - Committed with exactly the replies to the link's inputs, in the order Admit appended them,
//     in ticks where inputs of the sessions come first (checked.checkReplies; Mixed here);
//   - Durable between ticks only, never back, never beyond the last committed tick
//     (checked.Durable), and with nothing but the journal's synced watermark
//     (TestDurableMeansSynced);
//   - inputs not kept across Admit: the probe's one value, which it overwrites after every tick,
//     arrives in order in the live run and in the replay of the journal (Ledger.Probes, and the
//     replay world.finish ends with);
//   - Close once, last, after a Durable that covered the last tick (checked.Close, world.stop);
//   - the history is the same for every start on one journal directory (shard.onReport), and
//     another for a directory that was wiped (TestWipedSenderJournal).
func TestHostMeetsTheLinksContract(t *testing.T) {
	const ticks = 600

	w := newWorld(t, worldOptions{})
	w.east.inProcess = true

	for _, s := range w.shards() {
		w.launch(s, "")
	}

	for _, s := range w.shards() {
		w.await(s.name()+" to serve", s.serving)
	}

	w.setRate(w.east, 0, 3)
	w.setRate(w.west, 0, 3)
	w.play()

	from := w.east.status().Tick

	w.await("the shards to exchange for a while", func() bool {
		east := w.east.status()

		return east.Tick >= from+ticks && east.Mixed > 0 && east.Ledger.applied() > ticks/2
	})

	// The history the host gives the link is the one it keeps beside the journal.
	history := w.east.local.host.History()
	require.NotZero(t, history)
	require.Equal(t, strconv.FormatUint(history, 10), w.east.status().History)

	// A clean stop: world.stop holds the calls of the whole life to their counts.
	first := w.stop(w.east)

	require.GreaterOrEqual(t, first.Calls.Committed, uint64(ticks))
	require.Positive(t, first.Calls.Durable)
	require.Positive(t, first.Mixed, "the link's inputs never followed a session's")
	require.Equal(t, first.Link.Admitted+first.Link.Duplicates, first.Link.BrokerAcks,
		"Close did not send the acknowledgements the broker was owed")

	// The next host on the directory: the same history, the same tick, the same state.
	w.start(w.east)

	second := recoveredReport(w.east)

	require.Equal(t, history, w.east.local.host.History(), "a restart is the same history")
	require.Equal(t, first.Tick, second.Tick)
	require.Equal(t, first.Tick, second.Durable, "after a clean stop everything is durable")
	require.Equal(t, first.Ledger, second.Ledger)

	w.exchanging()

	out := w.finish()

	t.Logf("east, in this process: %d ticks in its first life, %d of them with the link's inputs behind a session's; "+
		"calls %+v; then tick %d, posted %d, applied %d",
		first.Ticks, first.Mixed, first.Calls, out.east.Tick, out.east.Ledger.Sent.Count, out.east.Ledger.applied())
}

// TestDurableMeansSynced withholds the sync of one shard's journal while the shard goes on
// ticking, posting and applying. The log then holds ticks that are written and not synced, and
// ticks that are not written at all, and a kill of the process would lose none of the first kind:
// only a sync that is held shows whether "durable" means synced.
//
// While the sync is held the host must report no tick durable, however many commit; the link
// must hand nothing those ticks posted to the broker; the other shard must apply exactly what the
// durable ticks posted and not one message more; and the broker must still hold every message
// the ticks that are not durable applied.
func TestDurableMeansSynced(t *testing.T) {
	const window = 150

	gate := newSyncGate()

	w := newWorld(t, worldOptions{})
	w.east.inProcess = true
	w.east.wrapStorage = gate.wrap
	// No snapshot inside the window: a snapshot syncs the log before it is written, and starts a
	// segment.
	w.east.snapshotEvery = 1 << 20

	for _, s := range w.shards() {
		w.launch(s, "")
	}

	for _, s := range w.shards() {
		w.await(s.name()+" to serve", s.serving)
	}

	// Every tick posts, both ways.
	w.setRate(w.east, 1, 3)
	w.setRate(w.west, 1, 3)
	w.exchanging()

	east, west := w.east, w.west

	gate.hold()
	// Registered after the host's own cleanup, so that it runs before it: a host cannot stop with
	// its sync held.
	t.Cleanup(gate.open)

	w.await("a sync of east's journal to wait at the gate over records that are written", gate.writtenNotSynced)

	// The journal's writer waits at the gate, so the watermark is where the last sync left it. The
	// host reports it at the next boundary: after a few ticks, what the link was told is all it
	// can be told.
	blocked := east.status().Tick

	w.await("east to tick on with its sync held", func() bool { return east.status().Tick >= blocked+3 })

	held := east.status()

	require.Less(t, held.Durable, held.Tick, "the host called a tick durable that is not synced")

	// From here on, every report of the shard must say the same of what is durable and of what
	// the link has let go.
	east.mu.Lock()
	east.watch = func(r report) {
		if r.Ev == evViolation {
			return
		}

		if r.Durable != held.Durable {
			w.problemf("east: the host reported tick %d durable while the journal's sync was held at tick %d",
				r.Durable, held.Durable)
		}

		if r.Link.Released != held.Link.Released || r.Link.Published > held.Link.Released {
			w.problemf("east: the link let messages go while their ticks were not durable: released %d, published %d, "+
				"and the durable ticks had posted %d", r.Link.Released, r.Link.Published, held.Link.Released)
		}
	}
	east.mu.Unlock()

	// Everything the durable ticks posted, the first Link.Released messages, since this is the
	// first process of the journal, reaches the other shard. Nothing else does, for as long as
	// the sync is held and however much is posted.
	arrived := func() bool {
		return west.status().Ledger.got(east.game.address(), east.game.life).Count == held.Link.Released
	}

	// East must also have applied enough of west's messages meanwhile for the check on the broker
	// below to mean something. How fast they come depends on the machine: one message is in
	// flight per destination, and a busy broker is slow. So the wait is for the count and not
	// only for the ticks.
	w.await("west to apply what east's durable ticks posted, and east enough of west's", func() bool {
		now := east.status()

		return arrived() && now.Tick >= held.Tick+window && now.Link.Admitted > held.Link.Admitted+window/2
	})

	// West has posted all the while, and east has applied it in ticks that are not durable: the
	// broker must still hold every one of those messages. The stream is read after the count, so
	// that it has had every message the count is of.
	now := east.status()

	inbox, ok := w.stream(inboxStream(east.game.address()))
	require.True(t, ok)

	w.await("east to tick on", func() bool { return east.status().Tick >= now.Tick+window/3 })

	last := east.status()

	require.True(t, arrived(), "west applied %d messages of east's, and east's durable ticks had posted %d",
		west.status().Ledger.got(east.game.address(), east.game.life).Count, held.Link.Released)
	require.Equal(t, held.Durable, last.Durable)
	require.GreaterOrEqual(t, last.Tick-held.Durable, uint64(window))
	require.Greater(t, last.Ledger.Sent.Count, held.Link.Released+window,
		"east posted too little with its sync held for the test to mean anything")
	require.Greater(t, now.Link.Admitted, held.Link.Admitted+window/2,
		"east applied too little with its sync held for the test to mean anything")
	require.GreaterOrEqual(t, inbox.Msgs, now.Link.Admitted-held.Link.Admitted,
		"the broker was told of messages applied by ticks that are not durable")

	t.Logf("sync held at durable tick %d: east ran to tick %d and posted %d messages, of which %d left it; "+
		"it applied %d messages, and the broker kept %d",
		held.Durable, last.Tick, last.Ledger.Sent.Count, last.Link.Published, last.Link.Admitted, inbox.Msgs)

	east.mu.Lock()
	east.watch = nil
	east.mu.Unlock()

	w.check()

	// The sync goes through, and everything that waited flows.
	gate.open()

	w.await("east's ticks to become durable", func() bool { return east.status().Durable > last.Tick })
	w.exchanging()
	w.finish()
}
