package cardinal_test

import (
	"errors"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// limNote is the message of the outbox limit tests. It measures len(Text) plus limOverhead.
type limNote struct {
	Text string
}

const limOverhead = 10

// limSend is a player's command: post Count notes of Size characters to To, then fail or panic
// if asked to.
type limSend struct {
	To    cardinal.Address
	Count int64
	Size  int64
	Fail  bool
	Panic bool
}

// limTally counts what the game saw of its posts: posted, refused as full, refused as too large.
type limTally struct {
	OK       int64
	Full     int64
	TooLarge int64
}

type limPoster struct {
	Sends cardinal.Cmds[limSend]
	Notes cardinal.Post[limNote]
	Tally cardinal.WriteSingleton[limTally]
}

func (s limPoster) Run(cardinal.Tick) {
	s.Sends.Each(func(c cardinal.Cmd[limSend]) error {
		tally := s.Tally.Mut()

		for range c.Body.Count {
			err := s.Notes.To(c.Body.To, limNote{Text: strings.Repeat("x", int(c.Body.Size))})

			switch {
			case err == nil:
				tally.OK++
			case errors.Is(err, cardinal.ErrOutboxFull):
				tally.Full++
			case errors.Is(err, cardinal.ErrMessageTooLarge):
				tally.TooLarge++
			default:
				panic(err)
			}
		}

		if c.Body.Panic {
			panic("lim: asked to")
		}

		if c.Body.Fail {
			return cardinal.Reject("asked to")
		}

		return nil
	})
}

var (
	limA = cardinal.ShardAddress("game", "a")
	limB = cardinal.ShardAddress("game", "b")
)

// limSize measures a limNote as len(Text) plus limOverhead. It checks that it is given the
// schema and only ever asked about limNote.
func limSize(schema []cardinal.SchemaEntry) (func(cardinal.OutboxMessage) int, error) {
	if len(schema) == 0 {
		return nil, errors.New("no schema")
	}

	return func(msg cardinal.OutboxMessage) int {
		return len((*limNote)(msg.Body).Text) + limOverhead
	}, nil
}

func limShard(t *testing.T, limits cardinal.OutboxLimits) *cardinal.Shard {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{Outbox: limits}, cardinal.Module("lim",
		cardinal.Outbox[limNote](),
		cardinal.Command[limSend](),
		cardinal.Singleton[limTally](),
		cardinal.System[limPoster](),
	))
	require.NoError(t, err)

	return shard
}

func limTick(t *testing.T, shard *cardinal.Shard, bodies ...any) (cardinal.TickResult, limTally) {
	t.Helper()

	before, _ := cardinal.GetSingleton[limTally](shard)

	res, err := shard.Tick(limIn(bodies...))
	require.NoError(t, err)
	require.Equal(t, shard.Digest(), shard.RecomputeDigest(), "the incremental digest drifted")

	after, _ := cardinal.GetSingleton[limTally](shard)

	return res, limTally{
		OK: after.OK - before.OK, Full: after.Full - before.Full, TooLarge: after.TooLarge - before.TooLarge,
	}
}

func limAck(id cardinal.OutboxID) cardinal.OutboxAck {
	return cardinal.OutboxAck{ID: id}
}

// limIn builds a tick's inputs: a limSend comes from a player, anything else from the host.
func limIn(bodies ...any) cardinal.TickInput {
	inputs := make([]cardinal.Input, len(bodies))

	for i, body := range bodies {
		sender := cardinal.HostIdentity
		if _, ok := body.(limSend); ok {
			sender = obHuman
		}

		inputs[i] = cardinal.Input{Sender: sender, Seq: uint64(i), Body: body}
	}

	return cardinal.TickInput{Inputs: inputs}
}

