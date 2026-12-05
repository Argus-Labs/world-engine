package combat

import (
	"iter"
	"math"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// SourceKind labels how a hit was delivered, for the wildcard multipliers scoped to a delivery and
// for a hook's onlyDamageKind gate. A DoT tick carries none: damage over time is its own axis.
type SourceKind uint8

// Delivery kinds of Rampage's abilityevent.SourceKind (internal/abilities/events/hook_types.go:28).
// A melee swing has no kind of its own: its hits carry the kind of the move, an arc for a sword and
// a direct hit for a spear's jab. A kind keeps its number, which goes on the wire: 2 was a melee
// kind, which Rampage does not have, and is not used again.
const (
	SourceKindUnknown    SourceKind = 0
	SourceKindProjectile SourceKind = 1
	SourceKindAoE        SourceKind = 3
	SourceKindArc        SourceKind = 4
	SourceKindDirect     SourceKind = 5 // dealt straight from a cast, with no delivery entity
	SourceKindOrb        SourceKind = 6
	SourceKindLaser      SourceKind = 7
)

// TriggerType classifies what event initiated a hook.
type TriggerType string

// Hook trigger types mirrored from Rampage's hook_executor_system.go.
const (
	TriggerOnHit            TriggerType = "on_hit"
	TriggerOnKill           TriggerType = "on_kill"
	TriggerOnCrit           TriggerType = "on_crit"
	TriggerOnEnter          TriggerType = "on_enter"
	TriggerOnExit           TriggerType = "on_exit"
	TriggerOnMeleeHit       TriggerType = "on_melee_hit"
	TriggerOnStackThreshold TriggerType = "on_stack_threshold"
)

// HookKind is the closed set of combat hook handlers routed by HookExecutorSystem.
type HookKind string

// Supported combat hook kinds.
const (
	HookApplyDamage       HookKind = "apply_damage"
	HookRend              HookKind = "rend"
	HookApplyStacks       HookKind = "apply_stacks"
	HookConsumeStacks     HookKind = "consume_stacks"
	HookApplyStun         HookKind = "apply_stun"
	HookApplyDot          HookKind = "apply_dot"
	HookRemoveDot         HookKind = "remove_dot"
	HookApplyBuff         HookKind = "apply_buff"
	HookRemoveStatus      HookKind = "remove_status_effect"
	HookSpawnDetonation   HookKind = "spawn_detonation"
	HookUnknownForTesting HookKind = "unknown"
)

// Hook kinds whose handler systems are outside combat. HookExecutorSystem gates, delays and scales
// such a hook like any other and sends it on DispatchedHookSignal for the system that owns it.
// They keep the names Rampage dispatches them under (the HookStr...Snake constants).
const (
	HookDash                   HookKind = "dash_hook"
	HookSpawnProjectile        HookKind = "spawn_projectile_hook"
	HookSpawnAoE               HookKind = "spawnAoE_hook"
	HookSpawnOrb               HookKind = "spawnOrb_hook"
	HookSpawnVFX               HookKind = "spawn_vfx_hook"
	HookPlaySound              HookKind = "playSound_hook"
	HookCameraShake            HookKind = "camera_shake_hook"
	HookSpawnLaser             HookKind = "spawnLaser_hook"
	HookKnockback              HookKind = "knockback_hook"
	HookOverrideMove           HookKind = "overrideMovementPattern_hook"
	HookSpawnConstruct         HookKind = "spawnConstruct_hook"
	HookSpawnWallSegment       HookKind = "spawnWallSegment_hook"
	HookModifyProjectileParams HookKind = "modifyProjectileParams_hook"
	HookArc                    HookKind = "arc_hook"
)

// dispatched reports whether HookExecutorSystem sends a hook of kind k on. It is Rampage's dispatch
// table (hookKinds in hook_executor_system.go) without the three names its executor handles itself
// and sends nothing for: gaining mana, reducing a cooldown and ricochet. Any other value is a hook
// nothing handles, which the executor drops.
func (k HookKind) dispatched() bool {
	switch k {
	case HookApplyDamage, HookRend, HookApplyStacks, HookConsumeStacks, HookApplyStun, HookApplyDot,
		HookRemoveDot, HookApplyBuff, HookRemoveStatus, HookSpawnDetonation:
		return true
	case HookDash, HookSpawnProjectile, HookSpawnAoE, HookSpawnOrb, HookSpawnVFX, HookPlaySound,
		HookCameraShake, HookSpawnLaser, HookKnockback, HookOverrideMove, HookSpawnConstruct,
		HookSpawnWallSegment, HookModifyProjectileParams, HookArc:
		return true
	case HookUnknownForTesting:
		return false
	}

	return false
}

// Status effect kind constants shared across apply, expiry, and cleanup systems.
const (
	StatusKindStunned      = "stunned"
	StatusKindBurning      = "burning"
	StatusKindAttackDebuff = "attack_debuff"
	StatusKindSlowed       = "slowed"
	StatusKindSpeedBoost   = "speed_boost"
	StatusKindAttackBuff   = "attack_buff"
)

// Buff type constants mirrored from Rampage's component/buff.go.
const (
	BuffTypeMovementSpeed  = "movement_speed"
	BuffTypeDamage         = "damage"
	BuffTypeCooldown       = "cooldown"
	BuffTypeHealing        = "healing"
	BuffTypePickupRange    = "pickup_range"
	BuffTypeStackingDamage = "stacking_damage"
)

// Stack behavior constants for DoTs.
const (
	StackBehaviorStack   = "stack"
	StackBehaviorRefresh = "refresh"
)

// InvulnerableSource identifies why an entity is currently invulnerable.
type InvulnerableSource string

// Canonical invulnerability sources mirrored from Rampage's component/invulnerable.go.
const (
	InvulnerableSourceNone   InvulnerableSource = ""
	InvulnerableSourceEnvVar InvulnerableSource = "env_var"
	InvulnerableSourceDash   InvulnerableSource = "dash"
	InvulnerableSourceShield InvulnerableSource = "shield"
	InvulnerableSourceDebug  InvulnerableSource = "debug"
	InvulnerableSourceRevive InvulnerableSource = "revive"
)

// AbilityPhase tracks where an ability instance sits in its cast cycle.
type AbilityPhase uint8

// Ability phases mirrored from Rampage's ability_runtime.go.
const (
	AbilityPhaseIdle AbilityPhase = iota
	AbilityPhaseTargeting
	AbilityPhaseAwaitingCommand
	AbilityPhaseCasting
)

// --- Components ---

// Health holds current and maximum hit points for any damageable entity.
type Health struct {
	HP        int
	MaxHP     int
	BaseMaxHP int
}

// Stats holds per-entity combat scaling stats (1.0 baseline for DamageDealtMultiplier).
type Stats struct {
	Power                 float32
	Focus                 float32
	OffensivePotency      float32
	SupportivePotency     float32
	DamageDealtMultiplier float32
}

// Stunned is stored sparsely: a row exists ONLY while the entity is actively stunned.
type Stunned struct {
	UntilTick cardinal.TickNum
	EffectID  string
}

// RendMark is stored sparsely: a row exists ONLY while an outbound projectile has marked the target.
type RendMark struct {
	UntilTick cardinal.TickNum
}

// Invulnerable is stored sparsely when active (or with a permanent base source).
type Invulnerable struct {
	Source        InvulnerableSource
	ExpiresAtTick cardinal.TickNum // 0 = permanent until explicitly cleared
}

// StackEntry is one stack counter carried on an enemy.
type StackEntry struct {
	Key          string
	Owner        cardinal.Entity // 0 for shared stacks; caster entity for private stacks
	Count        int
	UntilTick    cardinal.TickNum
	SlowPerStep  float32
	SlowStepSize int
}

// StackApplication describes one applyStacks hook firing on a target.
type StackApplication struct {
	Key                string
	Owner              cardinal.Entity
	Count              int
	MaxStacks          int
	DurationTicks      cardinal.TickNum
	Threshold          int
	ConsumeOnThreshold bool
	SlowPerStep        float32
	SlowStepSize       int
}

// StackApplyResult reports what one StackState.Apply call did.
type StackApplyResult struct {
	Count             int
	CountAtThreshold  int
	ThresholdsReached int
	UntilTick         cardinal.TickNum
}

// StackState holds active stacks on a target. Stored sparsely: deleted when Entries becomes empty.
//
//nolint:recvcheck // Live/SlowMultiplier take value receivers; mutators take pointers.
type StackState struct {
	Entries cardinal.List[StackEntry]
}

const (
	maxSlowPerStep            = 0.95
	minSlowMultiplierPerStack = 0.4
)

// Apply adds stacks from app and reports how many thresholds were crossed.
func (s *StackState) Apply(app StackApplication, tick cardinal.TickNum) StackApplyResult {
	i := s.Entries.IndexFunc(func(e StackEntry) bool {
		return e.Key == app.Key && e.Owner == app.Owner
	})

	entry := StackEntry{Key: app.Key, Owner: app.Owner}
	if i >= 0 {
		entry = s.Entries.At(i)
	}

	if entry.UntilTick <= tick {
		entry.Count = 0
	}

	before := entry.Count

	entry.Count += max(app.Count, 0)
	if app.MaxStacks > 0 && entry.Count > app.MaxStacks {
		entry.Count = max(app.MaxStacks, before)
	}

	entry.UntilTick = tick + app.DurationTicks
	if slowPerStack(app.SlowPerStep, app.SlowStepSize) > slowPerStack(entry.SlowPerStep, entry.SlowStepSize) {
		entry.SlowPerStep = app.SlowPerStep
		entry.SlowStepSize = app.SlowStepSize
	}

	result := StackApplyResult{UntilTick: entry.UntilTick}
	if app.Threshold > 0 {
		result.ThresholdsReached = entry.Count/app.Threshold - before/app.Threshold
		if result.ThresholdsReached > 0 {
			result.CountAtThreshold = (before/app.Threshold + 1) * app.Threshold
		}
	}

	if result.ThresholdsReached > 0 && app.ConsumeOnThreshold {
		if i >= 0 {
			s.Entries.Delete(i, i+1)
		}

		return result
	}

	result.Count = entry.Count

	if i >= 0 {
		s.Entries.Set(i, entry)
	} else {
		s.Entries.Append(entry)
	}

	return result
}

// Consume removes a live stack for (key, owner) if its count meets minimum and returns its count.
func (s *StackState) Consume(key string, owner cardinal.Entity, minimum int, tick cardinal.TickNum) int {
	for i, e := range s.Entries.All() {
		if e.Key == key && e.Owner == owner && e.UntilTick > tick && e.Count >= max(minimum, 1) {
			s.Entries.Delete(i, i+1)
			return e.Count
		}
	}

	return 0
}

// TakeExpired removes and returns every stack whose deadline has elapsed by tick.
func (s *StackState) TakeExpired(tick cardinal.TickNum) []StackEntry {
	var expired []StackEntry

	for e := range s.Entries.Values() {
		if e.UntilTick <= tick {
			expired = append(expired, e)
		}
	}

	if len(expired) > 0 {
		s.Entries.DeleteFunc(func(e StackEntry) bool { return e.UntilTick <= tick })
	}

	return expired
}

// Delay shifts every stack's expiration deadline forward by ticks during gameplay pause.
func (s *StackState) Delay(ticks cardinal.TickNum) {
	s.Entries.UpdateFunc(func(_ int, e StackEntry) StackEntry {
		e.UntilTick += ticks
		return e
	})
}

// Live returns the live count of (key, owner), or 0 if absent or expired.
func (s StackState) Live(key string, owner cardinal.Entity, tick cardinal.TickNum) int {
	for e := range s.Entries.Values() {
		if e.Key == key && e.Owner == owner && e.UntilTick > tick {
			return e.Count
		}
	}

	return 0
}

// SlowMultiplier computes the combined multiplicative movement speed factor from all live stacks.
func (s StackState) SlowMultiplier(tick cardinal.TickNum) float64 {
	multiplier := 1.0

	for e := range s.Entries.Values() {
		if e.UntilTick <= tick || e.SlowPerStep <= 0 || e.SlowStepSize <= 0 {
			continue
		}

		steps := e.Count / e.SlowStepSize
		if steps <= 0 {
			continue
		}

		perStep := math.Min(float64(e.SlowPerStep), maxSlowPerStep)
		multiplier *= math.Max(math.Pow(1-perStep, float64(steps)), minSlowMultiplierPerStack)
	}

	return multiplier
}

func slowPerStack(perStep float32, stepSize int) float32 {
	if perStep <= 0 || stepSize <= 0 {
		return 0
	}

	return perStep / float32(stepSize)
}

// CritConfig holds per-ability critical strike parameters.
type CritConfig struct {
	Chance         float32
	Multiplier     float32
	DotsCanCrit    bool
	HealingCanCrit bool
}

// HookSpec is a typed combat hook definition (replacing Rampage's untyped ParametersArray).
type HookSpec struct {
	Kind HookKind

	// Tags are the hook's own tags. A scaling rule of the hook's ability applies to it when the
	// hook carries the rule's tag. A hook travels with its tags: binding a hook to a context is
	// one assignment of Spec, as Rampage's SetHook binds parameters and tags together.
	Tags cardinal.List[string]

	// Optional gates enforced by HookExecutorSystem.
	OnlyEntityType     string
	OnlyTriggerType    TriggerType
	OnlyAoETag         string
	AoEZone            string // "core", "rim", or ""
	OnlyDamageKind     string // "dot", or a delivery kind ("projectile", "aoe", "arc", ...), or ""
	HitsOnTarget       int
	MinUniqueTargets   int
	ExcludeMobPrefix   string
	PreExecuteDelaySec float32

	// LaunchVFXID names the effect a spawn-AoE hook plays when it is launched (Rampage's
	// launchVfxId). The executor does not delay such a hook: the AoE system plays the launch at
	// once and lands the blast after the delay itself.
	LaunchVFXID string

	// SourceAbilityID names the ability an apply-damage hook's damage is attributed to when that is
	// not the hook's own: the moves of a manual weapon name the weapon (Rampage's sourceAbilityId).
	// Empty means the hook's own ability.
	SourceAbilityID string

	// Damage / DoT / Buff / Stun / Stack / Rend parameters.
	TargetSelf            bool // true = self-targeted; false = ctx.Target (fallback ctx.Caster)
	Damage                float32
	ModifierAmount        float32
	DamageMultiplier      float32
	DamageFalloff         float32
	RoundDamage           bool
	CritInnerRadiusOnly   bool
	Tag                   string
	StatusKind            string
	EffectID              string
	DurationSec           float32 // <0 means infinite for buffs/DoTs
	TickIntervalSec       float32
	Potency               float32
	StackBehavior         string
	IsInfinite            bool
	RemoveAllDots         bool
	BuffType              string
	ReturnMarkAmplifier   float32
	StackKey              string
	StackCount            int
	MaxStacks             int
	StackThreshold        int
	ConsumeOnThreshold    bool
	PrivateStack          bool
	SlowPerStep           float32
	SlowStepSize          int
	BlastDamageOnDetonate float32
}

// AbilityKit holds an ability's trigger hook lists and crit settings (replaces AbilityInstance snapshot).
type AbilityKit struct {
	AbilityID        string
	Crit             CritConfig
	OnProjectileHit  cardinal.List[HookSpec]
	OnMeleeHit       cardinal.List[HookSpec]
	OnKill           cardinal.List[HookSpec]
	OnCrit           cardinal.List[HookSpec]
	OnStackThreshold cardinal.List[HookSpec]
	OnCast           cardinal.List[HookSpec]

	// Scaling are the ability's stat-scaling rules: HookExecutorSystem rescales the tagged
	// parameters of each of its hooks from the owner's current stats before it dispatches the hook.
	Scaling cardinal.List[ScalingRule]
}

// AbilityInstance is an entity component representing one owned ability on a player or mob. The
// entity is spawned as a child of Owner, so it is destroyed with its owner.
type AbilityInstance struct {
	Owner         cardinal.Entity
	Kit           AbilityKit
	NumberOfCasts int
}

// AbilityRuntime tracks cooldown countdown and phase state for one AbilityInstance entity.
type AbilityRuntime struct {
	OwnerEntity           cardinal.Entity
	IsAutoCast            bool
	Suspended             bool
	Phase                 AbilityPhase
	CooldownRemaining     float32
	CooldownStarted       bool
	CooldownReducedUnsent bool
	HasTarget             bool
	RemainingCasts        int
}

// DoT is a damage-over-time (or heal-over-time when DamagePerTick < 0) entity pointing at Target.
// Unlike Rampage on old Cardinal, no SourceSerial/TargetSerial fields are needed because 64-bit
// generational Entity IDs never alias a destroyed entity.
//
// The entity is spawned as a child of Target: the DoTs on an entity are read with Dots.Of(target)
// and are destroyed with it. The one exception is a DoT created for a target that was not alive,
// which is a root and lives until DoTTickSystem's next pass (see ApplyDotHookSystem).
type DoT struct {
	DamagePerTick       int
	DurationSec         float32
	DurationTicks       uint32
	TickInterval        uint32
	ElapsedTickInterval uint32
	IsInfinite          bool
	Source              cardinal.Entity
	Target              cardinal.Entity
	SourceAbilityID     string
	Kit                 AbilityKit
	Tag                 string
	StackBehavior       string
	StatusKind          string
	Crit                CritConfig
}

// Buff is an active stat modifier entity pointing at Target.
// Uses ExpiresAtTick (or Infinite) instead of wall-clock UnixMillis + BuffClock singleton.
//
// The entity is spawned as a child of Target: the buffs on an entity are read with Buffs.Of(target)
// and are destroyed with it.
type Buff struct {
	BuffType       string
	ModifierAmount float32
	ExpiresAtTick  cardinal.TickNum
	DurationSec    float32
	Infinite       bool
	Tag            string
	Source         cardinal.Entity
	Target         cardinal.Entity
}

// BuffList is the cached modifier fold stored on an entity with active buffs.
type BuffList struct {
	MovementSpeedModifierSum float32
	DamageModifierSum        float32
	CooldownModifierSum      float32
	PickupRangeModifierSum   float32
}

// ModifierExtremes folds one buff into the strongest positive and strongest negative modifiers.
func ModifierExtremes(buff Buff, buffType string, maxPos, minNeg float32) (float32, float32) {
	if buff.BuffType != buffType {
		return maxPos, minNeg
	}

	if buff.ModifierAmount > 0 && buff.ModifierAmount > maxPos {
		maxPos = buff.ModifierAmount
	}

	if buff.ModifierAmount < 0 && buff.ModifierAmount < minNeg {
		minNeg = buff.ModifierAmount
	}

	return maxPos, minNeg
}

// SumBuffs folds all buffs targeting one entity into its cached BuffList sums.
func SumBuffs(buffs iter.Seq[Buff]) BuffList {
	var moveMax, moveMin, dmgMax, dmgMin, cdMax, cdMin, pickMax, pickMin, stackingDmg float32

	for buff := range buffs {
		moveMax, moveMin = ModifierExtremes(buff, BuffTypeMovementSpeed, moveMax, moveMin)

		dmgMax, dmgMin = ModifierExtremes(buff, BuffTypeDamage, dmgMax, dmgMin)
		if buff.BuffType == BuffTypeStackingDamage {
			stackingDmg += buff.ModifierAmount
		}

		cdMax, cdMin = ModifierExtremes(buff, BuffTypeCooldown, cdMax, cdMin)
		pickMax, pickMin = ModifierExtremes(buff, BuffTypePickupRange, pickMax, pickMin)
	}

	return BuffList{
		MovementSpeedModifierSum: moveMax + moveMin,
		DamageModifierSum:        dmgMax + dmgMin + stackingDmg,
		CooldownModifierSum:      cdMax + cdMin,
		PickupRangeModifierSum:   pickMax + pickMin,
	}
}

// MovementSpeedMultiplier returns effective move speed multiplier clamped to [0.01, 2.0].
func (bl BuffList) MovementSpeedMultiplier() float64 {
	return clampFloat64(1.0+float64(bl.MovementSpeedModifierSum), 0.01, 2.0)
}

// AttackDamageMultiplier returns effective outgoing damage multiplier clamped to [0.01, 2.0].
func (bl BuffList) AttackDamageMultiplier() float64 {
	return clampFloat64(1.0+float64(bl.DamageModifierSum), 0.01, 2.0)
}

// CooldownTickMultiplier returns effective cooldown tick speed multiplier clamped to [0.1, 3.0].
func (bl BuffList) CooldownTickMultiplier() float32 {
	mult := float32(1.0) + bl.CooldownModifierSum
	if mult < 0.1 {
		return 0.1
	}

	if mult > 3.0 {
		return 3.0
	}

	return mult
}

func clampFloat64(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}

	if v > hi {
		return hi
	}

	return v
}

