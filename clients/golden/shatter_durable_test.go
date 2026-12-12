package golden_test

import (
	"testing"

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/clients/golden/shatter/combat"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// Durable commands: the replies that travel in a ReplyBatch, outside the frames, and what a shard
// that does not wait for its journal before it sends a frame takes back when it is killed. The
// game of these scenarios declared CastShatter durable and Attack not. No message says which
// command is durable: a client learns it only from where the reply arrives.

// answer is a reply as a ReplyBatch carries it: with the tick that answered its command.
func answer(seq uint64, code cardinalv2.ReplyCode, message string, tick uint64) *cardinalv2.Reply {
	return &cardinalv2.Reply{Seq: seq, Code: code, Message: message, Tick: tick}
}

// batch is a ReplyBatch: replies outside a tick frame.
func (f fixture) batch(replies ...*cardinalv2.Reply) []byte {
	return marshal(f.t, &cardinalv2.ServerMessage{
		Kind: &cardinalv2.ServerMessage_Replies{Replies: &cardinalv2.ReplyBatch{Replies: replies}},
	})
}

// marked is the ShatterMark a cast sets, with the tick it expires at.
func marked(expiresAt cardinal.TickNum) combat.ShatterMark {
	return combat.ShatterMark{Percent: 200, ExpiresAt: expiresAt}
}

// shatterDurable is a session with durable commands: the frame of the tick that ran one carries
// what it did and not its reply, which comes later, in a batch, and completes the command as a
// reply of a frame does.
func shatterDurable(t *testing.T) *golden.Script {
	t.Helper()

	const (
		ok        = cardinalv2.ReplyCode_REPLY_CODE_OK
		rejected  = cardinalv2.ReplyCode_REPLY_CODE_REJECTED
		internal  = cardinalv2.ReplyCode_REPLY_CODE_INTERNAL
		throttled = cardinalv2.ReplyCode_REPLY_CODE_THROTTLED
	)

	f := shatterFixture(t)
	s := f.script()
	alice, bob, _, _, _ := shatterCast()
	nobody := ent(99, 1)

	s.Comment("The game declared CastShatter durable and Attack not. No message says so: a client learns")
	s.Comment("it only from where the reply arrives.")
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: f.upserts(
		row{alice, combat.Health{Current: 100, Max: 100}},
		row{bob, combat.Health{Current: 50, Max: 50}},
	)}))

	s.Comment("A cast and an attack, and the frame of the tick that ran both. It carries what both did and")
	s.Comment("the reply to the attack alone: the mark the cast set is in the state, and the cast waits.")
	f.command(s, combat.CastShatter{Target: bob})
	f.command(s, combat.Attack{Target: alice, Amount: 10})
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:    6,
		Upserts: f.upserts(row{alice, combat.Health{Current: 90, Max: 100}}, row{bob, marked(66)}),
		Events:  f.events(combat.DamageDealt{Target: alice, Amount: 10}),
		Replies: []*cardinalv2.Reply{reply(2, ok, "")},
	}))

	s.Comment("The frames of later ticks, while the shard's journal takes tick 6. The cast goes on waiting.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 7}))
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:    8,
		Upserts: f.upserts(row{alice, combat.Health{Current: 85, Max: 100}}),
		Events:  f.events(combat.DamageDealt{Target: alice, Amount: 5}),
	}))

	s.Comment("The journal has tick 6, and the reply comes in a batch of its own, outside the frames. It")
	s.Comment("names the tick that answered the command. The batch changes no state and is of no tick: the")
	s.Comment("state is still as of tick 8, and the next frame follows as if no batch had come between.")
	s.Recv(f.batch(answer(1, ok, "", 6)))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 9}))

	s.Comment("Three casts, and one batch that answers them in the shard's order, each with the outcome its")
	s.Comment("tick gave it: rejected by the game, with the game's text, accepted, and failed with its tick.")
	s.Comment("Replies are told apart by their sequence number, in a batch as in a frame.")
	f.command(s, combat.CastShatter{Target: alice})
	f.command(s, combat.CastShatter{Target: nobody})
	f.command(s, combat.CastShatter{Target: bob})
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 10, Upserts: f.upserts(row{alice, marked(70)})}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 11}))
	s.Recv(f.batch(
		answer(4, rejected, "target cannot be damaged", 10),
		answer(3, ok, "", 10),
		answer(5, internal, "", 11),
	))

	s.Comment("A reply nobody waits for is ignored, in a batch as in a frame: a number the client never")
	s.Comment("sent, and one that has its outcome already. A batch with no reply in it changes nothing.")
	s.Recv(f.batch(answer(1000, ok, "", 11), answer(3, rejected, "a reply nobody waits for", 10)))
	s.Recv(f.batch())

	s.Comment("A reply the shard gives without handing the command to a tick is in the next frame, whatever")
	s.Comment("the command's type: this cast came from a sender over its rate limit. No journal holds such a")
	s.Comment("refusal, so it waits for none.")
	f.command(s, combat.CastShatter{Target: alice})
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 12, Replies: []*cardinalv2.Reply{
		reply(6, throttled, "transport: rate limit exceeded"),
	}}))

	s.Comment("One batch written every odd way the format allows: fields nobody knows around the batch,")
	s.Comment("in it and in its replies, a reply's fields in reverse order, and its code twice: the last one")
	s.Comment("counts.")
	f.command(s, combat.CastShatter{Target: nobody})
	f.command(s, combat.CastShatter{Target: bob})
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 13, Upserts: f.upserts(row{bob, marked(73)})}))
	s.Recv(shatterOddBatch(f, 7, 8, 13))

	s.Comment("A baseline on a stream that is live, while a cast waits for its reply. The baseline replaces")
	s.Comment("the state, the cast goes on waiting, and the batch that answers it comes once the baseline")
	s.Comment("is complete. It names a tick before the baseline's: the state is the baseline's all the same.")
	f.command(s, combat.CastShatter{Target: alice})
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 14, Upserts: f.upserts(row{alice, marked(74)})}))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 20, More: true, Tables: f.upserts(
		row{alice, combat.Health{Current: 85, Max: 100}},
		row{bob, combat.Health{Current: 50, Max: 50}},
	)}))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 20, Tables: f.upserts(row{alice, marked(74)}, row{bob, marked(73)})}))
	s.Recv(f.batch(answer(9, ok, "", 14)))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 21}))

	s.Comment("The stream ends before the reply to a cast: the reply that waited for the journal went with")
	s.Comment("the stream. The cast waits for the next stream like any other command and goes again under")
	s.Comment("its number. The shard does not run it a second time: it answers from memory, in a batch,")
	s.Comment("after the baseline.")
	f.command(s, combat.CastShatter{Target: bob})
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 22, Upserts: f.upserts(row{bob, marked(82)})}))
	s.Close()
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 30, Tables: f.upserts(
		row{alice, combat.Health{Current: 85, Max: 100}},
		row{bob, combat.Health{Current: 50, Max: 50}},
		row{alice, marked(74)},
		row{bob, marked(82)},
	)}))
	s.Recv(f.batch(answer(10, ok, "", 22)))

	return s
}

