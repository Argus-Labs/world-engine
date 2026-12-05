package combat

import (
	"iter"
	"math"
	"slices"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// SourceKind classifies how a damage event was delivered for wildcard matching.
type SourceKind uint8

// Delivery source kinds matching Rampage's abilityevent.SourceKind.
const (
	SourceKindUnknown SourceKind = iota
	SourceKindProjectile
	SourceKindMelee
	SourceKindAoE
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
//nolint:recvcheck // Clone/Live/SlowMultiplier take value receivers; mutators take pointers.
type StackState struct {
	Entries []StackEntry
}

// Clone implements cardinal's fast-path cloner so savepoint rollbacks never alias slice backing arrays.
func (s StackState) Clone() StackState {
	return StackState{Entries: slices.Clone(s.Entries)}
}

const (
	maxSlowPerStep            = 0.95
	minSlowMultiplierPerStack = 0.4
)

// Apply adds stacks from app and reports how many thresholds were crossed.
func (s *StackState) Apply(app StackApplication, tick cardinal.TickNum) StackApplyResult {
	i := slices.IndexFunc(s.Entries, func(e StackEntry) bool {
		return e.Key == app.Key && e.Owner == app.Owner
	})
	if i < 0 {
		s.Entries = append(s.Entries, StackEntry{Key: app.Key, Owner: app.Owner})
		i = len(s.Entries) - 1
	}

	entry := s.Entries[i]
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
		s.Entries = slices.Delete(s.Entries, i, i+1)
		return result
	}

	result.Count = entry.Count
	s.Entries[i] = entry

	return result
}

// Consume removes a live stack for (key, owner) if its count meets minimum and returns its count.
func (s *StackState) Consume(key string, owner cardinal.Entity, minimum int, tick cardinal.TickNum) int {
	for i, e := range s.Entries {
		if e.Key == key && e.Owner == owner && e.UntilTick > tick && e.Count >= max(minimum, 1) {
			s.Entries = slices.Delete(s.Entries, i, i+1)
			return e.Count
		}
	}

	return 0
}

// TakeExpired removes and returns every stack whose deadline has elapsed by tick.
func (s *StackState) TakeExpired(tick cardinal.TickNum) []StackEntry {
	var expired []StackEntry

	kept := s.Entries[:0]
	for _, e := range s.Entries {
		if e.UntilTick <= tick {
			expired = append(expired, e)
			continue
		}

		kept = append(kept, e)
	}

	s.Entries = kept

	return expired
}

// Delay shifts every stack's expiration deadline forward by ticks during gameplay pause.
func (s *StackState) Delay(ticks cardinal.TickNum) {
	for i := range s.Entries {
		s.Entries[i].UntilTick += ticks
	}
}

// Live returns the live count of (key, owner), or 0 if absent or expired.
func (s StackState) Live(key string, owner cardinal.Entity, tick cardinal.TickNum) int {
	for _, e := range s.Entries {
		if e.Key == key && e.Owner == owner && e.UntilTick > tick {
			return e.Count
		}
	}

	return 0
}

// SlowMultiplier computes the combined multiplicative movement speed factor from all live stacks.
func (s StackState) SlowMultiplier(tick cardinal.TickNum) float64 {
	multiplier := 1.0

	for _, e := range s.Entries {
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

	// Optional gates enforced by HookExecutorSystem.
	OnlyEntityType     string
	OnlyTriggerType    TriggerType
	OnlyAoETag         string
	AoEZone            string // "core", "rim", or ""
	OnlyDamageKind     string // "dot", "projectile", "melee", "aoe", or ""
	HitsOnTarget       int
	MinUniqueTargets   int
	ExcludeMobPrefix   string
	PreExecuteDelaySec float32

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
	OnProjectileHit  []HookSpec
	OnMeleeHit       []HookSpec
	OnKill           []HookSpec
	OnCrit           []HookSpec
	OnStackThreshold []HookSpec
	OnCast           []HookSpec
}

// Clone implements cardinal's fast-path cloner.
func (k AbilityKit) Clone() AbilityKit {
	return AbilityKit{
		AbilityID:        k.AbilityID,
		Crit:             k.Crit,
		OnProjectileHit:  slices.Clone(k.OnProjectileHit),
		OnMeleeHit:       slices.Clone(k.OnMeleeHit),
		OnKill:           slices.Clone(k.OnKill),
		OnCrit:           slices.Clone(k.OnCrit),
		OnStackThreshold: slices.Clone(k.OnStackThreshold),
		OnCast:           slices.Clone(k.OnCast),
	}
}

// AbilityInstance is an entity component representing one owned ability on a player or mob.
type AbilityInstance struct {
	Owner         cardinal.Entity
	Kit           AbilityKit
	NumberOfCasts int
}

// Clone implements cardinal's fast-path cloner.
func (a AbilityInstance) Clone() AbilityInstance {
	return AbilityInstance{
		Owner:         a.Owner,
		Kit:           a.Kit.Clone(),
		NumberOfCasts: a.NumberOfCasts,
	}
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

// Clone implements cardinal's fast-path cloner.
func (d DoT) Clone() DoT {
	d.Kit = d.Kit.Clone()
	return d
}

// Buff is an active stat modifier entity pointing at Target.
// Uses ExpiresAtTick (or Infinite) instead of wall-clock UnixMillis + BuffClock singleton.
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

// MeleeHistory tracks which targets a player's current melee swing already hit (deduplication).
type MeleeHistory struct {
	Sequence uint32
	Index    uint32
	Targets  []cardinal.Entity
}

// Clone implements cardinal's fast-path cloner.
func (m MeleeHistory) Clone() MeleeHistory {
	return MeleeHistory{
		Sequence: m.Sequence,
		Index:    m.Index,
		Targets:  slices.Clone(m.Targets),
	}
}

// --- Singletons (persistent state surviving ticks and pauses) ---

// HookContext carries runtime context through the hook execution pipeline.
type HookContext struct {
	Caster          cardinal.Entity
	Target          cardinal.Entity
	CasterPos       Position
	TargetPos       Position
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
	Hooks  []DelayedHook
	Deaths []DelayedDeath
}

// Clone implements cardinal's fast-path cloner.
func (q DelayedQueue) Clone() DelayedQueue {
	return DelayedQueue{
		Hooks:  slices.Clone(q.Hooks),
		Deaths: slices.Clone(q.Deaths),
	}
}

// HealthIntent asks PlayerHealthSystem to apply DeltaHP to Player.
// Persists across pauses (replacing Rampage's pkg/queue[HealthIntent]).
type HealthIntent struct {
	Player  cardinal.Entity
	DeltaHP int
}

// HealthIntents is the persistent singleton queue consumed by PlayerHealthSystem.
type HealthIntents struct {
	Items []HealthIntent
}

// Clone implements cardinal's fast-path cloner.
func (h HealthIntents) Clone() HealthIntents {
	return HealthIntents{Items: slices.Clone(h.Items)}
}

// ContactHit records when Enemy last dealt contact damage to Player.
type ContactHit struct {
	Player cardinal.Entity
	Enemy  cardinal.Entity
	Tick   cardinal.TickNum
}

// ContactCooldowns is the persistent singleton tracking per-(player, enemy) contact cooldowns.
type ContactCooldowns struct {
	Hits []ContactHit
}

// Clone implements cardinal's fast-path cloner.
func (c ContactCooldowns) Clone() ContactCooldowns {
	return ContactCooldowns{Hits: slices.Clone(c.Hits)}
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
	ManualAttack    bool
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

// MeleeContactSignal triggers MeleeContactSystem for a player's melee strike sweep.
type MeleeContactSignal struct {
	Owner    cardinal.Entity
	Sequence uint32
	Index    uint32
	Origin   Position
	Reach    float64
	Kit      AbilityKit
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
