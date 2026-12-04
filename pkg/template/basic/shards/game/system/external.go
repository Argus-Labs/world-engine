package system

import (
	"github.com/argus-labs/world-engine/pkg/cardinal"
)

// ExternalCommand should originate from another game shard.
type ExternalCommand struct {
	Message string
}

func (ExternalCommand) Name() string {
	return "external"
}

type CallExternalCommand struct {
	Message string
}

func (CallExternalCommand) Name() string {
	return "call-external"
}

type CallExternalSystem struct {
	Commands    cardinal.Command[CallExternalCommand]
	Matchmaking cardinal.RemoteCommand[CreatePlayerCommand]
}

func (s *CallExternalSystem) Run(w *cardinal.World) {
	for cmd := range s.Commands.All() {
		w.Logger().Info().Msg("Received call-external message")

		s.Matchmaking.Send(CreatePlayerCommand{
			Nickname: cmd.Payload.Message,
		})
	}
}
