package intershard_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// publishedWhileNotDurable runs the scenario of exit criterion 5 and returns what the broker
// saw: how many of east's messages reached west's stream while east's storage withheld sync,
// and how many once it was released.
//
// The first number is read behind a barrier, not after a pause. A link that published at commit
// time would do so from a goroutine, some time after the tick; reading the stream right after
// the ticks would let it pass by being slow. So the scenario first waits until every message the
// link has handed to a publisher is acknowledged by the broker. The real link has handed over
// none, and the wait ends at once. A link that hands over at commit has handed over all of
// them, and the wait ends when they are all in the stream.
func publishedWhileNotDurable(t *testing.T, atCommit bool) (uint64, uint64) {
	t.Helper()

	const ticks, perTick = 5, 2

	p := newPair(t, nil)

	if atCommit {
		p.east.link.PublishAtCommit()
	}

	// A canary goes all the way first: the path from a post to the broker works, so a zero
	// below means "withheld", not "broken".
	p.post(t, 1, 1)
	p.published(t, 1)
	require.Equal(t, uint64(1), p.inbox(t).LastSeq)

	p.east.storage.hold()

	for i := range ticks {
		p.east.step(p.east.send(p.west, perTick, uint64(100+10*i)))
	}

	p.east.storage.waitBlocked()

	// The journal says so itself: the ticks ran and are not durable.
	require.Less(t, p.east.driver.Durable(), p.east.shard.TickNum()-ticks+1)

	// The posts committed (and the canary's acknowledgement with them). A link that publishes at
	// commit has the broker acknowledge them while the ticks go on, and a later tick may already
	// have taken some out of the outbox: there, that they reached the broker says they committed.
	if !atCommit {
		require.Equal(t, ticks*perTick, p.east.outbox(),
			"the posts committed (and the canary's acknowledgement with them)")
	}

	await(t, func() bool {
		stats := p.east.link.Stats()

		return stats.Released == stats.Published
	}, "the publishers to be idle")

	withheld := p.inbox(t).LastSeq - 1

	p.east.storage.release()
	p.settle(t)

	return withheld, p.inbox(t).LastSeq - 1
}

// TestNothingIsPublishedBeforeItsTickIsDurable is exit criterion 5 and invariant S1.
func TestNothingIsPublishedBeforeItsTickIsDurable(t *testing.T) {
	t.Parallel()

	withheld, released := publishedWhileNotDurable(t, false)

	require.Zero(t, withheld, "messages reached the broker while their ticks were not durable")
	require.Equal(t, uint64(10), released, "the messages did not appear once their ticks were durable")
}

// TestPublishAtCommitIsCaught shows that the test above can fail: on a link that hands a tick's
// posts to the publishers when the tick commits, the same scenario sees every message at the
// broker while the storage still withholds sync.
func TestPublishAtCommitIsCaught(t *testing.T) {
	t.Parallel()

	withheld, _ := publishedWhileNotDurable(t, true)

	require.Equal(t, uint64(10), withheld,
		"the scenario did not see the messages a commit-time publisher sent before durability")
}
