package cardinal_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// obNote and obBill are the two message types of the outbox tests.
type obNote struct {
	Text string
	N    int64
}

type obBill struct {
	Amount int64
}

// obSend is a player's command to post something: a note, a bill, or a note, a bill and a second
// note in that order. It can then fail, panic or reset the run.
type obSend struct {
	To    cardinal.Address
	Text  string
	Bill  int64
	Fail  bool
	Panic bool
	Reset bool
}

// obPulse makes the mailer post Count notes before it looks at its commands.
type obPulse struct {
	Count int64
}

// obHello is a message from another shard.
type obHello struct {
	Text string
}

var (
	obHome  = cardinal.ShardAddress("game", "home")
	obAway  = cardinal.ShardAddress("game", "away")
	obHuman = cardinal.PlayerIdentity("ob")
)

type obMailer struct {
	Sends cardinal.Cmds[obSend]
	Pulse cardinal.Recv[obPulse]
	Notes cardinal.Post[obNote]
	Bills cardinal.Post[obBill]
	Reset cardinal.Reset
}

func (s obMailer) Run(cardinal.Tick) {
	for pulse := range s.Pulse.All() {
		for i := range pulse.Count {
			s.Notes.To(obHome, obNote{Text: "pulse", N: i})
		}
	}

	s.Sends.Each(func(c cardinal.Cmd[obSend]) error {
		send := c.Body

		if send.Text != "" {
			s.Notes.To(send.To, obNote{Text: send.Text})
		}

		if send.Bill != 0 {
			s.Bills.To(send.To, obBill{Amount: send.Bill})
		}

		if send.Text != "" && send.Bill != 0 {
			s.Notes.To(send.To, obNote{Text: send.Text + " again"})
		}

		if send.Reset {
			s.Reset.Request()
		}

		if send.Panic {
			panic("ob: boom")
		}

		if send.Fail {
			return cardinal.Reject("ob says no")
		}

		return nil
	})
}

// obGreeter answers a message from another shard with a note posted back to it.
type obGreeter struct {
	Hellos cardinal.Cmds[obHello]
	Notes  cardinal.Post[obNote]
}

func (s obGreeter) Run(cardinal.Tick) {
	s.Hellos.Each(func(c cardinal.Cmd[obHello]) error {
		from, ok := c.Sender.Address()
		if !ok {
			return cardinal.Reject("not from a shard")
		}

		s.Notes.To(from, obNote{Text: "re: " + c.Body.Text})

		return nil
	})
}

func obModule() cardinal.ModuleDef {
	return cardinal.Module("ob",
		cardinal.Outbox[obNote](),
		cardinal.Outbox[obBill](cardinal.PerShard),
		cardinal.Command[obSend](),
		cardinal.Command[obHello](cardinal.From(cardinal.Shards)),
		cardinal.Signal[obPulse](cardinal.External),
		cardinal.System[obMailer](),
		cardinal.System[obGreeter](),
	)
}

func obShard(t *testing.T) *cardinal.Shard {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, obModule())
	require.NoError(t, err)

	return shard
}

// obIn builds a tick's inputs: an obSend comes from a player, an obHello from the away shard,
// anything else from the host.
func obIn(bodies ...any) cardinal.TickInput {
	inputs := make([]cardinal.Input, len(bodies))

	for i, body := range bodies {
		sender := cardinal.HostIdentity

		switch body.(type) {
		case obSend:
			sender = obHuman
		case obHello:
			sender = obAway.Identity()
		}

		inputs[i] = cardinal.Input{Sender: sender, Seq: uint64(i), Body: body}
	}

	return cardinal.TickInput{Inputs: inputs}
}

func obTick(t *testing.T, shard *cardinal.Shard, bodies ...any) cardinal.TickResult {
	t.Helper()

	res, err := shard.Tick(obIn(bodies...))
	require.NoError(t, err)
	require.Equal(t, shard.Digest(), shard.RecomputeDigest(), "the incremental digest drifted")

	return res
}

func obID(tick cardinal.TickNum, seq uint32) cardinal.OutboxID {
	return cardinal.OutboxID{Tick: tick, Seq: seq}
}

func obAck(tick cardinal.TickNum, seq uint32) cardinal.OutboxAck {
	return cardinal.OutboxAck{ID: obID(tick, seq)}
}

// obIDs returns the IDs of a ChangeSet's posted messages.
func obIDs(changes cardinal.ChangeSet) []cardinal.OutboxID {
	var ids []cardinal.OutboxID
	for _, msg := range changes.Outbox {
		ids = append(ids, msg.ID)
	}

	return ids
}

