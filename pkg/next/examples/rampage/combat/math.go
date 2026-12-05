package combat

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/detmath"
)

// The stat baselines of Rampage's hook_utils.go: the Power, and the offensive or supportive potency,
// at which a hook deals exactly what it authors. An owner above the baseline adds the hook's stat
// term in proportion; one at or below it adds nothing.
const (
	PowerForBaseDamage   float32 = 500
	PotencyForBaseEffect float32 = 500
	aoeFalloffNone       float32 = 1.0
)

// SplitMix64 mixing constants mirrored verbatim from Rampage's shards/gameplay/system/rng.go.
const (
	splitMix64Gamma  = 0x9E3779B97F4A7C15
	splitMix64Mix1   = 0xBF58476D1CE4E5B9
	splitMix64Mix2   = 0x94D049BB133111EB
	float32RollBits  = 24
	float32RollShift = 64 - float32RollBits
)

// SplitMix64 applies the splitmix64 finalizer to seed.
func SplitMix64(seed uint64) uint64 {
	z := seed + splitMix64Gamma
	z = (z ^ (z >> 30)) * splitMix64Mix1
	z = (z ^ (z >> 27)) * splitMix64Mix2

	return z ^ (z >> 31)
}

// MixSeed folds value into seed with full 64-bit avalanche.
func MixSeed(seed, value uint64) uint64 {
	return SplitMix64(seed ^ (value * splitMix64Gamma))
}

// UnitFloat32FromSeed maps seed uniformly onto [0, 1) using the top 24 bits.
func UnitFloat32FromSeed(seed uint64) float32 {
	return float32(SplitMix64(seed)>>float32RollShift) / float32(1<<float32RollBits)
}

// CeilPositive rounds v > 0 up to the nearest integer, or returns 0.
func CeilPositive(v float64) int {
	if v <= 0 {
		return 0
	}

	return int(math.Ceil(v - 1e-9))
}

// CeilPositiveAtLeast1 rounds v up with a minimum of 1.
func CeilPositiveAtLeast1(v float64) int {
	n := CeilPositive(v)
	if n < 1 {
		return 1
	}

	return n
}

// CeilMagnitude rounds |v| away from zero while preserving sign.
func CeilMagnitude(v float64) int {
	if v == 0 {
		return 0
	}

	if v > 0 {
		return int(math.Ceil(v - 1e-9))
	}

	return -int(math.Ceil(-v - 1e-9))
}

// DamageAfterResistance applies percentage resistance and rounds up.
func DamageAfterResistance(rawDamage, resistance float32) int {
	if rawDamage <= 0 {
		return 0
	}

	adjusted := float64(rawDamage) * (1.0 - float64(resistance)/100.0)

	return CeilPositive(adjusted)
}

// HealAfterModifier applies heal bonus percent to negative damage and rounds away from zero.
func HealAfterModifier(rawHeal, healBuffMod float32) int {
	if rawHeal >= 0 {
		return 0
	}

	magnitude := float64(-rawHeal) * (1.0 + float64(healBuffMod)/100.0)

	return -CeilPositive(magnitude)
}

func calculateDamage(damage, resistance float32) int {
	if damage < 0 {
		return HealAfterModifier(damage, 0)
	}

	return DamageAfterResistance(damage, resistance)
}

func splitEffectiveDamage(actualDamage, targetHPBefore int) (int, int) {
	if actualDamage <= 0 || targetHPBefore < 0 || actualDamage <= targetHPBefore {
		return actualDamage, 0
	}

	return targetHPBefore, actualDamage - targetHPBefore
}

// SecondsToTicks converts a duration in seconds to whole ticks, rounding down as Rampage's
// SecondsToTicks does, with a minimum of 1 for a positive duration.
func SecondsToTicks(sec float32) uint32 {
	if sec <= 0 {
		return 0
	}

	ticks := detmath.ToUint32(float64(sec * float32(ServerTickRateHz)))
	if ticks == 0 {
		return 1
	}

	return ticks
}

