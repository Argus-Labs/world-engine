package system

import (
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/component"
	"github.com/argus-labs/world-engine/pkg/template/basic/shards/game/event"
	systemevent "github.com/argus-labs/world-engine/pkg/template/basic/shards/game/system_event"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

type AttackPlayerCommand struct {
	Target string
	Damage uint32
}

func (a AttackPlayerCommand) Name() string {
	return "attack-player"
}

type AttackPlayerSystem struct {
	Players          cardinal.PairQuery[component.PlayerTag, component.Health]
	Commands         cardinal.Command[AttackPlayerCommand]
	PlayerDeath      cardinal.Event[event.PlayerDeath]
	PlayerDeathEvent cardinal.SystemEvent[systemevent.PlayerDeath]
}

func (s *AttackPlayerSystem) Run(w *cardinal.World) {
	for cmd := range s.Commands.All() {
		attacker := cmd.PlayerID()
		command := cmd.Payload

		for entity, player := range s.Players.All() {
			tag, hp := player.Unpack()
			if command.Target != tag.Nickname {
				continue
			}

			hp.HP -= int(command.Damage)
			if hp.HP > 0 {
				w.Logger().Info().
					Uint64("entity", uint64(entity)).
					Msgf("Player %s received %d damage", command.Target, command.Damage)
			} else {
				nickname := tag.Nickname

				w.Destroy(entity)

				s.PlayerDeath.SendTo(attacker, event.PlayerDeath{Nickname: nickname})
				s.PlayerDeathEvent.Emit(systemevent.PlayerDeath{Nickname: nickname})

				w.Logger().Info().Uint64("entity", uint64(entity)).Msgf("Player %s died", command.Target)
			}
		}
	}
}
