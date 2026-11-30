package system

import (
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
			tag, pos, online := player.Unpack()
			if payload.ArgusAuthID != tag.ArgusAuthID {
				continue
			}

			if !online.Online {
				s.PlayerSpawn.Broadcast(event.PlayerSpawn{
					ArgusAuthID:   tag.ArgusAuthID,
					ArgusAuthName: tag.ArgusAuthName,
					X:             payload.X,
					Y:             payload.Y,
				})
			}

			pos.X = int(payload.X)
			pos.Y = int(payload.Y)
			online.Online = true
			online.LastActive = w.Timestamp()

			s.PlayerMovement.Broadcast(event.PlayerMovement{
				ArgusAuthID: tag.ArgusAuthID,
				X:           payload.X,
				Y:           payload.Y,
			})

			w.Logger().Info().
				Uint64("entity", uint64(entity)).
				Msgf("Player %s (id: %s) moved to %d, %d", tag.ArgusAuthName, tag.ArgusAuthID, payload.X, payload.Y)
		}
	}
}
