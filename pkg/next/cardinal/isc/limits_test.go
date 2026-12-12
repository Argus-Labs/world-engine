package isc_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/isc"
)

// The tests in this file are section 8.1 of DESIGN.md: a message the broker will never take.

// smallPayload is the max_payload of the brokers in this file, small enough for a test to pass.
const smallPayload = 4096

// Blob is a message whose size the test chooses. N numbers a sender's blobs from 1.
type Blob struct {
	N    uint64
	Data string
}

// SendBlob is a player's command: post a blob of Size bytes, numbered N, to the shard at To.
type SendBlob struct {
	To   string
	N    uint64
	Size int64
}

// BlobLog is what a shard did with blobs: what it posted, what Post.To refused and why, and the
// N of every blob it took, in order.
type BlobLog struct {
	Posted   int64
	TooLarge int64
	Full     int64
	Got      cardinal.List[uint64]
}

type blobSender struct {
	Sends cardinal.Cmds[SendBlob]
	Out   cardinal.Post[Blob]
	Log   cardinal.WriteSingleton[BlobLog]
}

func (s blobSender) Run(cardinal.Tick) {
	s.Sends.Each(func(cmd cardinal.Cmd[SendBlob]) error {
		log := s.Log.Mut()

		blob := Blob{N: cmd.Body.N, Data: strings.Repeat("b", int(cmd.Body.Size))}

		err := s.Out.To(cardinal.Address(cmd.Body.To), blob)

		switch {
		case err == nil:
			log.Posted++
		case errors.Is(err, cardinal.ErrMessageTooLarge):
			log.TooLarge++
		case errors.Is(err, cardinal.ErrOutboxFull):
			log.Full++
		default:
			return err
		}

		return nil
	})
}

type blobReceiver struct {
	In  cardinal.Cmds[Blob]
	Log cardinal.WriteSingleton[BlobLog]
}

func (s blobReceiver) Run(cardinal.Tick) {
	s.In.Each(func(cmd cardinal.Cmd[Blob]) error {
		log := s.Log.Mut()
		log.Got.Append(cmd.Body.N)

		return nil
	})
}

// blobPair is a broker with max_payload smallPayload, a sender of blobs and their receiver.
func blobPair(t *testing.T, tune func(east *node)) *pair {
	t.Helper()

	b := startBrokerWith(t, smallPayload)
	p := &pair{b: b, js: b.admin(t)}
	p.east = newNode(t, b, "world.east", mail{extra: []cardinal.Part{
		cardinal.Command[SendBlob](), cardinal.Outbox[Blob](), cardinal.Singleton[BlobLog](cardinal.PerShard),
		cardinal.System[blobSender](),
	}})
	p.west = newNode(t, b, "world.west", mail{west: true, extra: []cardinal.Part{
		cardinal.Command[Blob](cardinal.From(cardinal.Shards)), cardinal.Singleton[BlobLog](cardinal.PerShard),
		cardinal.System[blobReceiver](),
	}})

	if tune != nil {
		tune(p.east)
	}

	p.east.start()
	p.west.start()

	await(t, func() bool { return p.west.link.Stats().Sessions > 0 }, "the receiver's first session")

	return p
}

func blobLog(t *testing.T, n *node) BlobLog {
	t.Helper()

	log, ok := cardinal.GetSingleton[BlobLog](n.shard)
	require.True(t, ok)

	return log
}

func blobsGot(t *testing.T, n *node) []uint64 {
	t.Helper()

	log := blobLog(t, n)

	return slices.Collect(log.Got.Values())
}

// sendBlob makes east post a blob in a tick of its own, and reports the shard's log after it.
func (p *pair) sendBlob(t *testing.T, n uint64, size int64) BlobLog {
	t.Helper()

	p.east.step(cardinal.Input{
		Sender: cardinal.PlayerIdentity("p"), Body: SendBlob{To: string(p.west.addr), N: n, Size: size},
	})

	return blobLog(t, p.east)
}

func parkedOf(t *testing.T, n *node) map[string]isc.Parked {
	t.Helper()

	outbound, ok := cardinal.GetSingleton[isc.Outbound](n.shard)
	require.True(t, ok)

	return maps.Collect(outbound.Parked.All())
}

// deadMessages returns the messages of a node's dead-letter stream, in order.
func deadMessages(t *testing.T, js jetstream.JetStream, n *node) []*jetstream.RawStreamMsg {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()

	stream, err := js.Stream(ctx, deadStream(n.addr))
	require.NoError(t, err)

	info, err := stream.Info(ctx)
	require.NoError(t, err)

	var out []*jetstream.RawStreamMsg

	for seq := info.State.FirstSeq; seq <= info.State.LastSeq && info.State.Msgs > 0; seq++ {
		raw, err := stream.GetMsg(ctx, seq)
		require.NoError(t, err)

		out = append(out, raw)
	}

	return out
}

