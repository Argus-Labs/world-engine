package cardinal

import (
	"context"
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/testhook"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/argus-labs/world-engine/pkg/testutils"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	microv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/micro/v1"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// -------------------------------------------------------------------------------------------------
// System registration tests
// -------------------------------------------------------------------------------------------------

func TestRegisterSystem_RunsCallerOwnedInstance(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	count := 7
	system := &privateStateSystem{dependency: &count, scratch: []int{3}}
	w.RegisterSystem(system)

	w.initECS()
	require.Equal(t, 7, count)
	w.tickECS()
	w.tickECS()

	require.Equal(t, 9, count)
	require.Equal(t, []int{3, 8, 9}, system.scratch)
	require.Same(t, w, system.world)
}

// TestRegisterSystem_RunReceivesItsWorld registers one instance in two worlds. Run must read the
// tick, entities, and commands of the world it is handed, not state captured at registration.
func TestRegisterSystem_RunReceivesItsWorld(t *testing.T) {
	t.Parallel()

	first, second := newCommandWorld(t), newCommandWorld(t)
	aFirst := first.RegisterComponent[testutils.ComponentA]()
	aSecond := second.RegisterComponent[testutils.ComponentA]()

	system := &worldProbeSystem{}
	first.RegisterSystem(system)
	second.RegisterSystem(system)

	first.currentTick.height = 10
	second.currentTick.height = 20

	aFirst.Set(first.Create(), testutils.ComponentA{X: 1})
	aSecond.Set(second.Create(), testutils.ComponentA{X: 2})
	aSecond.Set(second.Create(), testutils.ComponentA{X: 3})
	enqueueCommand(t, first, testutils.SimpleCommand{Value: 11}, "first")
	enqueueCommand(t, second, testutils.SimpleCommand{Value: 22}, "second")
	first.commands.drain()
	second.commands.drain()

	first.initECS()
	second.initECS()
	first.tickECS()
	second.tickECS()

	require.Len(t, system.worlds, 2)
	require.Same(t, first, system.worlds[0])
	require.Same(t, second, system.worlds[1])
	require.Equal(t, []worldProbeRun{
		{tick: 10, contains: []float64{1}, exact: []float64{1}, commands: []int{11}},
		{tick: 20, contains: []float64{2, 3}, exact: []float64{2, 3}, commands: []int{22}},
	}, system.runs)
}

func TestRegisterSystem_AllowsDistinctInstancesOfSameType(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	firstCount, secondCount := 10, 20
	w.RegisterSystem(&privateStateSystem{dependency: &firstCount})
	w.RegisterSystem(&privateStateSystem{dependency: &secondCount})

	w.initECS()
	w.tickECS()
	require.Equal(t, 11, firstCount)
	require.Equal(t, 21, secondCount)
}

// TestRegisterSystem_RejectsNil: a nil interface or a typed nil pointer would register under a
// valid name and dereference nil inside Run on the first tick, so registration rejects both.
// Value systems are still accepted.
func TestRegisterSystem_RejectsNil(t *testing.T) {
	t.Parallel()

	w := newBareWorld()

	require.Panics(t, func() { w.RegisterSystem(nil) })
	require.Panics(t, func() { w.AddSystem(nil) })

	var typedNil *privateStateSystem

	require.Panics(t, func() { w.RegisterSystem(typedNil) })
	require.NotPanics(t, func() { w.RegisterSystem(registeringSystem{}) })
}

func TestRegisterSystem_InitHookAndAddSystem(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	count := 0
	system := &privateStateSystem{dependency: &count}
	w.RegisterSystem(system, WithPhase(Init))

	ticks := 0

	w.AddSystem(func(*World) { ticks++ })

	w.initECS()
	w.tickECS()
	w.tickECS()

	require.Equal(t, 1, count)
	require.Equal(t, []int{1}, system.scratch)
	require.Equal(t, 2, ticks)
}

// TestRegister_RejectsAfterStart: registration closes when init runs the first system, so nothing
// can register once the world is running, including a system registering from inside Run.
func TestRegister_RejectsAfterStart(t *testing.T) {
	t.Parallel()

	registrations := map[string]func(w *World){
		"component":    func(w *World) { w.RegisterComponent[testutils.ComponentA]() },
		"command":      func(w *World) { w.RegisterCommand[testutils.SimpleCommand]() },
		"event":        func(w *World) { w.RegisterEvent[testutils.SimpleEvent]() },
		"system event": func(w *World) { w.RegisterSystemEvent[testutils.SimpleSystemEvent]() },
		"system":       func(w *World) { w.RegisterSystem(&privateStateSystem{dependency: new(int)}) },
		"add system":   func(w *World) { w.AddSystem(func(*World) {}) },
		"plugin":       func(w *World) { w.RegisterPlugin(noopPlugin{}) },
	}
	for kind, register := range registrations {
		t.Run(kind+" after start", func(t *testing.T) {
			t.Parallel()

			w := newBareWorld()
			w.init()
			require.PanicsWithError(t, ErrWorldStarted.Error(), func() { register(w) })
		})
	}

	t.Run("inside an init system", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()
		w.RegisterSystem(registeringSystem{}, WithPhase(Init))
		require.PanicsWithError(t, ErrWorldStarted.Error(), w.init)
	})

	t.Run("inside an update system", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()
		w.RegisterSystem(registeringSystem{})
		w.init()
		require.PanicsWithError(t, ErrWorldStarted.Error(), w.tickECS)
	})
}