// TestOutboxPostCommitAck: a posted message is listed in its tick's ChangeSet with its ID,
// destination, type and body, is state from then on, and leaves the outbox when the tick that
// carries its acknowledgement commits.
func TestOutboxPostCommitAck(t *testing.T) {
	t.Parallel()

	shard := obShard(t)
	empty := shard.Digest()

	res := obTick(t, shard, obSend{To: obHome, Text: "hi"})
	require.True(t, res.Replies[0].OK())
	require.Len(t, res.Changes.Outbox, 1)

	msg := res.Changes.Outbox[0]
	assert.Equal(t, obID(1, 0), msg.ID)
	assert.Equal(t, obHome, msg.To)
	assert.Equal(t, "ob.obNote", msg.Entry.Name)
	assert.Equal(t, cardinal.KindOutbox, msg.Entry.Kind)
	assert.Equal(t, obNote{Text: "hi"}, *(*obNote)(msg.Body))
	assert.Equal(t, obNote{Text: "hi"}, msg.Value())
	assert.Empty(t, res.Changes.OutboxAcked)

	want := []cardinal.Posted[obNote]{{ID: obID(1, 0), To: obHome, Body: obNote{Text: "hi"}}}
	assert.Equal(t, want, cardinal.PostedOf[obNote](res.Changes))
	assert.Nil(t, cardinal.PostedOf[obBill](res.Changes))

	// It is state: in the view and in the digest, tick after tick, until acknowledged.
	posted := shard.Digest()
	require.NotEqual(t, empty, posted)

	for range 3 {
		res = obTick(t, shard)
		assert.Empty(t, res.Changes.Outbox, "a message is listed by the tick that posted it and no other")
		assert.Equal(t, want, cardinal.OutboxOf[obNote](shard))
	}

	notes, ok := shard.View().OutboxByName("ob.obNote")
	require.True(t, ok)
	require.Equal(t, 1, notes.Len())
	assert.Equal(t, obID(1, 0), notes.Message(0).ID)
	assert.Equal(t, obNote{Text: "hi"}, *(*obNote)(notes.Message(0).Body))

	res = obTick(t, shard, obAck(1, 0))
	require.True(t, res.Replies[0].OK())
	assert.Equal(t, []cardinal.OutboxID{obID(1, 0)}, res.Changes.OutboxAcked)
	assert.Empty(t, res.Changes.Outbox)
	assert.Nil(t, cardinal.OutboxOf[obNote](shard))
	assert.Zero(t, notes.Len())

	// An empty outbox is an empty outbox, however it got empty: only the tick number differs.
	fresh := obShard(t)
	for range int(shard.TickNum()) {
		obTick(t, fresh)
	}

	assert.Equal(t, fresh.Digest(), shard.Digest())
}

// TestOutboxIDsNumberATicksPosts: a tick's messages are numbered from 0 in the order they were
// posted, across outboxes and systems, and the ChangeSet lists them in that order.
func TestOutboxIDsNumberATicksPosts(t *testing.T) {
	t.Parallel()

	shard := obShard(t)

	res := obTick(t, shard,
		obPulse{Count: 2},
		obSend{To: obAway, Text: "a", Bill: 7},
		obHello{Text: "yo"},
		obSend{To: obHome, Bill: 9},
	)

	type row struct {
		id   cardinal.OutboxID
		to   cardinal.Address
		body any
	}

	var got []row
	for _, msg := range res.Changes.Outbox {
		got = append(got, row{msg.ID, msg.To, msg.Value()})
	}

	// The mailer runs first: its pulse posts, then its commands in arrival order. The greeter's
	// answer comes last though its command arrived before the mailer's second.
	assert.Equal(t, []row{
		{obID(1, 0), obHome, obNote{Text: "pulse", N: 0}},
		{obID(1, 1), obHome, obNote{Text: "pulse", N: 1}},
		{obID(1, 2), obAway, obNote{Text: "a"}},
		{obID(1, 3), obAway, obBill{Amount: 7}},
		{obID(1, 4), obAway, obNote{Text: "a again"}},
		{obID(1, 5), obHome, obBill{Amount: 9}},
		{obID(1, 6), obAway, obNote{Text: "re: yo"}},
	}, got)

	// Each outbox holds its own messages in ID order.
	assert.Equal(t, []cardinal.Posted[obBill]{
		{ID: obID(1, 3), To: obAway, Body: obBill{Amount: 7}},
		{ID: obID(1, 5), To: obHome, Body: obBill{Amount: 9}},
	}, cardinal.OutboxOf[obBill](shard))

	// The next tick starts numbering again.
	res = obTick(t, shard, obSend{To: obHome, Text: "b"})
	assert.Equal(t, []cardinal.OutboxID{obID(2, 0)}, obIDs(res.Changes))
}

