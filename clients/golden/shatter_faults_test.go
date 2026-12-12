package golden_test

import (
	"testing"

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/clients/golden/shatter/combat"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// shatterRefused is two clients the shard does not accept.
func shatterRefused(t *testing.T) *golden.Script {
	t.Helper()

	f := shatterFixture(t)
	s := f.script()
	alice, _, _, _, _ := shatterCast()
	hash := f.cat.SchemaHash()

	s.Comment("The shard is at another protocol epoch, says so, and ends the stream.")
	s.Connect()
	s.Recv(f.helloWith(&cardinalv2.ServerHello{
		ProtocolEpoch: f.cat.Epoch() + 1,
		SchemaHash:    []byte("the hash of another schema"),
		Status:        cardinalv2.HelloStatus_HELLO_STATUS_UPDATE_REQUIRED,
		Message:       "this shard is at protocol epoch 2: update the client",
	}))

	s.Comment("Whatever follows a refusal is not applied.")
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 1, Tables: f.upserts(row{alice, combat.Health{Current: 1, Max: 1}})}))

	s.Comment("A status no client knows, with everything else as an accepted hello has it, is a refusal")
	s.Comment("all the same.")
	s.Session()
	s.Connect()
	s.Recv(f.helloWith(&cardinalv2.ServerHello{
		ProtocolEpoch: f.cat.Epoch(),
		SchemaHash:    hash[:],
		StreamEpoch:   41,
		Status:        cardinalv2.HelloStatus(9),
		TickRate:      20,
	}))

	s.Comment("A hello with no status at all is one too.")
	s.Session()
	s.Connect()
	s.Recv(f.helloWith(&cardinalv2.ServerHello{ProtocolEpoch: f.cat.Epoch(), SchemaHash: hash[:], StreamEpoch: 41}))

	return s
}

// shatterFaults is one client after another, each of which gets a message that is malformed or
// breaks the protocol, closes the stream, and fails the command it has waiting.
func shatterFaults(t *testing.T) *golden.Script {
	t.Helper()

	f := shatterFixture(t)
	s := f.script()
	alice, bob, _, _, _ := shatterCast()
	one := f.upserts(row{alice, combat.Health{Current: 1, Max: 1}})

	// live plays a handshake, a baseline at tick 5 with one row, and a command that stays
	// unanswered.
	live := func(why ...string) {
		for _, line := range why {
			s.Comment(line)
		}

		s.Session()
		s.Connect()
		s.Recv(f.hello(41, 20))
		s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: one}))
		f.command(s, combat.Attack{Target: alice, Amount: 1})
	}

	s.Comment("Upserts with two indexes, one generation and one row. Nothing is applied after a fault.")
	s.Connect()
	s.Recv(f.hello(41, 20))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: one}))
	f.command(s, combat.Attack{Target: alice, Amount: 1})

	bad := f.upserts(row{alice, combat.Health{Current: 2, Max: 2}})
	bad[0].Indexes = append(bad[0].Indexes, bob.Index())
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 6, Upserts: bad}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 7, Upserts: f.upserts(row{alice, combat.Health{Current: 3, Max: 3}})}))

	live("Deletes with one index and two generations, of a type nobody knows: malformed all the same.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 6, Deletes: []*cardinalv2.TableDeletes{
		{TypeId: 777, Indexes: []uint32{1}, Generations: []uint32{1, 1}},
	}}))

	live("Upserts of a type nobody knows, with a row too many.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 6, Upserts: []*cardinalv2.TableUpserts{
		{TypeId: 777, Indexes: []uint32{1}, Generations: []uint32{1}, Rows: [][]byte{nil, nil}},
	}}))

	live("A tick frame that ends three bytes early.")

	whole := f.tick(&cardinalv2.TickFrame{Tick: 6, Upserts: f.upserts(row{alice, combat.Health{Current: 2, Max: 2}})})
	s.Recv(whole[:len(whole)-3])

	live("A row that is not a valid payload: its first field is cut short.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 6, Upserts: f.rawUpserts(combat.Health{}, alice, []byte{0x08})}))

	live("A tick that does not come after the tick the state is as of.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 5}))

	s.Comment("The client can connect again after a fault. That frame was refused before anything in it was")
	s.Comment("applied, so the new baseline replaces exactly what the client held.")
	s.Connect()
	s.Recv(f.hello(41, 20))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 9, Tables: f.upserts(row{bob, combat.Health{Current: 4, Max: 4}})}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 10, Upserts: f.upserts(row{bob, combat.Health{Current: 3, Max: 4}})}))

	live("A tick before the tick the state is as of.")
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 4}))

	live("A second hello on one stream.")
	s.Recv(f.hello(41, 20))

	s.Comment("A tick frame while the baseline is still arriving.")
	s.Session()
	s.Connect()
	s.Recv(f.hello(41, 20))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, More: true, Tables: one}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 6}))

	s.Comment("A tick frame with no baseline at all.")
	s.Session()
	s.Connect()
	s.Recv(f.hello(41, 20))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 6}))

	s.Comment("A baseline before the hello.")
	s.Session()
	s.Connect()
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: one}))

	s.Comment("A tick frame before the hello.")
	s.Session()
	s.Connect()
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 6}))

	s.Comment("A hello that accepts the client at a protocol epoch that is not the client's.")
	s.Session()
	s.Connect()
	s.Recv(f.helloWith(&cardinalv2.ServerHello{
		ProtocolEpoch: f.cat.Epoch() + 1,
		StreamEpoch:   41,
		Status:        cardinalv2.HelloStatus_HELLO_STATUS_OK,
	}))

	s.Comment("Baseline upserts whose lists differ in length.")
	s.Session()
	s.Connect()
	s.Recv(f.hello(41, 20))

	short := f.upserts(row{alice, combat.Health{Current: 2, Max: 2}}, row{bob, combat.Health{}})
	short[0].Generations = short[0].GetGenerations()[:1]
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: short}))

	s.Comment("A baseline whose second part is of another tick than its first: the parts of one baseline")
	s.Comment("are of one tick.")
	s.Session()
	s.Connect()
	s.Recv(f.hello(41, 20))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, More: true, Tables: one}))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 6, Tables: f.upserts(row{bob, combat.Health{Current: 4, Max: 4}})}))

	live("A row whose key has generation 0. Generations start at 1: the key names no entity.")
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick: 6, Upserts: f.upserts(row{ent(bob.Index(), 0), combat.Health{Current: 4, Max: 4}}),
	}))

	s.Comment("A delete with generation 0 names no row the client can hold, and is ignored like any other")
	s.Comment("delete of a row it does not hold.")
	s.Session()
	s.Connect()
	s.Recv(f.hello(41, 20))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: one}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 6, Deletes: f.deletes(row{ent(alice.Index(), 0), combat.Health{}})}))

	s.Comment("A message with nothing in it, and one that is not protobuf at all.")
	s.Session()
	s.Connect()
	s.Recv(nil)
	s.Recv([]byte{0xff})

	return s
}
