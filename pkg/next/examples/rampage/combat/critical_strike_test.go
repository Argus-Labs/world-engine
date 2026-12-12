package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/critical_strike_test.go.
//
// ResolveCriticalStrike is a pure function of the tick and the damage event in both, so the tests
// run unchanged. The event's four crit fields are the signal's Crit, and its entity IDs are plain
// numbers: the roll only mixes them into its seed.

import (
	"math"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

func critEvent(damage float32) combat.ApplyDamageSignal {
	return combat.ApplyDamageSignal{
		Target: 100,
		Caster: 5,
		Damage: damage,
		Crit:   combat.CritConfig{Chance: 1.0, Multiplier: 2.0},
	}
}

// findTick returns a tick whose roll produces wantCrit for the given event, so the
// probabilistic tests below can assert on an exact damage value.
func findTick(t *testing.T, event combat.ApplyDamageSignal, wantCrit bool) cardinal.TickNum {
	t.Helper()

	for tick := range cardinal.TickNum(10_000) {
		if combat.ResolveCriticalStrike(tick, event).IsCrit == wantCrit {
			return tick
		}
	}

	t.Fatalf("no tick in 10k produced IsCrit=%v", wantCrit)

	return 0
}

func TestCriticalStrikeAppliesMultiplierOnHit(t *testing.T) {
	event := critEvent(100)
	result := combat.ResolveCriticalStrike(0, event)

	if !result.IsCrit {
		t.Fatal("chance 1.0 did not crit")
	}

	if result.Tiers != 1 {
		t.Fatalf("tiers = %d, want 1", result.Tiers)
	}

	if result.Damage != 200 {
		t.Fatalf("damage = %v, want 200", result.Damage)
	}
}

// Chance 1.0 is a guarantee, so it must not depend on the roll landing favourably.
func TestCriticalStrikeGuaranteesExactlyOneTierAtFullChance(t *testing.T) {
	event := critEvent(100)

	for tick := range cardinal.TickNum(500) {
		result := combat.ResolveCriticalStrike(tick, event)
		if !result.IsCrit || result.Tiers != 1 {
			t.Fatalf("tick %d: got tiers=%d isCrit=%v, want a guaranteed single crit",
				tick, result.Tiers, result.IsCrit)
		}
	}
}

// Whole multiples of 100% are all guaranteed, with no roll involved at any tick.
func TestCriticalStrikeGuaranteesWholeMultiplesOfFullChance(t *testing.T) {
	for _, test := range []struct {
		chance     float32
		wantTiers  int
		wantDamage float32 // multiplier 2.0 stacks additively: 1 + tiers*(2-1)
	}{
		{chance: 2.0, wantTiers: 2, wantDamage: 300},
		{chance: 3.0, wantTiers: 3, wantDamage: 400},
		{chance: 5.0, wantTiers: 5, wantDamage: 600},
	} {
		event := critEvent(100)
		event.Crit.Chance = test.chance

		for tick := range cardinal.TickNum(200) {
			result := combat.ResolveCriticalStrike(tick, event)
			if result.Tiers != test.wantTiers || result.Damage != test.wantDamage {
				t.Fatalf("chance %v tick %d: got tiers=%d damage=%v, want tiers=%d damage=%v",
					test.chance, tick, result.Tiers, result.Damage, test.wantTiers, test.wantDamage)
			}
		}
	}
}

// A fractional chance above 100% is "guaranteed tiers, then one roll for the remainder": the
// tier count must only ever be floor or floor+1, and the upgrade rate must match the fraction.
func TestCriticalStrikeRollsOnlyTheFractionAboveFullChance(t *testing.T) {
	const samples = 20_000

	for _, test := range []struct {
		chance   float32
		lowTier  int
		fraction float64
	}{
		{chance: 1.25, lowTier: 1, fraction: 0.25},
		{chance: 2.50, lowTier: 2, fraction: 0.50},
		{chance: 3.90, lowTier: 3, fraction: 0.90},
	} {
		event := critEvent(100)
		event.Crit.Chance = test.chance

		upgraded := 0

		for tick := range cardinal.TickNum(samples) {
			switch tiers := combat.ResolveCriticalStrike(tick, event).Tiers; tiers {
			case test.lowTier:
			case test.lowTier + 1:
				upgraded++
			default:
				t.Fatalf("chance %v tick %d: tiers = %d, want %d or %d",
					test.chance, tick, tiers, test.lowTier, test.lowTier+1)
			}
		}

		rate := float64(upgraded) / samples
		if diff := rate - test.fraction; diff > 0.02 || diff < -0.02 {
			t.Errorf("chance %v: upgraded on %.4f of hits, want ~%.2f", test.chance, rate, test.fraction)
		}
	}
}

func TestCriticalStrikeLeavesDamageUntouchedOnMiss(t *testing.T) {
	event := critEvent(100)
	event.Crit.Chance = 0

	result := combat.ResolveCriticalStrike(0, event)
	if result.IsCrit {
		t.Fatal("chance 0 crit")
	}

	if result.Damage != 100 {
		t.Fatalf("damage = %v, want 100 unchanged", result.Damage)
	}
}

// A multiplier of 0 is what an ability gets when its JSON sets CriticalChance and omits
// CriticalDamageMultiplier (both are `omitempty`). Without the eligibility guard a "crit"
// would multiply the hit by zero and delete the damage instead of amplifying it.
func TestCriticalStrikeIgnoresUnsetMultiplier(t *testing.T) {
	for _, multiplier := range []float32{0, 1} {
		event := critEvent(100)
		event.Crit.Multiplier = multiplier

		result := combat.ResolveCriticalStrike(0, event)
		if result.IsCrit {
			t.Errorf("multiplier %v reported a crit", multiplier)
		}

		if result.Damage != 100 {
			t.Errorf("multiplier %v: damage = %v, want 100 unchanged", multiplier, result.Damage)
		}
	}
}

func TestCriticalStrikeRequiresOptInForDoTAndHealing(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*combat.ApplyDamageSignal)
		wantCrit bool
	}{
		{"dot without opt-in", func(e *combat.ApplyDamageSignal) {
			e.IsDoT = true
		}, false},
		{"dot with opt-in", func(e *combat.ApplyDamageSignal) {
			e.IsDoT, e.Crit.DotsCanCrit = true, true
		}, true},
		{"heal without opt-in", func(e *combat.ApplyDamageSignal) {
			e.IsHealing, e.Damage = true, -50
		}, false},
		{"heal with opt-in", func(e *combat.ApplyDamageSignal) {
			e.IsHealing, e.Crit.HealingCanCrit, e.Damage = true, true, -50
		}, true},
		// A heal-over-time tick is both a DoT and a heal, so it must clear both gates.
		{"hot with only healing opt-in", func(e *combat.ApplyDamageSignal) {
			e.IsDoT, e.IsHealing, e.Crit.HealingCanCrit, e.Damage = true, true, true, -50
		}, false},
		{"hot with both opt-ins", func(e *combat.ApplyDamageSignal) {
			e.IsDoT, e.IsHealing = true, true
			e.Crit.DotsCanCrit, e.Crit.HealingCanCrit, e.Damage = true, true, -50
		}, true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			event := critEvent(100)
			test.mutate(&event)

			if got := combat.ResolveCriticalStrike(0, event).IsCrit; got != test.wantCrit {
				t.Fatalf("IsCrit = %v, want %v", got, test.wantCrit)
			}
		})
	}
}