// MeleeHistory is what a player's current melee swing has done so far: the targets it has hit, each
// of which it hits once, and where a thrust's tip stood at the end of the swing's last contact, so
// that the next contact sweeps on from there.
type MeleeHistory struct {
	Sequence uint32
	Index    uint32
	Targets  cardinal.List[cardinal.Entity]
	HasTip   bool
	Tip      Vec2
}

// --- Singletons (persistent state surviving ticks and pauses) ---

// TargetPoint is the place a hook is aimed at. Rampage's hook context holds it as three float32
// coordinates, narrowed from the float64 position of the entity or of the death (TargetX, TargetY
// and TargetZ, internal/abilities/events/hook_types.go:137), and the port holds the same bits: the
// place leaves combat with the hook, to whatever spawns a blast or a projectile there.
type TargetPoint struct {
	X        float32
	Y        float32 // ground-plane Z in Rampage's 3D world
	Altitude float32
}

// TargetPointOf narrows a position to the place a hook context holds: each coordinate rounded to
// float32, as Rampage's emitters convert an entity's position.
func TargetPointOf(pos Position) TargetPoint {
	return TargetPoint{X: float32(pos.X), Y: float32(pos.Y), Altitude: float32(pos.Altitude)}
}

// HookContext carries runtime context through the hook execution pipeline.
type HookContext struct {
	Caster          cardinal.Entity
	Target          cardinal.Entity
	CasterPos       Position
	TargetPos       TargetPoint
	AbilityID       string
	Kit             AbilityKit
	HasKit          bool
	Spec            HookSpec
	ContextDamage   float64
	Trigger         TriggerType
	EntityType      string
	SourceKind      SourceKind
	IsReturning     bool
	AuraEntity      cardinal.Entity
	AoETag          string
	AoEFalloff      float32
	KineticMult     float32
	OnHitEffectMult float32
	DamageMult      float32
	Projectile      cardinal.Entity
	UseProjBudget   bool
	ProjBudget      float32
	OverkillEnabled bool
	HitsOnTarget    int
	UniqueTargets   int
	StackCount      int
}

