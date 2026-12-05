// Package combat ports Rampage's core combat subsystem onto the Cardinal runtime in pkg/next.
//
// Dependencies outside combat (physics queries, movement state, game phase, debug flags,
// pet shields, wildcards, and authored ability data) are represented by the minimal stubs
// in this file.
package combat

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// ServerTickRateHz matches Rampage's fixed 20 Hz gameplay tick rate.
const ServerTickRateHz = 20

// Entity-type labels mirrored from Rampage's gamesystem constants.
const (
	EntityTypeEnemy     = "enemy"
	EntityTypePlayer    = "player"
	EntityTypeBoss      = "boss"
	EntityTypeConstruct = "construct"
)

// Down-cause classifications mirrored from Rampage's player_health.go.
const (
	CauseUnknown = "unknown"
	CauseOther   = "other"
	CauseEnemy   = "enemy"
	CauseElite   = "elite"
	CauseBoss    = "boss"
	CausePlayer  = "player"
)

// Collision category bitmasks for stubbed physics contact pairs.
const (
	CollisionCategoryPlayer uint32 = 1 << 0
	CollisionCategoryEnemy  uint32 = 1 << 1
)

// DefaultPierceValue is the fallback pierce cost for non-enemy targets.
const DefaultPierceValue = 1

// Vec2 is a point or a direction on the ground plane, replacing physics2dcomp.Vec2.
type Vec2 struct {
	X float64
	Y float64 // ground-plane Z in Rampage's 3D world
}

// Position stubs Transform2D + Altitude from physics2d and shared components.
type Position struct {
	X        float64
	Y        float64 // ground-plane Z in Rampage's 3D world
	Altitude float64
}

// Velocity stubs physics2dcomp.Velocity2D.
type Velocity struct {
	X float64
	Y float64
}

// GamePhase stubs Rampage's GamePhaseState singleton (pause and mode gates).
type GamePhase struct {
	Paused    bool
	TowerMode bool
	// ManualCombat says the match is a Combat Dungeon, the one mode in which players attack by
	// hand: melee contacts are resolved, and what a player deals to an enemy, a boss or a
	// construct is doubled (Rampage's combatmovequery.Enabled, internal/combatmove/query/query.go:17:
	// GameMode is GameModeCombatDungeon).
	ManualCombat bool
}

// DebugFlags stubs Rampage's DebugFlags singleton and debug env toggles.
type DebugFlags struct {
	EnableDebugCommands    bool
	InvulnerabilityEnabled bool
	ImmortalPlayers        bool
	PlayerDamageMultiplier float32 // 0 or <=0 treated as 1.0
}

// EffectivePlayerDamageMultiplier returns the active debug player damage multiplier (>= 1 fallback).
func (d DebugFlags) EffectivePlayerDamageMultiplier() float32 {
	if !d.EnableDebugCommands || d.PlayerDamageMultiplier <= 0 {
		return 1.0
	}

	return d.PlayerDamageMultiplier
}

// ContactPair stubs one narrow-phase contact from physics2d ActiveContacts.
type ContactPair struct {
	EntityA   cardinal.Entity
	EntityB   cardinal.Entity
	CategoryA uint32
	CategoryB uint32
}

// ActiveContacts stubs physics2d's per-tick narrow-phase contact list singleton.
type ActiveContacts struct {
	Pairs cardinal.List[ContactPair]
}

// PhysicsQuery stubs the two physics2d queries melee contact uses: AABB overlap and LOS wall raycast.
type PhysicsQuery interface {
	OverlapAABB(minX, minZ, maxX, maxZ float64) []cardinal.Entity
	WallBlocksLOS(ax, az, bx, bz float64) bool
}

// PlayerTag stubs player identification and verified ownership.
type PlayerTag struct {
	Owner    cardinal.Identity
	Nickname string
	IsBot    bool
	// Level is the player's level, which a stat-scaling rule may read. Rampage keeps it in a
	// component of its own; 0 reads as level 1.
	Level int
}

// DashState stubs player movement dash protection and damage scaling.
type DashState struct {
	IsDashing             bool
	DamageTakenMultiplier float32
}

// LevelUpMode stubs protected level-up reward selection state.
type LevelUpMode struct {
	Protected bool
}

// PetShield stubs visual pet damage absorption shields on players.
type PetShield struct {
	Active          bool
	VisualPetID     string
	RemainingAbsorb int
	MaxAbsorb       int
}