type noopPlugin struct{}

func (noopPlugin) Register(*World) {}

// registeringSystem tries to register a component from inside Run.
type registeringSystem struct{}

func (registeringSystem) Run(w *World) { w.RegisterComponent[testutils.ComponentA]() }

type worldProbeRun struct {
	tick     uint64
	contains []float64
	exact    []float64
	commands []int
}

type worldProbeSystem struct {
	worlds []*World
	runs   []worldProbeRun
}

func (s *worldProbeSystem) Run(w *World) {
	compA := w.Component[testutils.ComponentA]()
	cmds := w.Command[testutils.SimpleCommand]()

	run := worldProbeRun{tick: w.TickHeight()}
	for _, a := range compA.All() {
		run.contains = append(run.contains, a.X)
	}

	for eid := range Query(compA).Exact().All() {
		run.exact = append(run.exact, compA.MustGet(eid).X)
	}

	for cmd := range cmds.All() {
		run.commands = append(run.commands, cmd.Payload.Value)
	}

	s.worlds = append(s.worlds, w)
	s.runs = append(s.runs, run)
}

type privateStateSystem struct {
	dependency *int
	scratch    []int
	world      *World
}

func (s *privateStateSystem) Run(w *World) {
	s.world = w
	(*s.dependency)++
	s.scratch = append(s.scratch, *s.dependency)
}

// -------------------------------------------------------------------------------------------------
// System field binding tests
// -------------------------------------------------------------------------------------------------

// TestRegisterSystem_BindsNestedAndEmbeddedPointerFields: handle fields reached through an exported
// nested struct or a non-nil embedded pointer are bound like top-level fields.
func TestRegisterSystem_BindsNestedAndEmbeddedPointerFields(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	compA := w.RegisterComponent[testutils.ComponentA]()
	compB := w.RegisterComponent[testutils.ComponentB]()

	sys := &nestedHandlesSystem{BindHandles: &BindHandles{}}
	w.RegisterSystem(sys)

	assert.Same(t, compA.s, sys.Inner.A.s)
	assert.Same(t, compA.s, sys.A.s, "field promoted from the embedded pointer")
	assert.Same(t, compA.s, sys.Inner.Pair.a)
	assert.Same(t, compB.s, sys.Inner.Pair.b)
	assert.True(t, sys.Inner.Pair.exact, "nested query honours its tag")
}

// TestRegisterSystem_RejectsHandlesItCannotBind: a zero handle or query that RegisterSystem cannot
// set would panic on the first tick, so registration rejects it and names the field.
func TestRegisterSystem_RejectsHandlesItCannotBind(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		sys   System
		field string
	}{
		{"unexported field", &unexportedHandleSystem{}, "a"},
		{"unexported nested struct", &unexportedNestedSystem{}, "inner.A"},
		{"nil embedded pointer", &nestedHandlesSystem{}, "BindHandles"},
		{"slice element", &sliceHandleSystem{Handles: make([]Component[testutils.ComponentA], 1)}, "Handles[0]"},
		{"array element", &arrayHandleSystem{}, "Handles[0]"},
		{"map value", &mapHandleSystem{Handles: map[string]Component[testutils.ComponentA]{"a": {}}}, "Handles[a]"},
		{"value system nested field", valueNestedSystem{}, "Inner.A"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			w := newBareWorld()
			w.RegisterComponent[testutils.ComponentA]()
			w.RegisterComponent[testutils.ComponentB]()

			msg := panicText(func() { w.RegisterSystem(c.sys) })
			assert.Contains(t, msg, fmt.Sprintf("cardinal: binding %T.%s: ", c.sys, c.field))
		})
	}
}