// TestOutboxRejectedCommandPostsNothing: a command that returns an error takes back what it
// posted and the IDs it used, whatever was posted before it and whatever outbox it posted to.
func TestOutboxRejectedCommandPostsNothing(t *testing.T) {
	t.Parallel()

	shard := obShard(t)

	res := obTick(t, shard,
		obPulse{Count: 1},
		obSend{To: obHome, Text: "kept"},
		obSend{To: obAway, Text: "lost", Bill: 5, Fail: true},
		obSend{To: obAway, Bill: 6},
		obSend{To: obAway, Text: "lost too", Fail: true},
		obSend{To: obHome, Text: "last"},
	)

	assert.Equal(t, cardinal.CodeRejected, res.Replies[2].Code)
	assert.Equal(t, cardinal.CodeRejected, res.Replies[4].Code)

	// Numbered 0 to 3 with no gap where the rejected commands were.
	assert.Equal(t, []cardinal.OutboxID{obID(1, 0), obID(1, 1), obID(1, 2), obID(1, 3)}, obIDs(res.Changes))
	assert.Equal(t, []cardinal.Posted[obNote]{
		{ID: obID(1, 0), To: obHome, Body: obNote{Text: "pulse"}},
		{ID: obID(1, 1), To: obHome, Body: obNote{Text: "kept"}},
		{ID: obID(1, 3), To: obHome, Body: obNote{Text: "last"}},
	}, cardinal.OutboxOf[obNote](shard))
	assert.Equal(t, []cardinal.Posted[obBill]{
		{ID: obID(1, 2), To: obAway, Body: obBill{Amount: 6}},
	}, cardinal.OutboxOf[obBill](shard))

	// A shard that never saw the rejected commands is the same shard.
	twin := obShard(t)
	obTick(t, twin,
		obPulse{Count: 1},
		obSend{To: obHome, Text: "kept"},
		obSend{To: obAway, Bill: 6},
		obSend{To: obHome, Text: "last"},
	)
	assert.Equal(t, twin.Digest(), shard.Digest())
}

// TestOutboxAbortedTickPostsNothing: a tick that aborts leaves no entry, removes none, and uses
// up no ID: run again without the poison, it posts under the IDs a shard that never aborted gives.
func TestOutboxAbortedTickPostsNothing(t *testing.T) {
	t.Parallel()

	shard, never := obShard(t), obShard(t)

	for _, s := range []*cardinal.Shard{shard, never} {
		obTick(t, s, obSend{To: obHome, Text: "old"})
	}

	before := shard.Digest()

	// The tick posts, acknowledges the old message, and then panics.
	_, err := shard.Tick(obIn(
		obPulse{Count: 3},
		obAck(1, 0),
		obSend{To: obAway, Text: "x", Bill: 1},
		obSend{To: obAway, Panic: true},
	))
	require.ErrorIs(t, err, cardinal.ErrTickAborted)

	assert.Equal(t, before, shard.Digest())
	assert.Equal(t, before, shard.RecomputeDigest())
	assert.Equal(t, cardinal.TickNum(1), shard.TickNum())
	assert.Equal(t, []cardinal.Posted[obNote]{{ID: obID(1, 0), To: obHome, Body: obNote{Text: "old"}}},
		cardinal.OutboxOf[obNote](shard), "the acknowledgement was dropped with the tick")
	assert.Nil(t, cardinal.OutboxOf[obBill](shard))

	// The retry, and the same tick on the shard that never aborted.
	retry := []any{obPulse{Count: 1}, obSend{To: obAway, Text: "x", Bill: 1}}
	res := obTick(t, shard, retry...)
	want := obTick(t, never, retry...)

	assert.Equal(t, []cardinal.OutboxID{obID(2, 0), obID(2, 1), obID(2, 2), obID(2, 3)}, obIDs(res.Changes))
	assert.Equal(t, obIDs(want.Changes), obIDs(res.Changes))
	assert.Equal(t, never.Digest(), shard.Digest())
	assert.Equal(t, cardinal.OutboxOf[obNote](never), cardinal.OutboxOf[obNote](shard))
}

