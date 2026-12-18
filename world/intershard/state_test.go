package intershard_test

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/wire"
)

func arrived(sender string, history, epoch, tick uint64, seq uint32) world.InputItem {
	return world.InputItem{
		Sender: world.HostIdentity,
		Body: intershard.Arrived{
			Sender: sender, History: history, Epoch: epoch, Tick: tick, Seq: seq,
		},
		Durable: true,
	}
}

func marksOf(t *testing.T, sim *world.World) map[string]intershard.Mark {
	t.Helper()

	inbox := readVar[intershard.Inbox](t, sim, "isc.Inbox")

	return maps.Clone(inbox.Marks)
}

type stateOnlyGame struct {
	isc *intershard.State
}

func (g *stateOnlyGame) Update(ctx *world.Context) {
	g.isc.Process(ctx)
}

// TestMarksOnlyRise checks State.Process: a mark is the highest (Epoch, Tick, Seq) its sender's
// signals have named, whatever order they came in, and senders and histories do not mix.
func TestMarksOnlyRise(t *testing.T) {
	t.Parallel()

	sim, err := world.New(func(reg *world.Registry) world.Game {
		return &stateOnlyGame{isc: intershard.NewState(reg)}
	})
	require.NoError(t, err)
	require.True(t, intershard.HasState(sim.Schema()))

	tick := func(inputs ...world.InputItem) {
		res, tickErr := sim.Tick(inputs...)
		require.NoError(t, tickErr)

		for _, reply := range res.Replies {
			require.True(t, reply.OK(), "%+v", reply)
		}
	}

	tick(arrived("a.one", 7, 1, 3, 0), arrived("a.one", 7, 1, 3, 2), arrived("a.one", 7, 1, 3, 1))
	require.Equal(t, map[string]intershard.Mark{"a.one/7": {Epoch: 1, Tick: 3, Seq: 2}}, marksOf(t, sim))

	// A lower ID, a second history of the same sender, another sender, and a higher tick of the
	// first again, in one tick.
	tick(
		arrived("a.one", 7, 1, 2, 9),
		arrived("a.one", 8, 1, 1, 0),
		arrived("b.two", 7, 1, 9, 9),
		arrived("a.one", 7, 1, 4, 0),
	)
	require.Equal(t, map[string]intershard.Mark{
		"a.one/7": {Epoch: 1, Tick: 4},
		"a.one/8": {Epoch: 1, Tick: 1},
		"b.two/7": {Epoch: 1, Tick: 9, Seq: 9},
	}, marksOf(t, sim))

	// A higher epoch beats any lower epoch regardless of tick, and an older epoch with a higher
	// tick does not move the mark back.
	tick(arrived("a.one", 7, 2, 1, 0))
	require.Equal(t, intershard.Mark{Epoch: 2, Tick: 1}, marksOf(t, sim)["a.one/7"])

	tick(arrived("a.one", 7, 1, 999, 9))
	require.Equal(t, intershard.Mark{Epoch: 2, Tick: 1}, marksOf(t, sim)["a.one/7"])

	// A tick without signals and a signal that names the mark itself change nothing.
	tick()
	tick(arrived("a.one", 7, 2, 1, 0))
	require.Equal(t, map[string]intershard.Mark{
		"a.one/7": {Epoch: 2, Tick: 1},
		"a.one/8": {Epoch: 1, Tick: 1},
		"b.two/7": {Epoch: 1, Tick: 9, Seq: 9},
	}, marksOf(t, sim))

	// Only the host may send the signal.
	res, err := sim.Tick(world.InputItem{
		Sender: world.Address("a.one").Identity(),
		Body:   intershard.Arrived{Sender: "a.one", History: 7, Epoch: 9, Tick: 99},
	})
	require.NoError(t, err)
	require.Equal(t, world.CodeForbidden, res.Replies[0].Code)
	require.Equal(t, intershard.Mark{Epoch: 2, Tick: 1}, marksOf(t, sim)["a.one/7"])
}

// Whistle is the host's word that the run is over.
type Whistle struct{}