// TestRegisterSystem_AcceptsFieldsItNeedNotBind: populated handles, handles opted out with
// `cardinal:"-"`, empty containers, and handles behind named pointers are left alone.
func TestRegisterSystem_AcceptsFieldsItNeedNotBind(t *testing.T) {
	t.Parallel()

	w := newBareWorld()
	compA := w.RegisterComponent[testutils.ComponentA]()

	sys := &populatedHandlesSystem{
		a:       compA,
		inner:   BindHandles{A: compA},
		Handles: []Component[testutils.ComponentA]{compA},
		Shared:  &BindHandles{},
		world:   w,
	}

	require.NotPanics(t, func() { w.RegisterSystem(sys) })
	assert.Nil(t, sys.Shared.A.s, "named pointers are not followed")
}

// TestRegisterSystem_RejectsPopulatedHandleFromAnotherWorld: a handle populated before
// RegisterSystem is kept as is, so one taken from another world would make the system read and
// write that world. Registration rejects it wherever the field sits.
func TestRegisterSystem_RejectsPopulatedHandleFromAnotherWorld(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		sys   func(other *World) System
		field string
	}{
		{"component", func(o *World) System { return &fieldSystem[Component[bindA]]{H: o.Component[bindA]()} }, "H"},
		{"singleton", func(o *World) System {
			return &fieldSystem[Singleton[bindConfig]]{H: o.Singleton[bindConfig]()}
		}, "H"},
		{"command", func(o *World) System { return &fieldSystem[Command[bindCmd]]{H: o.Command[bindCmd]()} }, "H"},
		{"event", func(o *World) System { return &fieldSystem[Event[bindEvent]]{H: o.Event[bindEvent]()} }, "H"},
		{"system event", func(o *World) System {
			return &fieldSystem[SystemEvent[bindSysEvent]]{H: o.SystemEvent[bindSysEvent]()}
		}, "H"},
		{"remote command", func(o *World) System {
			return &fieldSystem[RemoteCommand[bindRemoteCmd]]{H: o.RemoteCommand[bindRemoteCmd]()}
		}, "H"},
		{"entity query", func(o *World) System { return &fieldSystem[EntityQuery]{H: o.Entities()} }, "H"},
		{"pair query", func(o *World) System {
			return &fieldSystem[PairQuery[bindA, bindB]]{H: Query2(o.Component[bindA](), o.Component[bindB]())}
		}, "H"},
		{"triple query", func(o *World) System {
			q := Query3(o.Component[bindA](), o.Component[bindB](), o.Component[bindC]())
			return &fieldSystem[TripleQuery[bindA, bindB, bindC]]{H: q}
		}, "H"},
		{"quad query", func(o *World) System {
			q := Query4(o.Component[bindA](), o.Component[bindB](), o.Component[bindC](), o.Component[bindD]())
			return &fieldSystem[QuadQuery[bindA, bindB, bindC, bindD]]{H: q}
		}, "H"},
		{"unexported field", func(o *World) System { return &unexportedFieldSystem{h: o.Component[bindA]()} }, "h"},
		{"slice element", func(o *World) System {
			return &fieldSystem[[]Component[bindA]]{H: []Component[bindA]{o.Component[bindA]()}}
		}, "H[0]"},
		{"value system", func(o *World) System { return valueFieldSystem{H: o.Component[bindA]()} }, "H"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			sys := c.sys(newBindWorld(t))
			w := newBindWorld(t)

			msg := panicText(func() { w.RegisterSystem(sys) })
			assert.Contains(t, msg, fmt.Sprintf("cardinal: binding %T.%s: ", sys, c.field))
			assert.Contains(t, msg, "different world")
		})
	}

	t.Run("same world", func(t *testing.T) {
		t.Parallel()

		w := newBindWorld(t)
		sys := &unexportedFieldSystem{h: w.Component[testutils.ComponentA]()}
		w.RegisterSystem(sys)
		w.RegisterSystem(sys)
	})
}

