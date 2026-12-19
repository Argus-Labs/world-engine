// Package combat is a synthetic fixture shared by host, codec and client tests.
// It uses a single integer counter per player and scheduled adjustments.
package combat

import "github.com/argus-labs/world-engine/world"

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
type Roster struct{ Names []string }

// Game holds the combat fixture's stores and messages.
type Game struct {
	Positions  world.Table[Position]
	Velocities world.Table[Velocity]
	Health     world.Table[Health]
	Tags       world.Table[PlayerTag]
	Enemies    world.Table[EnemyTag]
	LastHits   world.Table[LastHit]
	Debug      world.Var[DebugFlags]
	Roster     world.Var[Roster]
	Attacks    world.Command[AttackPlayerCommand]
	Pending    world.Timers[HealthIntent]
	Deaths     world.Event[EnemyDeath]
	Hits       world.Event[Hit]
	Pulses     world.Input[Pulse]
}

// New registers the combat fixture's schema.
//
//world:game
func New(reg *world.Registry) *Game {
	return &Game{
		Positions:  world.NewTable[Position](reg, "combat.Position", world.Public),
		Velocities: world.NewTable[Velocity](reg, "combat.Velocity", world.Public),
		Health:     world.NewTable[Health](reg, "combat.Health", world.Public),
		Tags:       world.NewTable[PlayerTag](reg, "combat.PlayerTag", world.Public),
		Enemies:    world.NewTable[EnemyTag](reg, "combat.EnemyTag", world.Public),
		LastHits:   world.NewTable[LastHit](reg, "combat.LastHit"),
		Debug:      world.NewVar[DebugFlags](reg, "combat.DebugFlags", world.Public),
		Roster:     world.NewVar[Roster](reg, "combat.Roster", world.Public),
		Attacks:    world.NewCommand[AttackPlayerCommand](reg, "combat.AttackPlayerCommand"),
		Pending:    world.NewTimers[HealthIntent](reg, "combat.HealthIntent"),
		Deaths:     world.NewEvent[EnemyDeath](reg, "combat.EnemyDeath"),
		Hits:       world.NewEvent[Hit](reg, "combat.Hit"),
		Pulses:     world.NewInput[Pulse](reg, "combat.Pulse"),
	}
}

// Update fires due health intents and handles player attack commands in order.
func (g *Game) Update(ctx *world.Context) {
	for change := range g.Pending.Fire(ctx) {
		if hp := g.Health.Mut(change.Player); hp != nil {
			hp.HP += change.DeltaHP
		}
	}

	for cmd := range g.Attacks.All(ctx) {
		matched := false

		for id, tag := range g.Tags.All() {
			if tag.Nickname == cmd.Body.TargetNickname && g.Health.Has(id) {
				g.Health.Mut(id).HP -= int(cmd.Body.Damage)
				g.Hits.Broadcast(ctx, Hit{Target: id})

				matched = true

				break
			}
		}

		if !matched {
			cmd.Reject("no matching player")
		}
	}
}
