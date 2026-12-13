package game

import (
	"log/slog"
	"strconv"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/transport"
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
	World  world.Entities
	Tags   world.Write[PlayerTag]
	Health world.Write[Health]
}

// Run implements the system.
func (s SpawnDefaultPlayers) Run(world.Tick) {
	for i := range DefaultPlayers {
		e := s.World.Spawn(world.HostIdentity)
		s.Tags.Set(e, PlayerTag{Nickname: DefaultPlayerName(i)})
		s.Health.Set(e, Health{HP: MaxHP})
	}
}

// TrackSessions keeps Presence from the session signals of transport.Module.
type TrackSessions struct {
	Connected    world.Recv[transport.Connected]
	Disconnected world.Recv[transport.Disconnected]
	Started      world.Recv[transport.Started]
	Presence     world.WriteSingleton[Presence]
}

// Run implements the system.
func (s TrackSessions) Run(world.Tick) {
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
	Commands world.Cmds[CreatePlayer]
	World    world.Entities
	Tags     world.Write[PlayerTag]
	Health   world.Write[Health]
	Created  world.Emit[NewPlayer]
	Log      world.Log
}

// Run implements the system.
func (s CreatePlayerSystem) Run(world.Tick) {
	s.Commands.Each(func(cmd world.Cmd[CreatePlayer]) error {
		nickname := cmd.Body.Nickname
		if nickname == "" {
			return world.Reject("a player needs a nickname")
		}

		for _, tag := range s.Tags.All() {
			if tag.Nickname == nickname {
				return world.Rejectf("the nickname %q is taken", nickname)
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
	Health world.Write[Health]
}

// Run implements the system.
func (s RegenSystem) Run(world.Tick) {
	for e, health := range s.Health.All() {
		if health.HP < MaxHP {
			s.Health.Set(e, Health{HP: health.HP + 1})
		}
	}
}

// AttackPlayerSystem applies every AttackPlayer command: the target loses the damage, and dies
// when it has no health left.
type AttackPlayerSystem struct {
	Commands world.Cmds[AttackPlayer]
	World    world.Entities
	Tags     world.Read[PlayerTag]
	Health   world.Write[Health]
	Deaths   world.Emit[PlayerDeath]
	Died     world.Send[PlayerDied]
	Log      world.Log
}

// Run implements the system.
func (s AttackPlayerSystem) Run(world.Tick) {
	s.Commands.Each(func(cmd world.Cmd[AttackPlayer]) error {
		target, found := s.find(cmd.Body.Target)
		if !found {
			return world.Rejectf("no player is called %q", cmd.Body.Target)
		}

		// Get, edit, Set: a copy of the row, written back. Each command runs in a savepoint, and
		// a row taken with Mut stays borrowed until the system returns, so every later command of
		// the batch would save it again.
		health, ok := s.Health.Get(target)
		if !ok {
			return world.Rejectf("%q cannot be damaged", cmd.Body.Target)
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

func (s AttackPlayerSystem) find(nickname string) (world.Entity, bool) {
	for e, tag := range s.Tags.All() {
		if tag.Nickname == nickname {
			return e, true
		}
	}

	return 0, false
}

// GraveyardSystem raises a gravestone for every player who died this tick.
type GraveyardSystem struct {
	Died   world.Recv[PlayerDied]
	World  world.Entities
	Graves world.Write[Gravestone]
}

// Run implements the system.
func (s GraveyardSystem) Run(t world.Tick) {
	for died := range s.Died.All() {
		e := s.World.Spawn(world.HostIdentity)
		s.Graves.Set(e, Gravestone{Nickname: died.Nickname, DiedAt: t.Number})
	}
}
