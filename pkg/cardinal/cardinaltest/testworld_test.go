package cardinaltest_test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTestWorld_RunSystemRunsOnlyThatSystem(t *testing.T) {
	t.Parallel()

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		a := w.RegisterComponent[testutils.ComponentA]()
		b := w.RegisterComponent[testutils.ComponentB]()
		w.RegisterSystem(&markA{a: a, b: b})
		w.RegisterSystem(&markB{a: a, b: b})
	})

	a := w.Component[testutils.ComponentA]()
	b := w.Component[testutils.ComponentB]()

	eid := w.Create()
	a.Set(eid, testutils.ComponentA{})
	b.Set(eid, testutils.ComponentB{})

	w.RunSystem(&markA{a: a, b: b})

	assert.Equal(t, testutils.ComponentA{X: 1}, *a.MustGet(eid))
	assert.Equal(t, testutils.ComponentB{}, *b.MustGet(eid))
}

func TestTestWorld_CommandReachesOnlyTheNextStep(t *testing.T) {
	t.Parallel()

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		w.RegisterCommand[testutils.SimpleCommand]()
	})
	reader := &readCommands{cmds: w.Command[testutils.SimpleCommand]()}

	w.SendCommand("alice", testutils.SimpleCommand{Value: 7})
	w.RunSystem(reader)
	require.Len(t, reader.got, 1)
	assert.Equal(t, testutils.SimpleCommand{Value: 7}, reader.got[0].Payload)
	player, ok := reader.got[0].Player()
	assert.True(t, ok)
	assert.Equal(t, "alice", player)

	w.RunSystem(reader)
	assert.Empty(t, reader.got)
}

func TestTestWorld_EventsAreTheLastStepsOutput(t *testing.T) {
	t.Parallel()

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		w.RegisterEvent[testutils.SimpleEvent]()
		w.RegisterEvent[testutils.AnotherEvent]()
	})

	w.RunSystem(&sendEvents{
		simple:  w.Event[testutils.SimpleEvent](),
		another: w.Event[testutils.AnotherEvent](),
	})
	assert.Equal(t, []cardinaltest.Sent[testutils.SimpleEvent]{
		{Recipient: "", Payload: testutils.SimpleEvent{Value: 1}},
		{Recipient: "alice", Payload: testutils.SimpleEvent{Value: 2}},
	}, w.Events[testutils.SimpleEvent]())
	assert.Equal(t, []cardinaltest.Sent[testutils.AnotherEvent]{
		{Recipient: "bob", Payload: testutils.AnotherEvent{Data: "hi"}},
	}, w.Events[testutils.AnotherEvent]())

	w.RunSystem(&noop{})
	assert.Empty(t, w.Events[testutils.SimpleEvent]())
	assert.Empty(t, w.Events[testutils.AnotherEvent]())
}

// A Reply in a test world reaches the command's player as a targeted event, and a reply to a
// shard's command reaches nobody.
func TestTestWorld_RecordsReplyToTheSender(t *testing.T) {
	t.Parallel()

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		w.RegisterCommand[testutils.SimpleCommand]()
		w.RegisterEvent[testutils.SimpleEvent]()
	})
	cmds := w.Command[testutils.SimpleCommand]()
	results := w.Event[testutils.SimpleEvent]()

	w.SendCommand("alice", testutils.SimpleCommand{Value: 3})
	w.SendShardCommand(cardinal.OtherWorld{Project: "proj", ShardID: "lobby"}, testutils.SimpleCommand{Value: 4})
	w.RunFunc(func(*cardinal.World) {
		for cmd := range cmds.All() {
			cmd.Reply(results, testutils.SimpleEvent{Value: cmd.Payload.Value})
		}
	})

	assert.Equal(t, []cardinaltest.Sent[testutils.SimpleEvent]{
		{Recipient: "alice", Payload: testutils.SimpleEvent{Value: 3}},
	}, w.Events[testutils.SimpleEvent]())
}