// TestOutboxLimitsRefuseAPostInItsOwnTick: with two messages allowed per destination, the third
// post to one destination in a tick is refused in that tick, the game sees it, and it takes no
// ID. An acknowledgement makes room when its tick commits.
func TestOutboxLimitsRefuseAPostInItsOwnTick(t *testing.T) {
	t.Parallel()

	shard := limShard(t, cardinal.OutboxLimits{Messages: 2})

	res, tally := limTick(t, shard, limSendOf(limA, 3, 1), limSendOf(limB, 1, 1))
	require.Equal(t, limTally{OK: 3, Full: 1}, tally)
	require.Equal(t, []cardinal.OutboxID{obID(1, 0), obID(1, 1), obID(1, 2)}, obIDs(res.Changes),
		"the refused post took no ID")
	require.Equal(t, map[cardinal.Address][2]int{limA: {2, 0}, limB: {1, 0}}, cardinal.OutboxUse(shard))

	// The acknowledgement leaves the outbox when its tick commits, so a post in the same tick
	// still finds the destination full.
	_, tally = limTick(t, shard, limAck(obID(1, 0)), limSendOf(limA, 1, 1))
	require.Equal(t, limTally{Full: 1}, tally)

	_, tally = limTick(t, shard, limSendOf(limA, 2, 1))
	require.Equal(t, limTally{OK: 1, Full: 1}, tally)
	require.Equal(t, map[cardinal.Address][2]int{limA: {2, 0}, limB: {1, 0}}, cardinal.OutboxUse(shard))

	// A destination whose messages are all acknowledged is forgotten.
	limTick(t, shard, limAck(obID(1, 2)))
	require.Equal(t, map[cardinal.Address][2]int{limA: {2, 0}}, cardinal.OutboxUse(shard))
}

// TestOutboxLimitsMeasureMessages: a message larger than MessageBytes is refused, and the bytes a
// destination holds are bounded by Bytes, as Size measures them.
func TestOutboxLimitsMeasureMessages(t *testing.T) {
	t.Parallel()

	shard := limShard(t, cardinal.OutboxLimits{MessageBytes: 20, Bytes: 50, Size: limSize})

	// 25 bytes: too large. 18 bytes: two fit in 50, a third would make 54.
	_, tally := limTick(t, shard, limSendOf(limA, 1, 15), limSendOf(limA, 3, 8), limSendOf(limB, 1, 10))
	require.Equal(t, limTally{OK: 3, Full: 1, TooLarge: 1}, tally)
	require.Equal(t, map[cardinal.Address][2]int{limA: {2, 36}, limB: {1, 20}}, cardinal.OutboxUse(shard))

	// 14 bytes still fit beside 36.
	_, tally = limTick(t, shard, limSendOf(limA, 1, 4))
	require.Equal(t, limTally{OK: 1}, tally)
}

// TestOutboxLimitsGiveBackWhatIsUndone: a rejected command and an aborted tick give back the share
// of what they posted.
func TestOutboxLimitsGiveBackWhatIsUndone(t *testing.T) {
	t.Parallel()

	shard := limShard(t, cardinal.OutboxLimits{Messages: 2, Bytes: 40, Size: limSize})

	failing := limSendOf(limA, 2, 1)
	failing.Fail = true

	res, tally := limTick(t, shard, failing, limSendOf(limA, 2, 1))
	require.Equal(t, cardinal.CodeRejected, res.Replies[0].Code)
	require.Equal(t, limTally{OK: 2}, tally, "the rejected command's posts were given back")
	require.Equal(t, []cardinal.OutboxID{obID(1, 0), obID(1, 1)}, obIDs(res.Changes))

	limTick(t, shard, limAck(obID(1, 0)), limAck(obID(1, 1)))
	require.Empty(t, cardinal.OutboxUse(shard))

	panicking := limSendOf(limA, 2, 1)
	panicking.Panic = true

	_, err := shard.Tick(limIn(panicking))
	require.ErrorIs(t, err, cardinal.ErrTickAborted)
	require.Empty(t, cardinal.OutboxUse(shard), "the aborted tick's posts were given back")

	_, tally = limTick(t, shard, limSendOf(limA, 3, 1))
	require.Equal(t, limTally{OK: 2, Full: 1}, tally)
}

// TestOutboxLimitsFollowTheState: a shard loaded from another's view, and a shard restored from a
// checkpoint, count what their outboxes hold and answer the next post as the original does.
func TestOutboxLimitsFollowTheState(t *testing.T) {
	t.Parallel()

	limits := cardinal.OutboxLimits{Messages: 3, Bytes: 60, Size: limSize}
	shard := limShard(t, limits)

	limTick(t, shard, limSendOf(limA, 2, 5), limSendOf(limB, 1, 30))

	loaded := limShard(t, limits)
	require.NoError(t, loaded.Load(shard.View()))
	require.Equal(t, cardinal.OutboxUse(shard), cardinal.OutboxUse(loaded))

	saved := shard.Checkpoint()

	next := []any{limSendOf(limA, 2, 5), limSendOf(limB, 1, 30)}
	res, tally := limTick(t, shard, next...)
	require.Equal(t, limTally{OK: 1, Full: 2}, tally)

	got, again := limTick(t, loaded, next...)
	require.Equal(t, tally, again)
	require.Equal(t, res.Digest, got.Digest)

	require.NoError(t, shard.Restore(saved))
	require.Equal(t, cardinal.OutboxUse(loaded)[limB], cardinal.OutboxUse(shard)[limB])
	require.Equal(t, [2]int{2, 30}, cardinal.OutboxUse(shard)[limA])
}

