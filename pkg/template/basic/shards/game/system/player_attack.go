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
		attacker, ok := cmd.Player()
		if !ok {
			continue // Only players attack; another shard has no one to send PlayerDeath to.
		}

		command := cmd.Payload

		for entity, player := range s.Players.All() {
			if command.Target != player.A.Nickname {
				continue
			}

			player.B.HP -= int(command.Damage)
			if player.B.HP > 0 {
				w.Logger().Info().
					Uint64("entity", uint64(entity)).
					Msgf("Player %s received %d damage", command.Target, command.Damage)
			} else {
				nickname := player.A.Nickname

				w.Destroy(entity)

				s.PlayerDeath.SendTo(attacker, event.PlayerDeath{Nickname: nickname})
				s.PlayerDeathEvent.Emit(systemevent.PlayerDeath{Nickname: nickname})

				w.Logger().Info().Uint64("entity", uint64(entity)).Msgf("Player %s died", command.Target)
			}
		}
	}
}
