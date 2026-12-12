package golden_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/clients/golden/shatter/combat"
	"github.com/argus-labs/world-engine/pkg/cardinal"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// The ShatterMark example: five small types, so its scenarios are the ones that walk through the
// session rules of FRAME.md.

func shatterFixture(t *testing.T) fixture {
	t.Helper()

	return newFixture(t, "shatter", combat.WireLock(), combat.WireCodecs(), combat.Module())
}

func shatterScenarios() []scenario {
	return []scenario{
		{name: "shatter", build: shatterSession},
		{name: "shatter-epoch", build: shatterEpoch},
		{name: "shatter-reconnect", build: shatterReconnect},
		{name: "shatter-restart", build: shatterRestart},
		{name: "shatter-window", build: shatterWindow},
		{name: "shatter-refused", build: shatterRefused},
		{name: "shatter-faults", build: shatterFaults},
		{name: "shatter-durable", build: shatterDurable},
		{name: "shatter-durable-faults", build: shatterDurableFaults},
		{name: "shatter-rollback", build: shatterRollback},
		{name: "shatter-goodbye", build: shatterGoodbye},
	}
}

// The entities of the scenarios. Between them they have a generation above 1, an index above
// 2^31, and every bit set.
func shatterCast() (cardinal.Entity, cardinal.Entity, cardinal.Entity, cardinal.Entity, cardinal.Entity) {
	return ent(1, 1), ent(2, 1), ent(3, 2), ent(0x8000_0001, 7), ent(math.MaxUint32, math.MaxUint32)
}

