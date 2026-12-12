// Package evolve is the shard of the sibling package as a later build of the game has it: Score
// has gained a field, Award has gained a field, and there is a new table, Badge. Every change is
// one a cardinal.lock can be updated across.
package evolve

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// BadgeAt is the score a player gets a badge at.
const BadgeAt = 10

// Score is a player's score. Streak is new: it counts the awards the player has had.
type Score struct {
	Points uint64
	Streak uint32
}

// Clock counts the ticks the shard has run.
type Clock struct {
	Ticks uint64
}

// Badge is new: a player whose score has reached BadgeAt has one.
type Badge struct {
	Level uint32
}

// Award gives its sender points. Bonus is new, and is added to them.
type Award struct {
	Points uint64
	Bonus  uint64
}

// Scoring applies the awards.
type Scoring struct {
	Awards   cardinal.Cmds[Award]
	Entities cardinal.Entities
	Scores   cardinal.Write[Score]
	Badges   cardinal.Write[Badge]
	Clock    cardinal.WriteSingleton[Clock]
}

// Run implements the system.
func (s Scoring) Run(cardinal.Tick) {
	s.Clock.Mut().Ticks++

	s.Awards.Each(func(cmd cardinal.Cmd[Award]) error {
		if cmd.Body.Points == 0 {
			return cardinal.Reject("nothing to award")
		}

		var player cardinal.Entity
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
		score.Points += cmd.Body.Points + cmd.Body.Bonus
		score.Streak++
		s.Scores.Set(player, score)

		if score.Points >= BadgeAt && !s.Badges.Has(player) {
			s.Badges.Set(player, Badge{Level: 1})
		}

		return nil
	})
}

// Module returns the build's one module.
func Module() cardinal.ModuleDef {
	return cardinal.Module("evolve",
		cardinal.Component[Score](),
		cardinal.Component[Badge](),
		cardinal.Singleton[Clock](),
		cardinal.Command[Award](),
		cardinal.System[Scoring](),
	)
}
