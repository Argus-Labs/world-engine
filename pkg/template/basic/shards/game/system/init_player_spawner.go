package system

import (
	"fmt"

	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/component"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

type PlayerSpawnerSystem struct {
	Tags   cardinal.Component[component.PlayerTag]
	Health cardinal.Component[component.Health]
}

func (s *PlayerSpawnerSystem) Run(w *cardinal.World) {
	for i := range 10 {
		name := fmt.Sprintf("default-%d", i)

		entity := w.Create()
		s.Tags.Set(entity, component.PlayerTag{Nickname: name})
		s.Health.Set(entity, component.Health{HP: 100})

		w.Logger().Info().Uint64("entity", uint64(entity)).Msgf("Created player %s", name)
	}
}