func TestTestWorld_EncodesOutputsAsPublishingDoes(t *testing.T) {
	t.Parallel()

	lobby := cardinal.OtherWorld{Project: "proj", ShardID: "lobby"}

	t.Run("unencodable event rejected at registration", func(t *testing.T) {
		t.Parallel()

		require.Panics(t, func() {
			cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
				w.RegisterEvent[unencodable]()
			})
		})
	})

	for _, tc := range []struct {
		name string
		send func(w *cardinal.World, events cardinal.Event[failingCodecEvent])
	}{
		{"event", func(_ *cardinal.World, events cardinal.Event[failingCodecEvent]) {
			events.Broadcast(failingCodecEvent{})
		}},
		{"shard command", func(w *cardinal.World, _ cardinal.Event[failingCodecEvent]) {
			w.SendToShard(lobby, failingCodecEvent{})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var events cardinal.Event[failingCodecEvent]

			w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
				events = w.RegisterEvent[failingCodecEvent]()
			})

			defer func() {
				assert.Contains(t, fmt.Sprint(recover()), "encode failing_codec_event: failed to serialize")
			}()

			w.RunFunc(func(w *cardinal.World) { tc.send(w, events) })
		})
	}
}

func TestTestWorld_OutputsAreWhatAReceiverGets(t *testing.T) {
	t.Parallel()

	lobby := cardinal.OtherWorld{Project: "proj", ShardID: "lobby"}

	var listEvents cardinal.Event[list]

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		listEvents = w.RegisterEvent[list]()
	})

	values := []int{1}

	w.RunFunc(func(w *cardinal.World) {
		listEvents.Broadcast(list{Values: values})
		w.SendToShard(lobby, list{Values: values})
		// Mutating the slice immediately inside the same system must NOT affect the eagerly encoded
		// wire bytes.
		values[0] = 2
	})

	assert.Equal(t, []cardinaltest.Sent[list]{{Payload: list{Values: []int{1}}}}, w.Events[list]())
	assert.Equal(t, []cardinaltest.ShardCommand[list]{{To: lobby, Payload: list{Values: []int{1}}}},
		w.ShardCommands[list]())
}

func TestTestWorld_OptionalNameTypes(t *testing.T) {
	t.Parallel()

	type plainComp struct{ Score int }

	type plainCmd struct{ Delta int }

	type plainEvent struct{ Total int }

	type plainSysEvent struct{ Reason string }

	var (
		comp   cardinal.Component[plainComp]
		cmd    cardinal.Command[plainCmd]
		evt    cardinal.Event[plainEvent]
		sysEvt cardinal.SystemEvent[plainSysEvent]
	)

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		comp = w.RegisterComponent[plainComp]()
		cmd = w.RegisterCommand[plainCmd]()
		evt = w.RegisterEvent[plainEvent]()
		sysEvt = w.RegisterSystemEvent[plainSysEvent]()
		w.AddSystem(func(*cardinal.World) {
			for c := range cmd.All() {
				for _, p := range comp.All() {
					p.Score += c.Payload.Delta
					evt.Broadcast(plainEvent{Total: p.Score})
					sysEvt.Emit(plainSysEvent{Reason: "scored"})
				}
			}
		})
	})

	eid := w.Create()
	comp.Set(eid, plainComp{Score: 10})
	w.SendCommand("alice", plainCmd{Delta: 5})
	w.Tick()

	assert.Equal(t, 15, comp.MustGet(eid).Score)
	assert.Equal(t, []cardinaltest.Sent[plainEvent]{{Payload: plainEvent{Total: 15}}}, w.Events[plainEvent]())
	assert.Equal(t, []plainSysEvent{{Reason: "scored"}}, w.Emitted[plainSysEvent]())
}

