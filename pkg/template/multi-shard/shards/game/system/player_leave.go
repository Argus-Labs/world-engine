package system

import (
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/command"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/component"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/event"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

type PlayerLeaveSystem struct {
	Players         cardinal.TripleQuery[component.PlayerTag, component.Position, component.OnlineStatus]
	Commands        cardinal.Command[command.PlayerLeave]
	PlayerDeparture cardinal.Event[event.PlayerDeparture]
}

// PlayerLeaveSystem is called when a player leaves a quadrant (e.g. to join another quadrant).
func (s *PlayerLeaveSystem) Run(w *cardinal.World) {
	players := make(map[string]cardinal.EntityID)

	for entity, player := range s.Players.All() {
		players[player.A.ArgusAuthID] = entity
	}

	for cmd := range s.Commands.All() {
		payload := cmd.Payload

		entity, exists := players[payload.ArgusAuthID]
		if !exists {
			w.Logger().Info().Msgf("Player with ID %s not found", payload.ArgusAuthID)
			continue
		}

		w.Destroy(entity)

		s.PlayerDeparture.Broadcast(event.PlayerDeparture{
			ArgusAuthID: payload.ArgusAuthID,
		})
	}
}