// A crit heal must stay a heal. Multiplying by a factor > 1 preserves the negative sign,
// unlike the additive potency scaling in applyPotency which needs an explicit sign split.
// Checked at multiple tiers because that is where the amplification factor grows.
func TestCriticalStrikeKeepsHealsNegative(t *testing.T) {
	for _, test := range []struct {
		chance float32
		want   float32
	}{
		{chance: 1.0, want: -100},
		{chance: 2.0, want: -150},
		{chance: 4.0, want: -250},
	} {
		event := critEvent(-50)
		event.IsHealing, event.Crit.HealingCanCrit = true, true
		event.Crit.Chance = test.chance

		result := combat.ResolveCriticalStrike(0, event)
		if !result.IsCrit {
			t.Fatalf("chance %v did not crit", test.chance)
		}

		if result.Damage != test.want {
			t.Errorf("chance %v: damage = %v, want %v (a bigger heal, not damage)",
				test.chance, result.Damage, test.want)
		}
	}
}

// Non-finite authored values must be rejected before reaching the int() truncation in
// critTiers, where converting NaN or Inf is undefined and would produce a garbage tier count.
func TestCriticalStrikeRejectsNonFiniteConfig(t *testing.T) {
	nan := float32(math.NaN())
	posInf := float32(math.Inf(1))
	negInf := float32(math.Inf(-1))

	for _, test := range []struct {
		name       string
		chance     float32
		multiplier float32
	}{
		{"nan chance", nan, 2.0},
		{"positive inf chance", posInf, 2.0},
		{"negative inf chance", negInf, 2.0},
		{"nan multiplier", 1.0, nan},
		{"inf multiplier", 1.0, posInf},
	} {
		t.Run(test.name, func(t *testing.T) {
			event := critEvent(100)
			event.Crit.Chance = test.chance
			event.Crit.Multiplier = test.multiplier

			result := combat.ResolveCriticalStrike(0, event)
			if result.IsCrit || result.Tiers != 0 {
				t.Fatalf("got tiers=%d isCrit=%v, want no crit", result.Tiers, result.IsCrit)
			}

			if result.Damage != 100 {
				t.Fatalf("damage = %v, want 100 unchanged", result.Damage)
			}
		})
	}
}