// TestSizerRefusesWhatTheBrokerWouldRefuse posts blobs of every size around the broker's
// max_payload from a shard whose MessageBytes is that max_payload, measured by isc.Sizer. Post.To
// refuses the ones too large in the tick that posts them; the broker takes every one it admitted,
// and the line between the two is within the room the size leaves for the history number.
func TestSizerRefusesWhatTheBrokerWouldRefuse(t *testing.T) {
	t.Parallel()

	p := blobPair(t, func(east *node) {
		east.limits, east.sized = cardinal.OutboxLimits{MessageBytes: smallPayload}, true
	})

	var (
		admitted []uint64
		largest  int64
		n        uint64
	)

	for size := int64(smallPayload - 400); size <= smallPayload; size += 2 {
		n++

		before := blobLog(t, p.east)
		after := p.sendBlob(t, n, size)

		if after.Posted > before.Posted {
			admitted = append(admitted, n)
			largest = size
		} else {
			require.Equal(t, before.TooLarge+1, after.TooLarge, "size %d", size)
		}
	}

	require.NotEmpty(t, admitted)
	require.Less(t, uint64(len(admitted)), n, "the largest blobs were refused")

	pump(t, func() bool { return len(blobsGot(t, p.west)) == len(admitted) && p.east.outbox() == 0 },
		"every admitted blob to arrive", p.east, p.west)

	// A blob the broker refused would have parked the destination, and nothing behind it would
	// have arrived.
	require.Equal(t, admitted, blobsGot(t, p.west))
	require.Zero(t, p.east.link.Stats().Parked)
	require.Empty(t, parkedOf(t, p.east))

	// The envelope and its header take a couple of hundred bytes beside the data, and the size is
	// exact but for the history number, which it counts at twenty digits.
	t.Logf("largest blob admitted: %d bytes of data, max_payload %d", largest, smallPayload)
	require.Greater(t, largest, int64(smallPayload-250), "the measure is far too cautious")
}

// TestARefusedMessageParksItsDestination posts a blob the broker will never take, with no limit
// to refuse it first, and a small one after it. The link parks the destination: it stops trying,
// the shard's state records why, and the small blob waits behind the big one. An operator drops
// the big one: it is dead-lettered without its body in the sender's own stream, and the small one
// goes.
func TestARefusedMessageParksItsDestination(t *testing.T) {
	t.Parallel()

	p := blobPair(t, nil)

	p.sendBlob(t, 1, 2*smallPayload)
	p.sendBlob(t, 2, 10)

	pump(t, func() bool { return len(parkedOf(t, p.east)) == 1 }, "the destination to be parked", p.east)

	parked := parkedOf(t, p.east)[string(p.west.addr)]
	require.Contains(t, parked.Reason, "maximum payload")
	require.Equal(t, 2, p.east.outbox(), "both blobs are still owed")

	// Not retried for ever: the attempts stop.
	errs := p.east.link.Stats().PublishErrors

	for range 50 {
		p.east.step()
		p.west.step()
		time.Sleep(2 * time.Millisecond)
	}

	require.Equal(t, errs, p.east.link.Stats().PublishErrors)
	require.Equal(t, 1, p.east.link.Stats().Parked)
	require.Empty(t, blobsGot(t, p.west), "the small blob went before the big one")

	// What an operator is shown: the destination, the broker's answer, the refused blob, and both
	// blobs waiting.
	listed := p.east.link.Parked()
	require.Len(t, listed, 1)
	require.Equal(t, p.west.addr, listed[0].To)
	require.Equal(t, parked.Reason, listed[0].Reason)
	require.Equal(t, cardinal.OutboxID{Tick: cardinal.TickNum(parked.Tick), Seq: parked.Seq}, listed[0].Refused)
	require.Equal(t, 2, listed[0].Messages)
	require.Greater(t, listed[0].Bytes, 2*smallPayload)
	require.False(t, listed[0].Since.IsZero())

	require.ErrorIs(t, p.east.link.Retry("world.nowhere"), isc.ErrNotParked)
	require.NoError(t, p.east.link.Drop(p.west.addr))

	pump(t, func() bool { return len(blobsGot(t, p.west)) == 1 && len(parkedOf(t, p.east)) == 0 },
		"the small blob to arrive", p.east, p.west)

	require.Equal(t, []uint64{2}, blobsGot(t, p.west))
	pump(t, func() bool { return p.east.outbox() == 0 }, "the outbox to drain", p.east, p.west)

	dead := deadMessages(t, p.js, p.east)
	require.Len(t, dead, 1)
	require.Equal(t, string(isc.DeadRejected), dead[0].Header.Get(isc.HeaderDeadReason))
	require.Contains(t, dead[0].Header.Get(isc.HeaderDeadDetail), "dropped by an operator")
	require.Empty(t, dead[0].Data)

	stats := p.east.link.Stats()
	require.Zero(t, stats.Parked)
	require.Equal(t, uint64(1), stats.Dropped)
	require.Empty(t, p.east.link.Parked())
}