// DelayedHook is a hook waiting on the persistent delayed queue.
type DelayedHook struct {
	ExecuteAt cardinal.TickNum
	CreatedAt cardinal.TickNum
	SkipDelay bool
	Context   HookContext
}

// DelayedDeath holds an EnemyDeath client event delayed by 1 tick so lethal hit numbers anchor cleanly.
type DelayedDeath struct {
	ExecuteAt cardinal.TickNum
	CreatedAt cardinal.TickNum
	Event     EnemyDeath
}

// DelayedQueue is the persistent singleton for delayed hooks and delayed enemy death broadcasts.
// Replaces Rampage's DelayedEvents singleton + DelayedEventQueueInitSystem + StaleRefs systems.
type DelayedQueue struct {
	Hooks  cardinal.List[DelayedHook]
	Deaths cardinal.List[DelayedDeath]
}

// HealthIntent asks PlayerHealthSystem to apply DeltaHP to Player. Intents wait in a
// cardinal.Queue, which is state: they persist across ticks and pauses until PlayerHealthSystem
// drains them (replacing Rampage's pkg/queue[HealthIntent]).
type HealthIntent struct {
	Player  cardinal.Entity
	DeltaHP int
}

// ContactHit records when Enemy last dealt contact damage to Player.
type ContactHit struct {
	Player cardinal.Entity
	Enemy  cardinal.Entity
	Tick   cardinal.TickNum
}

