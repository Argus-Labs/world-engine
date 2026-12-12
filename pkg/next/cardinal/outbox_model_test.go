package cardinal_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// fzPosted is one message of a ChangeSet of the fuzz module: its ID, its outbox number, its
// address number and the number its body was derived from.
type fzPosted struct {
	id   cardinal.OutboxID
	box  int
	addr int
	v    int64
}

func fzPostedOf(t *testing.T, res cardinal.TickResult) []fzPosted {
	t.Helper()

	var out []fzPosted

	for _, msg := range res.Changes.Outbox {
		posted := fzPosted{id: msg.ID, addr: -1}

		for i, addr := range fzAddrs {
			if addr == msg.To {
				posted.addr = i
			}
		}

		switch body := msg.Value().(type) {
		case fzMail:
			posted.v = body.V
		case fzParcel:
			posted.box, posted.v = 1, body.V
			require.True(t, sameParcel(body, body.V))
		default:
			require.Fail(t, "unexpected message type", "%T", body)
		}

		out = append(out, posted)
	}

	return out
}

// TestOutboxEqualsModel runs hand-written ticks that post and acknowledge through the fuzz
// harness. The harness checks every tick against the model, a second shard, a checkpoint taken
// and restored around the tick, and at the end a new shard loaded from the first one's view; each
// case then pins the outcome by hand. FuzzShardVsModel checks the same on arbitrary ticks.
func TestOutboxEqualsModel(t *testing.T) {
	t.Parallel()

	start := func(t *testing.T) *fzHarness {
		t.Helper()

		h := newFzHarness(t, nil)
		h.prefill(t, 6)

		return h
	}

	commit := func(t *testing.T, h *fzHarness, spec fzSpec) cardinal.TickResult {
		t.Helper()

		res, err := h.run(t, h.d.build(spec), true)
		require.NoError(t, err)

		return res
	}

	t.Run("posts from every place a system can post, and none from a rejected command", func(t *testing.T) {
		t.Parallel()

		h := start(t)
		res := commit(t, h, fzSpec{
			pre: []fzOp{fzMailTo(0, 1), fzParcelTo(1, 2)},
			cmds: []fzCmdSpec{
				fzAccept(fzMailTo(2, 3)),
				fzReject(fzMailTo(0, 4), fzParcelTo(0, 5)),
				fzOutcome(outcomeError, fzParcelTo(0, 50)),
				fzAccept(fzParcelTo(1, 6)),
			},
			post:  []fzOp{fzMailTo(0, 7)},
			pre2:  []fzOp{fzParcelTo(2, 8)},
			cmds2: []fzCmdSpec{fzReject(fzMailTo(1, 9)), fzAccept(fzMailTo(1, 10))},
			ptrs:  0b10110,
		})

		assert.Equal(t, []fzPosted{
			{id: obID(1, 0), box: 0, addr: 0, v: 1},
			{id: obID(1, 1), box: 1, addr: 1, v: 2},
			{id: obID(1, 2), box: 0, addr: 2, v: 3},
			{id: obID(1, 3), box: 1, addr: 1, v: 6},
			{id: obID(1, 4), box: 0, addr: 0, v: 7},
			{id: obID(1, 5), box: 1, addr: 2, v: 8},
			{id: obID(1, 6), box: 0, addr: 1, v: 10},
		}, fzPostedOf(t, res))

		h.finish(t)
	})

	t.Run("a command no system reaches posts nothing", func(t *testing.T) {
		t.Parallel()

		h := start(t)
		res := commit(t, h, fzSpec{
			pre:      []fzOp{fzMailTo(0, 1)},
			skipEach: true,
			cmds:     []fzCmdSpec{fzAccept(fzMailTo(0, 2))},
			post:     []fzOp{fzParcelTo(0, 3)},
		})

		assert.Equal(t, cardinal.CodeUnhandled, res.Replies[1].Code)
		assert.Equal(t, []fzPosted{{id: obID(1, 0), v: 1}, {id: obID(1, 1), box: 1, v: 3}}, fzPostedOf(t, res))

		h.finish(t)
	})

	t.Run("an aborted tick posts nothing, acknowledges nothing, and uses up no ID", func(t *testing.T) {
		t.Parallel()

		h := start(t)
		commit(t, h, fzSpec{pre: []fzOp{fzMailTo(0, 1), fzParcelTo(0, 2)}})

		for _, poison := range []fzSpec{
			{pre: []fzOp{fzMailTo(1, 3), fzPanic()}, acks: []cardinal.OutboxID{obID(1, 0)}},
			{
				pre:  []fzOp{fzParcelTo(1, 3)},
				cmds: []fzCmdSpec{fzAccept(fzMailTo(1, 4)), fzOutcome(outcomePanic, fzMailTo(1, 5))},
				acks: []cardinal.OutboxID{obID(1, 1)},
			},
			{
				cmds: []fzCmdSpec{fzOutcome(outcomeSwallow, fzMailTo(1, 6))},
				post: []fzOp{fzParcelTo(2, 7)},
				acks: []cardinal.OutboxID{obID(1, 0), obID(1, 1)},
			},
			{pre2: []fzOp{fzMailTo(1, 8), fzPanic()}, pre: []fzOp{fzParcelTo(2, 9)}},
		} {
			_, err := h.run(t, h.d.build(poison), true)
			require.ErrorIs(t, err, cardinal.ErrTickAborted)
		}

		require.Len(t, cardinal.OutboxOf[fzMail](h.first), 1)
		require.Len(t, cardinal.OutboxOf[fzParcel](h.first), 1)

		res := commit(t, h, fzSpec{pre: []fzOp{fzMailTo(2, 10)}, pre2: []fzOp{fzMailTo(2, 11)}})
		assert.Equal(t,
			[]fzPosted{{id: obID(2, 0), addr: 2, v: 10}, {id: obID(2, 1), addr: 2, v: 11}}, fzPostedOf(t, res))

		h.finish(t)
	})

	t.Run("acknowledgements: once, twice, unknown, and of the tick's own post", func(t *testing.T) {
		t.Parallel()

		h := start(t)
		commit(t, h, fzSpec{pre: []fzOp{fzMailTo(0, 1), fzParcelTo(0, 2), fzMailTo(1, 3), fzParcelTo(1, 4)}})

		res := commit(t, h, fzSpec{
			pre:  []fzOp{fzMailTo(0, 5)},
			acks: []cardinal.OutboxID{obID(1, 2), obID(1, 1), obID(1, 2), obID(7, 0), obID(2, 0), obID(1, 9)},
			ptrs: 0b101010,
		})

		assert.Equal(t, []cardinal.OutboxID{obID(1, 1), obID(1, 2)}, res.Changes.OutboxAcked)
		assert.Equal(t, []fzPosted{{id: obID(2, 0), v: 5}}, fzPostedOf(t, res))
		assert.Equal(t, []cardinal.Posted[fzMail]{
			{ID: obID(1, 0), To: fzAddrs[0], Body: fzMail{V: 1}},
			{ID: obID(2, 0), To: fzAddrs[0], Body: fzMail{V: 5}},
		}, cardinal.OutboxOf[fzMail](h.first))

		// The same acknowledgements again, a tick later: only the one that was too early works now.
		res = commit(t, h, fzSpec{acks: []cardinal.OutboxID{obID(1, 2), obID(1, 1), obID(2, 0)}})
		assert.Equal(t, []cardinal.OutboxID{obID(2, 0)}, res.Changes.OutboxAcked)

		res = commit(t, h, fzSpec{acks: []cardinal.OutboxID{obID(1, 0), obID(1, 3)}})
		assert.Equal(t, []cardinal.OutboxID{obID(1, 0), obID(1, 3)}, res.Changes.OutboxAcked)
		assert.Nil(t, cardinal.OutboxOf[fzMail](h.first))
		assert.Nil(t, cardinal.OutboxOf[fzParcel](h.first))

		h.finish(t)
	})

	t.Run("a reset keeps both outboxes, the resetting tick's posts included", func(t *testing.T) {
		t.Parallel()

		h := start(t)
		commit(t, h, fzSpec{pre: []fzOp{fzMailTo(0, 1), fzParcelTo(0, 2)}})

		res := commit(t, h, fzSpec{
			pre:  []fzOp{fzMailTo(1, 3), fzResetRun(), fzParcelTo(1, 4)},
			acks: []cardinal.OutboxID{obID(1, 0)},
		})
		require.True(t, res.Changes.Reset)
		assert.Equal(
			t,
			[]fzPosted{{id: obID(2, 0), addr: 1, v: 3}, {id: obID(2, 1), box: 1, addr: 1, v: 4}},
			fzPostedOf(t, res),
		)
		assert.Equal(t, []cardinal.OutboxID{obID(1, 0)}, res.Changes.OutboxAcked)

		// The tick after the reset runs the Init system and then posts and acknowledges as ever.
		res = commit(t, h, fzSpec{pre: []fzOp{fzMailTo(2, 5)}, acks: []cardinal.OutboxID{obID(1, 1), obID(2, 0)}})
		assert.Equal(t, []cardinal.OutboxID{obID(1, 1), obID(2, 0)}, res.Changes.OutboxAcked)
		assert.Equal(t, []cardinal.Posted[fzMail]{{ID: obID(3, 0), To: fzAddrs[2], Body: fzMail{V: 5}}},
			cardinal.OutboxOf[fzMail](h.first))
		assert.Len(t, cardinal.OutboxOf[fzParcel](h.first), 1)

		h.finish(t)
	})
}
