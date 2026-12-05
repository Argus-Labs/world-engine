package isc_test

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/isc"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
)

func arrived(sender string, history, tick uint64, seq uint32) cardinal.Input {
	return cardinal.Input{
		Sender: cardinal.HostIdentity,
		Body:   isc.Arrived{Sender: sender, History: history, Tick: tick, Seq: seq},
	}
}

func marksOf(t *testing.T, shard *cardinal.Shard) map[string]isc.Mark {
	t.Helper()

	inbox, ok := cardinal.GetSingleton[isc.Inbox](shard)
	require.True(t, ok)

	return maps.Collect(inbox.Marks.All())
}

// TestMarksOnlyRise checks the module's one system: a mark is the highest ID its sender's
// signals have named, whatever order they came in, and senders and histories do not mix.
func TestMarksOnlyRise(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, isc.Module())
	require.NoError(t, err)

	tick := func(inputs ...cardinal.Input) {
		res, err := shard.Tick(cardinal.TickInput{Inputs: inputs})
		require.NoError(t, err)

		for _, reply := range res.Replies {
			require.True(t, reply.OK(), "%+v", reply)
		}
	}

	tick(arrived("a.one", 7, 3, 0), arrived("a.one", 7, 3, 2), arrived("a.one", 7, 3, 1))
	require.Equal(t, map[string]isc.Mark{"a.one/7": {Tick: 3, Seq: 2}}, marksOf(t, shard))

	// A lower ID, a second history of the same sender, another sender, and the first again, in
	// one tick.
	tick(arrived("a.one", 7, 2, 9), arrived("a.one", 8, 1, 0), arrived("b.two", 7, 9, 9), arrived("a.one", 7, 4, 0))
	require.Equal(t, map[string]isc.Mark{
		"a.one/7": {Tick: 4}, "a.one/8": {Tick: 1}, "b.two/7": {Tick: 9, Seq: 9},
	}, marksOf(t, shard))

	// A tick without signals and a signal that names the mark itself change nothing.
	tick()
	tick(arrived("a.one", 7, 4, 0))
	require.Equal(t, map[string]isc.Mark{
		"a.one/7": {Tick: 4}, "a.one/8": {Tick: 1}, "b.two/7": {Tick: 9, Seq: 9},
	}, marksOf(t, shard))

	// Only the host may send the signal.
	res, err := shard.Tick(cardinal.TickInput{Inputs: []cardinal.Input{{
		Sender: cardinal.ShardIdentity("a.one"), Body: isc.Arrived{Sender: "a.one", History: 7, Tick: 99},
	}}})
	require.NoError(t, err)
	require.Equal(t, cardinal.CodeForbidden, res.Replies[0].Code)
	require.Equal(t, isc.Mark{Tick: 4}, marksOf(t, shard)["a.one/7"])
}

// Whistle is the host's word that the run is over.
type Whistle struct{}

// ender resets the run when the host says so.
type ender struct {
	Over  cardinal.Recv[Whistle]
	Reset cardinal.Reset
}

func (s ender) Run(cardinal.Tick) {
	if s.Over.Len() > 0 {
		s.Reset.Request()
	}
}

// TestResetKeepsTheMarks is window W8: a reset of the run wipes the run's state and leaves what
// the shard has taken from other shards. A repeat delivered after the reset is still a repeat.
func TestResetKeepsTheMarks(t *testing.T) {
	t.Parallel()

	p := newPair(t, func(_, west *node) {
		west.mail.extra = []cardinal.Part{cardinal.Signal[Whistle](cardinal.External), cardinal.System[ender]()}
		west.tune = func(o *isc.Options) { o.Duplicates = shortWindow }
	})

	p.post(t, 2, 100)
	p.published(t, 2)

	second := p.last(t)

	pump(t, func() bool { return p.inbox(t).Msgs == 0 && p.west.gotFrom(p.east).Count == 2 },
		"west to apply and acknowledge", p.west)

	before := marks(t, p.west)
	require.Len(t, before, 1)

	res := p.west.step(cardinal.Input{Sender: cardinal.HostIdentity, Body: Whistle{}})
	require.True(t, res.Changes.Reset)
	require.Equal(t, before, marks(t, p.west), "the reset wiped the record of what was taken")

	p.repeat(t, second)
	drained(t, p.js, p.west)

	require.Equal(t, uint64(1), p.west.link.Stats().Duplicates)
	require.Equal(t, uint64(2), p.west.gotFrom(p.east).Count)
}

// TestStagedShard builds the module into a shard that declares stages.
func TestStagedShard(t *testing.T) {
	t.Parallel()

	_, err := cardinal.NewShard(cardinal.ShardOptions{Stages: []cardinal.StageName{"sim"}}, isc.Module())
	require.ErrorIs(t, err, cardinal.ErrUnstagedSystem, "without InStage the module's system has no stage")

	p := newPair(t, func(east, west *node) {
		east.mail.stage, west.mail.stage = "sim", "sim"
	})

	p.post(t, 2, 100)
	p.settle(t)

	require.Equal(t, uint64(2), p.west.gotFrom(p.east).Count)
}