// ContactCooldowns is the persistent singleton tracking per-(player, enemy) contact cooldowns.
type ContactCooldowns struct {
	Hits cardinal.List[ContactHit]
}

// --- Intra-tick Signals (ephemeral, auto-cleared every tick) ---

// ExecuteHookSignal feeds raw hooks into HookExecutorSystem.
type ExecuteHookSignal struct {
	SkipDelay bool
	Context   HookContext
}

// DispatchedHookSignal fans gated hooks from HookExecutorSystem to individual hook handler systems.
type DispatchedHookSignal struct {
	Kind    HookKind
	Context HookContext
}

// ApplyDamageSignal is the single damage/heal convergence stream into DamageProcessingSystem.
type ApplyDamageSignal struct {
	Target          cardinal.Entity
	Caster          cardinal.Entity
	Damage          float32
	DamageBefore    float32
	Tag             string
	EntityType      string
	SourceAbilityID string
	SourceKind      SourceKind
	SourceBossID    string
	SourceDmgMult   float32
	Kit             AbilityKit
	HasKit          bool
	Crit            CritConfig
	IsCrit          bool
	CritTiers       int
	IsDoT           bool
	IsHealing       bool
	SourceDoT       cardinal.Entity
	Projectile      cardinal.Entity
	UseProjBudget   bool
	OverkillEnabled bool
}

