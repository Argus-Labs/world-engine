package system

import (
	"time"

	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/component"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/event"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

type OnlineStatusUpdater struct {
	Players         cardinal.PairQuery[component.OnlineStatus, component.PlayerTag]
	PlayerDeparture cardinal.Event[event.PlayerDeparture]
}

func (s *OnlineStatusUpdater) Run(w *cardinal.World) {
	for entity, player := range s.Players.All() {
		// If the player has not been active for 5 minutes, set them to offline
		if player.A.Online && w.Timestamp().Sub(player.A.LastActive) > 5*time.Minute {
			player.A.Online = false

			s.PlayerDeparture.Broadcast(event.PlayerDeparture{
				ArgusAuthID: player.B.ArgusAuthID,
			})

			w.Logger().Info().
				Uint64("entity", uint64(entity)).
				Msgf("Player %s (id: %s) is offline", player.B.ArgusAuthName, player.B.ArgusAuthID)
		}
	}
}
