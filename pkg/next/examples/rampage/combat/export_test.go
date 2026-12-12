package combat

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// The unexported helpers the tests ported from Rampage call, under the names Rampage's own
// export_test.go and white-box tests use where there is one.

// IsFullStrengthAoEHit exposes isFullStrengthAoEHit.
func IsFullStrengthAoEHit(ctx HookContext) bool { return isFullStrengthAoEHit(ctx) }

// SplitEffectiveDamage exposes splitEffectiveDamage.
func SplitEffectiveDamage(actualDamage, targetHPBefore int) (int, int) {
	return splitEffectiveDamage(actualDamage, targetHPBefore)
}

// ResolveHookRawDamage exposes resolveHookRawDamage for a hook whose caster is not known, which is
// what Rampage's ResolveHookRawDamage computes when it is given no owner search.
func ResolveHookRawDamage(ctx HookContext) (float32, float32, float32) {
	return resolveHookRawDamage(ctx, hookOwner{})
}

// ResolveHookRawDamageFor exposes resolveHookRawDamage for a caster with the given Power and
// outgoing-damage multiplier.
func ResolveHookRawDamageFor(ctx HookContext, power, attackMult float32) (float32, float32, float32) {
	return resolveHookRawDamage(ctx, hookOwner{power: power, hasStats: true, attackMult: attackMult})
}

// ScaleDoTDamage exposes scaleDoTDamage.
func ScaleDoTDamage(perTick, multiplier float32) float32 { return scaleDoTDamage(perTick, multiplier) }

// ShouldRefreshMatchingBuff exposes shouldRefreshMatchingBuff.
func ShouldRefreshMatchingBuff(existingRemaining, newRemaining float64) bool {
	return shouldRefreshMatchingBuff(existingRemaining, newRemaining)
}

// RemainingDurationSeconds exposes remainingDurationSeconds.
func RemainingDurationSeconds(buff Buff, tick cardinal.TickNum) float64 {
	return remainingDurationSeconds(buff, tick)
}

// BuffRemainingSeconds exposes buffRemainingSeconds.
func BuffRemainingSeconds(durationSec float32, elapsedMs uint64) float64 {
	return buffRemainingSeconds(durationSec, elapsedMs)
}

// BuffLifetimeTicks exposes buffLifetimeTicks.
func BuffLifetimeTicks(sec float32) cardinal.TickNum { return buffLifetimeTicks(sec) }

// DelayTicks exposes delayTicks.
func DelayTicks(sec float32) cardinal.TickNum { return delayTicks(sec) }

// DamageKindAllows exposes damageKindAllows.
func DamageKindAllows(onlyKind string, evt ApplyDamageSignal) bool {
	return damageKindAllows(onlyKind, evt)
}

// EntityTypeListed exposes entityTypeListed.
func EntityTypeListed(list, entityType string) bool { return entityTypeListed(list, entityType) }

// CanonicalStatusKind exposes canonicalStatusKind.
func CanonicalStatusKind(statusKind string) string { return canonicalStatusKind(statusKind) }

// NextStatusEffectID exposes nextStatusEffectID.
func NextStatusEffectID(tick cardinal.TickNum, site, kind string, target cardinal.Entity, seq *int) string {
	return nextStatusEffectID(tick, site, kind, target, seq)
}

// InflictTargetAllowed exposes inflictTargetAllowed.
func InflictTargetAllowed(isPlayer bool, targetEntity, senderEntity cardinal.Entity) bool {
	return inflictTargetAllowed(isPlayer, targetEntity, senderEntity)
}

// MaxDelayedEventTTLTicks is how long an entry may wait on the delayed queue.
const MaxDelayedEventTTLTicks = maxDelayedEventTTLTicks

// ScheduleHook exposes scheduleHook: Rampage's ScheduleHook, on a queue the caller holds.
func ScheduleHook(q *DelayedQueue, tick cardinal.TickNum, delay float32, ctx HookContext) {
	scheduleHook(q, tick, delay, ctx)
}

// EnqueuePostDamageHook exposes enqueuePostDamageHook: Rampage's EnqueuePostDamageHook.
func EnqueuePostDamageHook(q *DelayedQueue, tick cardinal.TickNum, ctx HookContext) {
	enqueuePostDamageHook(q, tick, ctx)
}

// ScheduleEnemyDeath exposes scheduleEnemyDeath: Rampage's ScheduleEnemyDeath.
func ScheduleEnemyDeath(q *DelayedQueue, tick cardinal.TickNum, delay float32, death EnemyDeath) {
	scheduleEnemyDeath(q, tick, delay, death)
}

// DotParams is dotParams with fields a test can set: what an apply_dot hook resolved to.
type DotParams struct {
	FinalDamagePT   int
	TickInterval    float32
	Duration        float32
	SourceAbilityID string
	Crit            CritConfig
}

// RefreshDoTFields exposes refreshDoTFields.
func RefreshDoTFields(existing *DoT, params DotParams) {
	refreshDoTFields(existing, dotParams{
		finalDamagePT:   params.FinalDamagePT,
		tickInterval:    params.TickInterval,
		duration:        params.Duration,
		sourceAbilityID: params.SourceAbilityID,
		crit:            params.Crit,
	})
}

// SendCooldownReduced exposes sendCooldownReduced.
func SendCooldownReduced(rt *AbilityRuntime, abilityID string) (AbilityCooldownReduced, bool) {
	return sendCooldownReduced(rt, abilityID)
}

// DamageKindDoT is the onlyDamageKind value for damage-over-time ticks.
const DamageKindDoT = damageKindDoT

// StackApplicationFromHook exposes stackApplicationFromHook.
func StackApplicationFromHook(ctx HookContext) (StackApplication, bool) {
	return stackApplicationFromHook(ctx)
}

// ConsumeStacksFromHook exposes consumeStacksFromHook.
func ConsumeStacksFromHook(stacks *StackState, ctx HookContext, tick cardinal.TickNum) (string, cardinal.Entity, int) {
	return consumeStacksFromHook(stacks, ctx, tick)
}

// StackPayoffHooks exposes stackPayoffHooks.
func StackPayoffHooks(hooks cardinal.List[HookSpec], key string) []HookSpec {
	return stackPayoffHooks(hooks, key)
}

// IsDispatchableHookKind exposes HookKind.dispatched: whether the executor routes a hook of kind k
// to a handler, which is what Rampage's IsDispatchableHookName answers for a hook name.
func IsDispatchableHookKind(k HookKind) bool { return k.dispatched() }

// ScalingStats are the stats of a hook's owner that a scaling rule may read.
type ScalingStats struct {
	Power, OffensivePotency, SupportivePotency, Focus float32
	PlayerLevel                                       int
}

// ApplyScalingRule exposes applyScalingRule: Rampage's scaling.ApplyRule.
func ApplyScalingRule(value float32, rule ScalingRule, stats ScalingStats) (float32, bool) {
	return applyScalingRule(value, rule, scalingContext{
		power:             stats.Power,
		offensivePotency:  stats.OffensivePotency,
		supportivePotency: stats.SupportivePotency,
		focus:             stats.Focus,
		playerLevel:       stats.PlayerLevel,
	})
}
