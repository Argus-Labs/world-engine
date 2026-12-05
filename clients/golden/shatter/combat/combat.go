// Package combat is the ShatterMark example of the API sketch as a package of its own, so that
// `world gen` can read it: the types, systems and module of
// pkg/next/cardinal/cardinaltest/shatter_example_test.go, unchanged. The golden corpus under
// clients/golden/corpus holds frames of its types, and the C# client generated from it is the
// one the sketch's Combat.g.cs describes.
//
// Regenerate with, from the repository root:
//
//	moon run client-csharp:gen
package combat

import (
	"time"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// Health is how much damage an entity can still take.
type Health struct{ Current, Max int32 }

// ShatterMark multiplies the next hit on its entity.
type ShatterMark struct {
	Percent   int32 // damage multiplier for the next hit
	ExpiresAt cardinal.TickNum
}

// CastShatter is the command that marks a target.
type CastShatter struct{ Target cardinal.Entity }

// Attack is the command that hits a target.
type Attack struct {
	Target cardinal.Entity
	Amount int32
}

// DamageDealt is the event of one hit.
type DamageDealt struct {
	Target    cardinal.Entity
	Amount    int32
	Shattered bool
}

// CastShatterSystem marks the target of each CastShatter.
type CastShatterSystem struct {
	Casts  cardinal.Cmds[CastShatter]
	Health cardinal.Read[Health]
	Marks  cardinal.Write[ShatterMark]
}

// Run implements the system.
func (s CastShatterSystem) Run(t cardinal.Tick) {
	s.Casts.Each(func(c cardinal.Cmd[CastShatter]) error {
		if !s.Health.Has(c.Body.Target) {
			return cardinal.Reject("target cannot be damaged")
		}

		s.Marks.Set(c.Body.Target, ShatterMark{Percent: 200, ExpiresAt: t.Plus(3 * time.Second)})

		return nil
	})
}

// ApplyDamage applies each Attack, and destroys a target that runs out of health.
type ApplyDamage struct {
	Attacks cardinal.Cmds[Attack]
	Health  cardinal.Write[Health]
	Marks   cardinal.Write[ShatterMark]
	Dealt   cardinal.Emit[DamageDealt]
	World   cardinal.Entities
}

// Run implements the system.
func (s ApplyDamage) Run(cardinal.Tick) {
	s.Attacks.Each(func(c cardinal.Cmd[Attack]) error {
		hp := s.Health.Mut(c.Body.Target)
		if hp == nil {
			return cardinal.Reject("no such target")
		}

		dmg, shattered := c.Body.Amount, false
		if m, ok := s.Marks.Get(c.Body.Target); ok {
			dmg, shattered = dmg*m.Percent/100, true

			s.Marks.Delete(c.Body.Target)
		}

		hp.Current -= dmg
		s.Dealt.Send(DamageDealt{Target: c.Body.Target, Amount: dmg, Shattered: shattered})

		if hp.Current <= 0 {
			s.World.Destroy(c.Body.Target) // Health, ShatterMark and every other row go with it
		}

		return nil
	})
}

// ExpireShatter removes the marks whose time is up.
type ExpireShatter struct {
	Marks cardinal.Write[ShatterMark]
}

// Run implements the system.
func (s ExpireShatter) Run(t cardinal.Tick) {
	for e, m := range s.Marks.All() {
		if t.Number >= m.ExpiresAt {
			s.Marks.Delete(e) // safe mid-iteration: deletes apply when the system returns
		}
	}
}

// Module declares the combat module.
func Module() cardinal.ModuleDef {
	return cardinal.Module("combat",
		cardinal.Component[Health](cardinal.Public),
		cardinal.Component[ShatterMark](cardinal.Public),

		cardinal.Command[CastShatter](),
		cardinal.Command[Attack](),
		cardinal.Event[DamageDealt](cardinal.About(func(d DamageDealt) cardinal.Entity { return d.Target })),

		cardinal.System[CastShatterSystem](),
		cardinal.System[ApplyDamage](),
		cardinal.System[ExpireShatter](),
	)
}