// TestRegisterSystem_ChecksTagOnPopulatedQuery: a populated field's struct tag must parse, and a
// query tagged `cardinal:"exact"` must already be Exact, as it is kept rather than rebuilt.
func TestRegisterSystem_ChecksTagOnPopulatedQuery(t *testing.T) {
	t.Parallel()

	w := newBindWorld(t)
	pair := Query2(w.Component[testutils.ComponentA](), w.Component[testutils.ComponentB]())

	type pairQuery = PairQuery[testutils.ComponentA, testutils.ComponentB]

	assert.Contains(t, panicText(func() { w.RegisterSystem(&exactFieldSystem[pairQuery]{H: pair}) }),
		"is not Exact")
	assert.Contains(t, panicText(func() { w.RegisterSystem(&typoFieldSystem[pairQuery]{H: pair}) }),
		`unknown cardinal struct tag option "exakt"`)
	assert.Contains(t,
		panicText(func() {
			w.RegisterSystem(&exactFieldSystem[Component[testutils.ComponentA]]{H: w.Component[testutils.ComponentA]()})
		}),
		`unsupported cardinal struct tag "exact"`)

	require.NotPanics(t, func() { w.RegisterSystem(&exactFieldSystem[pairQuery]{H: pair.Exact()}) })
	require.NotPanics(t, func() { w.RegisterSystem(&fieldSystem[pairQuery]{H: pair.Exact()}) })
}

type (
	bindA        = testutils.ComponentA
	bindB        = testutils.ComponentB
	bindC        = testutils.ComponentC
	bindD        = testutils.SimpleComponent
	bindCmd      = testutils.SimpleCommand
	bindEvent    = testutils.SimpleEvent
	bindSysEvent = testutils.SimpleSystemEvent
)

type bindConfig struct{ N int }

type bindRemoteCmd struct{ Msg string }

func newBindWorld(t *testing.T) *World {
	t.Helper()

	debug := false
	w, err := NewWorld(WorldOptions{
		Project:             "bind",
		ShardID:             "0",
		TickRate:            1,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        10,
		Debug:               &debug,
	})
	require.NoError(t, err)

	w.RegisterComponent[testutils.ComponentA]()
	w.RegisterComponent[testutils.ComponentB]()
	w.RegisterComponent[testutils.ComponentC]()
	w.RegisterComponent[testutils.SimpleComponent]()
	w.RegisterSingleton[bindConfig]()
	w.RegisterCommand[testutils.SimpleCommand]()
	w.RegisterEvent[testutils.SimpleEvent]()
	w.RegisterSystemEvent[testutils.SimpleSystemEvent]()
	w.RegisterRemoteCommand[bindRemoteCmd](OtherWorld{Project: "bind", ShardID: "1"})

	return w
}

type fieldSystem[H any] struct {
	H H
}

func (*fieldSystem[H]) Run(*World) {}

type exactFieldSystem[H any] struct {
	H H `cardinal:"exact"`
}

func (*exactFieldSystem[H]) Run(*World) {}

type typoFieldSystem[H any] struct {
	H H `cardinal:"exakt"`
}

func (*typoFieldSystem[H]) Run(*World) {}

type unexportedFieldSystem struct {
	h Component[testutils.ComponentA]
}

func (s *unexportedFieldSystem) Run(*World) { _ = s.h }

type valueFieldSystem struct {
	H Component[testutils.ComponentA]
}

func (valueFieldSystem) Run(*World) {}

type BindHandles struct {
	A Component[testutils.ComponentA]
}

type nestedHandlesSystem struct {
	*BindHandles

	Inner struct {
		A    Component[testutils.ComponentA]
		Pair PairQuery[testutils.ComponentA, testutils.ComponentB] `cardinal:"exact"`
	}
}

func (*nestedHandlesSystem) Run(*World) {}

type unexportedHandleSystem struct {
	a Component[testutils.ComponentA]
}

func (s *unexportedHandleSystem) Run(*World) { _ = s.a }

type unexportedNestedSystem struct {
	inner BindHandles
}

func (s *unexportedNestedSystem) Run(*World) { _ = s.inner }

type sliceHandleSystem struct {
	Handles []Component[testutils.ComponentA]
}

func (*sliceHandleSystem) Run(*World) {}

type arrayHandleSystem struct {
	Handles [1]Component[testutils.ComponentA]
}

func (*arrayHandleSystem) Run(*World) {}

type mapHandleSystem struct {
	Handles map[string]Component[testutils.ComponentA]
}

