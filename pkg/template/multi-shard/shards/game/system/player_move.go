package system

import (
	"time"

	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/command"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/component"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/game/event"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

type MovePlayerSystem struct {
	Players        cardinal.TripleQuery[component.PlayerTag, component.Position, component.OnlineStatus]
	Commands       cardinal.Command[command.MovePlayer]
	PlayerSpawn    cardinal.Event[event.PlayerSpawn]
	PlayerMovement cardinal.Event[event.PlayerMovement]
}

func (s *MovePlayerSystem) Run(w *cardinal.World) {
	for cmd := range s.Commands.All() {
		payload := cmd.Payload

		for entity, player := range s.Players.All() {
			if payload.ArgusAuthID != player.A.ArgusAuthID {
				continue
			}

			if !player.C.Online {
				s.PlayerSpawn.Broadcast(event.PlayerSpawn{
					ArgusAuthID:   player.A.ArgusAuthID,
					ArgusAuthName: player.A.ArgusAuthName,
					X:             payload.X,
					Y:             payload.Y,
				})
			}

			player.B.X = int(payload.X)
			player.B.Y = int(payload.Y)
			player.C.Online = true
			player.C.LastActive = time.Now()

			s.PlayerMovement.Broadcast(event.PlayerMovement{
				ArgusAuthID: player.A.ArgusAuthID,
				X:           payload.X,
				Y:           payload.Y,
			})

			w.Logger().Info().
				Uint64("entity", uint64(entity)).
				Msgf("Player %s (id: %s) moved to %d, %d", player.A.ArgusAuthName, player.A.ArgusAuthID, payload.X, payload.Y)
		}
	}
}