// shatterSession is one whole session: handshake, a baseline in parts, commands and their
// replies, an event about an entity destroyed in the same tick, a frame written every odd way
// the format allows, a reset, and the end of the stream.
func shatterSession(t *testing.T) *golden.Script {
	t.Helper()

	f := shatterFixture(t)
	s := f.script()
	alice, bob, reused, far, last := shatterCast()

	s.Comment("The handshake: the client's hello, then the shard's.")
	s.Connect()
	s.Recv(f.hello(41, 20))

	s.Comment("A baseline in three parts. A table comes in more than one entry and more than one part, a row")
	s.Comment("whose fields are all zero is an empty payload, and the state is not ready until the last part.")
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 100, More: true, Tables: f.upserts(
		row{alice, combat.Health{Current: 100, Max: 100}},
		row{bob, combat.Health{Current: 50, Max: 50}},
	)}))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 100, More: true, Tables: f.upserts(
		row{bob, combat.ShatterMark{Percent: 200, ExpiresAt: 160}},
		row{reused, combat.Health{Current: 10, Max: 10}},
		row{far, combat.Health{}},
	)}))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 100, Tables: f.upserts(
		row{last, combat.Health{Current: -1, Max: math.MaxInt32}},
		row{last, combat.ShatterMark{Percent: math.MinInt32, ExpiresAt: math.MaxUint64}},
	)}))

	s.Comment("Two commands and the frame that answers both. A reply arrives with its command's effects,")
	s.Comment("and after them: upserts, then events, then deletes, then replies.")
	f.command(s, combat.Attack{Target: bob, Amount: 10})
	f.command(s, combat.Attack{Target: ent(99, 1), Amount: 5})
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:    101,
		Upserts: f.upserts(row{bob, combat.Health{Current: 30, Max: 50}}),
		Events:  f.events(combat.DamageDealt{Target: bob, Amount: 20, Shattered: true}),
		Deletes: f.deletes(row{bob, combat.ShatterMark{}}),
		Replies: []*cardinalv2.Reply{
			reply(1, cardinalv2.ReplyCode_REPLY_CODE_OK, ""),
			reply(2, cardinalv2.ReplyCode_REPLY_CODE_REJECTED, "no such target"),
		},
	}))

	s.Comment("A lethal hit, two ticks later. The event about the entity comes while its row is still there,")
	s.Comment("and a delete for a row the client does not hold is not an error.")
	f.command(s, combat.Attack{Target: reused, Amount: 50})
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:    103,
		Events:  f.events(combat.DamageDealt{Target: reused, Amount: 50}),
		Deletes: f.deletes(row{reused, combat.Health{}}, row{reused, combat.ShatterMark{}}),
		Replies: []*cardinalv2.Reply{reply(3, cardinalv2.ReplyCode_REPLY_CODE_OK, "")},
	}))

	s.Comment("A reply of every code, of a code no client knows, and one nobody is waiting for. The shard's")
	s.Comment("own two are among them: over the rate limit (8), and a number older than it remembers (9).")

	for range 10 {
		f.command(s, combat.CastShatter{Target: alice})
	}

	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 104, Replies: []*cardinalv2.Reply{
		reply(4, cardinalv2.ReplyCode_REPLY_CODE_UNSPECIFIED, ""),
		reply(5, cardinalv2.ReplyCode_REPLY_CODE_INTERNAL, ""),
		reply(6, cardinalv2.ReplyCode_REPLY_CODE_UNHANDLED, ""),
		reply(7, cardinalv2.ReplyCode_REPLY_CODE_FORBIDDEN, ""),
		reply(8, cardinalv2.ReplyCode_REPLY_CODE_UNKNOWN, ""),
		reply(9, cardinalv2.ReplyCode_REPLY_CODE_MALFORMED, ""),
		reply(10, cardinalv2.ReplyCode(99), "a code from the future"),
		reply(1000, cardinalv2.ReplyCode_REPLY_CODE_OK, ""),
		reply(11, cardinalv2.ReplyCode_REPLY_CODE_REJECTED, "target \"cannot\" be damaged:\t100\\100 é✓"),
		reply(12, cardinalv2.ReplyCode_REPLY_CODE_THROTTLED, "transport: rate limit exceeded"),
		reply(
			13, cardinalv2.ReplyCode_REPLY_CODE_EXPIRED,
			"transport: the sequence number is older than the shard remembers",
		),
	}}))

	s.Comment("One frame written every odd way the format allows: sections in reverse order, columns split")
	s.Comment("and unpacked, rows before their keys, fields nobody knows at every level, type IDs nobody knows.")
	f.command(s, combat.CastShatter{Target: alice})
	s.Recv(shatterOddFrame(f, 105, 14))

	s.Comment("A kind of server message no client knows is skipped.")
	s.Recv(field(unknowns(nil, 60), 9, []byte("a kind of message from the future")))

	s.Comment("A type ID that names a type of another kind than its section holds names nothing there, and")
	s.Comment("is skipped like one nobody knows: an event's and a command's among the upserts and the")
	s.Comment("deletes, a table's among the singletons and the events. Their payloads are not read.")
	s.Recv(shatterOtherKinds(f, 106))

	s.Comment("A reset of the run. The frame's deletes remove every row the session held, and an ID in a")
	s.Comment("later frame names a new entity.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 107, Reset_: true, Deletes: f.deletes(
		row{alice, combat.Health{}}, row{bob, combat.Health{}}, row{far, combat.Health{}}, row{last, combat.Health{}},
		row{last, combat.ShatterMark{}},
	)}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 108, Upserts: f.upserts(row{alice, combat.Health{Current: 5, Max: 5}})}))

	s.Comment("A baseline on a stream that is live: the shard may send one at any time. It replaces the")
	s.Comment("state as the first one did, and the state is not ready again until its last part.")
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 120, More: true, Tables: f.upserts(
		row{bob, combat.Health{Current: 9, Max: 9}},
	)}))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 120, Tables: f.upserts(
		row{far, combat.Health{Current: 8, Max: 8}},
	)}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 121, Upserts: f.upserts(row{bob, combat.Health{Current: 7, Max: 9}})}))

	s.Comment("The stream ends with a command still waiting. It goes on waiting for the next stream, until")
	s.Comment("the application gives it up.")
	f.command(s, combat.Attack{Target: alice, Amount: 1})
	s.Close()
	s.Abandon()

	return s
}

// shatterOtherKinds is a tick frame whose every section holds, beside one entry of the right
// kind, entries under the type IDs of types of other kinds, with payloads that decode as nothing.
func shatterOtherKinds(f fixture, tick uint64) []byte {
	alice, bob, _, _, _ := shatterCast()
	health, dealt, attack := f.typeID(combat.Health{}), f.typeID(combat.DamageDealt{}), f.typeID(combat.Attack{})
	junk := []byte{0xff, 0xff}

	indexes, generations := []uint32{bob.Index()}, []uint32{bob.Generation()}

	upserts := f.upserts(row{alice, combat.Health{Current: 66, Max: 100}})
	upserts = append(upserts,
		&cardinalv2.TableUpserts{TypeId: dealt, Indexes: indexes, Generations: generations, Rows: [][]byte{junk}},
		&cardinalv2.TableUpserts{TypeId: attack, Indexes: indexes, Generations: generations, Rows: [][]byte{junk}},
	)

	events := f.events(combat.DamageDealt{Target: alice, Amount: 34})
	events = append(events,
		&cardinalv2.EventBatch{TypeId: health, Payloads: [][]byte{junk}},
		&cardinalv2.EventBatch{TypeId: attack, Payloads: [][]byte{junk}},
	)

	return f.tick(&cardinalv2.TickFrame{
		Tick:    tick,
		Upserts: upserts,
		Singletons: []*cardinalv2.SingletonUpsert{
			{TypeId: health, Value: junk},
			{TypeId: dealt, Value: junk},
		},
		Events: events,
		Deletes: []*cardinalv2.TableDeletes{
			{TypeId: dealt, Indexes: []uint32{alice.Index()}, Generations: []uint32{alice.Generation()}},
			{TypeId: attack, Indexes: []uint32{alice.Index()}, Generations: []uint32{alice.Generation()}},
		},
	})
}

