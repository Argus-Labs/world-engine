package conformance_test

import (
	"testing"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/tests/conformance"
	"github.com/argus-labs/world-engine/tests/conformance/shatter/combat"
	"github.com/argus-labs/world-engine/world"
)

// marked is the ShatterMark a cast sets, with the tick it expires at.
func marked(expiresAt world.TickNum) combat.ShatterMark {
	return combat.ShatterMark{Percent: 200, ExpiresAt: expiresAt}
}

func shatterRollback(t *testing.T) *conformance.Script {
	t.Helper()

	const ok = worldv3.ReplyCode_REPLY_CODE_OK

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

	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&worldv3.Baseline{Tick: 5, Tables: f.upserts(both(100, 50)...)}))
	f.command(s, combat.CastShatter{Target: alice})
	s.Recv(f.tick(&worldv3.TickFrame{
		Tick:    6,
		Upserts: f.upserts(row{alice, marked(66)}),
		Replies: []*worldv3.Reply{reply(1, ok, "")},
	}))

	s.Comment("An attack, answered in the frame of the tick that ran it, tick 7. The shard does not wait")
	s.Comment("for its snapshot before it sends a frame: the client holds the reply, and the snapshot does")
	s.Comment("not have the tick yet.")
	f.command(s, combat.Attack{Target: bob, Amount: 10})
	s.Recv(f.tick(&worldv3.TickFrame{
		Tick:    7,
		Upserts: f.upserts(row{bob, combat.Health{Current: 40, Max: 50}}),
		Events:  f.events(combat.DamageDealt{Target: bob, Amount: 10}),
		Replies: []*worldv3.Reply{reply(2, ok, "")},
	}))

	s.Comment("A second cast is sent after tick 9. The stream ends before its reply arrives.")
	s.Recv(f.tick(&worldv3.TickFrame{Tick: 8}))
	s.Recv(f.tick(&worldv3.TickFrame{
		Tick:    9,
		Upserts: f.upserts(row{alice, combat.Health{Current: 95, Max: 100}}),
		Events:  f.events(combat.DamageDealt{Target: alice, Amount: 5}),
	}))
	f.command(s, combat.CastShatter{Target: bob})

	s.Comment("The shard is killed. Its snapshot has tick 6 and nothing after it.")
	s.Close()

	s.Comment("It starts again from its snapshot: a new stream epoch, and the token the client held. The")
	s.Comment("client drops its state and sends again the one command it has no reply to, the second cast.")
	s.Comment("The attack has its outcome and does not go again.")
	s.Connect()
	s.Recv(f.helloIn(42, 20, "space-A"))

	s.Comment("The baseline is the state the snapshot kept, at tick 6: below tick 9, which the client's")
	s.Comment("state was of, and the client takes it. The first cast's mark is in it. The attack is in no")
	s.Comment("tick the shard still has, and bob has the health he had before it: the client was told OK")
	s.Comment("for a command that is gone.")
	s.Recv(f.baseline(&worldv3.Baseline{
		Tick:   6,
		Tables: f.upserts(append(both(100, 50), row{alice, marked(66)})...),
	}))

	s.Comment("The shard runs the second cast, for the first time in the ticks it keeps, at its new tick 7.")
	s.Comment("Ticks 7 and 8 come after the baseline's and not after tick 9: a client that held on to the")
	s.Comment("tick of the state it dropped would refuse them.")
	s.Recv(f.tick(&worldv3.TickFrame{
		Tick:    7,
		Upserts: f.upserts(row{bob, marked(67)}),
		Replies: []*worldv3.Reply{reply(3, ok, "")},
	}))
	s.Recv(f.tick(&worldv3.TickFrame{Tick: 8}))

	s.Comment("The count goes on: the next command is number 4. The shard remembers numbers 1 and 3 and")
	s.Comment("has never seen number 2, which it takes for a hole in the client's numbers.")
	f.command(s, combat.Attack{Target: bob, Amount: 10})
	s.Recv(f.tick(&worldv3.TickFrame{
		Tick:    9,
		Upserts: f.upserts(row{bob, combat.Health{Current: 30, Max: 50}}),
		Events:  f.events(combat.DamageDealt{Target: bob, Amount: 20, Shattered: true}),
		Deletes: f.deletes(row{bob, combat.ShatterMark{}}),
		Replies: []*worldv3.Reply{reply(4, ok, "")},
	}))

	return s
}
