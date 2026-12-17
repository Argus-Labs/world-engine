package session

import (
	"time"

	"github.com/argus-labs/world-engine/world"
)

// Players adds one temporary entity per connected identity. Include it after
// Module and before the systems that read the Roster. Sessions manage the
// root entity. Attach components and children to it for the lifetime of the
// connection. Keep independently owned characters and items on separate roots.
//
// A positive grace keeps the entity in the simulation for that much game
// time after disconnect. Reconnecting in time reclaims it; reconnecting and
// disconnecting again within the same tick during grace refreshes AwayUntil
// to that tick plus grace, matching separate-tick reconnect and disconnect.
// Pass zero for immediate cleanup. A server restart always ends the previous
// sessions.
func Players(grace time.Duration) world.ModuleDef {
	return world.Module("players",
		world.Singleton[Roster](world.PerWorld),
		world.Init(resetPlayers{}),
		world.System(trackPlayers{Grace: grace}),
	)
}

// Roster is private simulation state. Read it with world.ReadSingleton[Roster].
type Roster struct {
	Members   world.Map[world.Identity, world.Entity]
	AwayUntil world.Map[world.Identity, world.TickNum]
}

// Entity returns the player's session entity, or zero when the player is offline.
func (r Roster) Entity(id world.Identity) world.Entity {
	if _, away := r.AwayUntil.Get(id); away {
		return 0
	}

	e, _ := r.Members.Get(id)

	return e
}

// PlayerCmds handles commands for the sender's connected player entity.
// Declare it as a system field in a module that runs after [Players]. Use
// [world.Cmds] directly for commands that can run without a player entity.
type PlayerCmds[T any] struct {
	Commands world.Cmds[T]
	Roster   world.ReadSingleton[Roster]
}

// Each resolves the sender through the current roster, rejecting a command
// without a connected player. The handler runs in the command's savepoint,
// with the same ordering and rollback rules as [world.Cmds.Each].
func (c PlayerCmds[T]) Each(handle func(player world.Entity, body T) error) {
	c.Commands.Each(func(cmd world.Cmd[T]) error {
		player := c.Roster.Get().Entity(cmd.Sender)
		if player.IsZero() {
			return world.Reject("session ended")
		}

		return handle(player, cmd.Body)
	})
}

// Reset clears entities but keeps connections. Replace every old ID before gameplay resumes.
type resetPlayers struct {
	World  world.Entities
	Roster world.WriteSingleton[Roster]
}

func (s resetPlayers) Run(world.Tick) {
	r := s.Roster.Mut()
	for id := range r.AwayUntil.All() {
		r.Members.Delete(id)
	}

	r.AwayUntil.Clear()
	r.Members.UpdateFunc(func(id world.Identity, _ world.Entity) world.Entity {
		return s.World.Spawn(id)
	})
}

// trackPlayers updates Roster from session lifecycle signals each tick. When
// Grace is positive, a reconnect and disconnect arriving in the same tick
// while the player is already in grace refreshes AwayUntil to t.Plus(Grace).
type trackPlayers struct {
	Grace   time.Duration
	World   world.Entities
	Roster  world.WriteSingleton[Roster]
	Started world.Recv[Started]
	Joined  world.Recv[Connected]
	Left    world.Recv[Disconnected]
}

func (s trackPlayers) Run(t world.Tick) {
	players := s.Roster.Get()
	if s.Started.Len() != 0 {
		for _, e := range players.Members.All() {
			s.World.Destroy(e)
		}

		players = Roster{}
	} else {
		s.expire(&players, t.Number)
	}

	if s.Started.Len()+s.Joined.Len()+s.Left.Len() == 0 && players.Members.Len() == s.Roster.Get().Members.Len() {
		return
	}

	closed := s.applyDisconnected(&players, t)
	s.applyConnected(&players, closed, t)

	s.Roster.Set(players)
}

func (s trackPlayers) applyDisconnected(players *Roster, t world.Tick) map[world.Identity]int {
	// Per identity the host alternates open and close. The two signals have
	// separate streams. A close without a prior root consumes an open from
	// this same tick. Only the last still-open connection needs an entity.
	var closed map[world.Identity]int

	for left := range s.Left.All() {
		id := left.Identity
		if e := players.Entity(id); !e.IsZero() {
			if s.Grace > 0 {
				players.AwayUntil.Set(id, t.Plus(s.Grace))
			} else {
				s.World.Destroy(e)
				players.Members.Delete(id)
			}

			continue
		}

		if closed == nil {
			closed = make(map[world.Identity]int)
		}

		closed[id]++
	}

	return closed
}

func (s trackPlayers) applyConnected(players *Roster, closed map[world.Identity]int, t world.Tick) {
	for joined := range s.Joined.All() {
		id := joined.Identity
		if closed[id] > 0 {
			closed[id]--

			// Reconnecting and disconnecting within one tick during grace refreshes the deadline.
			if s.Grace > 0 {
				if _, away := players.AwayUntil.Get(id); away {
					players.AwayUntil.Set(id, t.Plus(s.Grace))
				}
			}

			continue
		}

		players.AwayUntil.Delete(id)

		if _, exists := players.Members.Get(id); !exists {
			players.Members.Set(id, s.World.Spawn(id))
		}
	}
}

// Iterate a snapshot so expiry can remove entries in deterministic order.
func (s trackPlayers) expire(players *Roster, now world.TickNum) {
	for id, deadline := range players.AwayUntil.All() {
		if deadline > now {
			continue
		}

		e, _ := players.Members.Get(id)
		s.World.Destroy(e)
		players.Members.Delete(id)
		players.AwayUntil.Delete(id)
	}
}