// maxTimedTicks bounds every tick count computed from a duration in seconds, so that a deadline, the
// current tick plus the count, cannot wrap however large the duration a hook carries. It is some
// 1,700 years of ticks: a status that long never ends in practice, which is what Rampage's
// arithmetic gives for such a duration where it is defined at all.
const maxTimedTicks cardinal.TickNum = 1 << 40

// wholeTicks is the number of whole ticks in sec seconds, rounded down and with no minimum. It is
// what Rampage computes for the lifetime of a stun and of a rend mark. sec must not be negative.
func wholeTicks(sec float32) cardinal.TickNum {
	return min(cardinal.TickNum(detmath.ToUint64(float64(sec*float32(ServerTickRateHz)))), maxTimedTicks)
}

// tickMillis is the length of one tick in milliseconds.
const tickMillis = 1000 / ServerTickRateHz

// delayTicks is the number of ticks a hook delayed by sec seconds waits. Rampage stamps a delayed
// event in whole milliseconds and runs it on the first tick at or past its stamp.
func delayTicks(sec float32) cardinal.TickNum {
	if sec <= 0 {
		return 0
	}

	ms := detmath.ToUint64(float64(sec * 1000))

	ticks := cardinal.TickNum(ms / tickMillis)
	if ms%tickMillis != 0 {
		ticks++
	}

	return min(ticks, maxTimedTicks)
}

// millisSeconds is ms milliseconds in seconds, computed the way Rampage computes a buff's elapsed
// time from its millisecond clock.
func millisSeconds(ms uint64) float64 {
	return float64(ms) / 1000.0
}

// tickSeconds is the time n ticks take, in seconds.
func tickSeconds(n cardinal.TickNum) float64 {
	return millisSeconds(uint64(n) * tickMillis)
}

// buffRemainingSeconds is the time a buff of durationSec seconds has left elapsedMs milliseconds
// after it began, never below 0. It reaches 0 exactly when the buff expires.
func buffRemainingSeconds(durationSec float32, elapsedMs uint64) float64 {
	remaining := float64(durationSec) - millisSeconds(elapsedMs)
	if remaining < 0 {
		return 0
	}

	return remaining
}

// buffLifetimeTicks is the number of ticks a buff of sec seconds lasts. Rampage's buff clock moves
// 50 ms a tick and a buff ends on the first tick where its elapsed seconds reach its duration, so a
// duration that is not a whole number of ticks lasts until the tick after it.
func buffLifetimeTicks(sec float32) cardinal.TickNum {
	if sec <= 0 {
		return 0
	}

	// A duration that is not a number never compares as reached, so the buff never ends; one too
	// long to count ends no sooner.
	want := float64(sec)
	if math.IsNaN(want) || want >= float64(maxTimedTicks)/ServerTickRateHz {
		return maxTimedTicks
	}

	n := cardinal.TickNum(detmath.ToUint64(want * ServerTickRateHz))

	for n > 0 && tickSeconds(n-1) >= want {
		n--
	}

	for tickSeconds(n) < want {
		n++
	}

	return n
}

// remainingDurationSeconds is the time buff has left at tick: +Inf for an infinite buff, else its
// duration less the time since it started, never below 0.
func remainingDurationSeconds(buff Buff, tick cardinal.TickNum) float64 {
	if buff.Infinite {
		return math.Inf(1)
	}

	// The ticks since the buff began: its lifetime less the ticks it still has. A pause moves the
	// expiry tick, and with it the start.
	var elapsed cardinal.TickNum
	if lifetime := buffLifetimeTicks(buff.DurationSec); tick+lifetime > buff.ExpiresAtTick {
		elapsed = tick + lifetime - buff.ExpiresAtTick
	}

	return buffRemainingSeconds(buff.DurationSec, uint64(elapsed)*tickMillis)
}

// shouldRefreshMatchingBuff reports whether a buff that duplicates one already on the target
// replaces its timer: only when it would last longer.
func shouldRefreshMatchingBuff(existingRemaining, newRemaining float64) bool {
	return newRemaining > existingRemaining
}

