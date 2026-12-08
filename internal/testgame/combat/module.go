// Package combat is a synthetic fixture shared by host, codec and client tests.
// It uses a single integer counter per player and a queue of adjustments.
package combat

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

type Position struct{ X, Y, Altitude float64 }
type Velocity struct{ X, Y float64 }
type Health struct{ HP, MaxHP int }
type PlayerTag struct{ Nickname string }
type EnemyTag struct {
	Type    string
	IsElite bool
}
type DebugFlags struct{ Enabled bool }
type ContactPair struct{ A, B cardinal.Entity }
type LastHit struct{ Pair ContactPair }
type AttackPlayerCommand struct {
	TargetNickname string
	Damage         uint32
}
type HealthIntent struct {
	Player  cardinal.Entity
	DeltaHP int
}
type EnemyDeath struct {
	Enemy cardinal.Entity
	Pos   Position
}
type Hit struct{ Target cardinal.Entity }
type Pulse struct{ Value int }
type Roster struct{ Names cardinal.List[string] }

// Adjust drains queued changes and handles player inputs in order.
type Adjust struct {
	Tags    cardinal.Read[PlayerTag]
	Values  cardinal.Write[Health]
	Inputs  cardinal.Cmds[AttackPlayerCommand]
	Pending cardinal.Drain[HealthIntent]
	Hits    cardinal.Emit[Hit]
}

func (s Adjust) Run(cardinal.Tick) {
	for change := range s.Pending.All() {
		if hp := s.Values.Mut(change.Player); hp != nil {
			hp.HP += change.DeltaHP
		}
	}

	s.Inputs.Each(func(input cardinal.Cmd[AttackPlayerCommand]) error {
		for id, tag := range s.Tags.All() {
			if tag.Nickname == input.Body.TargetNickname && s.Values.Has(id) {
				s.Values.Mut(id).HP -= int(input.Body.Damage)
				s.Hits.Send(Hit{Target: id})

				return nil
			}
		}

		return cardinal.Reject("no matching player")
	})
}

func Module() cardinal.ModuleDef {
	return cardinal.Module("combat",
		cardinal.Component[Position](cardinal.Public),
		cardinal.Component[Velocity](cardinal.Public),
		cardinal.Component[Health](cardinal.Public),
		cardinal.Component[PlayerTag](cardinal.Public),
		cardinal.Component[EnemyTag](cardinal.Public),
		cardinal.Component[LastHit](),
		cardinal.Singleton[DebugFlags](cardinal.Public),
		cardinal.Singleton[Roster](cardinal.Public),
		cardinal.Command[AttackPlayerCommand](),
		cardinal.Queue[HealthIntent](),
		cardinal.Event[EnemyDeath](),
		cardinal.Event[Hit](),
		cardinal.Signal[Pulse](cardinal.External),
		cardinal.System[Adjust](),
	)
}
