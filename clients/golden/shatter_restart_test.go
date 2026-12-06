package golden_test

import (
	"testing"

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/clients/golden/shatter/combat"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// shatterRestart is a client whose shard starts again. A new stream epoch drops the client's state
// whatever else the hello says, and the token decides what becomes of the commands that wait: the
// token the client held means that the shard's journal kept the client's sequence space, so they
// go again under their numbers and the count goes on. Without such a token they fail, and the
// count starts at 1.
func shatterRestart(t *testing.T) *golden.Script {
	t.Helper()

	const (
		ok       = cardinalv2.ReplyCode_REPLY_CODE_OK
		internal = cardinalv2.ReplyCode_REPLY_CODE_INTERNAL
	)

	f := shatterFixture(t)
	s := f.script()
	alice, bob, _, _, _ := shatterCast()

	// cast is the two entities, with the health bob has left.
	cast := func(left int32) []*cardinalv2.TableUpserts {
		return f.upserts(
			row{alice, combat.Health{Current: 100, Max: 100}},
			row{bob, combat.Health{Current: left, Max: 50}},
		)
	}

	s.Comment("A client that has just started. Its hello says that it keeps its sequence space across a")
	s.Comment("restart of the shard, as every hello of a client of today does. One command is answered.")
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: cast(50)}))
	f.command(s, combat.Attack{Target: bob, Amount: 1})
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:    6,
		Upserts: f.upserts(row{bob, combat.Health{Current: 49, Max: 50}}),
		Replies: []*cardinalv2.Reply{reply(1, ok, "")},
	}))

	s.Comment("Three commands, and the stream ends before a reply to any of them. The shard ran the first")
	s.Comment("two, in ticks its journal kept, and the third never reached it. The client cannot tell.")
	f.command(s, combat.Attack{Target: bob, Amount: 2})
	f.command(s, combat.CastShatter{Target: alice})
	f.command(s, combat.Attack{Target: bob, Amount: 4})
	s.Close()

	s.Comment("The shard started again: its hello has a new stream epoch. It has the token the client")
	s.Comment("held too, so the shard's journal kept the client's sequence space. The client drops its")
	s.Comment("state, as it does on every new stream epoch, and sends the waiting commands again, oldest")
	s.Comment("first, each under the number it had. None of them fails.")
	s.Connect()
	s.Recv(f.helloIn(42, 20, "space-A"))

	s.Comment("The baseline is the state the journal kept: the effects of the commands that ran are in")
	s.Comment("it, and its tick is not below the last frame the client was sent.")
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 8, Tables: cast(47)}))

	s.Comment("The shard answers the commands it ran from memory, each with the reply it was first given,")
	s.Comment("a failure inside the shard included, and runs the one it never took. Every command has one")
	s.Comment("outcome, and none ran twice.")
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:    9,
		Upserts: f.upserts(row{bob, combat.Health{Current: 43, Max: 50}}),
		Events:  f.events(combat.DamageDealt{Target: bob, Amount: 4}),
		Replies: []*cardinalv2.Reply{reply(2, ok, ""), reply(3, internal, ""), reply(4, ok, "")},
	}))

	s.Comment("The count goes on: the next command is number 5.")
	f.command(s, combat.Attack{Target: bob, Amount: 3})
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:    10,
		Upserts: f.upserts(row{bob, combat.Health{Current: 40, Max: 50}}),
		Replies: []*cardinalv2.Reply{reply(5, ok, "")},
	}))

	s.Comment("The shard starts again while no command waits, and its hello has the same token once more.")
	s.Comment("The state is dropped, nothing is sent again, and the count still goes on: number 6.")
	s.Close()
	s.Connect()
	s.Recv(f.helloIn(43, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 12, Tables: cast(40)}))
	f.command(s, combat.Attack{Target: bob, Amount: 5})

	s.Comment("The shard starts again, and this time its hello has another token: the journal does not")
	s.Comment("hold the client's sequence space. The command that waits fails with the client's own code,")
	s.Comment("and the count starts at 1 again.")
	s.Close()
	s.Connect()
	s.Recv(f.helloIn(44, 20, "space-B"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 14, Tables: cast(40)}))
	f.command(s, combat.Attack{Target: bob, Amount: 6})
	s.Recv(f.tick(&cardinalv2.TickFrame{
		Tick:    15,
		Upserts: f.upserts(row{bob, combat.Health{Current: 34, Max: 50}}),
		Replies: []*cardinalv2.Reply{reply(1, ok, "")},
	}))

	s.Comment("A shard from before the token sends none, and remembers nothing across a restart. No token")
	s.Comment("under a new stream epoch names no sequence space, although the client held none either:")
	s.Comment("the command that waits fails, and the count starts at 1 again.")
	s.Session()
	s.Connect()
	s.Recv(f.hello(41, 20))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: cast(50)}))
	f.command(s, combat.Attack{Target: bob, Amount: 7})
	s.Close()
	s.Connect()
	s.Recv(f.hello(42, 20))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 9, Tables: cast(50)}))
	f.command(s, combat.Attack{Target: bob, Amount: 8})

	return s
}
