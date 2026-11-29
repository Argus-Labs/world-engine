package main

import (
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	otherworld "github.com/argus-labs/world-engine/pkg/template/basic/pkg/other_worlds"
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/component"
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/event"
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/system"
	systemevent "github.com/argus-labs/world-engine/pkg/template/basic/shards/game/system_event"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

func main() {
	w, err := cardinal.NewWorld(cardinal.WorldOptions{
		TickRate:            1,
		SnapshotRate:        50,
		SnapshotStorageType: snapshot.StorageTypeJetStream,
	})
	if err != nil {
		panic(err.Error())
	}

	tags := w.RegisterComponent[component.PlayerTag]()
	health := w.RegisterComponent[component.Health]()
	gravestones := w.RegisterComponent[component.Gravestone]()

	createPlayer := w.RegisterCommand[system.CreatePlayerCommand]()
	attackPlayer := w.RegisterCommand[system.AttackPlayerCommand]()
	callExternal := w.RegisterCommand[system.CallExternalCommand]()

	newPlayerEvent := w.RegisterEvent[event.NewPlayer]()
	playerDeathEvent := w.RegisterEvent[event.PlayerDeath]()

	playerDeathSysEvent := w.RegisterSystemEvent[systemevent.PlayerDeath]()

	w.RegisterSystem(&system.PlayerSpawnerSystem{
		Tags:   tags,
		Health: health,
	}, cardinal.WithPhase(cardinal.Init))

	w.RegisterSystem(&system.CreatePlayerSystem{
		Tags:      tags,
		Health:    health,
		Commands:  createPlayer,
		NewPlayer: newPlayerEvent,
	})
	w.RegisterSystem(&system.RegenSystem{
		Health: health,
	})
	w.RegisterSystem(&system.AttackPlayerSystem{
		Players:          cardinal.Query2(tags, health),
		Commands:         attackPlayer,
		PlayerDeath:      playerDeathEvent,
		PlayerDeathEvent: playerDeathSysEvent,
	})
	w.RegisterSystem(&system.GraveyardSystem{
		Gravestones:  gravestones,
		PlayerDeaths: playerDeathSysEvent,
	})
	w.RegisterSystem(&system.CallExternalSystem{
		Commands:         callExternal,
		MatchmakingWorld: otherworld.Matchmaking(),
	})

	w.StartGame()
}