// shatterOddBatch is a reply batch no stock encoder writes and every client must read. It answers
// the command with the first sequence number REJECTED and the one with the second OK, both at the
// given tick.
func shatterOddBatch(f fixture, first, second, tick uint64) []byte {
	const (
		ok       = cardinalv2.ReplyCode_REPLY_CODE_OK
		rejected = cardinalv2.ReplyCode_REPLY_CODE_REJECTED
	)

	// The first reply: its fields in reverse order, fields nobody knows among them, and its code
	// twice: the last one counts.
	one := varint(nil, 4, tick)
	one = field(one, 3, []byte("target cannot be damaged"))
	one = varint(one, 2, uint64(ok))
	one = unknowns(one, 16)
	one = varint(one, 2, uint64(rejected))
	one = varint(one, 1, first)

	// The second: as a stock encoder writes it, and fields nobody knows after it.
	two := unknowns(marshal(f.t, answer(second, ok, "", tick)), 25)

	// The batch: fields nobody knows before its replies, between them and after them.
	batch := field(unknowns(nil, 20), 1, one)
	batch = unknowns(field(unknowns(batch, 30), 1, two), 50)

	return unknowns(field(unknowns(nil, 40), 4, batch), 44)
}

// shatterDurableFaults is one client after another, each of which gets a reply batch where none
// may come, or one that is not valid, closes the stream, and fails the command it has waiting. A
// batch breaks the protocol wherever a tick frame does: before the hello, before the baseline,
// and between the parts of a baseline.
func shatterDurableFaults(t *testing.T) *golden.Script {
	t.Helper()

	const ok = cardinalv2.ReplyCode_REPLY_CODE_OK

	f := shatterFixture(t)
	s := f.script()
	alice, _, _, _, _ := shatterCast()
	one := f.upserts(row{alice, combat.Health{Current: 1, Max: 1}})
	cast := combat.CastShatter{Target: alice}

	s.Comment("A reply batch with no baseline at all. A command may be sent as soon as the shard said")
	s.Comment("hello, and its reply may not come before the state it is of: the batch breaks the protocol,")
	s.Comment("as a tick frame does there, and the command fails. Nothing is applied after a fault.")
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	f.command(s, cast)
	s.Recv(f.batch(answer(1, ok, "", 6)))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: one}))

	s.Comment("A reply batch while the baseline is still arriving.")
	s.Session()
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	f.command(s, cast)
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, More: true, Tables: one}))
	s.Recv(f.batch(answer(1, ok, "", 5)))

	s.Comment("A reply batch between two parts of a baseline on a stream that was live. The state is not")
	s.Comment("complete again until the baseline's last part, and a batch may not come before that.")
	s.Session()
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: one}))
	f.command(s, cast)
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 6, Upserts: f.upserts(row{alice, marked(66)})}))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 9, More: true, Tables: one}))
	s.Recv(f.batch(answer(1, ok, "", 6)))

	s.Comment("A reply batch before the hello, on the stream a client opens while a command of its last")
	s.Comment("stream waits. The batch answers nothing: no hello has said yet whether the shard still knows")
	s.Comment("the command's number.")
	s.Session()
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: one}))
	f.command(s, cast)
	s.Close()
	s.Connect()
	s.Recv(f.batch(answer(1, ok, "", 6)))

	s.Comment("A reply batch with no reply in it breaks the protocol where any other does: before the")
	s.Comment("hello, and before the baseline.")
	s.Session()
	s.Connect()
	s.Recv(f.batch())
	s.Session()
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.batch())

	s.Comment("A reply batch on a live stream whose reply is not a valid message: its first field is cut")
	s.Comment("short.")
	s.Session()
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: one}))
	f.command(s, cast)
	s.Recv(field(nil, 4, field(nil, 1, []byte{0x08})))

	s.Comment("A reply batch that ends three bytes early.")
	s.Session()
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: one}))
	f.command(s, cast)

	whole := f.batch(answer(1, cardinalv2.ReplyCode_REPLY_CODE_REJECTED, "target cannot be damaged", 6))
	s.Recv(whole[:len(whole)-3])

	return s
}