func TestTestWorld_ShardCommandsAreTheLastStepsOutput(t *testing.T) {
	t.Parallel()

	lobby := cardinal.OtherWorld{Project: "proj", ShardID: "lobby"}
	w := cardinaltest.NewTestWorld(t, func(*cardinal.World) {})

	w.RunSystem(&sendToShard{to: lobby})
	assert.Equal(t, []cardinaltest.ShardCommand[testutils.SimpleCommand]{
		{To: lobby, Payload: testutils.SimpleCommand{Value: 3}},
	}, w.ShardCommands[testutils.SimpleCommand]())

	w.RunSystem(&noop{})
	assert.Empty(t, w.ShardCommands[testutils.SimpleCommand]())
}

func TestTestWorld_SystemEvents(t *testing.T) {
	t.Parallel()

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		w.RegisterSystemEvent[testutils.SimpleSystemEvent]()
		w.RegisterSystemEvent[hit]()
	})
	simpleSys := w.SystemEvent[testutils.SimpleSystemEvent]()
	hitSys := w.SystemEvent[hit]()
	armor := &armor{in: simpleSys, out: hitSys}

	// Emitted before the step: an input the system reads, not an output of the step.
	simpleSys.Emit(testutils.SimpleSystemEvent{Value: 5})
	w.RunSystem(armor)

	assert.Equal(t, []testutils.SimpleSystemEvent{{Value: 5}}, armor.seen)
	assert.Equal(t, []hit{{Damage: 10}}, w.Emitted[hit]())
	assert.Empty(t, w.Emitted[testutils.SimpleSystemEvent]())
	// The step clears system events, as the end of a tick does.
	assert.Empty(t, slices.Collect(simpleSys.All()))
	assert.Empty(t, slices.Collect(hitSys.All()))
}

func TestTestWorld_TickRunsHooksInOrderOnTheTestClock(t *testing.T) {
	t.Parallel()

	var log []observation

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		// Registered out of phase order: Tick orders by phase, not by registration.
		w.RegisterSystem(&observe{hook: "post", log: &log}, cardinal.WithPhase(cardinal.PostUpdate))
		w.RegisterSystem(&observe{hook: "update", log: &log})
		w.RegisterSystem(&observe{hook: "pre", log: &log}, cardinal.WithPhase(cardinal.PreUpdate))
		w.RegisterSystem(&observe{hook: "init", log: &log}, cardinal.WithPhase(cardinal.Init))
	})
	for range 3 {
		w.Tick()
	}

	assert.Equal(t, []observation{
		{Hook: "init", Height: 0, Time: time.Unix(0, 0)},
		{Hook: "pre", Height: 0, Time: time.Unix(0, 0)},
		{Hook: "update", Height: 0, Time: time.Unix(0, 0)},
		{Hook: "post", Height: 0, Time: time.Unix(0, 0)},
		{Hook: "pre", Height: 1, Time: time.Unix(1, 0)},
		{Hook: "update", Height: 1, Time: time.Unix(1, 0)},
		{Hook: "post", Height: 1, Time: time.Unix(1, 0)},
		{Hook: "pre", Height: 2, Time: time.Unix(2, 0)},
		{Hook: "update", Height: 2, Time: time.Unix(2, 0)},
		{Hook: "post", Height: 2, Time: time.Unix(2, 0)},
	}, log)
}

// NewWorld would read these and dial the unreachable NATS URL for JetStream snapshot storage.
// Not parallel: t.Setenv changes the process environment.
func TestTestWorld_IgnoresEnvironment(t *testing.T) {
	t.Setenv("CARDINAL_SNAPSHOT_STORAGE_TYPE", "JETSTREAM")
	t.Setenv("NATS_URL", "nats://127.0.0.1:1")

	w := cardinaltest.NewTestWorld(t, func(*cardinal.World) {})
	w.Tick()

	assert.Equal(t, uint64(1), w.TickHeight())
}

