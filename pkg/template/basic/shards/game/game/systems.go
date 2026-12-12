package game

import (
	"log/slog"
	"strconv"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
)

const (
	// MaxHP is the health a player starts with, and the most regeneration gives back.
	MaxHP = 100
	// DefaultPlayers is how many players a run starts with.
	DefaultPlayers = 10
)

// DefaultPlayerName returns the nickname of the i-th player a run starts with.
func DefaultPlayerName(i int) string {
	return "default-" + strconv.Itoa(i)
}

// SpawnDefaultPlayers builds the state a run starts from: DefaultPlayers players, owned by the
// host.
type SpawnDefaultPlayers struct {
	World  cardinal.Entities
	Tags   cardinal.Write[PlayerTag]
	Health cardinal.Write[Health]
}

// Run implements the system.
func (s SpawnDefaultPlayers) Run(cardinal.Tick) {
	for i := range DefaultPlayers {
		e := s.World.Spawn(cardinal.HostIdentity)
		s.Tags.Set(e, PlayerTag{Nickname: DefaultPlayerName(i)})
		s.Health.Set(e, Health{HP: MaxHP})
	}
}

// TrackSessions keeps Presence from the session signals of transport.Module.
type TrackSessions struct {
	Connected    cardinal.Recv[transport.Connected]
	Disconnected cardinal.Recv[transport.Disconnected]
	Started      cardinal.Recv[transport.Started]
	Presence     cardinal.WriteSingleton[Presence]
}

// Run implements the system.
func (s TrackSessions) Run(cardinal.Tick) {
	// No session survives a restart of the host, and none is reported as disconnected.
	if s.Started.Len() > 0 {
		s.Presence.Set(Presence{})
	}

	if s.Connected.Len() == 0 && s.Disconnected.Len() == 0 {
		return
	}

	presence := s.Presence.Mut()

	for range s.Connected.All() {
		presence.Online++
	}

	for range s.Disconnected.All() {
		if presence.Online > 0 {
			presence.Online--
		}
	}
}

// CreatePlayerSystem creates a player for every CreatePlayer command.
type CreatePlayerSystem struct {
	Commands cardinal.Cmds[CreatePlayer]
	World    cardinal.Entities
	Tags     cardinal.Write[PlayerTag]
	Health   cardinal.Write[Health]
	Created  cardinal.Emit[NewPlayer]
	Log      cardinal.Log
}

// Run implements the system.
func (s CreatePlayerSystem) Run(cardinal.Tick) {
	s.Commands.Each(func(cmd cardinal.Cmd[CreatePlayer]) error {
		nickname := cmd.Body.Nickname
		if nickname == "" {
			return cardinal.Reject("a player needs a nickname")
		}

		for _, tag := range s.Tags.All() {
			if tag.Nickname == nickname {
				return cardinal.Rejectf("the nickname %q is taken", nickname)
			}
		}

		e := s.World.Spawn(cmd.Sender)
		s.Tags.Set(e, PlayerTag{Nickname: nickname})
		s.Health.Set(e, Health{HP: MaxHP})
		s.Created.Send(NewPlayer{Nickname: nickname})

		s.Log.Info("created a player", slog.String("nickname", nickname), slog.String("sender", string(cmd.Sender)))

		return nil
	})
}

// RegenSystem gives every wounded entity one hit point back per tick.
type RegenSystem struct {
	Health cardinal.Write[Health]
}

// Run implements the system.
func (s RegenSystem) Run(cardinal.Tick) {
	for e, health := range s.Health.All() {
		if health.HP < MaxHP {
			s.Health.Set(e, Health{HP: health.HP + 1})
		}
	}
}

// AttackPlayerSystem applies every AttackPlayer command: the target loses the damage, and dies
// when it has no health left.
type AttackPlayerSystem struct {
	Commands cardinal.Cmds[AttackPlayer]
	World    cardinal.Entities
	Tags     cardinal.Read[PlayerTag]
	Health   cardinal.Write[Health]
	Deaths   cardinal.Emit[PlayerDeath]
	Died     cardinal.Send[PlayerDied]
	Log      cardinal.Log
}

// Run implements the system.
func (s AttackPlayerSystem) Run(cardinal.Tick) {
	s.Commands.Each(func(cmd cardinal.Cmd[AttackPlayer]) error {
		target, found := s.find(cmd.Body.Target)
		if !found {
			return cardinal.Rejectf("no player is called %q", cmd.Body.Target)
		}

		// Get, edit, Set: a copy of the row, written back. Each command runs in a savepoint, and
		// a row taken with Mut stays borrowed until the system returns, so every later command of
		// the batch would save it again.
		health, ok := s.Health.Get(target)
		if !ok {
			return cardinal.Rejectf("%q cannot be damaged", cmd.Body.Target)
		}

		health.HP -= int(cmd.Body.Damage)
		if health.HP > 0 {
			s.Health.Set(target, health)

			return nil
		}

		// Destroying the entity removes its rows with it.
		s.World.Destroy(target)
		s.Deaths.Send(PlayerDeath{Nickname: cmd.Body.Target, Killer: cmd.Sender})
		s.Died.Send(PlayerDied{Nickname: cmd.Body.Target})

		s.Log.Info("a player died", slog.String("nickname", cmd.Body.Target), slog.String("killer", string(cmd.Sender)))

		return nil
	})
}

func (s AttackPlayerSystem) find(nickname string) (cardinal.Entity, bool) {
	for e, tag := range s.Tags.All() {
		if tag.Nickname == nickname {
			return e, true
		}
	}

	return 0, false
}

// GraveyardSystem raises a gravestone for every player who died this tick.
type GraveyardSystem struct {
	Died   cardinal.Recv[PlayerDied]
	World  cardinal.Entities
	Graves cardinal.Write[Gravestone]
}

// Run implements the system.
func (s GraveyardSystem) Run(t cardinal.Tick) {
	for died := range s.Died.All() {
		e := s.World.Spawn(cardinal.HostIdentity)
		s.Graves.Set(e, Gravestone{Nickname: died.Nickname, DiedAt: t.Number})
	}
}