// TestOutboxAcknowledgementIsIdempotent: an acknowledgement removes a message once. A repeat, an
// ID that was never posted, the same ID twice in one tick and the ID of a message the same tick
// posts are all accepted and change nothing.
func TestOutboxAcknowledgementIsIdempotent(t *testing.T) {
	t.Parallel()

	shard := obShard(t)
	obTick(t, shard, obSend{To: obHome, Text: "one", Bill: 1})
	obTick(t, shard, obSend{To: obHome, Text: "two"})

	// Three messages: note (1,0), bill (1,1), note (1,2), note (2,0).
	require.Len(t, cardinal.OutboxOf[obNote](shard), 3)
	require.Len(t, cardinal.OutboxOf[obBill](shard), 1)

	// Twice in one tick, by value and by pointer.
	ack := obAck(1, 2)
	res := obTick(t, shard, obAck(1, 2), &ack, obAck(1, 2))

	for _, reply := range res.Replies {
		assert.True(t, reply.OK())
	}

	assert.Equal(t, []cardinal.OutboxID{obID(1, 2)}, res.Changes.OutboxAcked)
	assert.Len(t, cardinal.OutboxOf[obNote](shard), 2)

	// Again, an unknown ID, and an ID of this very tick. The tick posts (4,0). An acknowledgement
	// of it can only be a mistake or a replay of another history: it must not remove a message no
	// host has published.
	before := cardinal.OutboxOf[obNote](shard)
	next := shard.TickNum() + 1
	res = obTick(t, shard, obAck(1, 2), obAck(9, 9), obAck(1, 7), obAck(next, 0), obSend{To: obAway, Text: "new"})

	for _, reply := range res.Replies {
		assert.True(t, reply.OK())
	}

	posted := cardinal.Posted[obNote]{ID: obID(next, 0), To: obAway, Body: obNote{Text: "new"}}

	assert.Empty(t, res.Changes.OutboxAcked)
	assert.Equal(t, []cardinal.OutboxID{obID(next, 0)}, obIDs(res.Changes))
	assert.Equal(t, append(before, posted), cardinal.OutboxOf[obNote](shard))

	// Several at once, out of order, across outboxes.
	res = obTick(t, shard, obAck(2, 0), obAck(1, 1), obAck(1, 0))

	assert.Equal(t, []cardinal.OutboxID{obID(1, 0), obID(1, 1), obID(2, 0)}, res.Changes.OutboxAcked, "in ID order")
	assert.Len(t, cardinal.OutboxOf[obNote](shard), 1)
	assert.Nil(t, cardinal.OutboxOf[obBill](shard))
}

// TestOutboxAckIsTheHostsInput: only the host may acknowledge, a nil pointer is refused like any
// nil input, and a shard with no outbox accepts an acknowledgement and does nothing.
func TestOutboxAckIsTheHostsInput(t *testing.T) {
	t.Parallel()

	shard := obShard(t)
	obTick(t, shard, obSend{To: obHome, Text: "hi"})

	res, err := shard.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: obHuman, Seq: 1, Body: obAck(1, 0)},
		{Sender: obAway.Identity(), Seq: 2, Body: obAck(1, 0)},
		{Sender: cardinal.HostIdentity, Seq: 3, Body: (*cardinal.OutboxAck)(nil)},
	}})
	require.NoError(t, err)

	assert.Equal(t, cardinal.CodeForbidden, res.Replies[0].Code)
	assert.Equal(t, cardinal.CodeForbidden, res.Replies[1].Code)
	assert.Equal(t, cardinal.CodeUnknown, res.Replies[2].Code)
	assert.Empty(t, res.Changes.OutboxAcked)
	assert.Len(t, cardinal.OutboxOf[obNote](shard), 1)

	plain, err := cardinal.NewShard(cardinal.ShardOptions{}, obsModule())
	require.NoError(t, err)

	before := plain.Digest()

	res, err = plain.Tick(obIn(obAck(1, 0)))
	require.NoError(t, err)
	assert.True(t, res.Replies[0].OK())
	assert.Empty(t, res.Changes.OutboxAcked)

	never, err := cardinal.NewShard(cardinal.ShardOptions{}, obsModule())
	require.NoError(t, err)

	_, err = never.Tick(cardinal.TickInput{})
	require.NoError(t, err)
	assert.Equal(t, never.Digest(), plain.Digest())
	assert.NotEqual(t, before, plain.Digest(), "the tick ran")
}

// obScript is a run of ticks that posts, rejects, aborts, acknowledges and resets.
func obScript() [][]any {
	return [][]any{
		{obSend{To: obHome, Text: "a", Bill: 1}},
		{obPulse{Count: 2}, obSend{To: obAway, Text: "b", Fail: true}, obSend{To: obAway, Bill: 2}},
		{obAck(1, 1), obHello{Text: "c"}},
		{obSend{To: obAway, Text: "poison", Panic: true}},
		{obAck(2, 0), obAck(2, 0), obSend{To: obHome, Text: "d", Reset: true}},
		{obPulse{Count: 1}, obAck(5, 0)},
		{obSend{To: obHome, Text: "e", Bill: 3}, obAck(1, 0)},
		{},
	}
}

// obStep is what one tick of obScript told the host.
type obStep struct {
	Aborted bool
	Digest  uint64
	Notes   []cardinal.Posted[obNote]
	Bills   []cardinal.Posted[obBill]
	IDs     []cardinal.OutboxID
	Acked   []cardinal.OutboxID
}

func obRun(t *testing.T, shard *cardinal.Shard, script [][]any) []obStep {
	t.Helper()

	steps := make([]obStep, len(script))

	for i, bodies := range script {
		res, err := shard.Tick(obIn(bodies...))
		if err != nil {
			require.ErrorIs(t, err, cardinal.ErrTickAborted)

			steps[i] = obStep{Aborted: true, Digest: shard.Digest()}

			continue
		}

		steps[i] = obStep{
			Digest: res.Digest,
			Notes:  cardinal.PostedOf[obNote](res.Changes),
			Bills:  cardinal.PostedOf[obBill](res.Changes),
			IDs:    obIDs(res.Changes),
			Acked:  append([]cardinal.OutboxID(nil), res.Changes.OutboxAcked...),
		}
	}

	return steps
}