// shatterOddFrame is a tick frame no stock encoder writes and every client must read. It updates
// alice's and bob's Health, gives alice a ShatterMark and takes it away again, reports a hit on
// alice, and answers the command with the given sequence number.
func shatterOddFrame(f fixture, tick, seq uint64) []byte {
	alice, bob, _, far, _ := shatterCast()
	health, mark := f.typeID(combat.Health{}), f.typeID(combat.ShatterMark{})
	dealt, hit := f.enc(combat.DamageDealt{Target: alice, Amount: 1})
	zigzag := protowire.EncodeZigZag

	// Replies first, though they apply last.
	frame := field(nil, 6, marshal(f.t, reply(seq, cardinalv2.ReplyCode_REPLY_CODE_OK, "")))
	frame = unknowns(frame, 90)

	// Deletes: unpacked keys, unknown fields, the type ID last.
	deletes := varint(nil, 2, uint64(alice.Index()))
	deletes = varint(deletes, 3, uint64(alice.Generation()))
	deletes = unknowns(deletes, 50)
	deletes = varint(deletes, 1, uint64(mark))
	frame = field(frame, 5, deletes)

	// Events: the payload before the type ID, and a batch of a type nobody knows.
	frame = field(frame, 4, varint(field(nil, 2, hit), 1, uint64(dealt)))
	frame = field(frame, 4, field(varint(nil, 1, 778), 2, []byte("an event from the future")))

	// Upserts of a type nobody knows: its rows are skipped unread, but its columns must agree.
	strange := varint(nil, 1, 777)
	strange = field(strange, 2, packed(5, 6))
	strange = field(strange, 3, packed(1, 1))
	strange = field(field(strange, 4, []byte{0xff, 0xff}), 4, nil)
	frame = field(frame, 2, strange)

	// Alice's row has unknown fields of every wire type, its fields out of order, and one field
	// twice: the last one counts.
	aliceRow := varint(nil, 15, 7)
	aliceRow = varint(aliceRow, 2, zigzag(88))
	aliceRow = varint(aliceRow, 1, zigzag(1))
	aliceRow = unknowns(aliceRow, 16)
	aliceRow = varint(aliceRow, 1, zigzag(77))
	_, bobRow := f.enc(combat.Health{Current: 31, Max: 50})

	// Upserts of Health: rows before their keys, generations unpacked and then packed, indexes
	// split over two packed chunks, the type ID last.
	rows := field(field(nil, 4, aliceRow), 4, bobRow)
	rows = varint(rows, 3, uint64(alice.Generation()))
	rows = field(rows, 2, packed(uint64(alice.Index())))
	rows = unknowns(rows, 20)
	rows = varint(rows, 3, uint64(bob.Generation()))
	rows = field(rows, 3, packed(uint64(far.Generation())))
	rows = field(rows, 2, packed(uint64(bob.Index()), uint64(far.Index())))
	rows = field(rows, 4, nil)
	rows = varint(rows, 1, uint64(health))
	frame = field(frame, 2, rows)

	for _, upsert := range f.upserts(row{alice, combat.ShatterMark{Percent: 150, ExpiresAt: 200}}) {
		frame = field(frame, 2, marshal(f.t, upsert))
	}

	// The tick last.
	frame = varint(frame, 1, tick)

	return unknowns(field(unknowns(nil, 40), 3, frame), 44)
}

