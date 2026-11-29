package system

import (
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/component"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

type RegenSystem struct {
	Health cardinal.Component[component.Health]
}

func (s *RegenSystem) Run(_ *cardinal.World) {
	for _, health := range s.Health.All() {
		health.HP += 10
	}
}
