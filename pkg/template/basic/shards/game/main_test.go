package main_test

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	otherworld "github.com/argus-labs/world-engine/pkg/template/basic/pkg/other_worlds"
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/component"
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/event"
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/system"
	systemevent "github.com/argus-labs/world-engine/pkg/template/basic/shards/game/system_event"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDST(t *testing.T) {
	cardinal.RunDST(t, func(w *cardinal.World) {
		registerSystems(w)
	}, nil)
}

func TestGraveyardSystem(t *testing.T) {
	t.Parallel()

	// registerSystems also runs PlayerSpawnerSystem at init, so the world starts with 10 players.
	w := cardinal.NewTestWorld(t, registerSystems)
	playerDeaths := w.SystemEvent[systemevent.PlayerDeath]()
	gravestones := w.Component[component.Gravestone]()

	playerDeaths.Emit(systemevent.PlayerDeath{Nickname: "bob"})

	w.RunSystem(&system.GraveyardSystem{
		Gravestones:  gravestones,
		PlayerDeaths: playerDeaths,
	})

	var graves []component.Gravestone
	for _, grave := range gravestones.All() {
		graves = append(graves, *grave)
	}

	assert.Equal(t, []component.Gravestone{{Nickname: "bob"}}, graves)
}

func TestE2E(t *testing.T) {
	cardinal.RunE2E(t, func() *cardinal.World {
		debug := false

		// Keep world setup aligned with shards/game/main.go.
		w, err := cardinal.NewWorld(cardinal.WorldOptions{
			Project:             "project",
			ShardID:             "game",
			TickRate:            1,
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
}