// shatterRollback is a client whose shard is killed and comes back at a tick below the last frame
// the client was sent. A shard does not wait for its journal before it sends a frame, so a restart
// can take back state, events and the replies to commands that are not durable. It never takes
// back the reply to a durable command, which the shard sends only once the journal has the tick.
// shatterRestart is the restart that takes nothing back.
func shatterRollback(t *testing.T) *golden.Script {
	t.Helper()

	const ok = cardinalv2.ReplyCode_REPLY_CODE_OK

	f := shatterFixture(t)
	s := f.script()
	alice, bob, _, _, _ := shatterCast()

	// both is the two entities, with the health each has left.
	both := func(aliceLeft, bobLeft int32) []row {
		return []row{
			{alice, combat.Health{Current: aliceLeft, Max: 100}},
			{bob, combat.Health{Current: bobLeft, Max: 50}},
		}
	}

	s.Comment("The game declared CastShatter durable and Attack not. A cast, the frame of the tick that")
	s.Comment("ran it, and its reply in a batch: the shard's journal has tick 6, and with it the client's")
	s.Comment("sequence space.")
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: f.upserts(both(100, 50)...)}))
	f.command(s, combat.CastShatter{Target: alice})
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 6, Upserts: f.upserts(row{alice, marked(66)})}))
	s.Recv(f.batch(answer(1, ok, "", 6)))

	s.Comment("An attack, answered in the frame of the tick that ran it, tick 7. The shard does not wait")
	s.Comment("for its journal before it sends a frame: the client holds the reply, and the journal does")
	s.Comment("not have the tick yet.")
	f.command(s, combat.Attack{Target: bob, Amount: 10})
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:    7,
		Upserts: f.upserts(row{bob, combat.Health{Current: 40, Max: 50}}),
		Events:  f.events(combat.DamageDealt{Target: bob, Amount: 10}),
		Replies: []*cardinalv2.Reply{reply(2, ok, "")},
	}))

	s.Comment("A second cast. The frame of tick 8 shows its mark and holds no reply, which waits for the")
	s.Comment("journal. The frame of tick 9 follows.")
	f.command(s, combat.CastShatter{Target: bob})
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 8, Upserts: f.upserts(row{bob, marked(68)})}))
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:    9,
		Upserts: f.upserts(row{alice, combat.Health{Current: 95, Max: 100}}),
		Events:  f.events(combat.DamageDealt{Target: alice, Amount: 5}),
	}))

	s.Comment("The shard is killed. Its journal has tick 6 and nothing after it.")
	s.Close()

	s.Comment("It starts again from its journal: a new stream epoch, and the token the client held. The")
	s.Comment("client drops its state and sends again the one command it has no reply to, the second cast.")
	s.Comment("The attack has its outcome and does not go again.")
	s.Connect()
	s.Recv(f.helloIn(42, 20, "space-A"))

	s.Comment("The baseline is the state the journal kept, at tick 6: below tick 9, which the client's")
	s.Comment("state was of, and the client takes it. The first cast's mark is in it. The attack is in no")
	s.Comment("tick the shard still has, and bob has the health he had before it: the client was told OK")
	s.Comment("for a command that is gone. That is what a command that is not durable can lose.")
	s.Recv(f.baseline(&cardinalv2.Baseline{
		Tick:   6,
		Tables: f.upserts(append(both(100, 50), row{alice, marked(66)})...),
	}))

	s.Comment("The shard runs the second cast, for the first time in the ticks it keeps, at its new tick 7.")
	s.Comment("Ticks 7 and 8 come after the baseline's and not after tick 9: a client that held on to the")
	s.Comment("tick of the state it dropped would refuse them. The reply comes when the journal has tick 7.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 7, Upserts: f.upserts(row{bob, marked(67)})}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 8}))
	s.Recv(f.batch(answer(3, ok, "", 7)))

	s.Comment("The count goes on: the next command is number 4. The shard remembers numbers 1 and 3 and")
	s.Comment("has never seen number 2, which it takes for a hole in the client's numbers.")
	f.command(s, combat.Attack{Target: bob, Amount: 10})
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:    9,
		Upserts: f.upserts(row{bob, combat.Health{Current: 30, Max: 50}}),
		Events:  f.events(combat.DamageDealt{Target: bob, Amount: 20, Shattered: true}),
		Deletes: f.deletes(row{bob, combat.ShatterMark{}}),
		Replies: []*cardinalv2.Reply{reply(4, ok, "")},
	}))

	return s
}