func TestTestWorld_Misuse(t *testing.T) {
	t.Parallel()

	t.Run("unregistered command", func(t *testing.T) {
		t.Parallel()

		tb := &fakeTB{}
		w := cardinaltest.NewTestWorld(tb, func(*cardinal.World) {})

		failure := tb.run(func() { w.SendCommand("alice", testutils.SimpleCommand{Value: 1}) })

		assert.Contains(t, failure, "unregistered command: simple_command")
	})

	t.Run("StartGame", func(t *testing.T) {
		t.Parallel()

		tb := &fakeTB{}
		w := cardinaltest.NewTestWorld(tb, func(*cardinal.World) {})

		failure := tb.run(w.StartGame)

		assert.Contains(t, failure, "StartGame called on a TestWorld")
	})
}

func TestRequireDeterministic_PassesAScriptThatReplays(t *testing.T) {
	t.Parallel()

	lobby := cardinal.OtherWorld{Project: "proj", ShardID: "lobby"}

	cardinaltest.RequireDeterministic(t, func(w *cardinal.World) {
		a := w.RegisterComponent[testutils.ComponentA]()
		b := w.RegisterComponent[testutils.ComponentB]()
		w.RegisterCommand[testutils.SimpleCommand]()
		w.RegisterEvent[testutils.SimpleEvent]()
		w.RegisterEvent[testutils.AnotherEvent]()
		w.RegisterSystemEvent[testutils.SimpleSystemEvent]()
		w.RegisterSystemEvent[hit]()
		w.RegisterSystem(&markA{a: a, b: b})
		w.RegisterSystem(&markB{a: a, b: b}, cardinal.WithPhase(cardinal.PostUpdate))
	}, func(w *cardinaltest.TestWorld) {
		eid := w.Create()
		w.Component[testutils.ComponentA]().Set(eid, testutils.ComponentA{})
		w.Component[testutils.ComponentB]().Set(eid, testutils.ComponentB{})
		w.SendCommand("alice", testutils.SimpleCommand{Value: 7})
		w.RunSystem(&readCommands{cmds: w.Command[testutils.SimpleCommand]()})
		w.RunSystem(&sendEvents{
			simple:  w.Event[testutils.SimpleEvent](),
			another: w.Event[testutils.AnotherEvent](),
		})
		w.RunSystem(&sendToShard{to: lobby})
		w.SystemEvent[testutils.SimpleSystemEvent]().Emit(testutils.SimpleSystemEvent{Value: 5})
		w.RunSystem(&armor{
			in:  w.SystemEvent[testutils.SimpleSystemEvent](),
			out: w.SystemEvent[hit](),
		})
		w.Tick()
	})
}