// RemoveDoTSignal asks DotRemovalSystem to tear down a DoT entity.
type RemoveDoTSignal struct {
	DoT    cardinal.Entity
	Target cardinal.Entity
}

// EnemyDeathSignal notifies cleanup, explosion, and metrics systems when an enemy dies.
type EnemyDeathSignal struct {
	Enemy           cardinal.Entity
	EnemyType       string
	IsElite         bool
	KilledBy        cardinal.Entity
	Pos             Position
	SourceAbilityID string
}

// BossDeathSignal notifies cleanup and metrics systems when a boss dies.
type BossDeathSignal struct {
	Boss            cardinal.Entity
	BossID          string
	Featured        bool
	KilledBy        cardinal.Entity
	Pos             Position
	SourceAbilityID string
}

// DamageAppliedSignal feeds CombatMetricTrackingSystem after DamageProcessingSystem resolves a hit.
type DamageAppliedSignal struct {
	Source          cardinal.Entity
	Target          cardinal.Entity
	Amount          int
	EffectiveAmount int
	OverkillAmount  int
	TargetHPBefore  int
	TargetType      string
	SourceAbilityID string
	Tag             string
	IsCrit          bool
	CritTiers       int
}

// ProjectileDamageResolvedSignal reports base-damage budget consumption back to projectile systems.
type ProjectileDamageResolvedSignal struct {
	Projectile       cardinal.Entity
	Target           cardinal.Entity
	TargetType       string
	TargetHPBefore   int
	TargetResistance float32
	TargetPierce     int
	MinDamageFloor   bool
	DamageBudget     float32
	WasLethal        bool
	OverkillEnabled  bool
}

