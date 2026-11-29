package main_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	otherworld "github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/other_world"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/command"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/component"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/event"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/system"
	"github.com/stretchr/testify/require"
)

func TestDST(t *testing.T) {
	cardinal.RunDST(t, func(w *cardinal.World) {
		registerSystems(w)
	}, nil)
}

func TestE2E(t *testing.T) {
	cardinal.RunE2E(t, func() *cardinal.World {
		debug := false

		// Keep world setup aligned with shards/game/main.go.
		w, err := cardinal.NewWorld(cardinal.WorldOptions{
			Project:             "project",
			ShardID:             "game",
			TickRate:            20,
			SnapshotRate:        50,
			SnapshotStorageType: snapshot.StorageTypeJetStream,
			Debug:               &debug,
		})
		require.NoError(t, err)

		registerSystems(w)

		return w
	})
}

func registerSystems(w *cardinal.World) {
	tags := w.RegisterComponent[component.PlayerTag]()
	positions := w.RegisterComponent[component.Position]()
	online := w.RegisterComponent[component.OnlineStatus]()

	spawnCmd := w.RegisterCommand[command.PlayerSpawn]()
	moveCmd := w.RegisterCommand[command.MovePlayer]()
	leaveCmd := w.RegisterCommand[command.PlayerLeave]()

	spawnEvent := w.RegisterEvent[event.PlayerSpawn]()
	moveEvent := w.RegisterEvent[event.PlayerMovement]()
	departureEvent := w.RegisterEvent[event.PlayerDeparture]()

	players := cardinal.Query3(tags, positions, online)

	w.RegisterSystem(&system.PlayerSpawnSystem{
		ChatWorld:   otherworld.Chat(),
		Tags:        tags,
		Positions:   positions,
		Online:      online,
		Commands:    spawnCmd,
		PlayerSpawn: spawnEvent,
	})
	w.RegisterSystem(&system.MovePlayerSystem{
		Players:        players,
		Commands:       moveCmd,
		PlayerSpawn:    spawnEvent,
		PlayerMovement: moveEvent,
	})
	w.RegisterSystem(&system.PlayerLeaveSystem{
		Players:         players,
		Commands:        leaveCmd,
		PlayerDeparture: departureEvent,
	})
	w.RegisterSystem(&system.OnlineStatusUpdater{
		Players:         cardinal.Query2(online, tags),
		PlayerDeparture: departureEvent,
	})
}
