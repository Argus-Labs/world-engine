// Package evolve is a small shard as an earlier build of a game had it. The journal's tests write a
// log and snapshots with it and recover them with the later build in the sibling package, which
// has the same package name and module name, and so the same wire names.
package evolve

import "github.com/argus-labs/world-engine/pkg/world"

// Score is a player's score.
type Score struct {
	Points uint64
}

// Clock counts the ticks the shard has run.
type Clock struct {
	Ticks uint64
}

// Award gives its sender points.
type Award struct {
	Points uint64
}

// Scoring applies the awards.
type Scoring struct {
	Awards   world.Cmds[Award]
	Entities world.Entities
	Scores   world.Write[Score]
	Clock    world.WriteSingleton[Clock]
}

// Run implements the system.
func (s Scoring) Run(world.Tick) {
	s.Clock.Mut().Ticks++

	s.Awards.Each(func(cmd world.Cmd[Award]) error {
		if cmd.Body.Points == 0 {
			return world.Reject("nothing to award")
		}

		var player world.Entity
		for e := range s.Entities.OwnedBy(cmd.Sender) {
			player = e

			break
		}

		if player.IsZero() {
			player = s.Entities.Spawn(cmd.Sender)
			s.Scores.Set(player, Score{})
		}

		// Get, edit and Set, not Mut: in a command loop, Mut makes every later command's
		// savepoint copy the row again.
		score, _ := s.Scores.Get(player)
		score.Points += cmd.Body.Points
		s.Scores.Set(player, score)

		return nil
	})
}

// Module returns the build's one module.
func Module() world.ModuleDef {
	return world.Module("evolve",
		world.Component[Score](),
		world.Singleton[Clock](),
		world.Command[Award](),
		world.System(Scoring{}),
	)
}