// HealthUpdateRequestSignal feeds HealthUpdateEmitterSystem to mint unique per-tick event IDs.
type HealthUpdateRequestSignal struct {
	Entity        cardinal.Entity
	Nickname      string
	CurrentHP     int
	MaxHP         int
	Change        int
	DisplayChange int
	Reason        string
}

// Melee move patterns: the shape a move's contact sweeps (Rampage's combatmove Shape.Pattern).
const (
	// MeleePatternArc is a sector of ArcDegrees about the swing's direction, out to Reach.
	MeleePatternArc = "arc"
	// MeleePatternThrust is the path of a tip of Radius along the swing's direction.
	MeleePatternThrust = "thrust"
)

// MeleeContactSignal is one contact interval of a player's melee swing: where the player stands,
// where the swing points, the move's shape and the part of the move the interval covers.
// MeleeContactSystem resolves it into hits (Rampage's combatmove Contact,
// internal/combatmove/events/intent.go:22).
type MeleeContactSignal struct {
	Owner    cardinal.Entity
	Sequence uint32
	Index    uint32
	Origin   Position
	Reach    float64
	// Kit is the ability the swing is bound to. A contact with no ability resolves nothing.
	Kit AbilityKit

	// Direction is the unit vector the swing points along, on the ground plane.
	Direction Vec2
	// Pattern, with Reach, ArcDegrees and Radius, is the move's shape. A pattern that is neither an
	// arc nor a thrust touches nothing.
	Pattern    string
	ArcDegrees float64
	Radius     float64
	// From and To are the two ends of the interval as fractions of Reach along Direction: a
	// thrust's tip travels from one to the other. An arc does not read them.
	From float64
	To   float64
	// SourceKind is the move's delivery kind, which the swing's hits carry.
	SourceKind SourceKind
}

