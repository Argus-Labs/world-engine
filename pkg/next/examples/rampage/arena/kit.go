package arena

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// The arena counts in ticks and in units a tick, so that a run is the same run at any tick rate:
// a test that ticks a shard four hundred times a second plays the game a shard at twenty plays.
const (
	// HeadingEvery is the SyncEvery interval of Heading.
	HeadingEvery = 4

	heroHP     = 1500
	heroRadius = 0.5
	// heroStep is how far a hero walks in a tick.
	heroStep = 0.3
	// heroRing is the radius of the circle the heroes are seated on, about the origin.
	heroRing = 3.0

	castCooldown  cardinal.TickNum = 2
	swingCooldown cardinal.TickNum = 6
	// castRange is how far a hero can cast.
	castRange = 14.0

	// A swing is an arc of swingArcDegrees out to swingReach, or a jab whose tip, of thrustRadius,
	// travels out to thrustReach.
	swingReach      = 3.0
	swingArcDegrees = 120.0
	thrustReach     = 4.5
	thrustRadius    = 0.6

	// reviveAfter is how long a hero stays down, and regenEvery how often one that is hurt gets
	// regenHP back.
	reviveAfter cardinal.TickNum = 60
	regenEvery  cardinal.TickNum = 20
	regenHP                      = 15

	// retargetEvery is how often a mob looks for a nearer hero than the one it walks at.
	retargetEvery = 16
	// contactSlack is how much farther than touching a mob may stand and still be in contact.
	contactSlack = 0.05

	// bossRespawn is how long after a boss dies the next one comes.
	bossRespawn cardinal.TickNum = 200

	defaultBodyRadius = 0.5
)

// mobKind is one kind of mob the spawner makes.
type mobKind struct {
	name          string
	elite         bool
	hp            int
	speed         float64
	radius        float64
	contactDamage float32
}

// The kinds.

func kindFodder() mobKind {
	return mobKind{name: "fodder", hp: 220, speed: 0.125, radius: 0.5, contactDamage: 5}
}

func kindElite() mobKind {
	return mobKind{name: "brute", elite: true, hp: 700, speed: 0.1, radius: 0.7, contactDamage: 12}
}

func kindExploder() mobKind {
	return mobKind{name: "exploding_mob", hp: 160, speed: 0.175, radius: 0.45, contactDamage: 3}
}

func kindBoss() mobKind {
	return mobKind{name: "lava_wyrm", hp: 30_000, speed: 0.06, radius: 1.5, contactDamage: 25}
}

// Out of mobKindOdds spawns, how many are elites and how many explode. The rest are fodder.
const (
	mobKindOdds  = 16
	eliteOdds    = 1
	exploderOdds = 2
)

// CastSlots is how many hooks a hero's ability has to cast: Cast.Slot is below it.
const CastSlots = 6

// Kit returns the ability every hero of the arena has. Its OnCast hooks are what Cast fires, by
// slot: a bolt, a burn, a chill, a stun, stacks that slow, and a rend mark. A swing lands its
// OnMeleeHit hook on everything it touches, and a kill gives the hero a short damage buff.
func Kit() combat.AbilityKit {
	return combat.AbilityKit{
		AbilityID: "firebolt",
		Crit:      combat.CritConfig{Chance: 0.25, Multiplier: 1.5},
		OnCast: cardinal.ListOf(
			combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 90, ModifierAmount: 10, Tag: "firebolt"},
			combat.HookSpec{
				Kind: combat.HookApplyDot, Damage: 20, DurationSec: 1.5, TickIntervalSec: 0.2, Tag: "burn",
				StackBehavior: combat.StackBehaviorRefresh,
			},
			combat.HookSpec{
				Kind: combat.HookApplyBuff, BuffType: combat.BuffTypeMovementSpeed, ModifierAmount: -0.3,
				DurationSec: 1.5, Tag: "chill",
			},
			combat.HookSpec{Kind: combat.HookApplyStun, DurationSec: 0.5, EffectID: "stun"},
			combat.HookSpec{
				Kind: combat.HookApplyStacks, StackKey: "sliced", StackCount: 2, MaxStacks: 10, DurationSec: 2,
				StackThreshold: 4, ConsumeOnThreshold: true, SlowPerStep: 0.15, SlowStepSize: 2,
			},
			combat.HookSpec{Kind: combat.HookRend, DurationSec: 2, ReturnMarkAmplifier: 2},
		),
		OnKill: cardinal.ListOf(combat.HookSpec{
			Kind: combat.HookApplyBuff, BuffType: combat.BuffTypeDamage, ModifierAmount: 0.1, DurationSec: 1,
		}),
		OnMeleeHit: cardinal.ListOf(combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 45, Tag: "slash"}),
	}
}