// TestOutboxIDsAreReproducible: the IDs a shard gives its messages depend on its inputs alone. A
// second shard fed the same inputs, a shard put back to a checkpoint and run again, and a new
// shard loaded from the first one's view part way all post the same messages under the same IDs
// and acknowledge the same ones at the same ticks.
func TestOutboxIDsAreReproducible(t *testing.T) {
	t.Parallel()

	script := obScript()
	want := obRun(t, obShard(t), script)

	// The script does what it is meant to: an abort, posts on both sides of a reset, IDs that
	// start again from 0 every tick.
	require.True(t, want[3].Aborted)
	require.Equal(t, []cardinal.OutboxID{obID(1, 0), obID(1, 1), obID(1, 2)}, want[0].IDs)
	require.Equal(t, []cardinal.OutboxID{obID(2, 0), obID(2, 1), obID(2, 2)}, want[1].IDs)
	require.Equal(t, []cardinal.OutboxID{obID(1, 1)}, want[2].Acked)
	require.Equal(t, []cardinal.OutboxID{obID(4, 0)}, want[4].IDs, "the aborted tick used up no tick number and no ID")

	t.Run("a second shard", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, want, obRun(t, obShard(t), script))
	})

	for cut := range script {
		t.Run("checkpoint and restore", func(t *testing.T) {
			t.Parallel()

			shard := obShard(t)
			head := obRun(t, shard, script[:cut])
			checkpoint := shard.Checkpoint()

			// Run the rest, put the shard back, and run the rest again.
			first := obRun(t, shard, script[cut:])
			require.NoError(t, shard.Restore(checkpoint))
			require.Equal(t, checkpoint.Digest(), shard.RecomputeDigest())

			second := obRun(t, shard, script[cut:])

			assert.Equal(t, want, append(head, first...))
			assert.Equal(t, first, second)
		})

		t.Run("view and load", func(t *testing.T) {
			t.Parallel()

			source := obShard(t)
			head := obRun(t, source, script[:cut])

			loaded := obShard(t)
			require.NoError(t, loaded.Load(source.View()))
			require.Equal(t, source.Digest(), loaded.Digest())
			require.Equal(t, loaded.Digest(), loaded.RecomputeDigest())
			require.Equal(t, cardinal.OutboxOf[obNote](source), cardinal.OutboxOf[obNote](loaded))
			require.Equal(t, cardinal.OutboxOf[obBill](source), cardinal.OutboxOf[obBill](loaded))

			assert.Equal(t, want, append(head, obRun(t, loaded, script[cut:])...))
		})
	}
}

// TestOutboxSurvivesReset: a reset of the run removes no message, neither one posted before it
// nor one posted by the resetting tick itself, whether or not the outbox is declared PerShard.
// Only an acknowledgement does.
func TestOutboxSurvivesReset(t *testing.T) {
	t.Parallel()

	shard := obShard(t)

	for _, entry := range shard.Schema() {
		if entry.Kind == cardinal.KindOutbox {
			assert.True(t, entry.PerShard, "%s: an outbox always belongs to the shard", entry.Name)
		}
	}

	obTick(t, shard, obSend{To: obHome, Text: "before", Bill: 1})

	res := obTick(t, shard, obSend{To: obAway, Text: "with", Bill: 2, Reset: true})
	require.True(t, res.Changes.Reset)
	assert.Equal(t, []cardinal.OutboxID{obID(2, 0), obID(2, 1), obID(2, 2)}, obIDs(res.Changes),
		"the resetting tick's posts go out like any tick's")
	assert.Empty(t, res.Changes.OutboxAcked)

	wantNotes := []cardinal.Posted[obNote]{
		{ID: obID(1, 0), To: obHome, Body: obNote{Text: "before"}},
		{ID: obID(1, 2), To: obHome, Body: obNote{Text: "before again"}},
		{ID: obID(2, 0), To: obAway, Body: obNote{Text: "with"}},
		{ID: obID(2, 2), To: obAway, Body: obNote{Text: "with again"}},
	}
	wantBills := []cardinal.Posted[obBill]{
		{ID: obID(1, 1), To: obHome, Body: obBill{Amount: 1}},
		{ID: obID(2, 1), To: obAway, Body: obBill{Amount: 2}},
	}

	assert.Equal(t, wantNotes, cardinal.OutboxOf[obNote](shard), "the outbox without PerShard")
	assert.Equal(t, wantBills, cardinal.OutboxOf[obBill](shard), "the outbox with PerShard")

	// The run after the reset still holds them, and acknowledges them like any others.
	res = obTick(t, shard, obAck(1, 0), obAck(2, 1))
	assert.Equal(t, []cardinal.OutboxID{obID(1, 0), obID(2, 1)}, res.Changes.OutboxAcked)
	assert.Equal(t, wantNotes[1:], cardinal.OutboxOf[obNote](shard))
	assert.Equal(t, wantBills[:1], cardinal.OutboxOf[obBill](shard))
}

