package golden_test

import (
	"math"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/clients/golden/shatter/combat"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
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
		{name: "shatter-refused", build: shatterRefused},
		{name: "shatter-faults", build: shatterFaults},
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

	s.Comment("A reply of every code, of a code no client knows, and one nobody is waiting for.")

	for range 8 {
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
	}}))

	s.Comment("One frame written every odd way the format allows: sections in reverse order, columns split")
	s.Comment("and unpacked, rows before their keys, fields nobody knows at every level, type IDs nobody knows.")
	f.command(s, combat.CastShatter{Target: alice})
	s.Recv(shatterOddFrame(f, 105, 12))

	s.Comment("A kind of server message no client knows is skipped.")
	s.Recv(field(unknowns(nil, 60), 9, []byte("a kind of message from the future")))

	s.Comment("A reset of the run. The frame's deletes remove every row the session held, and an ID in a")
	s.Comment("later frame names a new entity.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 106, Reset_: true, Deletes: f.deletes(
		row{alice, combat.Health{}}, row{bob, combat.Health{}}, row{far, combat.Health{}}, row{last, combat.Health{}},
		row{last, combat.ShatterMark{}},
	)}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 107, Upserts: f.upserts(row{alice, combat.Health{Current: 5, Max: 5}})}))

	s.Comment("The stream ends with a command still waiting.")
	f.command(s, combat.Attack{Target: alice, Amount: 1})
	s.Close()

	return s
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
// keeps what it holds until the new baseline replaces it, and then into another one, where it
// drops everything and fails the commands still waiting.
func shatterEpoch(t *testing.T) *golden.Script {
	t.Helper()

	f := shatterFixture(t)
	s := f.script()
	alice, bob, _, _, _ := shatterCast()

	s.Comment("A first stream, with reserved fields in the shard's hello that a client of today skips.")
	s.Connect()
	s.Recv(field(nil, 1, field(varint(protoBody(f.hello(41, 20)), 7, 3), 8, []byte("a reconnect token"))))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: f.upserts(
		row{alice, combat.Health{Current: 100, Max: 100}},
		row{bob, combat.Health{Current: 50, Max: 50}},
	)}))
	f.command(s, combat.Attack{Target: bob, Amount: 10})

	s.Comment("A second stream in the same stream epoch: the client's hello names the epoch it holds. Nothing")
	s.Comment("is dropped at the hello; the baseline then replaces the state, row by row.")
	s.Connect()
	s.Recv(f.hello(41, 20))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 9, Tables: f.upserts(
		row{bob, combat.Health{Current: 40, Max: 50}},
	)}))
	f.command(s, combat.CastShatter{Target: bob})

	s.Comment("A third stream, and the shard has a new stream epoch: it lost ticks. The client drops its")
	s.Comment("state and fails every command still waiting, and sequence numbers start again at 1.")
	s.Connect()
	s.Recv(f.hello(42, 30))
	f.command(s, combat.Attack{Target: alice, Amount: 1})
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 3, Tables: f.upserts(
		row{alice, combat.Health{Current: 7, Max: 7}},
	)}))
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:    4,
		Upserts: f.upserts(row{alice, combat.Health{Current: 6, Max: 7}}),
		Replies: []*cardinalv2.Reply{reply(1, cardinalv2.ReplyCode_REPLY_CODE_OK, "")},
	}))

	return s
}

// protoBody returns the body of the one field a ServerMessage holds.
func protoBody(message []byte) []byte {
	_, _, n := protowire.ConsumeTag(message)
	body, _ := protowire.ConsumeBytes(message[n:])

	return body
}