// TestRecoveredRefuses lists what Recovered and New will not start on.
func TestRecoveredRefuses(t *testing.T) {
	t.Parallel()

	b := startBroker(t)
	nc := b.connect(t)
	t.Cleanup(nc.Close)

	n := newNode(t, b, "world.east", mail{}).start()

	_, err := isc.New(isc.Options{Address: "world.east", Catalog: n.catalog})
	require.ErrorIs(t, err, isc.ErrOptions, "no connection")

	_, err = isc.New(isc.Options{Address: "world.east", Conn: nc})
	require.ErrorIs(t, err, isc.ErrOptions, "no catalog")

	_, err = isc.New(isc.Options{Address: "World East", Conn: nc, Catalog: n.catalog})
	require.ErrorIs(t, err, isc.ErrOptions)
	require.ErrorIs(t, err, isc.ErrAddress)

	fresh := func() *isc.Link {
		l, err := isc.New(isc.Options{Address: "world.east", Conn: nc, Catalog: n.catalog})
		require.NoError(t, err)

		t.Cleanup(func() { _ = l.Close(t.Context()) })

		return l
	}

	// The host draws a history when it starts a journal from nothing. Zero means it did not.
	require.ErrorIs(t, fresh().Recovered(n.shard, 0, 0), isc.ErrHistory)

	// A shard without the module has nowhere to keep what it has taken.
	bare, err := cardinal.NewShard(cardinal.ShardOptions{}, mail{}.modules()[0])
	require.NoError(t, err)
	require.ErrorIs(t, fresh().Recovered(bare, 1, 0), isc.ErrNoModule)

	// A catalog bound to another shard does not hold this shard's types.
	other, err := cardinal.NewShard(cardinal.ShardOptions{}, mail{west: true, extra: []cardinal.Part{
		cardinal.Outbox[Receipt](),
	}}.modules()...)
	require.NoError(t, err)
	require.ErrorIs(t, fresh().Recovered(other, 1, 0), isc.ErrNotBound)

	// Once only.
	require.ErrorIs(t, n.link.Recovered(n.shard, 1, 0), isc.ErrStarted)

	// A link that was never started ignores the tick loop and closes.
	idle := fresh()
	require.Empty(t, idle.Admit(nil))
	idle.Committed(&cardinal.TickResult{}, nil)
	idle.Durable(5)
	require.NoError(t, idle.Close(t.Context()))
}

// TestNewJournalOfTheSender is window W9 for the sender: a journal started from nothing has a
// history of its own, so its IDs, which start again, are not taken for the old ones.
func TestNewJournalOfTheSender(t *testing.T) {
	t.Parallel()

	p := newPair(t, nil)

	p.post(t, 3, 100)
	p.settle(t)

	first := p.east.history

	// The sender's journal is gone. The host draws a new history for the new one.
	wipe := func(history uint64) {
		p.east.kill()
		p.east.abandon(p.east.storage)

		p.east.storage = newGate(journal.NewMemStorage())
		p.east.history = history
		p.east.start()
		p.east.step()
		p.east.sync()
		p.east.durable()
	}

	wipe(first + 1000)

	p.post(t, 2, 200)
	pump(t, func() bool { return p.west.gotFrom(p.east).Count == 5 }, "the new life's messages", p.east, p.west)

	require.Len(t, marks(t, p.west), 2, "one mark for each life of the sender")

	// What A4 is for: a new journal under the old number. Its first IDs are the old life's first
	// IDs. Inside the duplicate window the broker takes them for republishes and stores nothing;
	// outside it the receiver finds them at or below the old life's mark. Either way they are gone,
	// and nothing can tell.
	wipe(first)

	p.post(t, 2, 300)
	pump(t, func() bool {
		lost := p.east.link.Stats().Republished + p.west.link.Stats().Duplicates

		return p.east.outbox() == 0 && p.inbox(t).Msgs == 0 && lost == 2
	}, "the reused IDs to be dealt with", p.east, p.west)

	require.Equal(t, uint64(5), p.west.gotFrom(p.east).Count, "a reused ID was taken for a new message")
}

// TestNewJournalOfTheReceiver is window W9 for the receiver: with its marks gone it takes what
// its stream still holds, in order, and goes on from there.
func TestNewJournalOfTheReceiver(t *testing.T) {
	t.Parallel()

	p := newPair(t, nil)

	p.post(t, 3, 100)
	p.settle(t)

	p.west.kill()
	p.west.abandon(p.west.storage)

	// East goes on posting while west is away. The broker holds the messages.
	p.post(t, 2, 200)
	p.published(t, 5)

	p.west.storage = newGate(journal.NewMemStorage())
	p.west.history++
	p.west.start()

	pump(t, func() bool { return p.inbox(t).Msgs == 0 && p.east.outbox() == 0 }, "west to take what waited",
		p.east, p.west)

	got := p.west.gotFrom(p.east)
	require.Equal(t, uint64(2), got.Count, "the new life applied what was still in the stream")
	require.Equal(t, uint64(5), got.Last)
}