// TestInboundShardMessageIsACommand: a message from another shard needs nothing of its own. It is
// a command declared with From(Shards): the sender is the shard's identity, a player may not send
// it, the reply carries the sender and its sequence number so the host can route it back, and the
// system can post an answer to the address the sender names.
func TestInboundShardMessageIsACommand(t *testing.T) {
	t.Parallel()

	shard := obShard(t)
	sender := cardinal.ShardIdentity("game.away")

	require.Equal(t, obAway.Identity(), sender)

	from, ok := sender.Address()
	require.True(t, ok)
	require.Equal(t, obAway, from)

	res, err := shard.Tick(cardinal.TickInput{Inputs: []cardinal.Input{
		{Sender: sender, Seq: 41, Body: obHello{Text: "ping"}},
		{Sender: obHuman, Seq: 42, Body: obHello{Text: "not a shard"}},
		{Sender: cardinal.HostIdentity, Seq: 43, Body: obHello{Text: "nor the host"}},
		{Sender: sender, Seq: 44, Body: obSend{To: obHome, Text: "a player's command"}},
	}})
	require.NoError(t, err)

	// The reply to the shard: accepted, and addressed.
	assert.Equal(t, cardinal.CodeOK, res.Replies[0].Code)
	assert.Equal(t, sender, res.Replies[0].Sender)
	assert.Equal(t, uint64(41), res.Replies[0].Seq)

	to, ok := res.Replies[0].Sender.Shard()
	require.True(t, ok)
	assert.Equal(t, "game.away", to, "what the host routes the reply by")

	assert.Equal(t, cardinal.CodeForbidden, res.Replies[1].Code)
	assert.Equal(t, cardinal.CodeForbidden, res.Replies[2].Code)
	assert.Equal(t, cardinal.CodeForbidden, res.Replies[3].Code, "and a shard may not send a player's command")

	// The system's answer, posted to where the message came from.
	assert.Equal(t, []cardinal.Posted[obNote]{{ID: obID(1, 0), To: obAway, Body: obNote{Text: "re: ping"}}},
		cardinal.PostedOf[obNote](res.Changes))
}

// TestOutboxRegistration: what NewShard accepts and refuses of an outbox, and what the schedule
// says about a system that posts.
func TestOutboxRegistration(t *testing.T) {
	t.Parallel()

	shard := obShard(t)
	schedule := shard.Schedule()

	assert.Equal(t, []string{"ob.obNote", "ob.obBill"}, schedule[0].Posts)
	assert.Equal(t, []string{"ob.obNote"}, schedule[1].Posts)
	assert.NotEqual(t, schedule[0].Wave, schedule[1].Wave, "two systems that post cannot run side by side")

	_, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("bad",
		cardinal.System[obGreeter](),
		cardinal.Command[obHello](cardinal.From(cardinal.Shards)),
	))
	require.ErrorIs(t, err, cardinal.ErrUndeclaredType)

	_, err = cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("bad",
		cardinal.Outbox[obNote](cardinal.Public),
	))
	require.ErrorIs(t, err, cardinal.ErrInvalidOption)

	_, err = cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("bad",
		cardinal.Outbox[obNote](),
		cardinal.Init[obInitPoster](),
	))
	require.ErrorIs(t, err, cardinal.ErrInvalidSystem)

	_, err = cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("bad",
		cardinal.Outbox[obNote](),
		cardinal.Event[obNote](),
	))
	require.ErrorIs(t, err, cardinal.ErrDuplicateType)

	// An outbox no system posts to is legal: nothing is lost by it.
	_, err = cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("quiet", cardinal.Outbox[obNote]()))
	require.NoError(t, err)
}

// obInitPoster is an Init system that holds a Post, which is not allowed.
type obInitPoster struct {
	Notes cardinal.Post[obNote]
}

func (obInitPoster) Run(cardinal.Tick) {}

// obNoOutboxes is a state source from before outboxes existed: it has no LoadOutbox.
type obNoOutboxes struct {
	cardinal.StateSource
}

// obFilled is a state source whose outboxes hold what fill appends.
type obFilled struct {
	cardinal.StateSource

	fill func(entry *cardinal.SchemaEntry, into *cardinal.OutboxLoader)
}

func (f obFilled) LoadOutbox(entry *cardinal.SchemaEntry, into *cardinal.OutboxLoader) error {
	f.fill(entry, into)
	return nil
}