// PlayerWildcards stubs Rampage's folded wildcard combat multipliers on a player.
//
// Three of the damage multipliers are scoped to a delivery, and the damage's SourceKind picks one:
// projectile, AoE and arc. An orb, a laser and a direct hit have no bucket, by design.
type PlayerWildcards struct {
	DamageMultiplier           float32
	DoTDamageMultiplier        float32
	ProjectileDamageMultiplier float32
	ArcDamageMultiplier        float32
	AoEDamageMultiplier        float32
	NonCritDamageMultiplier    float32
	CritDamageBonus            float32
	DoTTickRate                float32
	DoTDuration                float32
	SlowMultiplier             float32
	FocusMultiplier            float32
}

// WildcardStat converts an unset (<= 0) wildcard multiplier to 1.0.
func WildcardStat(v float32) float32 {
	if v <= 0 {
		return 1.0
	}

	return v
}

// DamageMultiplierFor computes the combined wildcard damage multiplier for one hit. The delivery
// multiplier is neutral for a kind with no bucket: an orb, a laser, a direct hit, or a hit whose
// emitter set no kind (Rampage's deliveryMultiplier, internal/player/components/wildcards.go:156).
func (w PlayerWildcards) DamageMultiplierFor(isDoT bool, sourceKind SourceKind) float32 {
	mult := WildcardStat(w.DamageMultiplier)
	if isDoT {
		return mult * WildcardStat(w.DoTDamageMultiplier)
	}

	switch sourceKind {
	case SourceKindProjectile:
		return mult * WildcardStat(w.ProjectileDamageMultiplier)
	case SourceKindAoE:
		return mult * WildcardStat(w.AoEDamageMultiplier)
	case SourceKindArc:
		return mult * WildcardStat(w.ArcDamageMultiplier)
	case SourceKindUnknown, SourceKindDirect, SourceKindOrb, SourceKindLaser:
		return mult
	}

	return mult
}

// DownedState tracks a player's downed/bleedout status.
type DownedState struct {
	IsDowned               bool
	DownedAtTick           cardinal.TickNum
	ConsecutiveDownedCount int
	BleedoutDuration       float64
}

// LastHit records the most recent damage source on a player for player_downed reporting.
type LastHit struct {
	Type      string
	EnemyType string
	AbilityID string
	Tag       string
}

// Metric records per-player combat telemetry (damage dealt, kills, deaths, healing).
type Metric struct {
	DamageDealt     int
	BossDamageDealt int
	DamageReceived  int
	HealingDone     int
	MobsDefeated    int
	EliteKills      int
	Deaths          int
}

// EnemyTag identifies a mob entity and its archetype metadata.
type EnemyTag struct {
	Type    string
	IsElite bool
	IsBoss  bool
}

// EnemyStats holds mob contact damage, pierce resistance, and body radius.
type EnemyStats struct {
	ContactDamage float32
	PierceValue   int
	BodyRadius    float64
}

// BossMetadata holds boss identity and defense scaling.
type BossMetadata struct {
	BossID            string
	DefenseMultiplier float32
	Featured          bool
}

// ConstructTag identifies a destructible construct entity.
type ConstructTag struct {
	IsAlive bool
}

// RoomBound stubs Challenge Tower room-aggro latching on damage.
type RoomBound struct {
	RoomID int
	Active bool
}

// MobAbilityState tracks an exploding mob's fuse cast lock.
type MobAbilityState struct {
	CastLockUntilTick     cardinal.TickNum
	CastLockDurationTicks cardinal.TickNum
}

// AoEZone stubs active AoE zones checked by RemoveStatusEffectHookSystem's overlapping-zone guard.
type AoEZone struct {
	AbilityID string
	Members   cardinal.List[cardinal.Entity]
}

// ProjectileStub stands in for the projectile module, which is not part of this example. Combat
// tells it how much of a projectile's damage budget each hit used, with
// ProjectileDamageResolvedSignal. A signal nothing receives is a startup error, so a shard that
// runs combat without the real projectile module lists this one after it.
func ProjectileStub() cardinal.ModuleDef {
	return cardinal.Module("projectile_stub", cardinal.System[ProjectileResolvedSink]())
}

// ProjectileResolvedSink receives ProjectileDamageResolvedSignal and does nothing with it.
type ProjectileResolvedSink struct {
	Resolved cardinal.Recv[ProjectileDamageResolvedSignal]
}

// Run implements the system.
func (ProjectileResolvedSink) Run(cardinal.Tick) {}

// Contains reports whether target is currently inside this zone.
func (z AoEZone) Contains(target cardinal.Entity) bool {
	return z.Members.ContainsFunc(func(e cardinal.Entity) bool { return e == target })
}