// CriticalStrikeResult is the outcome of one crit roll.
type CriticalStrikeResult struct {
	Damage float32
	Tiers  int
	IsCrit bool
}

// ResolveCriticalStrike rolls critical strike tiers deterministically from (tick, caster, target, sourceDoT).
func ResolveCriticalStrike(tick cardinal.TickNum, evt ApplyDamageSignal) CriticalStrikeResult {
	if !critEligible(evt) {
		return CriticalStrikeResult{Damage: evt.Damage}
	}

	tiers := critTiers(tick, evt)
	if tiers <= 0 {
		return CriticalStrikeResult{Damage: evt.Damage}
	}

	return CriticalStrikeResult{
		Damage: evt.Damage * critAmplification(evt.Crit.Multiplier, tiers),
		Tiers:  tiers,
		IsCrit: true,
	}
}

func critEligible(evt ApplyDamageSignal) bool {
	if evt.Damage == 0 {
		return false
	}

	if !isFinite(evt.Crit.Chance) || !isFinite(evt.Crit.Multiplier) {
		return false
	}

	if evt.Crit.Chance <= 0 || evt.Crit.Multiplier <= 1 {
		return false
	}

	if evt.IsHealing && !evt.Crit.HealingCanCrit {
		return false
	}

	if evt.IsDoT && !evt.Crit.DotsCanCrit {
		return false
	}

	return true
}

func critTiers(tick cardinal.TickNum, evt ApplyDamageSignal) int {
	guaranteed := int(evt.Crit.Chance)

	fraction := evt.Crit.Chance - float32(guaranteed)
	if fraction <= 0 {
		return guaranteed
	}

	seed := MixSeed(MixSeed(uint64(tick), uint64(evt.Caster)), uint64(evt.Target))
	seed = MixSeed(seed, uint64(evt.SourceDoT))

	if UnitFloat32FromSeed(seed) < fraction {
		return guaranteed + 1
	}

	return guaranteed
}

func critAmplification(multiplier float32, tiers int) float32 {
	return 1 + float32(tiers)*(multiplier-1)
}

func isFinite(v float32) bool {
	return !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0)
}

// DeriveStatusKindFromBuffType maps a BuffType and signed modifier to its canonical StatusKind.
func DeriveStatusKindFromBuffType(buffType string, modifierAmount float32) string {
	switch buffType {
	case BuffTypeMovementSpeed:
		if modifierAmount < 0 {
			return StatusKindSlowed
		}

		if modifierAmount > 0 {
			return StatusKindSpeedBoost
		}

		return buffType
	case BuffTypeDamage, BuffTypeStackingDamage:
		if modifierAmount < 0 {
			return StatusKindAttackDebuff
		}

		if modifierAmount > 0 {
			return StatusKindAttackBuff
		}

		return buffType
	}

	return buffType
}

// DoTEffectID builds the client EffectID of a DoT's status effect, the same for the applied and the
// removed event. A DoT with a tag is named by the tag alone, so two DoTs under one tag share an ID;
// a DoT without one is named by its status kind and its entity (Rampage's
// system/dot_status_effect.go:19).
func DoTEffectID(tag, statusKind string, dotEntity cardinal.Entity) string {
	if tag != "" {
		return tag
	}

	return fmt.Sprintf("%s_%d", statusKind, uint64(dotEntity))
}

// nextStatusEffectID names a status effect a system applies to target at tick, as Rampage's
// NextStatusEffectID does: "se_<tick>_<target>_<site>_<kind>_<seq>". site keeps two systems'
// counters apart and seq, which it advances, keeps two applications of one kind to one target in
// one tick apart. A replay of the tick names the effect the same way.
func nextStatusEffectID(tick cardinal.TickNum, site, kind string, target cardinal.Entity, seq *int) string {
	*seq++

	return fmt.Sprintf("se_%d_%d_%s_%s_%d", uint64(tick), uint64(target), site, kind, *seq)
}