func (*mapHandleSystem) Run(*World) {}

type valueNestedSystem struct {
	Inner BindHandles
}

func (valueNestedSystem) Run(*World) {}

type populatedHandlesSystem struct {
	a        Component[testutils.ComponentA]
	inner    BindHandles
	skipped  Component[testutils.ComponentA] `cardinal:"-"`
	Handles  []Component[testutils.ComponentA]
	Empty    []Component[testutils.ComponentA]
	Shared   *BindHandles
	world    *World
	children []*World
}

func (s *populatedHandlesSystem) Run(*World) {
	_, _, _, _, _ = s.a, s.inner, s.skipped, s.world, s.children
}

// panicText returns the message fn panics with, or "" if it returns normally.
func panicText(fn func()) string {
	var msg string

	func() {
		defer func() {
			if r := recover(); r != nil {
				msg = fmt.Sprint(r)
			}
		}()

		fn()
	}()

	return msg
}

// -------------------------------------------------------------------------------------------------
// Commands smoke tests
// -------------------------------------------------------------------------------------------------

func TestCommands_Smoke(t *testing.T) {
	t.Parallel()

	t.Run("round trip", func(t *testing.T) {
		t.Parallel()
		prng := testutils.NewRand(t)
		w := newCommandWorld(t)
		cmds := w.Command[testutils.SimpleCommand]()

		count := prng.IntN(100)
		model := make([]testutils.SimpleCommand, count)

		senders := make([]commandSender, count)
		for i := range count {
			model[i] = testutils.SimpleCommand{Value: prng.IntN(1_000_000)}

			senders[i] = playerSender(testutils.RandString(prng, 8))
			if testutils.RandBool(prng) {
				senders[i] = shardSender(RandServiceAddress(prng))
			}
		}

		for i, cmd := range model {
			enqueueCommandFrom(t, w, cmd, senders[i])
		}

		w.commands.drain()
		assert.Equal(t, len(model), cmds.Len())

		var results []CommandContext[testutils.SimpleCommand]
		for ctx := range cmds.All() {
			results = append(results, ctx)
		}

		assert.Len(t, results, len(model), "completeness: expected %d commands, got %d", len(model), len(results))

		for i, result := range results {
			assert.Equal(t, model[i], result.Payload, "round-trip integrity: payload mismatch at index %d", i)
			assert.Equal(t, senders[i], result.sender, "round-trip integrity: sender mismatch at index %d", i)
		}
	})

	t.Run("empty iteration", func(t *testing.T) {
		t.Parallel()

		w := newCommandWorld(t)
		cmds := w.Command[testutils.SimpleCommand]()
		w.commands.drain()

		count := 0
		for range cmds.All() {
			count++
		}

		assert.Equal(t, 0, count)
	})

	t.Run("early termination", func(t *testing.T) {
		t.Parallel()

		w := newCommandWorld(t)
		cmds := w.Command[testutils.SimpleCommand]()

		for i := range 10 {
			enqueueCommand(t, w, testutils.SimpleCommand{Value: i}, "player")
		}

		w.commands.drain()

		count := 0
		for range cmds.All() {
			count++
			break
		}

		assert.Equal(t, 1, count)
	})

	t.Run("register twice returns same handle", func(t *testing.T) {
		t.Parallel()

		w := newCommandWorld(t)
		cmds := w.RegisterCommand[testutils.SimpleCommand]()

		enqueueCommand(t, w, testutils.SimpleCommand{Value: 1}, "player")
		w.commands.drain()

		count := 0
		for range cmds.All() {
			count++
		}

		assert.Equal(t, 1, count)
	})

	t.Run("unregistered command lookup panics", func(t *testing.T) {
		t.Parallel()

		w := &World{state: newECSState(), systemEvents: newSystemEventManager(), commands: newCommandManager()}

		require.Panics(t, func() { w.Command[testutils.SimpleCommand]() })
	})

	t.Run("type sharing a registered name panics", func(t *testing.T) {
		t.Parallel()

		w := newCommandWorld(t)
		cmds := w.Command[testutils.SimpleCommand]()
		enqueueCommand(t, w, testutils.SimpleCommand{Value: 42}, "player")
		w.commands.drain()

		require.Panics(t, func() { w.RegisterCommand[impostorCommand]() })
		require.Panics(t, func() { w.Command[impostorCommand]() })

		var values []int
		for cmd := range cmds.All() {
			values = append(values, cmd.Payload.Value)
		}

		assert.Equal(t, []int{42}, values)
	})
}

