// Package combat is the ShatterMark example of the API sketch as a package of its own, so that
// `world gen` can read it. The golden corpus under tests/conformance/corpus holds frames of its
// types, and the C# client generated from it is the one the sketch's Combat.g.cs describes.
//
// Regenerate with, from the repository root:
//
//	moon run conformance:gen
package combat

import (
	"time"

	"github.com/argus-labs/world-engine/world"
)

// Health is how much damage an entity can still take.
type Health struct{ Current, Max int32 }

// ShatterMark multiplies the next hit on its entity.
type ShatterMark struct {
	Percent   int32 // damage multiplier for the next hit
	ExpiresAt world.TickNum
}

// CastShatter is the command that marks a target.
type CastShatter struct{ Target world.Entity }

// Attack is the command that hits a target.
type Attack struct {
	Target world.Entity
	Amount int32
}

// DamageDealt is the event of one hit.
type DamageDealt struct {
	Target    world.Entity
	Amount    int32
	Shattered bool
}

// Game holds the combat game's stores and messages.
type Game struct {
	Health  world.Table[Health]
	Marks   world.Table[ShatterMark]
	Casts   world.Command[CastShatter]
	Attacks world.Command[Attack]
	Dealt   world.Event[DamageDealt]
}

// New registers the combat game's schema.
//
//world:game
func New(reg *world.Registry) *Game {
	return &Game{
		Health:  world.NewTable[Health](reg, "combat.Health", world.Public),
		Marks:   world.NewTable[ShatterMark](reg, "combat.ShatterMark", world.Public),
		Casts:   world.NewCommand[CastShatter](reg, "combat.CastShatter"),
		Attacks: world.NewCommand[Attack](reg, "combat.Attack"),
		Dealt:   world.NewEvent[DamageDealt](reg, "combat.DamageDealt"),
	}
}

// Update handles CastShatter and Attack commands, then expires marks whose time is up.
func (g *Game) Update(ctx *world.Context) {
	for c := range g.Casts.All(ctx) {
		if !g.Health.Has(c.Body.Target) {
			c.Reject("target cannot be damaged")

			continue
		}

		g.Marks.Set(c.Body.Target, ShatterMark{Percent: 200, ExpiresAt: ctx.Plus(3 * time.Second)})
	}

	for c := range g.Attacks.All(ctx) {
		hp := g.Health.Mut(c.Body.Target)
		if hp == nil {
			c.Reject("no such target")

			continue
		}

		dmg, shattered := c.Body.Amount, false
		if m, ok := g.Marks.Get(c.Body.Target); ok {
			dmg, shattered = dmg*m.Percent/100, true

			g.Marks.Delete(c.Body.Target)
		}

		hp.Current -= dmg
		g.Dealt.About(ctx, c.Body.Target, DamageDealt{Target: c.Body.Target, Amount: dmg, Shattered: shattered})

		if hp.Current <= 0 {
			ctx.Entities.Destroy(c.Body.Target) // Health, ShatterMark and every other row go with it
		}
	}

	for e, m := range g.Marks.All() {
		if ctx.Tick >= m.ExpiresAt {
			g.Marks.Delete(e)
		}
	}
}
