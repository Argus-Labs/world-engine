package combat

import (
	"math"
	"strings"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// Operations and stats of a ScalingRule, as Rampage's ability data writes them.
const (
	ScalingOperationAdd      = "add"
	ScalingOperationMultiply = "multiply"

	ScalingStatPower             = "power"
	ScalingStatOffensivePotency  = "offensive_potency"
	ScalingStatSupportivePotency = "supportive_potency"
	ScalingStatFocus             = "focus"
	ScalingStatPlayerLevel       = "player_level"
	ScalingStatEliteKills        = "elite_kills"
)

// ScalingRule rescales one parameter of every hook of an ability that carries the rule's tag, from
// a stat of the hook's owner. It mirrors Rampage's StatScalingRule: the parameter grows by
// (stat - Baseline) * PerPoint, added to it or multiplied into it.
type ScalingRule struct {
	Tag       string  // the hook tag the rule applies to
	Stat      string  // the owner's stat it reads
	Target    string  // the hook parameter it rescales, by its authored name
	Operation string  // ScalingOperationAdd or ScalingOperationMultiply
	Baseline  float32 // the stat value at which the parameter keeps its authored value
	PerPoint  float32 // what one point of the stat above the baseline is worth
	RoundUp   bool    // round the result away from zero to a whole number
	Min       float32 // lower bound, when HasMin
	Max       float32 // upper bound, when HasMax
	HasMin    bool
	HasMax    bool
}

// scalingContext is what a scaling rule may read of a hook's owner. Rampage's context also has the
// owner's health, which the hook executor never fills in, so a rule on it does not apply there.
type scalingContext struct {
	power             float32
	offensivePotency  float32
	supportivePotency float32
	focus             float32
	playerLevel       int
}

// stat returns the value of the stat a rule names. The names a rule may use are the canonical ones
// and the aliases Rampage accepts, in any case and with spaces around them.
func (c scalingContext) stat(name string) (float32, bool) {
	switch name {
	case ScalingStatPower:
		return c.power, true
	case ScalingStatOffensivePotency, "offensivepotency", "infusion", "potency":
		return c.offensivePotency, true
	case ScalingStatSupportivePotency, "supportivepotency", "grit":
		return c.supportivePotency, true
	case ScalingStatFocus:
		return c.focus, true
	case ScalingStatPlayerLevel, "playerlevel", "level":
		return float32(c.playerLevel), true
	case ScalingStatEliteKills, "elitekills":
		// Elite kills are counted for a rule only where Rampage folds upgrades, not here.
		return 0, true
	}

	if normalized := normalizeScalingName(name); normalized != name {
		return c.stat(normalized)
	}

	return 0, false
}

func normalizeScalingName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// applyScalingRule returns value rescaled by rule for an owner with the stats in sc, and whether
// the rule applied. It is Rampage's scaling.ApplyRule.
func applyScalingRule(value float32, rule ScalingRule, sc scalingContext) (float32, bool) {
	stat, ok := sc.stat(rule.Stat)
	if !ok || !isFinite(value) || !isFinite(stat) {
		return value, false
	}

	delta := stat - rule.Baseline
	result := value

	// Each product is rounded to float32 before it meets the add, so that no architecture fuses the
	// two into one instruction and rounds once where the others round twice.
	switch normalizeScalingName(rule.Operation) {
	case ScalingOperationAdd:
		result += float32(delta * rule.PerPoint)
	case ScalingOperationMultiply:
		result *= 1 + float32(delta*rule.PerPoint)
	default:
		return value, false
	}

	if !isFinite(result) {
		return value, false
	}

	if rule.RoundUp {
		result = roundMagnitudeUp(result)
	}

	if rule.HasMin && result < rule.Min {
		result = rule.Min
	}

	if rule.HasMax && result > rule.Max {
		result = rule.Max
	}

	return result, true
}

// roundMagnitudeUp rounds value away from zero to a whole number, forgiving a float error of a
// millionth.
func roundMagnitudeUp(value float32) float32 {
	const epsilon = 1e-6

	if value > 0 {
		return float32(math.Ceil(float64(value) - epsilon))
	}

	if value < 0 {
		return -float32(math.Ceil(float64(-value) - epsilon))
	}

	return 0
}

// scalingField returns the field of spec that holds the parameter a rule names by its authored
// name, or nil when a hook of spec's kind has no such parameter.
func scalingField(spec *HookSpec, target string) *float32 {
	switch target {
	case "damage":
		// An apply_dot hook keeps its damage per tick in Damage and has no damage parameter.
		if spec.Kind != HookApplyDot {
			return &spec.Damage
		}
	case "damagePerTick":
		if spec.Kind == HookApplyDot {
			return &spec.Damage
		}
	case "powerModifier", "modifierAmount", "parameterModifier":
		return &spec.ModifierAmount
	case "damageMultiplier":
		return &spec.DamageMultiplier
	case "damageFalloffMultiplier":
		return &spec.DamageFalloff
	case "duration":
		return &spec.DurationSec
	case "tickInterval":
		return &spec.TickIntervalSec
	case "potency":
		return &spec.Potency
	case "preExecuteDelay":
		return &spec.PreExecuteDelaySec
	case "returnMarkAmplifier":
		return &spec.ReturnMarkAmplifier
	case "slowPerStep":
		return &spec.SlowPerStep
	}

	return nil
}

// authorsScalingTarget reports whether the hook authored the parameter a rule names. Rampage
// rescales a parameter only when the hook has it; a typed HookSpec cannot tell a parameter left
// out from one written as 0, so a field holding 0 counts as left out.
func authorsScalingTarget(authored *HookSpec, target string) bool {
	field := scalingField(authored, target)

	return field != nil && *field != 0
}

// hasTagFold reports whether tags holds target, comparing as Rampage does: exactly, or else
// without regard to case and surrounding spaces.
func hasTagFold(tags cardinal.List[string], target string) bool {
	for tag := range tags.Values() {
		if tag == target || strings.EqualFold(strings.TrimSpace(tag), strings.TrimSpace(target)) {
			return true
		}
	}

	return false
}

// hasApplicableScalingRule reports whether any rule of the hook's ability reaches a parameter the
// hook has. It keeps the owner lookups away from hooks no rule touches.
func hasApplicableScalingRule(ctx *HookContext) bool {
	for rule := range ctx.Kit.Scaling.Values() {
		if hasTagFold(ctx.Spec.Tags, rule.Tag) && authorsScalingTarget(&ctx.Spec, rule.Target) {
			return true
		}
	}

	return false
}

// scaleHookParameters rescales the tagged parameters of ctx's hook by the rules of its ability,
// each rule in turn on the result of the one before. ctx is the caller's own copy, so neither the
// kit the hook was read from nor the ability instance changes. It is Rampage's ScaleHookParameters.
func scaleHookParameters(ctx *HookContext, sc scalingContext) {
	// Which parameters the hook has is settled before any rule changes one.
	authored := ctx.Spec

	for rule := range ctx.Kit.Scaling.Values() {
		if !hasTagFold(ctx.Spec.Tags, rule.Tag) || !authorsScalingTarget(&authored, rule.Target) {
			continue
		}

		field := scalingField(&ctx.Spec, rule.Target)

		if resolved, applied := applyScalingRule(*field, rule, sc); applied {
			*field = resolved
		}
	}
}
