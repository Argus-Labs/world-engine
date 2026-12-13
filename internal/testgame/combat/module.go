// Package combat is a synthetic fixture shared by host, codec and client tests.
// It uses a single integer counter per player and a queue of adjustments.
package combat

import "github.com/argus-labs/world-engine/pkg/world"

type Position struct{ X, Y, Altitude float64 }
type Velocity struct{ X, Y float64 }
type Health struct{ HP, MaxHP int }
type PlayerTag struct{ Nickname string }
type EnemyTag struct {
	Type    string
	IsElite bool
}
type DebugFlags struct{ Enabled bool }
type ContactPair struct{ A, B world.Entity }
type LastHit struct{ Pair ContactPair }
type AttackPlayerCommand struct {
	TargetNickname string
	Damage         uint32
}
type HealthIntent struct {
	Player  world.Entity
	DeltaHP int
}
type EnemyDeath struct {
	Enemy world.Entity
	Pos   Position
}
type Hit struct{ Target world.Entity }
type Pulse struct{ Value int }
type Roster struct{ Names world.List[string] }

// Adjust drains queued changes and handles player inputs in order.
type Adjust struct {
	Tags    world.Read[PlayerTag]
	Values  world.Write[Health]
	Inputs  world.Cmds[AttackPlayerCommand]
	Pending world.Drain[HealthIntent]
	Hits    world.Emit[Hit]
}

func (s Adjust) Run(world.Tick) {
	for change := range s.Pending.All() {
		if hp := s.Values.Mut(change.Player); hp != nil {
			hp.HP += change.DeltaHP
		}
	}

	s.Inputs.Each(func(input world.Cmd[AttackPlayerCommand]) error {
		for id, tag := range s.Tags.All() {
			if tag.Nickname == input.Body.TargetNickname && s.Values.Has(id) {
				s.Values.Mut(id).HP -= int(input.Body.Damage)
				s.Hits.Send(Hit{Target: id})

				return nil
			}
		}

		return world.Reject("no matching player")
	})
}

func Module() world.ModuleDef {
	return world.Module("combat",
		world.Component[Position](world.Public),
		world.Component[Velocity](world.Public),
		world.Component[Health](world.Public),
		world.Component[PlayerTag](world.Public),
		world.Component[EnemyTag](world.Public),
		world.Component[LastHit](),
		world.Singleton[DebugFlags](world.Public),
		world.Singleton[Roster](world.Public),
		world.Command[AttackPlayerCommand](),
		world.Queue[HealthIntent](),
		world.Event[EnemyDeath](),
		world.Event[Hit](),
		world.Signal[Pulse](world.External),
		world.System(Adjust{}),
	)
}