// TestOutboxLoadValidation: Load refuses a source that cannot say what the outboxes hold, and one
// whose outboxes hold what no run of the shard could have left, and leaves the shard as it was.
func TestOutboxLoadValidation(t *testing.T) {
	t.Parallel()

	source := obShard(t)
	obTick(t, source, obSend{To: obHome, Text: "a", Bill: 1})
	obTick(t, source)

	note := obNote{Text: "n"}
	bill := obBill{Amount: 2}

	notes := func(ids ...cardinal.OutboxID) func(*cardinal.SchemaEntry, *cardinal.OutboxLoader) {
		return func(entry *cardinal.SchemaEntry, into *cardinal.OutboxLoader) {
			if entry.Name != "ob.obNote" {
				return
			}

			for _, id := range ids {
				into.AppendCopy(id, obHome, unsafe.Pointer(&note))
			}
		}
	}

	cases := map[string]struct {
		src  cardinal.StateSource
		want string
	}{
		"a source with no outboxes": {
			obNoOutboxes{source.View()}, "is not an OutboxSource",
		},
		"IDs out of order": {
			obFilled{source.View(), notes(obID(1, 1), obID(1, 0))}, "after message 1/1",
		},
		"an ID twice": {
			obFilled{source.View(), notes(obID(2, 0), obID(2, 0))}, "after message 2/0",
		},
		"an ID from a tick that has not run": {
			obFilled{source.View(), notes(obID(3, 0))}, "no tick up to 2 can have posted",
		},
		"an ID from tick 0": {
			obFilled{source.View(), notes(obID(0, 0))}, "no tick up to 2 can have posted",
		},
		"an ID in two outboxes": {
			obFilled{source.View(), func(entry *cardinal.SchemaEntry, into *cardinal.OutboxLoader) {
				if entry.Name == "ob.obNote" {
					into.AppendCopy(obID(1, 0), obHome, unsafe.Pointer(&note))
					into.AppendCopy(obID(2, 0), obHome, unsafe.Pointer(&note))
				} else {
					*(*obBill)(into.Append(obID(2, 0), obAway)) = bill
				}
			}}, "two outboxes hold a message with ID 2/0",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			shard := obShard(t)
			obTick(t, shard, obSend{To: obAway, Text: "mine"})

			before := shard.Digest()

			err := shard.Load(tc.src)
			require.ErrorIs(t, err, cardinal.ErrInvalidState)
			require.ErrorContains(t, err, tc.want)

			assert.Equal(t, before, shard.Digest())
			assert.Equal(t, before, shard.RecomputeDigest())
			assert.Equal(t, []cardinal.Posted[obNote]{{ID: obID(1, 0), To: obAway, Body: obNote{Text: "mine"}}},
				cardinal.OutboxOf[obNote](shard))
		})
	}

	t.Run("a valid source, through the loader", func(t *testing.T) {
		t.Parallel()

		shard := obShard(t)

		require.NoError(
			t,
			shard.Load(obFilled{source.View(), func(entry *cardinal.SchemaEntry, into *cardinal.OutboxLoader) {
				assert.Equal(t, entry, into.Entry())

				if entry.Name == "ob.obNote" {
					*(*obNote)(into.Append(obID(1, 0), obHome)) = note
					into.AppendCopy(obID(2, 5), obAway, unsafe.Pointer(&note))
				} else {
					*(*obBill)(into.Append(obID(1, 1), obAway)) = bill
				}
			}}),
		)

		assert.Equal(t, shard.Digest(), shard.RecomputeDigest())
		assert.Equal(t, []cardinal.Posted[obNote]{
			{ID: obID(1, 0), To: obHome, Body: note},
			{ID: obID(2, 5), To: obAway, Body: note},
		}, cardinal.OutboxOf[obNote](shard))
		assert.Equal(
			t,
			[]cardinal.Posted[obBill]{{ID: obID(1, 1), To: obAway, Body: bill}},
			cardinal.OutboxOf[obBill](shard),
		)

		// And the loaded messages are acknowledged like posted ones.
		res := obTick(t, shard, obAck(2, 5), obAck(1, 1))
		assert.Equal(t, []cardinal.OutboxID{obID(1, 1), obID(2, 5)}, res.Changes.OutboxAcked)
	})

	t.Run("a shard with no outbox loads a source with none", func(t *testing.T) {
		t.Parallel()

		from, err := cardinal.NewShard(cardinal.ShardOptions{}, obsModule())
		require.NoError(t, err)

		into, err := cardinal.NewShard(cardinal.ShardOptions{}, obsModule())
		require.NoError(t, err)
		require.NoError(t, into.Load(obNoOutboxes{from.View()}))
	})
}