// shatterEpoch is a client that reconnects twice: first into the same stream epoch, where it
// keeps what it holds until the new baseline replaces it, and then into another one with another
// token, where it drops everything and fails the commands still waiting. shatterRestart is the
// new stream epoch whose hello has the token the client held.
func shatterEpoch(t *testing.T) *golden.Script {
	t.Helper()

	f := shatterFixture(t)
	s := f.script()
	alice, bob, _, _, _ := shatterCast()

	s.Comment("A first stream. The shard's hello carries a field that is held for later and one nobody")
	s.Comment("knows, which a client of today skips, and the reconnect token.")
	s.Connect()
	s.Recv(field(nil, 1, field(varint(protoBody(f.helloIn(41, 20, "space-1")), 7, 3), 9, []byte("from the future"))))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: f.upserts(
		row{alice, combat.Health{Current: 100, Max: 100}},
		row{bob, combat.Health{Current: 50, Max: 50}},
	)}))
	f.command(s, combat.Attack{Target: bob, Amount: 10})

	s.Comment("A second stream in the same stream epoch, opened over the first: the client's hello names")
	s.Comment("the epoch and the token it holds. Nothing is dropped at the hello, the command that waits is")
	s.Comment("sent again, and the baseline then replaces the state, row by row.")
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-1"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 9, Tables: f.upserts(
		row{bob, combat.Health{Current: 40, Max: 50}},
	)}))
	f.command(s, combat.CastShatter{Target: bob})

	s.Comment("A third stream, and the shard has a new stream epoch and another token: it started again,")
	s.Comment("and it does not hold the client's sequence space. The client drops its state and fails every")
	s.Comment("command still waiting, and sequence numbers start again at 1. Its next hello carries the new")
	s.Comment("epoch and the new token.")
	s.Connect()
	s.Recv(f.helloIn(42, 30, "space-2"))
	f.command(s, combat.Attack{Target: alice, Amount: 1})
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 3, Tables: f.upserts(
		row{alice, combat.Health{Current: 7, Max: 7}},
	)}))
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:    4,
		Upserts: f.upserts(row{alice, combat.Health{Current: 6, Max: 7}}),
		Replies: []*cardinalv2.Reply{reply(1, cardinalv2.ReplyCode_REPLY_CODE_OK, "")},
	}))
	s.Close()
	s.Connect()

	return s
}

// shatterReconnect is what becomes of a client's commands when its stream ends: they wait, and
// the next stream's hello says whether the shard still knows their numbers.
func shatterReconnect(t *testing.T) *golden.Script {
	t.Helper()

	const (
		ok       = cardinalv2.ReplyCode_REPLY_CODE_OK
		rejected = cardinalv2.ReplyCode_REPLY_CODE_REJECTED
	)

	f := shatterFixture(t)
	s := f.script()
	alice, bob, _, _, _ := shatterCast()
	both := f.upserts(row{alice, combat.Health{Current: 100, Max: 100}}, row{bob, combat.Health{Current: 50, Max: 50}})

	s.Comment("A client that has just started holds no reconnect token: its hello carries the field with no")
	s.Comment("bytes in it. The shard's hello names the sequence space its commands are counted in.")
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: both}))

	s.Comment("Three commands, and a frame that answers the second alone: replies are told apart by their")
	s.Comment("sequence number, whatever order they come in.")
	f.command(s, combat.Attack{Target: bob, Amount: 1})
	f.command(s, combat.Attack{Target: bob, Amount: 2})
	f.command(s, combat.Attack{Target: bob, Amount: 3})
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 6, Replies: []*cardinalv2.Reply{reply(2, ok, "")}}))

	s.Comment("The stream ends. The two commands without a reply go on waiting.")
	s.Close()

	s.Comment("The next stream: the client's hello carries the stream epoch and the token it holds, and the")
	s.Comment("shard's hello has the same token. The shard still knows the client's numbers, so the client")
	s.Comment("sends the waiting commands again, oldest first, under the numbers they had.")
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 20, Tables: both}))

	s.Comment("The shard answers them, in its own order. The reply to the second command comes once more,")
	s.Comment("as it can when a command was sent on two streams, and nobody is waiting for it now.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 21, Replies: []*cardinalv2.Reply{
		reply(2, ok, ""), reply(3, rejected, "no such target"), reply(1, ok, ""),
	}}))

	s.Comment("A stream opened over one that is still open is the same: the waiting command goes again.")
	f.command(s, combat.CastShatter{Target: alice})
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 30, Tables: both}))

	s.Comment("The stream ends, and the next hello has another token in the same stream epoch: the shard")
	s.Comment("forgot the client, or another instance of its identity took its place. The client cannot")
	s.Comment("learn what became of the command that waits, fails it with its own code, and counts from 1")
	s.Comment("again. The state is still of this stream epoch: nothing is dropped.")
	s.Close()
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-B"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 40, Tables: both}))
	f.command(s, combat.Attack{Target: alice, Amount: 4})

	s.Comment("A reply under a number of the sequence space that is gone answers nothing.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 41, Replies: []*cardinalv2.Reply{reply(4, ok, ""), reply(1, ok, "")}}))

	s.Comment("A refusal fails the commands that wait: the stream after it could be of any shard.")
	f.command(s, combat.Attack{Target: alice, Amount: 5})
	s.Close()
	s.Connect()
	s.Recv(f.helloWith(&cardinalv2.ServerHello{
		ProtocolEpoch: f.cat.Epoch() + 1,
		Status:        cardinalv2.HelloStatus_HELLO_STATUS_UPDATE_REQUIRED,
		Message:       "update the client",
	}))

	s.Comment("The application is started again: a new client, which holds nothing. Its hello names no")
	s.Comment("stream epoch and carries no token, the shard starts a sequence space for it, and its first")
	s.Comment("command is number 1 whatever the instance before it sent.")
	s.Session()
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-C"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 50, Tables: both}))
	f.command(s, combat.Attack{Target: bob, Amount: 6})
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 51, Replies: []*cardinalv2.Reply{reply(1, ok, "")}}))

	s.Comment("Another instance of the same identity opens a session, and the shard ends this one and says")
	s.Comment("so. The client fails the command that waits, with its own code, and does not connect again")
	s.Comment("by itself: two instances that both did would replace each other for ever.")
	f.command(s, combat.Attack{Target: bob, Amount: 8})
	s.Superseded()

	s.Comment("Its user asks for it back. The other instance was given a sequence space of its own, so the")
	s.Comment("shard starts one more for this client, which counts from 1 again.")
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-D"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 55, Tables: both}))
	f.command(s, combat.Attack{Target: bob, Amount: 9})
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 56, Replies: []*cardinalv2.Reply{reply(1, ok, "")}}))

	s.Comment("A shard from before the token sends none, on this stream and on the next: no token twice is")
	s.Comment("the same sequence space, the one the identity always had.")
	s.Session()
	s.Connect()
	s.Recv(f.hello(41, 20))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 60, Tables: both}))
	f.command(s, combat.Attack{Target: bob, Amount: 7})
	s.Close()
	s.Connect()
	s.Recv(f.hello(41, 20))

	return s
}