func TestCriticalStrikeIsDeterministicForSameInputs(t *testing.T) {
	event := critEvent(100)
	event.Crit.Chance = 0.5

	for tick := range cardinal.TickNum(200) {
		first := combat.ResolveCriticalStrike(tick, event)
		if second := combat.ResolveCriticalStrike(tick, event); first != second {
			t.Fatalf("tick %d: %+v then %+v", tick, first, second)
		}
	}

	// The same inputs also roll as they do in Rampage: these are the verdicts Rampage's own
	// ResolveCriticalStrike gives this event on ticks 0 to 63, tick n in bit n.
	const rampageVerdicts = 0xc116761a21515bd5
	if got := critVerdicts(event); got != rampageVerdicts {
		t.Fatalf("verdicts of ticks 0..63 = %#x, Rampage rolls %#x", got, uint64(rampageVerdicts))
	}
}

// critVerdicts rolls event on ticks 0 to 63 and returns the verdicts, tick n in bit n.
func critVerdicts(event combat.ApplyDamageSignal) uint64 {
	var verdicts uint64

	for tick := range cardinal.TickNum(64) {
		if combat.ResolveCriticalStrike(tick, event).IsCrit {
			verdicts |= 1 << tick
		}
	}

	return verdicts
}

// The reason the roll's seed mixes the target and not just the tick: an AoE resolves every
// target on one tick, and a tick-only seed would make all of them share a verdict.
func TestCriticalStrikeVariesAcrossTargetsWithinOneTick(t *testing.T) {
	event := critEvent(100)
	event.Crit.Chance = 0.5

	crits := 0

	const targets = 40
	for target := range targets {
		event.Target = cardinal.Entity(200 + target)
		if combat.ResolveCriticalStrike(1234, event).IsCrit {
			crits++
		}
	}

	if crits == 0 || crits == targets {
		t.Fatalf("all %d targets on one tick agreed (%d crits) — seed ignores the target", targets, crits)
	}
}

// Stacked DoTs (StackBehaviorStack) tick from the same caster onto the same target on the
// same tick, and deliberately share a tag, so nothing but the DoT entity can separate them.
func TestCriticalStrikeVariesAcrossStackedDoTsOnOneTarget(t *testing.T) {
	event := critEvent(100)
	event.Crit.Chance = 0.5
	event.IsDoT, event.Crit.DotsCanCrit = true, true

	crits := 0

	const stacks = 40
	for stack := range stacks {
		event.SourceDoT = cardinal.Entity(9000 + stack)
		if combat.ResolveCriticalStrike(4321, event).IsCrit {
			crits++
		}
	}

	if crits == 0 || crits == stacks {
		t.Fatalf("all %d stacks agreed (%d crits) — seed ignores SourceDoT", stacks, crits)
	}
}

// One DoT stack must still re-roll every tick rather than locking in its first verdict.
func TestCriticalStrikeVariesAcrossTicksForOneDoT(t *testing.T) {
	event := critEvent(100)
	event.Crit.Chance = 0.5
	event.IsDoT, event.Crit.DotsCanCrit = true, true
	event.SourceDoT = 9001

	crits := 0

	const ticks = 60
	for tick := range cardinal.TickNum(ticks) {
		if combat.ResolveCriticalStrike(tick, event).IsCrit {
			crits++
		}
	}

	if crits == 0 || crits == ticks {
		t.Fatalf("all %d ticks of one DoT agreed (%d crits)", ticks, crits)
	}

	// The DoT entity is mixed into the roll as Rampage mixes it: Rampage's verdicts for this DoT
	// on ticks 0 to 63, tick n in bit n.
	const rampageVerdicts = 0x27ac7eb396c5da7c
	if got := critVerdicts(event); got != rampageVerdicts {
		t.Fatalf("verdicts of ticks 0..63 = %#x, Rampage rolls %#x", got, uint64(rampageVerdicts))
	}
}

func TestCriticalStrikeSkipsZeroDamage(t *testing.T) {
	event := critEvent(0)
	if result := combat.ResolveCriticalStrike(findTick(t, critEvent(100), true), event); result.IsCrit {
		t.Fatal("zero damage reported a crit")
	}
}
