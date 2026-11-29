package system

import (
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/component"
	systemevent "github.com/argus-labs/world-engine/pkg/template/basic/shards/game/system_event"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

type GraveyardSystem struct {
	Gravestones  cardinal.Component[component.Gravestone]
	PlayerDeaths cardinal.SystemEvent[systemevent.PlayerDeath]
}

func (s *GraveyardSystem) Run(w *cardinal.World) {
	for event := range s.PlayerDeaths.All() {
		entity := w.Create()
		s.Gravestones.Set(entity, component.Gravestone{Nickname: event.Nickname})

		w.Logger().Info().Msgf("Created grave stone for player %s", event.Nickname)
	}
}