// --- Commands (Client -> Shard) ---

// AttackPlayerCommand is Rampage's debug attack_player command.
type AttackPlayerCommand struct {
	TargetNickname string
	Damage         uint32
}

// InflictStatusEffectCommand inflicts a status effect on a single entity or selector ("all_mobs"/"all_players").
type InflictStatusEffectCommand struct {
	Target              cardinal.Entity
	TargetSelector      string // "all_mobs", "all_players", or ""
	StatusKind          string
	DurationSeconds     float32
	DPS                 float32
	MovementSpeedFactor float32
	AttackDamageFactor  float32
	StackBehavior       string
}

// --- Outbound Events (Shard -> Clients) ---

// DamageApplied notifies clients of resolved damage or healing numbers.
type DamageApplied struct {
	Target             cardinal.Entity
	Source             cardinal.Entity
	Damage             int
	Tag                string
	IsCrit             bool
	IsStatusEffectTick bool
}

// EnemyHealthUpdate broadcasts enemy HP delta.
type EnemyHealthUpdate struct {
	Enemy  cardinal.Entity
	HP     int
	MaxHP  int
	Damage int
}

// EnemyDeath broadcasts enemy death (after 1-tick anchor delay).
type EnemyDeath struct {
	Enemy cardinal.Entity
	Pos   Position
}

