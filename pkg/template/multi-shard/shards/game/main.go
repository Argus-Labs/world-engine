package main

import (
	otherworld "github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/other_world"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/command"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/component"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/event"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/system"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

func main() {
	w, err := cardinal.NewWorld(cardinal.WorldOptions{
		TickRate:     20,
		SnapshotRate: 50,
	})
	if err != nil {
		panic(err.Error())
	}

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

	w.StartGame()
}
