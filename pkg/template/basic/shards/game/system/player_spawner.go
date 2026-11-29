package system

import (
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/component"
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/event"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

type CreatePlayerCommand struct {
	Nickname string `json:"nickname"`
}

func (a CreatePlayerCommand) Name() string {
	return "create-player"
}

type CreatePlayerSystem struct {
	Tags      cardinal.Component[component.PlayerTag]
	Health    cardinal.Component[component.Health]
	Commands  cardinal.Command[CreatePlayerCommand]
	NewPlayer cardinal.Event[event.NewPlayer]
}

func (s *CreatePlayerSystem) Run(w *cardinal.World) {
	for cmd := range s.Commands.All() {
		command := cmd.Payload

		entity := w.Create()
		s.Tags.Set(entity, component.PlayerTag{Nickname: command.Nickname})
		s.Health.Set(entity, component.Health{HP: 100})

		s.NewPlayer.Broadcast(event.NewPlayer{Nickname: command.Nickname})
		w.Logger().Info().Uint64("entity", uint64(entity)).Str("sender", cmd.Sender()).
			Msgf("Created player %s", command.Nickname)
	}
}