// BossHealthUpdate broadcasts boss HP delta.
type BossHealthUpdate struct {
	Boss      cardinal.Entity
	BossID    string
	CurrentHP int
	MaxHP     int
	Change    int
	Reason    string
}

// BossDeath broadcasts boss defeat.
type BossDeath struct {
	Boss cardinal.Entity
}

// ConstructHealthUpdate broadcasts non-lethal construct HP delta.
type ConstructHealthUpdate struct {
	Construct cardinal.Entity
	CurrentHP int
	MaxHP     int
	Change    int
}

// HealthUpdate is the deduplicated client health update emitted by HealthUpdateEmitterSystem.
type HealthUpdate struct {
	Entity        cardinal.Entity
	Nickname      string
	CurrentHP     int
	MaxHP         int
	Change        int
	DisplayChange int
	Reason        string
	EventID       string
}

// PlayerDowned notifies clients when a player enters downed state.
type PlayerDowned struct {
	Player           cardinal.Entity
	Nickname         string
	Pos              Position
	BleedoutDuration float64
}

// StatusEffectApplied notifies clients to render a status icon/VFX.
type StatusEffectApplied struct {
	EffectID        string
	Target          cardinal.Entity
	StatusKind      string
	DurationSeconds float32
}

// StatusEffectRemoved notifies clients to tear down a status icon/VFX.
type StatusEffectRemoved struct {
	EffectID   string
	Target     cardinal.Entity
	StatusKind string
}

// SpeedBoostApplied notifies clients of movement speed modifier changes.
type SpeedBoostApplied struct {
	Target         cardinal.Entity
	ModifierAmount float32
	Duration       float32
	TotalModifier  float32
	Tag            string
}

// StacksChanged notifies clients of a stack counter update (Count == 0 means ended).
type StacksChanged struct {
	Target           cardinal.Entity
	StackKey         string
	Owner            cardinal.Entity
	Count            int
	ExpiresInSeconds float32
	Threshold        int
}

// ShieldStateChanged broadcasts pet shield absorb state changes.
type ShieldStateChanged struct {
	Owner           cardinal.Entity
	VisualPetID     string
	Active          bool
	RemainingAbsorb int
	MaxAbsorb       int
}

// ActiveAbilityCooldownFinished notifies clients an active ability is ready.
type ActiveAbilityCooldownFinished struct {
	Owner     cardinal.Entity
	AbilityID string
}

// AbilityCooldownReduced notifies clients an active cooldown was reduced.
type AbilityCooldownReduced struct {
	Owner             cardinal.Entity
	AbilityID         string
	CooldownRemaining float32
}

// VFXSpawned notifies clients of a combat VFX spawn (e.g. DoT tick fire).
type VFXSpawned struct {
	VFXID  string
	Source cardinal.Entity
	Target cardinal.Entity
	Pos    Position
	Tag    string
}
