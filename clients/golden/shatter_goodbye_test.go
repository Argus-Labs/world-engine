package golden_test

import (
	"testing"

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/clients/golden/shatter/combat"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// goodbye is a ServerMessage that says goodbye for the reason.
func (f fixture) goodbye(reason cardinalv2.GoodbyeReason, message string) []byte {
	return marshal(f.t, &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Goodbye{
		Goodbye: &cardinalv2.Goodbye{Reason: reason, Message: message},
	}})
}

// shatterGoodbye is one client the shard ends again and again, and says why each time: a goodbye,
// then the end of the stream, which says nothing more; a reason the client does not know; a
// goodbye that nothing follows; and a goodbye followed by messages that are not applied.
func shatterGoodbye(t *testing.T) *golden.Script {
	t.Helper()

	f := shatterFixture(t)
	s := f.script()
	alice, bob, _, _, _ := shatterCast()
	ok := cardinalv2.ReplyCode_REPLY_CODE_OK
	both := f.upserts(row{alice, combat.Health{Current: 100, Max: 100}}, row{bob, combat.Health{Current: 80, Max: 80}})

	s.Comment("A newer session of the same identity replaces this one, and the shard says so before it")
	s.Comment("ends the stream. The goodbye is the verdict: the client fails the command that waits and is")
	s.Comment("superseded at once. The stream's end, the status \"aborted\" and then a reset that got to the")
	s.Comment("client first, changes nothing.")
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-A"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 10, Tables: both}))
	f.command(s, combat.Attack{Target: bob, Amount: 5})
	s.Recv(
		f.goodbye(
			cardinalv2.GoodbyeReason_GOODBYE_REASON_REPLACED,
			"session superseded by a newer session for this identity",
		),
	)
	s.Superseded()
	s.Close()

	s.Comment("Its user asks for it back. The client is too slow to read its stream, and the shard ends it")
	s.Comment("for that: it may come back at once, and its command waits for the next stream, which goes on")
	s.Comment("in its sequence space. The stream then breaks, which says nothing more.")
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-B"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 20, Tables: both}))
	f.command(s, combat.Attack{Target: bob, Amount: 6})
	s.Recv(
		f.goodbye(
			cardinalv2.GoodbyeReason_GOODBYE_REASON_LAGGED,
			"session lagged: the client is not reading its stream",
		),
	)
	s.Close()
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-B"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 30, Tables: both}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 31, Replies: []*cardinalv2.Reply{reply(1, ok, "")}}))

	s.Comment("The client floods the shard, which says so and ends the stream. The client must not come")
	s.Comment("back by itself, and its command waits. Nothing follows the goodbye: no status and no end of")
	s.Comment("the stream. The client has ended it all the same, and applies nothing that comes after it.")
	f.command(s, combat.Attack{Target: bob, Amount: 7})
	s.Recv(
		f.goodbye(
			cardinalv2.GoodbyeReason_GOODBYE_REASON_FLOODED,
			"session flooded: too many commands are waiting for a tick",
		),
	)
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 32, Replies: []*cardinalv2.Reply{reply(2, ok, "")}}))

	s.Comment("Its user asks for it back, and the command goes again on the new stream. The shard is")
	s.Comment("stopping, and ends this one: the client may come back at once.")
	s.Connect()
	s.Recv(f.helloIn(41, 20, "space-B"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 40, Tables: both}))
	s.Recv(f.goodbye(cardinalv2.GoodbyeReason_GOODBYE_REASON_STOPPING, "the shard is stopping"))
	s.Close()

	s.Comment("A shard that started again. Its journal fell behind, the replies to durable commands that")
	s.Comment("waited for it could not be kept, and it ends the stream for that: the client may come back")
	s.Comment("at once.")
	s.Connect()
	s.Recv(f.helloIn(42, 20, "space-B"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: both}))
	s.Recv(f.tick(&cardinalv2.TickFrame{Tick: 6, Replies: []*cardinalv2.Reply{reply(2, ok, "")}}))
	s.Recv(f.goodbye(
		cardinalv2.GoodbyeReason_GOODBYE_REASON_STALLED,
		"session stalled: the shard's journal is behind, and the replies to its durable commands could not be kept",
	))

	s.Comment("A reason this client does not know, then a status that says the client may come back. The")
	s.Comment("client stays away: a reason it does not know is one after which it does not come back by")
	s.Comment("itself, and the goodbye, not the status, says why the stream ended.")
	s.Connect()
	s.Recv(f.helloIn(42, 20, "space-B"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 7, Tables: both}))
	f.command(s, combat.Attack{Target: alice, Amount: 1})
	s.Recv(f.goodbye(cardinalv2.GoodbyeReason(99), "a reason from the future"))
	s.Close()

	s.Comment("No reason at all, with fields nobody knows around it: the same.")
	s.Connect()
	s.Recv(f.helloIn(42, 20, "space-B"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 8, Tables: both}))
	s.Recv(field(unknowns(nil, 90), 5, unknowns(nil, 10)))

	s.Comment("A goodbye that is not the last member on the wire is not one: the message is the tick frame")
	s.Comment("that comes after it.")
	s.Connect()
	s.Recv(f.helloIn(42, 20, "space-B"))
	s.Recv(f.baseline(&cardinalv2.Baseline{Tick: 9, Tables: both}))
	s.Recv(append(f.goodbye(cardinalv2.GoodbyeReason_GOODBYE_REASON_REPLACED, "overridden"),
		f.tick(&cardinalv2.TickFrame{Tick: 10, Replies: []*cardinalv2.Reply{reply(3, ok, "")}})...))

	return s
}
