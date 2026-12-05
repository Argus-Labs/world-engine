package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/global_upgrade_test.go.
//
// Of that file's 45 tests these five are on code the port carries: the multiplier a player's
// wildcards put on one hit, PlayerWildcards.DamageMultiplierFor, which Rampage keeps beside its
// systems in player/components/wildcards.go. The other 40 fold upgrades and held wildcards into
// stats, which the port does not do.
//
// Rampage names how a hit was delivered with a string and the port with the SourceKind enum, and
// the stat block's fields have other names: Rampage's DoTMultiplier, ProjectileMultiplier and
// AoEMultiplier are DoTDamageMultiplier, ProjectileDamageMultiplier and AoEDamageMultiplier here.
// The port has no arc kind. What it has in the place of Rampage's arc kind and ArcMultiplier is its
// melee kind and MeleeDamageMultiplier, so the arc case runs as melee. It has no orb, laser or
// direct kind either; the tests stand two values outside the enum in for the kinds without a card.

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// Rampage's delivery kinds that the port's SourceKind has no constant for. Nothing in the port
// sends them; like any kind without a card, they take no delivery bucket.
const (
	wildcardKindOrb    combat.SourceKind = 0xF0
	wildcardKindDirect combat.SourceKind = 0xF1
)

// wildcardSourceKind returns the port's SourceKind for a delivery kind as Rampage names it.
func wildcardSourceKind(t *testing.T, rampageKind string) combat.SourceKind {
	t.Helper()

	switch rampageKind {
	case "":
		return combat.SourceKindUnknown
	case "projectile":
		return combat.SourceKindProjectile
	case "aoe":
		return combat.SourceKindAoE
	case "arc":
		return combat.SourceKindMelee
	case "orb":
		return wildcardKindOrb
	case "direct":
		return wildcardKindDirect
	}

	t.Fatalf("no SourceKind stands for Rampage's delivery kind %q", rampageKind)

	return combat.SourceKindUnknown
}

// Wildcard damage multipliers fold on the RESOLVED damage number, not on authored parameters. That
// is what makes them immune to how a hook was authored: flame_spitter's burn is
// "$ctx.SourceDamage * 0.3", and a parameter-editing multiplier either missed it entirely or, once
// it also scaled the source, applied itself twice.
func TestWildcardMultiplierNeutralWhenUnset(t *testing.T) {
	t.Parallel()

	var held combat.PlayerWildcards
	if got := held.DamageMultiplierFor(false, wildcardSourceKind(t, "")); got != 1.0 {
		t.Fatalf("unset direct multiplier = %v, want 1.0", got)
	}

	if got := held.DamageMultiplierFor(true, wildcardSourceKind(t, "")); got != 1.0 {
		t.Fatalf("unset DoT multiplier = %v, want 1.0", got)
	}
}

// The DoT bucket is ON TOP of the all-damage bucket, so a burn build gets both.
func TestWildcardMultiplierStacksDoTOnTopOfDamage(t *testing.T) {
	t.Parallel()

	held := combat.PlayerWildcards{DamageMultiplier: 1.25, DoTDamageMultiplier: 1.75}
	if got := held.DamageMultiplierFor(false, wildcardSourceKind(t, "")); got != 1.25 {
		t.Fatalf("direct hit = %v, want 1.25", got)
	}

	if got := held.DamageMultiplierFor(true, wildcardSourceKind(t, "")); got != 1.25*1.75 {
		t.Fatalf("DoT tick = %v, want %v", got, 1.25*1.75)
	}
}

// A DoT multiplier alone must not touch direct damage — that separation is the whole point of Slow
// Burn being a specialization rather than a second damage card.
func TestWildcardDoTMultiplierDoesNotAffectDirectDamage(t *testing.T) {
	t.Parallel()

	held := combat.PlayerWildcards{DoTDamageMultiplier: 2.0}
	if got := held.DamageMultiplierFor(false, wildcardSourceKind(t, "")); got != 1.0 {
		t.Fatalf("direct hit = %v, want 1.0 (DoT-only wildcard)", got)
	}

	if got := held.DamageMultiplierFor(true, wildcardSourceKind(t, "")); got != 2.0 {
		t.Fatalf("DoT tick = %v, want 2.0", got)
	}
}

// Delivery-scoped multipliers stack on top of the unscoped one and select by SourceKind. An
// untagged hit, or a kind with no card (orb, laser, direct), takes the unscoped multiplier only —
// so a missing tag under-applies rather than mis-applying.
func TestWildcardDeliveryMultiplierSelectsByKind(t *testing.T) {
	t.Parallel()

	held := combat.PlayerWildcards{
		DamageMultiplier:           1.25,
		ProjectileDamageMultiplier: 1.30,
		AoEDamageMultiplier:        1.35,
		MeleeDamageMultiplier:      1.20, // Rampage's ArcMultiplier
	}

	cases := map[string]float32{
		"projectile": 1.25 * 1.30,
		"aoe":        1.25 * 1.35,
		"arc":        1.25 * 1.20,
		"orb":        1.25, // tagged, but no card for it
		"direct":     1.25,
		"":           1.25, // untagged emitter
	}
	for kind, want := range cases {
		if got := held.DamageMultiplierFor(false, wildcardSourceKind(t, kind)); got != want {
			t.Errorf("kind %q = %v, want %v", kind, got, want)
		}
	}
}

// A DoT tick carries no delivery kind by design, so it must take the DoT bucket and never a
// delivery bucket — a burn applied by a projectile is DoT damage, not projectile damage.
func TestWildcardDoTIgnoresDeliveryKind(t *testing.T) {
	t.Parallel()

	held := combat.PlayerWildcards{
		DamageMultiplier:           1.25,
		DoTDamageMultiplier:        1.75,
		ProjectileDamageMultiplier: 1.30,
	}

	want := float32(1.25 * 1.75)
	// Even if a kind were somehow set on a DoT event, the DoT branch must win.
	for _, kind := range []string{"", "projectile", "aoe"} {
		if got := held.DamageMultiplierFor(true, wildcardSourceKind(t, kind)); got != want {
			t.Errorf("DoT with kind %q = %v, want %v", kind, got, want)
		}
	}
}