// Each system reads how many worlds setup has built, which differs between the two runs the way
// package-level state would. It runs as step 3, after two steps that agree.
func TestRequireDeterministic_NamesTheFirstStepThatDiffers(t *testing.T) {
	t.Parallel()

	lobby := cardinal.OtherWorld{Project: "proj", ShardID: "lobby"}

	tests := []struct {
		differs string
		system  func(w *cardinal.World, built int)
	}{
		{"world state", func(w *cardinal.World, built int) {
			a := w.Component[testutils.ComponentA]()

			b := w.Component[testutils.ComponentB]()
			for _, pair := range cardinal.Query2(a, b).All() {
				pair.A.X = float64(built)
			}
		}},
		{"events", func(w *cardinal.World, built int) {
			w.Event[testutils.SimpleEvent]().Broadcast(testutils.SimpleEvent{Value: built})
		}},
		{"shard commands", func(w *cardinal.World, built int) {
			w.SendToShard(lobby, testutils.SimpleCommand{Value: built})
		}},
		{"emitted system events", func(w *cardinal.World, built int) {
			w.SystemEvent[hit]().Emit(hit{Damage: built})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.differs, func(t *testing.T) {
			t.Parallel()

			built := 0
			setup := func(w *cardinal.World) {
				built++

				w.RegisterComponent[testutils.ComponentA]()
				w.RegisterComponent[testutils.ComponentB]()
				w.RegisterEvent[testutils.SimpleEvent]()
				w.RegisterSystemEvent[hit]()
			}
			tb := &fakeTB{}

			failure := tb.run(func() {
				cardinaltest.RequireDeterministic(tb, setup, func(w *cardinaltest.TestWorld) {
					eid := w.Create()
					w.Component[testutils.ComponentA]().Set(eid, testutils.ComponentA{})
					w.Component[testutils.ComponentB]().Set(eid, testutils.ComponentB{})
					w.RunSystem(&noop{})
					w.RunSystem(&noop{})
					w.RunFunc(func(w *cardinal.World) { tt.system(w, built) })
				})
			})

			assert.Equal(t, "cardinaltest: RequireDeterministic: step 3 differs between runs in "+tt.differs, failure)
		})
	}
}

func TestRequireDeterministic_FailsWhenTheRunsTakeDifferentSteps(t *testing.T) {
	t.Parallel()

	built := 0
	tb := &fakeTB{}

	failure := tb.run(func() {
		cardinaltest.RequireDeterministic(tb, func(*cardinal.World) { built++ }, func(w *cardinaltest.TestWorld) {
			for range built {
				w.RunSystem(&noop{})
			}
		})
	})

	assert.Equal(t, "cardinaltest: RequireDeterministic: the first run made 1 steps, the second 2", failure)
}

// World.Tick ticks are not steps, so a difference they cause shows up only when the script returns.
func TestRequireDeterministic_ComparesTheWorldWhenTheScriptReturns(t *testing.T) {
	t.Parallel()

	built := 0
	setup := func(w *cardinal.World) {
		built++

		a := w.RegisterComponent[testutils.ComponentA]()
		b := w.RegisterComponent[testutils.ComponentB]()
		w.AddSystem(func(*cardinal.World) {
			for _, pair := range cardinal.Query2(a, b).All() {
				pair.A.X = float64(built)
			}
		})
	}
	tb := &fakeTB{}

	failure := tb.run(func() {
		cardinaltest.RequireDeterministic(tb, setup, func(w *cardinaltest.TestWorld) {
			eid := w.Create()
			w.Component[testutils.ComponentA]().Set(eid, testutils.ComponentA{})
			w.Component[testutils.ComponentB]().Set(eid, testutils.ComponentB{})
			w.World.Tick(time.UnixMilli(1))
		})
	})

	assert.Equal(
		t,
		"cardinaltest: RequireDeterministic: the runs differ in world state when the script returns",
		failure,
	)
}

// -------------------------------------------------------------------------------------------------
// Fixtures
// -------------------------------------------------------------------------------------------------

type markA struct {
	a cardinal.Component[testutils.ComponentA]
	b cardinal.Component[testutils.ComponentB]
}

func (s *markA) Run(*cardinal.World) {
	for _, pair := range cardinal.Query2(s.a, s.b).All() {
		pair.A.X = 1
	}
}

type markB struct {
	a cardinal.Component[testutils.ComponentA]
	b cardinal.Component[testutils.ComponentB]
}

func (s *markB) Run(*cardinal.World) {
	for _, pair := range cardinal.Query2(s.a, s.b).All() {
		pair.B.ID = 1
	}
}

type readCommands struct {
	cmds cardinal.Command[testutils.SimpleCommand]
	got  []cardinal.CommandContext[testutils.SimpleCommand]
}

func (s *readCommands) Run(*cardinal.World) {
	s.got = slices.Collect(s.cmds.All())
}

type sendEvents struct {
	simple  cardinal.Event[testutils.SimpleEvent]
	another cardinal.Event[testutils.AnotherEvent]
}

func (s *sendEvents) Run(*cardinal.World) {
	s.simple.Broadcast(testutils.SimpleEvent{Value: 1})
	s.another.SendTo("bob", testutils.AnotherEvent{Data: "hi"})
	s.simple.SendTo("alice", testutils.SimpleEvent{Value: 2})
}

type sendToShard struct {
	to cardinal.OtherWorld
}

func (s *sendToShard) Run(w *cardinal.World) {
	w.SendToShard(s.to, testutils.SimpleCommand{Value: 3})
}

type noop struct{}

func (*noop) Run(*cardinal.World) {}

// armor records each SimpleSystemEvent it receives and emits a hit of twice its value.
type armor struct {
	in   cardinal.SystemEvent[testutils.SimpleSystemEvent]
	out  cardinal.SystemEvent[hit]
	seen []testutils.SimpleSystemEvent
}

func (s *armor) Run(*cardinal.World) {
	for evt := range s.in.All() {
		s.seen = append(s.seen, evt)
		s.out.Emit(hit{Damage: evt.Value * 2})
	}
}

// hit is a system event with a hand-written varint codec, like testutils.SimpleEvent.
type hit struct {
	Damage int
}

func (hit) Name() string                 { return "hit" }
func (h hit) SizeWire() int              { return len(h.MarshalWire()) }
func (h hit) AppendWire(b []byte) []byte { return append(b, h.MarshalWire()...) }
func (h hit) MarshalWire() []byte        { return binary.AppendVarint(nil, int64(h.Damage)) }
func (hit) UnmarshalWire(b []byte) (any, error) {
	v, n := binary.Varint(b)
	if n <= 0 {
		return hit{}, errors.New("hit: malformed wire bytes")
	}

	return hit{Damage: int(v)}, nil
}

// unencodable has a field MessagePack cannot encode, even when nil.
type unencodable struct{ Callback func() }

func (unencodable) Name() string { return "unencodable" }

// failingCodecEvent passes static type validation (valid two-sided codec) but fails at encode time.
type failingCodecEvent struct{}

func (failingCodecEvent) Name() string                    { return "failing_codec_event" }
func (failingCodecEvent) MarshalBinary() ([]byte, error)  { return nil, errors.New("boom") }
func (*failingCodecEvent) UnmarshalBinary(_ []byte) error { return nil }

// list is an event and command with a slice field and a hand-written varint codec.
type list struct {
	Values []int
}

func (list) Name() string                 { return "list" }
func (l list) SizeWire() int              { return len(l.MarshalWire()) }
func (l list) AppendWire(b []byte) []byte { return append(b, l.MarshalWire()...) }

func (l list) MarshalWire() []byte {
	var b []byte
	for _, v := range l.Values {
		b = binary.AppendVarint(b, int64(v))
	}

	return b
}

func (list) UnmarshalWire(b []byte) (any, error) {
	var l list

	for len(b) > 0 {
		v, n := binary.Varint(b)
		if n <= 0 {
			return list{}, errors.New("list: malformed wire bytes")
		}

		l.Values = append(l.Values, int(v))
		b = b[n:]
	}

	return l, nil
}

type observation struct {
	Hook   string
	Height uint64
	Time   time.Time
}

// observe appends its hook, the tick height and the timestamp to log each time it runs.
type observe struct {
	hook string
	log  *[]observation
}

func (s *observe) Run(w *cardinal.World) {
	*s.log = append(*s.log, observation{Hook: s.hook, Height: w.TickHeight(), Time: w.Timestamp()})
}

// fakeTB records a fatal failure instead of failing the test that owns it. Methods TestWorld does
// not call are left to the nil embedded interface and panic if reached.
type fakeTB struct {
	testing.TB

	failure string
}

func (*fakeTB) Helper()             {}
func (*fakeTB) Log(...any)          {}
func (*fakeTB) Logf(string, ...any) {}

func (f *fakeTB) Fatal(args ...any) {
	f.failure = fmt.Sprint(args...)

	runtime.Goexit()
}

func (f *fakeTB) Fatalf(format string, args ...any) {
	f.failure = fmt.Sprintf(format, args...)

	runtime.Goexit()
}

// run calls fn on its own goroutine, because Fatal ends the calling goroutine as [testing.T]'s does,
// and returns the recorded failure.
func (f *fakeTB) run(fn func()) string {
	done := make(chan struct{})
	go func() {
		defer close(done)

		fn()
	}()

	<-done

	return f.failure
}