// TestOutboxDigestCoversTheMessage: two outboxes are the same state only if they hold the same
// messages under the same IDs for the same destinations.
func TestOutboxDigestCoversTheMessage(t *testing.T) {
	t.Parallel()

	digest := func(ticks ...[]any) uint64 {
		shard := obShard(t)
		for _, bodies := range ticks {
			obTick(t, shard, bodies...)
		}

		// Bring every shard to the same tick number, so that only the outboxes can differ.
		for shard.TickNum() < 4 {
			obTick(t, shard)
		}

		return shard.Digest()
	}

	base := digest([]any{obSend{To: obHome, Text: "a"}})

	assert.Equal(t, base, digest([]any{obSend{To: obHome, Text: "a"}}))
	assert.NotEqual(t, base, digest([]any{obSend{To: obHome, Text: "b"}}), "another body")
	assert.NotEqual(t, base, digest([]any{obSend{To: obAway, Text: "a"}}), "another destination")
	assert.NotEqual(t, base, digest(nil, []any{obSend{To: obHome, Text: "a"}}), "another tick")
	assert.NotEqual(
		t,
		base,
		digest([]any{obSend{To: obHome, Bill: 1}, obSend{To: obHome, Text: "a"}}, []any{obAck(1, 0)}),
		"another sequence number",
	)
	assert.NotEqual(t, base, digest([]any{obSend{To: obHome, Text: "a"}}, []any{obAck(1, 0)}), "acknowledged")
}

// TestAddressAndOutboxIDText: an address is the part of a shard identity after its prefix, and an
// ID's text form parses back to the ID.
func TestAddressAndOutboxIDText(t *testing.T) {
	t.Parallel()

	addr := cardinal.ShardAddress("rampage", "gameplay-usw1-3")
	assert.Equal(t, cardinal.Address("rampage.gameplay-usw1-3"), addr)
	assert.Equal(t, cardinal.ShardIdentity("rampage.gameplay-usw1-3"), addr.Identity())

	project, shard, ok := addr.Split()
	assert.True(t, ok)
	assert.Equal(t, "rampage", project)
	assert.Equal(t, "gameplay-usw1-3", shard)

	for _, bad := range []cardinal.Address{"", "rampage", ".x", "x.", "a.b.c"} {
		_, _, ok = bad.Split()
		assert.False(t, ok, "%q", bad)
	}

	_, ok = cardinal.PlayerIdentity("p").Address()
	assert.False(t, ok)

	_, ok = cardinal.HostIdentity.Address()
	assert.False(t, ok)

	id := cardinal.OutboxID{Tick: 1234567890123, Seq: 4294967295}
	assert.Equal(t, "1234567890123/4294967295", id.String())

	parsed, err := cardinal.ParseOutboxID(id.String())
	require.NoError(t, err)
	assert.Equal(t, id, parsed)

	for _, bad := range []string{"", "12", "1/", "/1", "1/2/3", "-1/2", "1/4294967296", "a/b"} {
		_, err = cardinal.ParseOutboxID(bad)
		require.ErrorIs(t, err, cardinal.ErrInvalidOutboxID, "%q", bad)
	}

	assert.Negative(t, obID(1, 9).Compare(obID(2, 0)))
	assert.Negative(t, obID(2, 0).Compare(obID(2, 1)))
	assert.Zero(t, obID(2, 1).Compare(obID(2, 1)))
	assert.Positive(t, obID(3, 0).Compare(obID(2, 1)))
}

// obFlood posts a fixed number of plain-data messages every tick.
type obFlood struct {
	Count int

	Bills cardinal.Post[obBill]
}

func (s obFlood) Run(tick cardinal.Tick) {
	for i := range s.Count {
		s.Bills.To(obHome, obBill{Amount: int64(tick.Number) + int64(i)})
	}
}

// TestOutboxSteadyStateDoesNotAllocate: once its buffers have grown, a tick that posts messages
// and acknowledges the ones the tick before posted allocates nothing, with the acknowledgements
// going in as pointers to values the host reuses.
func TestOutboxSteadyStateDoesNotAllocate(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what escapes to the heap")
	}

	const perTick = 16

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("flood",
		cardinal.Outbox[obBill](),
		cardinal.System(obFlood{Count: perTick}),
	))
	require.NoError(t, err)

	acks := make([]cardinal.OutboxAck, perTick)
	inputs := make([]cardinal.Input, perTick)

	for i := range inputs {
		inputs[i] = cardinal.Input{Sender: cardinal.HostIdentity, Seq: uint64(i), Body: &acks[i]}
	}

	acked := 0

	tick := func() {
		// Acknowledge what the last tick posted, newest first.
		last := shard.TickNum()
		for i := range acks {
			acks[i].ID = cardinal.OutboxID{Tick: last, Seq: uint32(perTick - 1 - i)}
		}

		res, tickErr := shard.Tick(cardinal.TickInput{Inputs: inputs})
		if tickErr != nil || len(res.Changes.Outbox) != perTick {
			t.Fatal(tickErr, len(res.Changes.Outbox))
		}

		acked += len(res.Changes.OutboxAcked)
	}

	for range 8 {
		tick()
	}

	require.Zero(t, testing.AllocsPerRun(200, tick))
	require.Equal(t, int(shard.TickNum()-1)*perTick, acked)
	require.Len(t, cardinal.OutboxOf[obBill](shard), perTick, "only the last tick's posts are left")
	require.Equal(t, shard.Digest(), shard.RecomputeDigest())
}