// newCommandWorld returns a world with the command manager and service wired, and SimpleCommand
// registered.
func newCommandWorld(t *testing.T) *World {
	t.Helper()

	w := &World{
		state:        newECSState(),
		systemEvents: newSystemEventManager(),
		commands:     newCommandManager(),
	}
	w.service = newService(w, AuthModeDev, "")
	w.RegisterCommand[testutils.SimpleCommand]()

	return w
}

// enqueueCommand is a helper that marshals a command payload through its wire layer and enqueues it
// from player.
func enqueueCommand(t *testing.T, w *World, payload Named, player PlayerID) {
	t.Helper()
	enqueueCommandFrom(t, w, payload, playerSender(player))
}

// enqueueCommandFrom is enqueueCommand for any sender.
func enqueueCommandFrom(t *testing.T, w *World, payload Named, sender commandSender) {
	t.Helper()

	bytes, err := serializeValue(payload)
	require.NoError(t, err)
	require.NotNil(t, bytes)

	cmdpb := &iscv1.Command{
		Name:    payload.Name(),
		Address: &microv1.ServiceAddress{},
		Payload: bytes,
	}

	err = w.commands.enqueue(context.Background(), cmdpb, sender)
	require.NoError(t, err)
}

// -------------------------------------------------------------------------------------------------
// Events smoke tests
// -------------------------------------------------------------------------------------------------

func TestEvents_Smoke(t *testing.T) {
	t.Parallel()

	t.Run("round trip", func(t *testing.T) {
		t.Parallel()
		prng := testutils.NewRand(t)
		w, events := newEventWorld(t)

		count := prng.IntN(100)

		model := make([]testutils.SimpleEvent, count)
		for i := range count {
			model[i] = testutils.SimpleEvent{Value: prng.Int()}
		}

		for _, evt := range model {
			events.Broadcast(evt)
		}

		collected := dispatchEvents(t, w)
		assert.Len(t, collected, len(model), "completeness: expected %d events, got %d", len(model), len(collected))

		for i, evt := range collected {
			ep := evt.payload

			var decoded testutils.SimpleEvent
			require.NoError(t, deserializeValue(ep.data, &decoded))
			assert.Equal(t, model[i], decoded, "round-trip integrity: event mismatch at index %d", i)
			assert.Empty(t, evt.recipient, "broadcast events have no recipient")
		}
	})

	t.Run("send to", func(t *testing.T) {
		t.Parallel()
		w, events := newEventWorld(t)

		events.SendTo("player", testutils.SimpleEvent{Value: 7})

		collected := dispatchEvents(t, w)
		require.Len(t, collected, 1)

		ep := collected[0].payload

		var decoded testutils.SimpleEvent
		require.NoError(t, deserializeValue(ep.data, &decoded))
		assert.Equal(t, testutils.SimpleEvent{Value: 7}, decoded)
		assert.Equal(t, "player", collected[0].recipient)
	})

	t.Run("emit empty", func(t *testing.T) {
		t.Parallel()
		w, _ := newEventWorld(t)

		assert.Empty(t, dispatchEvents(t, w))
	})

	t.Run("register twice returns handle", func(t *testing.T) {
		t.Parallel()
		w, _ := newEventWorld(t)
		events := w.RegisterEvent[testutils.SimpleEvent]()

		events.Broadcast(testutils.SimpleEvent{Value: 1})
		assert.Len(t, dispatchEvents(t, w), 1)
	})

	t.Run("unregistered event lookup panics", func(t *testing.T) {
		t.Parallel()

		w := &World{events: newEventManager(1024)}

		require.Panics(t, func() { w.Event[testutils.SimpleEvent]() })

		var zero Event[testutils.SimpleEvent]

		require.Panics(t, func() { zero.Broadcast(testutils.SimpleEvent{Value: 1}) })
		require.Panics(t, func() { zero.SendTo("player", testutils.SimpleEvent{Value: 1}) })
	})
}

// newEventWorld returns a world with the event manager wired and SimpleEvent registered.
func newEventWorld(t *testing.T) (*World, Event[testutils.SimpleEvent]) {
	t.Helper()

	w := &World{events: newEventManager(1024)}
	events := w.RegisterEvent[testutils.SimpleEvent]()

	return w, events
}

