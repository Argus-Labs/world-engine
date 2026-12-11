package combat

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// Stat-scaling baselines mirrored from Rampage's stat_scaling.go.
const (
	PowerForBaseDamage   float32 = 100.0
	PotencyForBaseEffect float32 = 100.0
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

// SecondsToTicks converts a duration in seconds to whole ticks (minimum 1 for positive durations).
func SecondsToTicks(sec float32) uint32 {
	if sec <= 0 {
		return 0
	}

	ticks := uint32(math.Round(float64(sec) * float64(ServerTickRateHz)))
	if ticks == 0 {
		return 1
	}

	return ticks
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

// DoTEffectID builds the deterministic client EffectID for a DoT status effect.
func DoTEffectID(tag, statusKind string, dotEntity cardinal.Entity) string {
	if tag != "" {
		return fmt.Sprintf("%s_%d", tag, uint64(dotEntity))
	}

	return fmt.Sprintf("%s_%d", statusKind, uint64(dotEntity))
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

func isFullStrengthAoEHit(ctx HookContext) bool {
	return ctx.AoEFalloff <= 0 || ctx.AoEFalloff >= aoeFalloffNone
}

func resolveHookRawDamage(
	ctx HookContext,
	stats cardinal.Read[Stats],
	buffs cardinal.Read[BuffList],
) float32 {
	kinetic := defaultOne(ctx.KineticMult)
	effect := defaultOne(ctx.OnHitEffectMult)
	falloff := defaultOne(ctx.AoEFalloff)

	if ctx.UseProjBudget {
		return ctx.ProjBudget * effect * falloff
	}

	baseDamage := ctx.Spec.Damage
	if baseDamage == 0 {
		baseDamage = 10.0
	}

	damage := baseDamage

	if ctx.Spec.ModifierAmount != 0 {
		if cs, ok := stats.Get(ctx.Caster); ok {
			damage += ctx.Spec.ModifierAmount * statBonusFraction(cs.Power, PowerForBaseDamage)
		}
	}

	damage *= defaultOne(ctx.Spec.DamageMultiplier)
	if bl, ok := buffs.Get(ctx.Caster); ok {
		damage *= float32(bl.AttackDamageMultiplier())
	}

	damage *= defaultOne(ctx.DamageMult)
	damage *= kinetic * effect * falloff

	if ctx.Spec.RoundDamage || ctx.Trigger == TriggerOnMeleeHit {
		damage = float32(math.Round(float64(damage)))
	}

	return damage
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
