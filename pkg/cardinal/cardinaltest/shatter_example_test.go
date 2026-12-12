package cardinaltest_test

import (
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"
)

// A combat module written and tested the way a game's is, with package cardinal and package
// cardinaltest as imported above: a shatter mark that doubles the next hit on its target, an
// attack that consumes it, and a system that expires it. The tests drive it with cardinaltest's
// manual clock. It is the design spike's combat example, kept as a compiling example of the API.

type Health struct{ Current, Max int32 }

type ShatterMark struct {
	Percent   int32 // damage multiplier for the next hit
	ExpiresAt cardinal.TickNum
}

type CastShatter struct{ Target cardinal.Entity }

type Attack struct {
	Target cardinal.Entity
	Amount int32
}

type DamageDealt struct {
	Target    cardinal.Entity
	Amount    int32
	Shattered bool
}

type CastShatterSystem struct {
	Casts  cardinal.Cmds[CastShatter]
	Health cardinal.Read[Health]
	Marks  cardinal.Write[ShatterMark]
}

func (s CastShatterSystem) Run(t cardinal.Tick) {
	s.Casts.Each(func(c cardinal.Cmd[CastShatter]) error {
		if !s.Health.Has(c.Body.Target) {
			return cardinal.Reject("target cannot be damaged")
		}

		s.Marks.Set(c.Body.Target, ShatterMark{Percent: 200, ExpiresAt: t.Plus(3 * time.Second)})

		return nil
	})
}

type ApplyDamage struct {
	Attacks cardinal.Cmds[Attack]
	Health  cardinal.Write[Health]
	Marks   cardinal.Write[ShatterMark]
	Dealt   cardinal.Emit[DamageDealt]
	World   cardinal.Entities
}

func (s ApplyDamage) Run(cardinal.Tick) {
	s.Attacks.Each(func(c cardinal.Cmd[Attack]) error {
		// Get, edit, Set: a command copies the row once. A pointer from Mut would be saved again by
		// every later command's savepoint.
		hp, ok := s.Health.Get(c.Body.Target)
		if !ok {
			return cardinal.Reject("no such target")
		}

		dmg, shattered := c.Body.Amount, false
		if m, marked := s.Marks.Get(c.Body.Target); marked {
			dmg, shattered = dmg*m.Percent/100, true

			s.Marks.Delete(c.Body.Target)
		}

		hp.Current -= dmg
		s.Health.Set(c.Body.Target, hp)
		s.Dealt.Send(DamageDealt{Target: c.Body.Target, Amount: dmg, Shattered: shattered})

		if hp.Current <= 0 {
			s.World.Destroy(c.Body.Target) // Health, ShatterMark and every other row go with it
		}

		return nil
	})
}

type ExpireShatter struct {
	Marks cardinal.Write[ShatterMark]
}

func (s ExpireShatter) Run(t cardinal.Tick) {
	for e, m := range s.Marks.All() {
		if t.Number >= m.ExpiresAt {
			s.Marks.Delete(e) // safe mid-iteration: deletes apply when the system returns
		}
	}
}

var combatModule = cardinal.Module("combat",
	cardinal.Component[Health](cardinal.Public),
	cardinal.Component[ShatterMark](cardinal.Public),

	cardinal.Command[CastShatter](),
	cardinal.Command[Attack](),
	cardinal.Event[DamageDealt](cardinal.About(func(d DamageDealt) cardinal.Entity { return d.Target })),

	cardinal.System[CastShatterSystem](),
	cardinal.System[ApplyDamage](),
	cardinal.System[ExpireShatter](),
)

func TestShatterDoublesNextHit(t *testing.T) {
	w := cardinaltest.New(t, combatModule)
	alice, bob := w.Player("alice"), w.Player("bob")
	target := w.Spawn(bob, Health{Current: 100, Max: 100})

	w.Send(alice, CastShatter{Target: target})
	w.Tick()
	w.Send(alice, Attack{Target: target, Amount: 10})
	w.Tick()

	if hp, _ := cardinaltest.Get[Health](w, target); hp.Current != 80 {
		t.Fatalf("hp = %d, want 80", hp.Current)
	}

	if _, ok := cardinaltest.Get[ShatterMark](w, target); ok {
		t.Fatal("mark should be consumed by the hit")
	}

	want := DamageDealt{Target: target, Amount: 20, Shattered: true}
	if got := cardinaltest.Events[DamageDealt](w); len(got) != 1 || got[0] != want {
		t.Fatalf("events = %v, want [%v]", got, want)
	}
}

func TestShatterRejectsTargetWithoutHealth(t *testing.T) {
	w := cardinaltest.New(t, combatModule)
	alice := w.Player("alice")
	rock := w.Spawn(alice)

	res := w.Send(alice, CastShatter{Target: rock})
	w.Tick()

	if res.Err() == nil {
		t.Fatal("want a rejection")
	}

	if _, ok := cardinaltest.Get[ShatterMark](w, rock); ok {
		t.Fatal("a rejected command must leave no trace")
	}
}

func TestShatterExpiresAndLethalDestroyCascades(t *testing.T) {
	w := cardinaltest.New(t, combatModule)
	alice, bob := w.Player("alice"), w.Player("bob")
	target := w.Spawn(bob, Health{Current: 50, Max: 50})

	w.Send(alice, CastShatter{Target: target})
	w.Tick() // tick 1 -> ExpiresAt = 1 + 60 = 61

	if _, ok := cardinaltest.Get[ShatterMark](w, target); !ok {
		t.Fatal("mark should exist after cast")
	}

	// Advance to tick 60 (not yet expired).
	w.TickN(59)

	if _, ok := cardinaltest.Get[ShatterMark](w, target); !ok {
		t.Fatal("mark should still be active at tick 60")
	}

	// Tick 61: ExpireShatter deletes it.
	w.Tick()

	if _, ok := cardinaltest.Get[ShatterMark](w, target); ok {
		t.Fatal("mark should expire at tick 61")
	}

	// Two attacks in the same tick: first kills target, second must reject cleanly.
	r1 := w.Send(alice, Attack{Target: target, Amount: 50})
	r2 := w.Send(alice, Attack{Target: target, Amount: 10})
	w.Tick()

	if r1.Err() != nil {
		t.Fatalf("first attack failed: %v", r1.Err())
	}

	if r2.Err() == nil {
		t.Fatal("second attack against dead target in same tick must reject")
	}

	if w.Alive(target) {
		t.Fatal("target should be destroyed")
	}

	if _, ok := cardinaltest.Get[Health](w, target); ok {
		t.Fatal("Health row must cascade on Destroy")
	}
}