// dispatchEvents runs the world's default event handlers and returns every event they received.
func dispatchEvents(t *testing.T, w *World) []eventRecord {
	t.Helper()

	var collected []eventRecord

	w.events.registerHandler(eventKindDefault, func(_ context.Context, evt eventRecord) error {
		collected = append(collected, evt)
		return nil
	})
	require.NoError(t, w.events.dispatch(context.Background()))

	return collected
}

// -------------------------------------------------------------------------------------------------
// System events smoke tests
// -------------------------------------------------------------------------------------------------

func TestSystemEvents_Smoke(t *testing.T) {
	t.Parallel()

	t.Run("round trip", func(t *testing.T) {
		t.Parallel()
		prng := testutils.NewRand(t)
		_, sysEvents := newSystemEventWorld(t)

		count := prng.IntN(10_000)

		model := make([]testutils.SimpleSystemEvent, count)
		for i := range count {
			model[i] = testutils.SimpleSystemEvent{Value: prng.Int()}
		}

		for _, evt := range model {
			sysEvents.Emit(evt)
		}

		assert.Equal(t, len(model), sysEvents.Len())

		var results []testutils.SimpleSystemEvent
		for evt := range sysEvents.All() {
			results = append(results, evt)
		}

		assert.Len(t, results, len(model), "completeness: expected %d events, got %d", len(model), len(results))

		for i, result := range results {
			assert.Equal(t, model[i], result, "round-trip integrity: event mismatch at index %d", i)
		}
	})

	t.Run("empty iteration", func(t *testing.T) {
		t.Parallel()

		_, sysEvents := newSystemEventWorld(t)

		count := 0
		for range sysEvents.All() {
			count++
		}

		assert.Equal(t, 0, count)
	})

	t.Run("early termination", func(t *testing.T) {
		t.Parallel()

		_, sysEvents := newSystemEventWorld(t)

		for i := range 10 {
			sysEvents.Emit(testutils.SimpleSystemEvent{Value: i})
		}

		count := 0
		for range sysEvents.All() {
			count++
			break
		}

		assert.Equal(t, 1, count)
	})

	t.Run("register twice returns same handle", func(t *testing.T) {
		t.Parallel()

		w, sysEvents := newSystemEventWorld(t)
		again := w.RegisterSystemEvent[testutils.SimpleSystemEvent]()

		sysEvents.Emit(testutils.SimpleSystemEvent{Value: 1})

		count := 0
		for range again.All() {
			count++
		}

		assert.Equal(t, 1, count)
	})

	t.Run("unregistered system event lookup panics", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()

		require.Panics(t, func() { w.SystemEvent[testutils.SimpleSystemEvent]() })

		var zero SystemEvent[testutils.SimpleSystemEvent]

		require.Panics(t, func() { zero.Emit(testutils.SimpleSystemEvent{Value: 1}) })
		require.Panics(t, func() {
			for range zero.All() {
			}
		})
	})
}

// newSystemEventWorld returns a world with SimpleSystemEvent registered.
func newSystemEventWorld(t *testing.T) (*World, SystemEvent[testutils.SimpleSystemEvent]) {
	t.Helper()

	w := newBareWorld()
	se := w.RegisterSystemEvent[testutils.SimpleSystemEvent]()

	return w, se
}

// -------------------------------------------------------------------------------------------------
// Query smoke tests
// -------------------------------------------------------------------------------------------------