// shatterWindow is the rule that keeps a client's numbers within reach of the shard's memory: it
// never sends a number Window or more above that of its oldest command without a reply.
func shatterWindow(t *testing.T) *golden.Script {
	t.Helper()

	const ok = cardinalv2.ReplyCode_REPLY_CODE_OK

	f := shatterFixture(t)
	s := f.script()
	s.Digest = true
	alice, _, _, _, _ := shatterCast()
	attack := combat.Attack{Target: alice, Amount: 1}

	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{
		Tick: 5, Tables: f.upserts(row{alice, combat.Health{Current: 100, Max: 100}}),
	}))

	s.Comment("128 commands with no reply to any: numbers 1 to 128. The oldest without a reply is number 1,")
	s.Comment("so number 128 is the last the client may send.")

	for range golden.Window {
		f.command(s, attack)
	}

	s.Comment("The application asks for one more. Number 129 is 128 above the oldest unanswered command:")
	s.Comment("the client sends nothing, says so, and the number is not spent.")
	require.NoError(t, s.Ask(attack))

	s.Comment("A reply to number 1. The oldest unanswered command is number 2 now, and number 129 may go.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 6, Replies: []*cardinalv2.Reply{reply(1, ok, "")}}))
	f.command(s, attack)
	require.NoError(t, s.Ask(attack))

	s.Comment("Replies to every command but number 2. One command without a reply is enough to hold the")
	s.Comment("numbers back: counting the commands that wait is not the rule, the distance is.")

	replies := make([]*cardinalv2.Reply, 0, golden.Window)
	for seq := uint64(3); seq <= golden.Window+1; seq++ {
		replies = append(replies, reply(seq, ok, ""))
	}

	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 7, Replies: replies}))
	require.NoError(t, s.Ask(attack))

	s.Comment("The stream ends and the next one is of the same sequence space: the client sends number 2")
	s.Comment("again, and still may not send number 130.")
	s.Close()
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 8}))
	require.NoError(t, s.Ask(attack))

	s.Comment("The reply to number 2, and the numbers go on.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 9, Replies: []*cardinalv2.Reply{reply(2, ok, "")}}))
	f.command(s, attack)
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 10, Replies: []*cardinalv2.Reply{reply(golden.Window+2, ok, "")}}))

	return s
}

// protoBody returns the body of the one field a ServerMessage holds.
func protoBody(message []byte) []byte {
	_, _, n := protowire.ConsumeTag(message)
	body, _ := protowire.ConsumeBytes(message[n:])

	return body
}
