package system

import (
	"fmt"
	"time"

	chatcommand "github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/command"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/command"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/component"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/event"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

type PlayerSpawnSystem struct {
	Chat        cardinal.RemoteCommand[chatcommand.UserChat]
	Tags        cardinal.Component[component.PlayerTag]
	Positions   cardinal.Component[component.Position]
	Online      cardinal.Component[component.OnlineStatus]
	Commands    cardinal.Command[command.PlayerSpawn]
	PlayerSpawn cardinal.Event[event.PlayerSpawn]
}

func (s *PlayerSpawnSystem) Run(w *cardinal.World) {
	// Index the players already in the world so a repeated spawn reuses the existing entity.
	// Reading the world each tick keeps this correct after a snapshot restore.
	existing := make(map[string]bool)
	for _, tag := range s.Tags.All() {
		existing[tag.ArgusAuthID] = true
	}

	for cmd := range s.Commands.All() {
		payload := cmd.Payload

		// Regardless of whether the player exists or not, we emit a spawn event
		// Because the act of spawning is also creating (if they don’t already exist)
		s.PlayerSpawn.Broadcast(event.PlayerSpawn{
			ArgusAuthID:   payload.ArgusAuthID,
			ArgusAuthName: payload.ArgusAuthName,
			X:             payload.X,
			Y:             payload.Y,
		})

		if existing[payload.ArgusAuthID] {
			w.Logger().Info().Msgf("Player with ID %s already exists, skipping creation", payload.ArgusAuthID)
			continue
		}

		id := w.Spawn(
			s.Tags.With(component.PlayerTag{ArgusAuthID: payload.ArgusAuthID, ArgusAuthName: payload.ArgusAuthName}),
			s.Positions.With(component.Position{X: int(payload.X), Y: int(payload.Y)}),
			s.Online.With(component.OnlineStatus{Online: true, LastActive: w.Timestamp()}),
		)

		existing[payload.ArgusAuthID] = true

		w.Logger().Info().
			Uint64("entity", uint64(id)).
			Msgf("Created player %s (id: %s)", payload.ArgusAuthName, payload.ArgusAuthID)

		// Inform chat shard about the spawn
		s.Chat.Send(chatcommand.UserChat{
			ArgusAuthID:   payload.ArgusAuthID,
			ArgusAuthName: payload.ArgusAuthName,
			Message:       fmt.Sprintf("%s joined at (%s)", payload.ArgusAuthName, w.Timestamp().Format(time.RFC3339)),
		})
	}
}