// TestOutboxLimitsAreChecked: NewShard refuses limits it cannot keep.
func TestOutboxLimitsAreChecked(t *testing.T) {
	t.Parallel()

	failing := func([]cardinal.SchemaEntry) (func(cardinal.OutboxMessage) int, error) {
		return nil, errors.New("no")
	}

	for name, limits := range map[string]cardinal.OutboxLimits{
		"negative":            {Messages: -1},
		"bytes without size":  {Bytes: 10},
		"message bytes alone": {MessageBytes: 10},
		"size fails":          {Bytes: 10, Size: failing},
	} {
		_, err := cardinal.NewShard(cardinal.ShardOptions{Outbox: limits}, cardinal.Module("lim",
			cardinal.Outbox[limNote](), cardinal.Command[limSend](), cardinal.Singleton[limTally](),
			cardinal.System[limPoster](),
		))
		require.ErrorIs(t, err, cardinal.ErrInvalidLimits, name)
	}

	require.Nil(t, cardinal.OutboxUse(limShard(t, cardinal.OutboxLimits{})), "no limits, no limiter")
}

// TestOutboxLimitsCountWhatTheOutboxesHold runs seeded ticks of posts, rejected commands, aborted
// ticks and acknowledgements, and after each checks the limiter's count against one taken from
// the state, and the outcome of every tick against a shard loaded from the first one's view.
func TestOutboxLimitsCountWhatTheOutboxesHold(t *testing.T) {
	t.Parallel()

	limits := cardinal.OutboxLimits{Messages: 6, Bytes: 120, MessageBytes: 30, Size: limSize}
	addrs := []cardinal.Address{limA, limB, cardinal.ShardAddress("game", "c")}

	for seed := range uint64(20) {
		rng := rand.New(rand.NewPCG(seed, 2026))
		shard := limShard(t, limits)

		for range 60 {
			var bodies []any

			for range rng.IntN(4) {
				send := limSendOf(addrs[rng.IntN(len(addrs))], int64(rng.IntN(4)), int64(rng.IntN(25)))
				send.Fail = rng.IntN(5) == 0
				bodies = append(bodies, send)
			}

			// Acknowledge about half of what is held.
			view := shard.View()
			for i := range view.Outboxes() {
				box := view.Outbox(i)
				for j := range box.Len() {
					if rng.IntN(2) == 0 {
						bodies = append(bodies, limAck(box.Message(j).ID))
					}
				}
			}

			if rng.IntN(8) == 0 {
				poison := limSendOf(addrs[0], 1, 1)
				poison.Panic = true

				_, err := shard.Tick(limIn(append(bodies, poison)...))
				require.ErrorIs(t, err, cardinal.ErrTickAborted)
			}

			twin := limShard(t, limits)
			require.NoError(t, twin.Load(shard.View()))

			res, tally := limTick(t, shard, bodies...)
			again, twinTally := limTick(t, twin, bodies...)

			require.Equal(t, tally, twinTally, "seed %d", seed)
			require.Equal(t, res.Digest, again.Digest, "seed %d", seed)
			require.Equal(t, counted(shard), cardinal.OutboxUse(shard), "seed %d", seed)
		}
	}
}

// counted returns, for each destination, how many messages the shard's outboxes hold and how many
// bytes they measure.
func counted(shard *cardinal.Shard) map[cardinal.Address][2]int {
	out := make(map[cardinal.Address][2]int)

	view := shard.View()
	for i := range view.Outboxes() {
		box := view.Outbox(i)
		for j := range box.Len() {
			msg := box.Message(j)
			use := out[msg.To]
			out[msg.To] = [2]int{use[0] + 1, use[1] + len((*limNote)(msg.Body).Text) + limOverhead}
		}
	}

	return out
}

func limSendOf(to cardinal.Address, count, size int64) limSend {
	return limSend{To: to, Count: count, Size: size}
}