// TestResetKeepsTheMarks is window W8: a reset of the run wipes the run's state and leaves what
// the shard has taken from other shards. A repeat delivered after the reset is still a repeat.
func TestResetKeepsTheMarks(t *testing.T) {
	t.Parallel()

	p := newPair(t, func(_, west *node) {
		west.mail.setup = func(reg *world.Registry) func(ctx *world.Context) {
			whistle := world.NewInput[Whistle](reg, "mail.Whistle")

			return func(ctx *world.Context) {
				for range whistle.All(ctx) {
					ctx.Reset()
				}
			}
		}
		west.tune = func(o *intershard.Options) { o.Duplicates = shortWindow }
	})

	p.post(t, 2, 100)
	p.published(t, 2)

	second := p.last(t)

	pump(t, func() bool { return p.inbox(t).Msgs == 0 && p.west.gotFrom(p.east).Count == 2 },
		"west to apply and acknowledge", p.west)

	before := marks(t, p.west)
	require.Len(t, before, 1)

	res := p.west.step(world.InputItem{Sender: world.HostIdentity, Body: Whistle{}})
	require.True(t, res.Changes.Reset)
	require.Equal(t, before, marks(t, p.west), "the reset wiped the record of what was taken")

	p.repeat(t, second)
	drained(t, p.js, p.west)

	require.Equal(t, uint64(1), p.west.link.Stats().Duplicates)
	require.Equal(t, uint64(2), p.west.gotFrom(p.east).Count)
}

type bareGame struct{}

func (*bareGame) Update(*world.Context) {}

// TestRecoveredRefuses lists what Recovered and New will not start on.
func TestRecoveredRefuses(t *testing.T) {
	t.Parallel()

	b := startBroker(t)
	nc := b.connect(t)
	t.Cleanup(nc.Close)

	n := newNode(t, b, "world.east", mail{}).start()

	_, err := intershard.New(intershard.Options{Address: "world.east", Catalog: n.catalog})
	require.ErrorIs(t, err, intershard.ErrOptions, "no connection")

	_, err = intershard.New(intershard.Options{Address: "world.east", Conn: nc})
	require.ErrorIs(t, err, intershard.ErrOptions, "no catalog")

	_, err = intershard.New(intershard.Options{Address: "World East", Conn: nc, Catalog: n.catalog})
	require.ErrorIs(t, err, intershard.ErrOptions)
	require.ErrorIs(t, err, intershard.ErrAddress)

	fresh := func() *intershard.Link {
		l, newErr := intershard.New(intershard.Options{Address: "world.east", Conn: nc, Catalog: n.catalog})
		require.NoError(t, newErr)

		t.Cleanup(func() { _ = l.Close(t.Context()) })

		return l
	}

	// The host draws a history when it starts storage from nothing. Zero means it did not.
	require.ErrorIs(t, fresh().Recovered(n.shard, 0, 0, nil), intershard.ErrHistory)

	// Nil shard is rejected.
	require.ErrorIs(t, fresh().Recovered(nil, 1, 0, nil), intershard.ErrOptions)

	// A shard that did not call intershard.NewState has nowhere to keep what it has taken.
	bare, err := world.New(func(reg *world.Registry) world.Game {
		_ = world.NewVar[Ledger](reg, "mail.Ledger", world.PerWorld)

		return &bareGame{}
	})
	require.NoError(t, err)
	require.False(t, intershard.HasState(bare.Schema()))
	require.ErrorIs(t, fresh().Recovered(bare, 1, 0, nil), intershard.ErrNoState)

	// A catalog bound to another shard does not hold this shard's types.
	other, err := world.New(newMailGame(mail{
		west: true,
		setup: func(reg *world.Registry) func(*world.Context) {
			_ = world.NewOutbox[Receipt](reg, "mail.Receipt")

			return nil
		},
	}))
	require.NoError(t, err)
	require.ErrorIs(t, fresh().Recovered(other, 1, 0, nil), intershard.ErrNotBound)

	// A world whose outbox codecs were not bound via BindCodecs is rejected.
	unbound, err := world.New(newMailGame(mail{}))
	require.NoError(t, err)

	unboundCat, err := wire.ReflectCatalog(unbound.Schema())
	require.NoError(t, err)

	lUnbound, err := intershard.New(intershard.Options{Address: "world.east", Conn: nc, Catalog: unboundCat})
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnbound.Close(t.Context()) })
	require.ErrorIs(t, lUnbound.Recovered(unbound, 1, 0, nil), intershard.ErrNotBound)

	// Once only.
	require.ErrorIs(t, n.link.Recovered(n.shard, 1, 0, nil), intershard.ErrStarted)

	// A link that was never started ignores the tick loop, flushes and closes.
	idle := fresh()
	admitted, msgIDs := idle.Admit(nil)
	require.Empty(t, admitted)
	require.Empty(t, msgIDs)
	require.Empty(t, idle.Committed(&world.TickResult{}, nil))
	idle.Durable(5)
	require.NoError(t, idle.Flush(t.Context()))
	require.NoError(t, idle.Close(t.Context()))
}

// ShardNotice is an Input (not Command) that accepts shards as senders.
type ShardNotice struct {
	Value uint64
}

type SendNotice struct {
	To    string
	Value uint64
}

type NoticeLog struct {
	Values []uint64
}

