package system

import (
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/command"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/component"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/shards/chat/event"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

type UserChatSystem struct {
	UserTags  cardinal.Component[component.UserTag]
	Chats     cardinal.Component[component.Chat]
	Commands  cardinal.Command[command.UserChat]
	UserChats cardinal.Event[event.UserChat]
}

func (s *UserChatSystem) Run(w *cardinal.World) {
	for cmd := range s.Commands.All() {
		payload := cmd.Payload

		timestamp := w.Timestamp()
		id := w.Spawn(
			s.UserTags.With(component.UserTag{
				ArgusAuthID:   payload.ArgusAuthID,
				ArgusAuthName: payload.ArgusAuthName,
			}),
			s.Chats.With(component.Chat{
				Message:   payload.Message,
				Timestamp: timestamp,
			}),
		)

		w.Logger().Info().
			Uint64("entity", uint64(id)).
			Msgf("Created chat message %s (id: %s)", payload.Message, payload.ArgusAuthID)

		s.UserChats.Broadcast(event.UserChat{
			ArgusAuthID:   payload.ArgusAuthID,
			ArgusAuthName: payload.ArgusAuthName,
			Message:       payload.Message,
			Timestamp:     timestamp,
		})
	}
}