func TestQuery_Smoke(t *testing.T) {
	t.Parallel()

	t.Run("iter contains", func(t *testing.T) {
		t.Parallel()
		prng := testutils.NewRand(t)
		fixture := newQueryFixture(t)

		var expectedIDs []EntityID

		for range prng.IntN(100) {
			if testutils.RandBool(prng) {
				eid := fixture.createMover()
				expectedIDs = append(expectedIDs, eid)
			} else {
				fixture.createSingle()
			}
		}

		var moverIDs []EntityID
		for eid := range fixture.Movers.All() {
			moverIDs = append(moverIDs, eid)
		}

		assert.Equal(t, expectedIDs, moverIDs)
	})

	t.Run("iter exact", func(t *testing.T) {
		t.Parallel()
		prng := testutils.NewRand(t)
		fixture := newQueryFixture(t)

		var expectedIDs []EntityID

		for range prng.IntN(100) {
			if testutils.RandBool(prng) {
				eid := fixture.createSingle()
				expectedIDs = append(expectedIDs, eid)
			} else {
				fixture.createMover()
			}
		}

		var singleIDs []EntityID
		for eid := range fixture.Singles.All() {
			singleIDs = append(singleIDs, eid)
		}

		assert.Equal(t, expectedIDs, singleIDs)
	})

	t.Run("get and match", func(t *testing.T) {
		t.Parallel()
		prng := testutils.NewRand(t)
		fixture := newQueryFixture(t)

		compB := testutils.ComponentB{
			ID: prng.Uint64(), Label: testutils.RandString(prng, 8), Enabled: testutils.RandBool(prng)}
		moverID := fixture.createMover()
		fixture.A.Set(moverID, testutils.ComponentA{X: prng.Float64(), Y: prng.Float64(), Z: prng.Float64()})
		fixture.B.Set(moverID, compB)

		singleID := fixture.createSingle()
		fixture.A.Set(singleID, testutils.ComponentA{X: prng.Float64(), Y: prng.Float64(), Z: prng.Float64()})

		_, gotB, ok := fixture.Movers.Get(moverID)
		require.True(t, ok)
		assert.Equal(t, compB, *gotB)

		_, _, ok = fixture.Movers.Get(singleID)
		assert.False(t, ok)
		assert.False(t, fixture.Singles.Has(moverID))
		assert.True(t, fixture.Singles.Has(singleID))

		_, _, ok = fixture.Movers.Get(999)
		assert.False(t, ok)
	})

	t.Run("single", func(t *testing.T) {
		t.Parallel()
		prng := testutils.NewRand(t)

		exactlyOneFixture := newQueryFixture(t)
		mover := exactlyOneFixture.createMover()
		compB := testutils.ComponentB{
			ID:      prng.Uint64(),
			Label:   testutils.RandString(prng, 8),
			Enabled: testutils.RandBool(prng),
		}
		exactlyOneFixture.B.Set(mover, compB)

		result, _, gotB, err := exactlyOneFixture.Movers.Single()
		require.NoError(t, err)
		assert.Equal(t, mover, result)
		assert.Equal(t, compB, *gotB)

		emptyFixture := newQueryFixture(t)
		_, _, _, err = emptyFixture.Movers.Single()
		require.ErrorIs(t, err, ErrSingleNoResult)

		multipleFixture := newQueryFixture(t)
		multipleFixture.createMover()
		multipleFixture.createMover()
		_, _, _, err = multipleFixture.Movers.Single()
		require.ErrorIs(t, err, ErrSingleMultipleResult)
	})
}

type queryFixture struct {
	W       *World
	A       Component[testutils.ComponentA]
	B       Component[testutils.ComponentB]
	Movers  PairQuery[testutils.ComponentA, testutils.ComponentB]
	Singles EntityQuery
}

func (f *queryFixture) createMover() EntityID {
	eid := f.W.Create()
	f.A.Set(eid, testutils.ComponentA{})
	f.B.Set(eid, testutils.ComponentB{})

	return eid
}

func (f *queryFixture) createSingle() EntityID {
	eid := f.W.Create()
	f.A.Set(eid, testutils.ComponentA{})

	return eid
}

func newQueryFixture(t *testing.T) *queryFixture {
	t.Helper()

	w := newBareWorld()
	a := w.RegisterComponent[testutils.ComponentA]()
	b := w.RegisterComponent[testutils.ComponentB]()

	return &queryFixture{
		W:       w,
		A:       a,
		B:       b,
		Movers:  Query2(a, b),
		Singles: Query(a).Exact(),
	}
}

func TestWithName_DistinguishesClosuresFromTheSameFactory(t *testing.T) {
	t.Parallel()

	factory := func(counter *int) func(*World) {
		return func(*World) { *counter++ }
	}

	var (
		a, b int
		rec  testhook.Recorder
	)

	w, err := newHarnessTestWorld(zerolog.NewTestWriter(t), func(w *World) {
		w.AddSystem(factory(&a), WithName("counter-a"))
		w.AddSystem(factory(&b), WithName("counter-b"))
	}, &rec)
	require.NoError(t, err)

	var names []string

	for _, sched := range w.schedules() {
		for _, sys := range sched.systems {
			names = append(names, sys.name)
		}
	}

	assert.Equal(t, []string{"counter-a", "counter-b"}, names)

	harnessStep(w, &rec, w.tickECS)
	assert.Equal(t, 1, a)
	assert.Equal(t, 1, b)
}
