package hosttest_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// outage waits until both shards have felt that the broker is away: each has gone on ticking and
// posting, nothing it posted has been accepted, and its outbox holds what it posted. from is
// where each stood before.
func (w *testWorld) outage(from []report) {
	w.t.Helper()

	const ticks = 100

	w.await("both shards to tick on, and to keep what they post, with the broker away", func() bool {
		for i, s := range w.shards() {
			r := s.status()

			if r.Ev != evStatus || r.Tick < from[i].Tick+ticks || r.Link.OutboxDepth < ticks/2 {
				return false
			}
		}

		return true
	})
}

// standing returns where both shards stand.
func (w *testWorld) standing() []report {
	return []report{w.east.status(), w.west.status()}
}

// TestBrokerRestart takes the broker away from two shards that post to each other, three times:
// it is stopped cleanly and started again; it is killed and started again; and it is killed
// together with one of the shards, which starts again before the broker does. The broker is a
// process of its own with its store on disk, and comes back on the same port with the same store.
//
// While the broker is away the shards must go on ticking, with what they post kept in their
// outboxes. When it is back the exchange must go on, and at the end the claim must hold: every
// message applied exactly once, in order, both outboxes empty, nothing dead-lettered.
func TestBrokerRestart(t *testing.T) {
	w := newWorld(t, worldOptions{})

	for _, s := range w.shards() {
		w.launch(s, "")
	}

	for _, s := range w.shards() {
		w.await(s.name()+" to serve", s.serving)
	}

	w.setRate(w.east, 1, 3)
	w.setRate(w.west, 1, 3)
	w.play()

	// Stopped cleanly.
	w.exchanging()

	from := w.standing()

	w.broker.stop()
	w.outage(from)
	w.broker.start()
	w.exchanging()

	t.Logf("the broker was stopped and started: east at tick %d, west at tick %d", w.east.status().Tick,
		w.west.status().Tick)

	// Killed, with messages on their way in both directions.
	from = w.standing()

	w.broker.kill()
	w.outage(from)
	w.broker.start()
	w.exchanging()

	t.Logf("the broker was killed and started: east at tick %d, west at tick %d", w.east.status().Tick,
		w.west.status().Tick)

	// Killed, and a shard with it. The shard starts with no broker to talk to, and must serve and
	// tick all the same: a link waits for the broker in none of its calls.
	w.broker.kill()
	w.murder(w.east)
	w.start(w.east)

	from = []report{recoveredReport(w.east), w.west.status()}

	w.outage(from)
	w.broker.start()
	w.exchanging()

	out := w.finish()

	// West lived through all three, and its reader started over each time.
	require.GreaterOrEqual(t, out.west.Link.Sessions, uint64(2),
		"west's reader never noticed that the broker was away")

	t.Logf("east: tick %d, posted %d, applied %d; link %+v", out.east.Tick, out.east.Ledger.Sent.Count,
		out.east.Ledger.applied(), out.east.Link)
	t.Logf("west: tick %d, posted %d, applied %d; link %+v", out.west.Tick, out.west.Ledger.Sent.Count,
		out.west.Ledger.applied(), out.west.Link)
}

// TestWipedSenderSnapshots kills a shard that posts to another, removes its snapshots and starts it
// again. The new snapshot directory is another life of the shard: its ticks, and with them the IDs
// of its messages, start again from 1, far below the marks the receiver keeps for the life before.
// The host draws a new history for it, so the receiver keeps marks of their own for it, and the
// broker, which tells a message published twice by its ID, sees new IDs.
//
// Nothing the new life posts may be dropped as a repeat, by the receiver or by the broker: the
// receiver applies every message of the new life, exactly once and in order, and counts no
// repeat. The same must hold when the wipe leaves the host's own file, host.json, behind.
//
// The receiver posts nothing here. What a shard takes after its own snapshots were wiped is the
// other half of DESIGN.md's W9, and nothing can be said of its order: its record of what it had
// taken is gone.
func TestWipedSenderSnapshots(t *testing.T) {
	for name, keepMeta := range map[string]bool{"everything is wiped": false, "host.json is left behind": true} {
		t.Run(name, func(t *testing.T) {
			wipedSender(t, keepMeta)
		})
	}
}