// TestInboundInputType verifies that inter-shard messages can target a world.Input registered
// with world.From(world.Shards) as well as a world.Command, for both PostDurable and SendLive.
func TestInboundInputType(t *testing.T) {
	t.Parallel()

	p := newPair(t, func(east, west *node) {
		east.mail.setup = func(reg *world.Registry) func(*world.Context) {
			cmds := world.NewCommand[SendNotice](reg, "mail.SendNotice")
			out := world.NewOutbox[ShardNotice](reg, "mail.ShardNotice")

			return func(ctx *world.Context) {
				for cmd := range cmds.All(ctx) {
					if cmd.Body.Value%2 == 0 {
						out.SendLive(ctx, world.Address(cmd.Body.To), ShardNotice{Value: cmd.Body.Value})
					} else {
						_ = out.PostDurable(ctx, world.Address(cmd.Body.To), ShardNotice{Value: cmd.Body.Value})
					}
				}
			}
		}
		west.mail.setup = func(reg *world.Registry) func(*world.Context) {
			in := world.NewInput[ShardNotice](reg, "mail.ShardNotice", world.From(world.Shards))
			log := world.NewVar[NoticeLog](reg, "mail.NoticeLog", world.PerWorld)

			return func(ctx *world.Context) {
				for item := range in.All(ctx) {
					l := log.Mut()
					l.Values = append(l.Values, item.Body.Value)
				}
			}
		}
	})

	// Durable odd value and live even value, both delivered to the receiver's Input[ShardNotice].
	p.east.step(world.InputItem{
		Sender: world.PlayerIdentity("p"), Body: SendNotice{To: string(p.west.addr), Value: 1},
	})
	p.east.step(world.InputItem{
		Sender: world.PlayerIdentity("p"), Body: SendNotice{To: string(p.west.addr), Value: 2},
	})

	pump(t, func() bool {
		log := readVar[NoticeLog](t, p.west.shard, "mail.NoticeLog")

		return len(log.Values) == 2 && p.east.outbox() == 0 && p.inbox(t).Msgs == 0
	}, "both durable and live Input messages to be applied", p.east, p.west)

	log := readVar[NoticeLog](t, p.west.shard, "mail.NoticeLog")
	require.ElementsMatch(t, []uint64{1, 2}, log.Values)
	require.Zero(t, p.west.link.Stats().DeadLetters)
	require.Equal(t, uint64(1), p.west.link.Stats().Applied)
	require.Equal(t, uint64(1), p.west.link.Stats().LiveApplied)
}

// TestNewStorageOfTheSender is window W9 for the sender: storage started from nothing has a
// history of its own, so its IDs, which start again, are not taken for the old ones.
func TestNewStorageOfTheSender(t *testing.T) {
	t.Parallel()

	p := newPair(t, nil)

	p.post(t, 3, 100)
	p.settle(t)

	first := p.east.history

	// The sender's storage is gone. The host draws a new history for the new one.
	wipe := func(history uint64) {
		p.east.crash()
		p.east.store = &memStore{}
		p.east.streamEpoch = 0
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

	// What A4 is for: new storage under the old history number. Its first IDs are the old life's
	// first IDs. Inside the duplicate window the broker takes them for republishes and stores
	// nothing; outside it the receiver finds them at or below the old life's mark. Either way they
	// are gone, and nothing can tell.
	wipe(first)

	p.post(t, 2, 300)
	pump(t, func() bool {
		lost := p.east.link.Stats().Republished + p.west.link.Stats().Duplicates

		return p.east.outbox() == 0 && p.inbox(t).Msgs == 0 && lost == 2
	}, "the reused IDs to be dealt with", p.east, p.west)

	require.Equal(t, uint64(5), p.west.gotFrom(p.east).Count, "a reused ID was taken for a new message")
}

// TestNewStorageOfTheReceiver is window W9 for the receiver: with its marks gone it takes what
// its stream still holds, in order, and goes on from there.
func TestNewStorageOfTheReceiver(t *testing.T) {
	t.Parallel()

	p := newPair(t, nil)

	p.post(t, 3, 100)
	p.settle(t)

	p.west.crash()

	// East goes on posting while west is away. The broker holds the messages.
	p.post(t, 2, 200)
	p.published(t, 5)

	p.west.store = &memStore{}
	p.west.streamEpoch = 0
	p.west.history++
	p.west.start()

	pump(t, func() bool { return p.inbox(t).Msgs == 0 && p.east.outbox() == 0 }, "west to take what waited",
		p.east, p.west)

	got := p.west.gotFrom(p.east)
	require.Equal(t, uint64(2), got.Count, "the new life applied what was still in the stream")
	require.Equal(t, uint64(5), got.Last)
}