// TestAParkedDestinationOutlivesTheProcess parks a destination, restarts the sender, and finds
// the record in its state; the new life tries the message once and parks it again. The broker is
// then made to take larger messages, an operator retries, and both blobs arrive in order.
func TestAParkedDestinationOutlivesTheProcess(t *testing.T) {
	t.Parallel()

	p := blobPair(t, nil)

	p.sendBlob(t, 1, 2*smallPayload)
	p.sendBlob(t, 2, 10)

	pump(t, func() bool { return len(parkedOf(t, p.east)) == 1 }, "the destination to be parked", p.east)
	p.east.sync()
	p.east.crash(processCrash)
	p.east.start()

	require.Len(t, parkedOf(t, p.east), 1, "the record is state")
	await(t, func() bool { return p.east.link.Stats().Parked == 1 }, "the new life to park it again")

	p.b.maxPayload = 4 * smallPayload
	p.b.restart()

	// The client learns the new max_payload when it reconnects; a retry before then is refused
	// by the client's own check and parks the destination again.
	await(t, func() bool { return p.east.nc.IsConnected() && p.east.nc.MaxPayload() == 4*smallPayload },
		"east to reconnect")
	require.NoError(t, p.east.link.Retry(p.west.addr))

	pump(t, func() bool { return len(blobsGot(t, p.west)) == 2 && len(parkedOf(t, p.east)) == 0 },
		"both blobs to arrive", p.east, p.west)

	require.Equal(t, []uint64{1, 2}, blobsGot(t, p.west))
	require.Zero(t, p.east.link.Stats().Parked)
}

// TestADeadLetterTooLargeForTheBrokerGoesWithoutItsBody sends a receiver a message it cannot
// apply that, with the dead letter's headers, is more than the broker takes. The dead letter goes
// without the body, saying how large it was, and the inbox goes on.
func TestADeadLetterTooLargeForTheBrokerGoesWithoutItsBody(t *testing.T) {
	t.Parallel()

	b := startBrokerWith(t, smallPayload)
	js := b.admin(t)

	west := newNode(t, b, "world.west", mail{west: true}).start()
	await(t, func() bool { return west.link.Stats().Sessions > 0 }, "west's first session")

	g := newGhost(t, js, west)
	big := g.envelope(g.addr, west.addr, 1, "mail.Nothing", make([]byte, smallPayload-200))
	g.publish(big)
	g.send(2, "mail.East", g.east(1))

	drained(t, js, west)

	dead := deadMessages(t, js, west)
	require.Len(t, dead, 1)
	require.Equal(t, string(isc.DeadUnknownType), dead[0].Header.Get(isc.HeaderDeadReason))
	require.Empty(t, dead[0].Data)
	require.Equal(t, strconv.Itoa(len(big)), dead[0].Header.Get(isc.HeaderDeadBytes))

	got, _ := west.ledger().Got.Get(string(g.addr))
	require.Equal(t, uint64(1), got.Count, "the message behind it was applied")
}

// TestOutboxLimitsReplayAfterACrash fills a destination's budget, with a refused post in the log
// and snapshots every two ticks, and recovers the shard after a crash: the replay refuses what the
// live run refused, reaches the same state, and answers the next post as the live run would.
func TestOutboxLimitsReplayAfterACrash(t *testing.T) {
	t.Parallel()

	p := blobPair(t, func(east *node) {
		east.limits, east.sized = cardinal.OutboxLimits{Messages: 3, MessageBytes: smallPayload}, true
		east.every = 2
	})

	// Nobody reads the shard at "world.away": its messages stay in the outbox.
	away := &node{addr: "world.away"}
	send := func(n uint64, size int64) BlobLog {
		p.east.step(cardinal.Input{
			Sender: cardinal.PlayerIdentity("p"), Body: SendBlob{To: string(away.addr), N: n, Size: size},
		})

		return blobLog(t, p.east)
	}

	send(1, 10)
	send(2, 10)
	require.Equal(t, int64(1), send(3, 2*smallPayload).TooLarge)
	send(4, 10)
	require.Equal(t, BlobLog{Posted: 3, TooLarge: 1, Full: 1}, send(5, 10))

	p.east.sync()

	digest, tick := p.east.shard.Digest(), p.east.shard.TickNum()

	p.east.crash(processCrash)
	p.east.start()

	require.Equal(t, tick, p.east.shard.TickNum())
	require.Equal(t, digest, p.east.shard.Digest(), "the recovered state is not the live one")
	require.Equal(t, 3, p.east.outbox())
	require.Equal(t, int64(2), send(6, 10).Full, "the recovered shard posted past the budget")
}