func buildBuffIdentityTag(target cardinal.Entity, buffType string, modifierAmount float32) string {
	kind := DeriveStatusKindFromBuffType(buffType, modifierAmount)
	absMod := float32(math.Abs(float64(modifierAmount)))
	modStr := strconv.FormatFloat(float64(absMod), 'f', -1, 32)

	return fmt.Sprintf("%s_%d_%s", kind, uint64(target), modStr)
}

func statBonusFraction(stat, baseline float32) float32 {
	if baseline <= 0 || stat <= baseline {
		return 0
	}

	return (stat - baseline) / baseline
}

// carriedKit is the kit a damage event or a DoT carries for the hooks a kill or a crit runs later.
// Only those hooks read the ability's scaling rules, so a kit with neither trigger carries none:
// Rampage's kill trigger is empty for such an ability (CloneKillTriggerSnapshot).
func carriedKit(kit AbilityKit) AbilityKit {
	if kit.OnKill.Len() == 0 && kit.OnCrit.Len() == 0 {
		kit.Scaling.Reset()
	}

	return kit
}

func isFullStrengthAoEHit(ctx HookContext) bool {
	return ctx.AoEFalloff <= 0 || ctx.AoEFalloff >= aoeFalloffNone
}

// hookOwner is what a damage hook reads of its caster: its Power, when it has Stats, and the
// outgoing-damage multiplier of its buffs, 1 when it has none.
type hookOwner struct {
	power      float32
	hasStats   bool
	attackMult float32
}

// resolveHookRawDamage returns an apply_damage hook's base damage, the raw damage it deals before
// crits and resistance, and its Power coefficient. owner is the zero value when the caster is not
// known, which leaves the base damage unscaled.
func resolveHookRawDamage(ctx HookContext, owner hookOwner) (float32, float32, float32) {
	kinetic := defaultOne(ctx.KineticMult)
	effect := defaultOne(ctx.OnHitEffectMult)
	falloff := defaultOne(ctx.AoEFalloff)

	if ctx.UseProjBudget {
		budget := ctx.ProjBudget * effect * falloff

		return budget, budget, 0
	}

	// A hook that leaves its damage out deals 10.
	baseDamage := ctx.Spec.Damage
	if baseDamage == 0 {
		baseDamage = 10.0
	}

	damage := baseDamage
	if ctx.Spec.ModifierAmount != 0 && owner.hasStats {
		damage += ctx.Spec.ModifierAmount * statBonusFraction(owner.power, PowerForBaseDamage)
	}

	damage *= defaultOne(ctx.Spec.DamageMultiplier)
	if owner.attackMult != 0 {
		damage *= owner.attackMult
	}

	if ctx.DamageMult != 0 {
		damage *= ctx.DamageMult
	}

	// One factor at a time, in Rampage's order: the product of the three, taken first, rounds
	// differently.
	damage *= kinetic
	damage *= effect
	damage *= falloff

	if ctx.Spec.RoundDamage {
		damage = float32(math.Round(float64(damage)))
	}

	return baseDamage, damage, ctx.Spec.ModifierAmount
}

// scaleDoTDamage scales a DoT's damage per tick by multiplier, which counts only when it is
// positive and not 1.
func scaleDoTDamage(perTick, multiplier float32) float32 {
	if multiplier <= 0 || multiplier == 1 {
		return perTick
	}

	return perTick * multiplier
}

func defaultOne(v float32) float32 {
	if v <= 0 {
		return 1.0
	}

	return v
}

func canonicalStatusKind(statusKind string) string {
	switch strings.ToLower(strings.TrimSpace(statusKind)) {
	case "":
		return ""
	case "stun":
		return StatusKindStunned
	case "slow", "freeze", "frozen":
		return StatusKindSlowed
	default:
		return strings.ToLower(strings.TrimSpace(statusKind))
	}
}

func entityTypeListed(list, entityType string) bool {
	for list != "" {
		item, rest, _ := strings.Cut(list, ",")
		if strings.TrimSpace(item) == entityType {
			return true
		}

		list = rest
	}

	return false
}
