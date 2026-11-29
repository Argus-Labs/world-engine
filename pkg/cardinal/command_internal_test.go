package cardinal

import (
	"bytes"
	"go/parser"
	"go/token"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/command"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/event"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/plugin"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/schema"
	syncstate "github.com/argus-labs/world-engine/pkg/cardinal/sync"
	"github.com/argus-labs/world-engine/pkg/micro"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type idempotentNote struct {
	Idempotent

	Text string
}

func (idempotentNote) Name() string { return "idempotent_note" }

type idempotentShardCmd struct {
	Idempotent

	Code int
}

func (idempotentShardCmd) Name() string { return "idempotent_shard_cmd" }

// Core command policy (FromPlayers, FromShards, Idempotent) works in a non-sync world without
// instantiating sync state or registering sync hooks.
func TestCommandPolicyWorksWithoutSync(t *testing.T) {
	var seen []string

	w := NewTestWorld(t, func(w *World) {
		w.RegisterCommand[idempotentNote](FromPlayers)
		w.RegisterCommand[idempotentShardCmd](FromShards)
		w.RegisterSystem(hookSystem(func(w *World) {
			for cmd := range w.Commands[idempotentNote]() {
				seen = append(seen, cmd.Sender()+":"+cmd.Payload.Text)
			}
		}))
	})

	assert.Nil(t, w.sync, "non-sync world must not instantiate sync publisher")
	assert.Nil(t, w.hooks, "non-sync world without targeted commands needs no hooks")

	// Player sends an idempotent command twice: runs once, repeat dropped silently.
	first := idempotentNote{CommandID: 11, Text: "hello"}
	w.Command("alice", first)
	w.Command("alice", first)
	w.Tick()
	assert.Equal(t, []string{"alice:hello"}, seen)
	assert.Empty(t, w.Events[CommandRejected]())

	// Next tick retry of admitted ID is also dropped silently.
	w.Command("alice", first)
	w.Tick()
	assert.Equal(t, []string{"alice:hello"}, seen)
	assert.Empty(t, w.Events[CommandRejected]())

	// Player sends a FromShards command with a CommandID: rejected with ShardOnly and remembered.
	shardCmd := idempotentShardCmd{CommandID: 22, Code: 1}
	w.Command("alice", shardCmd)
	w.Tick()
	assert.Equal(t, []Sent[CommandRejected]{{
		Recipient: "alice",
		Payload:   CommandRejected{Command: "idempotent_shard_cmd", Reason: ShardOnly, CommandID: 22},
	}}, w.Events[CommandRejected]())

	w.Command("alice", shardCmd)
	w.Tick()
	assert.Equal(t, []Sent[CommandRejected]{{
		Recipient: "alice",
		Payload:   CommandRejected{Command: "idempotent_shard_cmd", Reason: ShardOnly, CommandID: 22},
	}}, w.Events[CommandRejected]())

	// Shard sends a FromPlayers command: rejected before reaching handlers.
	raw, err := schema.Serialize(idempotentNote{Text: "from-shard"})
	require.NoError(t, err)
	require.NoError(t, w.commands.Enqueue(t.Context(),
		&iscv1.Command{Name: "idempotent_note", Address: w.address, Payload: raw},
		command.ShardSender(micro.GetAddress("other", "shard"))))
	w.Tick()
	assert.Equal(t, []string{"alice:hello"}, seen)
	assert.Empty(t, w.Events[CommandRejected]())
}

// tick.go, world.go, and service.go must stay isolated from pkg/cardinal/sync.
func TestCoreFilesDoNotImportSync(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	for _, file := range []string{"tick.go", "world.go", "service.go"} {
		parsed, err := parser.ParseFile(fset, file, nil, parser.ImportsOnly)
		require.NoError(t, err, file)

		for _, imp := range parsed.Imports {
			assert.NotEqual(t, `"github.com/argus-labs/world-engine/pkg/cardinal/sync"`, imp.Path.Value,
				"%s must not import pkg/cardinal/sync", file)
		}
	}
}

// EmitSystemEvent never runs plugin Emit hooks (system events have no client audience).
func TestEmitSystemEventSkipsPluginEmitHooks(t *testing.T) {
	calls := 0
	w := NewTestWorld(t, func(w *World) {
		w.RegisterSystemEvent[hookBenchNote]()
		w.hooks = plugin.New(w.world)
		w.hooks.Register(plugin.Hooks{Name: "spy", Emit: func(*plugin.Emit) { calls++ }})
	})

	w.RunSystem(hookSystem(func(w *World) {
		w.EmitSystemEvent(hookBenchNote{N: 1})
	}))
	assert.Zero(t, calls, "EmitSystemEvent must not invoke Emit hooks")
}

// EnableSync's admit predicate is cached per tick so event dispatch never invokes it O(events * subscribers).
func TestSyncAdmitPredicateCachedAcrossDispatchEvents(t *testing.T) {
	admitCalls := 0
	w := NewTestWorld(t, func(w *World) {
		w.RegisterComponent[syncHealth]()
		w.RegisterComponent[syncPrivate]()
		w.RegisterEvent[accessSpawn]()
		w.EnableSync(func(string) bool {
			admitCalls++
			return true
		})
	})
	w.World.events.RegisterHandler(event.KindDefault, w.service.publishDefaultEvent)

	for _, name := range []string{"alice", "bob", "carol"} {
		openStream(t, w.service, name, syncstate.EventName, "access_spawn")
	}

	e := w.Create[syncAvatar]()
	w.Tick()

	admitCalls = 0

	for range 10 {
		w.Broadcast(accessSpawn{Entity: uint32(e.ID())})
	}

	w.Tick()
	assert.Equal(t, 3, admitCalls, "admit should run once per subscriber at Commit, not once per event*subscriber")
}

// publishDefaultEvent checks subscriber match before asking evt.Audience.Admits, and distinguishes
// audience denial from a missing stream in debug logs.
func TestPublishDefaultEventChecksMatchBeforeAudienceAndLogsSeparately(t *testing.T) {
	prevLevel := zerolog.GlobalLevel()

	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(prevLevel) })

	var logs bytes.Buffer

	admitCalls := 0
	w := NewTestWorld(t, func(w *World) {
		w.RegisterEvent[hookBenchNote]()
		w.hooks = plugin.New(w.world)
		w.hooks.Register(plugin.Hooks{Name: "deny", Emit: func(e *plugin.Emit) {
			e.Narrow(hookAudience(func(string) bool {
				admitCalls++
				return false
			}))
		}})
	})
	w.service.log = zerolog.New(&logs)
	w.World.events.RegisterHandler(event.KindDefault, w.service.publishDefaultEvent)

	// Connected stream, NOT subscribed to hook_bench_note -> Audience.Admits must not be called.
	openStream(t, w.service, "unsubscribed", "other_event")
	w.SendTo("unsubscribed", hookBenchNote{N: 1})
	w.Tick()
	assert.Zero(t, admitCalls, "unsubscribed recipient must not trigger Audience.Admits")
	assert.NotContains(t, logs.String(), "recipient has no open stream")
	assert.NotContains(t, logs.String(), "event denied by audience")

	// Connected stream, subscribed -> Audience denies -> logged as audience denial, not missing stream.
	logs.Reset()
	openStream(t, w.service, "subscribed", "hook_bench_note")
	w.SendTo("subscribed", hookBenchNote{N: 2})
	w.Tick()
	assert.Equal(t, 1, admitCalls)
	assert.Contains(t, logs.String(), "event denied by audience")
	assert.NotContains(t, logs.String(), "recipient has no open stream")

	// Disconnected recipient -> logged as missing stream, Audience.Admits not called.
	logs.Reset()

	admitCalls = 0

	w.SendTo("offline", hookBenchNote{N: 3})
	w.Tick()
	assert.Zero(t, admitCalls)
	assert.Contains(t, logs.String(), "recipient has no open stream")
	assert.NotContains(t, logs.String(), "event denied by audience")
}