func wipedSender(t *testing.T, keepMeta bool) {
	t.Helper()

	// The first life posts for a while, so that its marks at the receiver are far above where the
	// second life's IDs start.
	const (
		firstLife  = 400
		secondLife = 200
	)

	w := newWorld(t, worldOptions{})
	east, west := w.east, w.west

	for _, s := range w.shards() {
		w.launch(s, "")
	}

	for _, s := range w.shards() {
		w.await(s.name()+" to serve", s.serving)
	}

	w.setRate(east, 1, 3)

	w.await("west to apply the messages of east's first life", func() bool {
		return west.status().Ledger.got(east.game.address(), 1).Count >= firstLife
	})

	// East is killed with messages on their way, and its snapshots are removed. Its last report is
	// of a tick no earlier than any whose messages left it.
	w.murder(east)

	old := east.status()
	history := old.History

	require.NotEmpty(t, history)

	// What the first life got to the broker is applied; nothing more can come of it.
	inbox := inboxStream(west.game.address())

	w.await("west to apply what east's first life had published", func() bool {
		state, ok := w.stream(inbox)

		return ok && state.Msgs == 0
	})

	before := west.status()
	first := before.Ledger.got(east.game.address(), 1)

	require.LessOrEqual(t, first.Count, old.Ledger.Sent.Count)

	w.wipe(east, keepMeta)
	w.start(east)

	// Another life: a snapshot directory started from nothing, under another history.
	born := recoveredReport(east)

	require.Zero(t, born.Tick, "the wiped snapshot directory did not start from nothing")
	require.NotEmpty(t, born.History)
	require.NotEqual(t, history, born.History,
		"a snapshot directory started from nothing was given the history of the one before")
	require.Equal(t, uint32(2), east.game.life)

	w.await("west to apply the messages of east's second life", func() bool {
		return west.status().Ledger.got(east.game.address(), 2).Count >= secondLife
	})

	out := w.finish()

	// The second life's IDs start below the first life's mark. West took first.Count messages of
	// the first life, which posted at most three a tick, so its mark for that life is at a tick no
	// earlier than a third of that; and the second life's first message has the ID of the tick
	// Ledger.First.
	require.Positive(t, out.east.Ledger.First)
	require.Less(t, out.east.Ledger.First, first.Count/3,
		"the second life's first message was posted at tick %d, which is not below the first life's mark",
		out.east.Ledger.First)

	// Nothing was taken for a repeat: not by the receiver, whose process ran all along, and not by
	// the broker. The second life starts with an empty outbox, so the broker can call a message of
	// its a repeat only after an attempt to publish it failed, and the receiver can see one twice
	// only if its reader started over; both take a machine that stands still for longer than the
	// link waits for the broker, and neither is what this test is about.
	require.LessOrEqual(t, out.east.Link.Republished, out.east.Link.PublishErrors,
		"the broker took messages of east's second life for repeats")

	if out.west.Link.Sessions == before.Link.Sessions {
		require.Equal(t, before.Link.Duplicates, out.west.Link.Duplicates,
			"west dropped messages of east's second life as repeats")
	}

	require.GreaterOrEqual(t, out.east.Ledger.Sent.Count, uint64(secondLife))
	require.Equal(t, out.east.Ledger.Sent, out.west.Ledger.got(east.game.address(), 2))
	require.Equal(t, first, out.west.Ledger.got(east.game.address(), 1), "the first life's messages changed")

	t.Logf("first life: history %s, ran to tick %d, posted %d, of which west applied %d; "+
		"second life: history %s, ran to tick %d, posted %d, of which west applied %d; west counted %d repeats",
		history, old.Tick, old.Ledger.Sent.Count, first.Count,
		born.History, out.east.Tick, out.east.Ledger.Sent.Count,
		out.west.Ledger.got(east.game.address(), 2).Count, out.west.Link.Duplicates)
}
