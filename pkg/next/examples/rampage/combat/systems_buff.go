package combat

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

const (
	modifierEpsilon          float64 = 0.0001
	maxSlowDebuffClamp       float32 = -0.95
	statusBuffPrefixSlowed           = "status_slowed_"
	statusBuffPrefixAtkDebuf         = "status_attack_debuff_"
)

// BuffManagerSystem expires buff entities (using tick-based deadlines instead of BuffClock),
// cleans up buffs whose target lost its Health, recomputes BuffList folds, and broadcasts expiry.
//
// Its one pass over the Buff table is the expiry check every buff needs every tick. What it no
// longer does is scan the table again for each target that lost a buff: recomputeBuffList reads
// the target's children.
type BuffManagerSystem struct {
	Phase        cardinal.ReadSingleton[GamePhase]
	Health       cardinal.Read[Health]
	Buffs        cardinal.Write[Buff]
	BuffLists    cardinal.Write[BuffList]
	World        cardinal.Entities
	SpeedEvents  cardinal.Emit[SpeedBoostApplied]
	StatusEvents cardinal.Emit[StatusEffectRemoved]
}

type expiredBuffTarget struct {
	target     cardinal.Entity
	buffTypes  []string
	statusInfo []expiredBuffStatus
}

type expiredBuffStatus struct {
	tag  string
	kind string
}

// Run delays timed buffs on pause, or expires due buffs and recomputes target BuffLists.
func (s BuffManagerSystem) Run(t cardinal.Tick) {
	if s.Phase.Get().Paused {
		s.delayTimedBuffs()
		return
	}

	affected := s.collectExpired(t.Number)
	s.recomputeAndEmit(affected)
}

func (s BuffManagerSystem) delayTimedBuffs() {
	for e, b := range s.Buffs.All() {
		if !b.Infinite {
			s.Buffs.Mut(e).ExpiresAtTick++
		}
	}
}

func (s BuffManagerSystem) collectExpired(tick cardinal.TickNum) []expiredBuffTarget {
	var affected []expiredBuffTarget

	for e, b := range s.Buffs.All() {
		if !s.Health.Has(b.Target) {
			s.World.Destroy(e)
			continue
		}

		if b.Infinite || tick < b.ExpiresAtTick {
			continue
		}

		slot := findOrAppendAffected(&affected, b.Target)
		if !slices.Contains(slot.buffTypes, b.BuffType) {
			slot.buffTypes = append(slot.buffTypes, b.BuffType)
		}

		if kind := DeriveStatusKindFromBuffType(b.BuffType, b.ModifierAmount); kind != "" && b.Tag != "" {
			slot.statusInfo = append(slot.statusInfo, expiredBuffStatus{tag: b.Tag, kind: kind})
		}

		// Tombstoned immediately: recomputeBuffList below will not see e!
		s.World.Destroy(e)
	}

	return affected
}

func (s BuffManagerSystem) recomputeAndEmit(affected []expiredBuffTarget) {
	for i := range affected {
		target := affected[i].target
		if !s.Health.Has(target) {
			continue
		}

		bl := recomputeBuffList(s.Buffs.Read, s.BuffLists, target)

		for _, bt := range affected[i].buffTypes {
			if bt == BuffTypeMovementSpeed {
				s.SpeedEvents.Send(SpeedBoostApplied{
					Target:         target,
					ModifierAmount: bl.MovementSpeedModifierSum,
					TotalModifier:  bl.MovementSpeedModifierSum,
				})
			}
		}

		for _, info := range affected[i].statusInfo {
			s.StatusEvents.Send(StatusEffectRemoved{
				EffectID:   info.tag,
				Target:     target,
				StatusKind: info.kind,
			})
		}
	}
}

func findOrAppendAffected(affected *[]expiredBuffTarget, target cardinal.Entity) *expiredBuffTarget {
	for i := range *affected {
		if (*affected)[i].target == target {
			return &(*affected)[i]
		}
	}

	*affected = append(*affected, expiredBuffTarget{target: target})

	return &(*affected)[len(*affected)-1]
}

// recomputeBuffList folds target's buffs into its BuffList. A buff is a child entity of its
// target, so the fold reads the target's children, oldest first, and costs nothing in the size of
// the Buff table.
func recomputeBuffList(
	buffs cardinal.Read[Buff],
	buffLists cardinal.Write[BuffList],
	target cardinal.Entity,
) BuffList {
	bl := SumBuffs(func(yield func(Buff) bool) {
		for _, b := range buffs.Of(target) {
			if !yield(b) {
				return
			}
		}
	})

	if bl == (BuffList{}) {
		buffLists.Delete(target)
	} else {
		buffLists.Set(target, bl)
	}

	return bl
}

// ApplyStatBoostHookSystem applies buffs/debuffs with duration-aware merging, rend/wildcard slow
// scaling, BuffTypeStackingDamage per-source stacking, and no-op event suppression.
type ApplyStatBoostHookSystem struct {
	Hooks       cardinal.Recv[DispatchedHookSignal]
	Health      cardinal.Read[Health]
	Wildcards   cardinal.Read[PlayerWildcards]
	Buffs       cardinal.Write[Buff]
	BuffLists   cardinal.Write[BuffList]
	World       cardinal.Entities
	SpeedEvents cardinal.Emit[SpeedBoostApplied]
	AppliedEvts cardinal.Emit[StatusEffectApplied]
	RemovedEvts cardinal.Emit[StatusEffectRemoved]
}

// Run applies every dispatched apply_buff hook.
func (s ApplyStatBoostHookSystem) Run(t cardinal.Tick) {
	for evt := range s.Hooks.All() {
		if evt.Kind != HookApplyBuff {
			continue
		}

		s.applyOne(t.Number, evt.Context)
	}
}

func (s ApplyStatBoostHookSystem) applyOne(tick cardinal.TickNum, ctx HookContext) {
	buffType := ctx.Spec.BuffType
	mod := ctx.Spec.ModifierAmount

	if buffType == "" || mod == 0 {
		return
	}

	mod = s.scaleModifier(ctx, buffType, mod)

	target := resolveHookTarget(ctx)
	if !s.Health.Has(target) {
		return
	}

	incoming := buildIncomingBuff(tick, ctx, target, buffType, mod)

	changed, finalTag := s.mergeBuff(tick, incoming)
	bl := recomputeBuffList(s.Buffs.Read, s.BuffLists, target)

	if !changed {
		return
	}

	if buffType == BuffTypeMovementSpeed {
		s.SpeedEvents.Send(SpeedBoostApplied{
			Target:         target,
			ModifierAmount: mod,
			Duration:       ctx.Spec.DurationSec,
			TotalModifier:  bl.MovementSpeedModifierSum,
			Tag:            finalTag,
		})
	}

	s.AppliedEvts.Send(StatusEffectApplied{
		EffectID:        finalTag,
		Target:          target,
		StatusKind:      DeriveStatusKindFromBuffType(buffType, mod),
		DurationSeconds: ctx.Spec.DurationSec,
	})
}

func (s ApplyStatBoostHookSystem) scaleModifier(ctx HookContext, buffType string, mod float32) float32 {
	if mult := ctx.OnHitEffectMult; mult > 0 && mult != 1.0 {
		mod *= mult
		if buffType == BuffTypeMovementSpeed && mod < maxSlowDebuffClamp {
			mod = maxSlowDebuffClamp
		}
	}

	if buffType == BuffTypeMovementSpeed && mod < 0 {
		if wc, ok := s.Wildcards.Get(ctx.Caster); ok {
			mod *= WildcardStat(wc.SlowMultiplier)
			if mod < maxSlowDebuffClamp {
				mod = maxSlowDebuffClamp
			}
		}
	}

	return mod
}

func buildIncomingBuff(
	tick cardinal.TickNum,
	ctx HookContext,
	target cardinal.Entity,
	buffType string,
	mod float32,
) Buff {
	tag := ctx.Spec.Tag
	if tag == "" {
		tag = buildBuffIdentityTag(target, buffType, mod)
	}

	if buffType == BuffTypeStackingDamage {
		tag = fmt.Sprintf("%s_%d", tag, uint64(ctx.Caster))
	}

	infinite := ctx.Spec.DurationSec < 0 || ctx.Spec.IsInfinite

	var expiresAt cardinal.TickNum
	if !infinite {
		expiresAt = tick + buffLifetimeTicks(ctx.Spec.DurationSec)
	}

	return Buff{
		BuffType:       buffType,
		ModifierAmount: mod,
		ExpiresAtTick:  expiresAt,
		DurationSec:    ctx.Spec.DurationSec,
		Infinite:       infinite,
		Tag:            tag,
		Source:         ctx.Caster,
		Target:         target,
	}
}

// mergeBuff refreshes the buff on the target that incoming duplicates, or creates incoming as a
// new child entity of the target. The target is alive: applyOne checked that it has Health.
func (s ApplyStatBoostHookSystem) mergeBuff(tick cardinal.TickNum, incoming Buff) (bool, string) {
	for e, existing := range s.Buffs.Of(incoming.Target) {
		if existing.BuffType != incoming.BuffType {
			continue
		}

		if math.Abs(float64(existing.ModifierAmount-incoming.ModifierAmount)) > modifierEpsilon {
			continue
		}

		if incoming.BuffType == BuffTypeStackingDamage && existing.Source != incoming.Source {
			continue
		}

		if !buffShouldRefresh(existing, incoming, tick) {
			return false, existing.Tag
		}

		oldTag := existing.Tag
		mut := s.Buffs.Mut(e)
		mut.ExpiresAtTick = incoming.ExpiresAtTick
		mut.DurationSec = incoming.DurationSec
		mut.Infinite = incoming.Infinite
		mut.Tag = incoming.Tag

		if oldTag != incoming.Tag {
			s.RemovedEvts.Send(StatusEffectRemoved{
				EffectID:   oldTag,
				Target:     incoming.Target,
				StatusKind: DeriveStatusKindFromBuffType(existing.BuffType, existing.ModifierAmount),
			})
		}

		return true, incoming.Tag
	}

	s.Buffs.Set(s.World.SpawnChild(incoming.Target), incoming)

	return true, incoming.Tag
}

// buffShouldRefresh compares the time the two buffs have left, in seconds as Rampage does: an
// existing buff's duration less the time since it started, against the new buff's whole duration.
func buffShouldRefresh(existing, incoming Buff, tick cardinal.TickNum) bool {
	return shouldRefreshMatchingBuff(
		remainingDurationSeconds(existing, tick),
		remainingDurationSeconds(incoming, tick),
	)
}

// RemoveStatusEffectHookSystem removes statuses (stun, slow, attack_debuff, burning) by EffectID
// or StatusKind, honoring overlapping AoE zones and recomputing BuffList sums once.
type RemoveStatusEffectHookSystem struct {
	Hooks       cardinal.Recv[DispatchedHookSignal]
	Health      cardinal.Read[Health]
	AoEs        cardinal.Read[AoEZone]
	Dots        cardinal.Read[DoT]
	Stunned     cardinal.Write[Stunned]
	Buffs       cardinal.Write[Buff]
	BuffLists   cardinal.Write[BuffList]
	World       cardinal.Entities
	RemoveDoT   cardinal.Send[RemoveDoTSignal]
	RemovedEvts cardinal.Emit[StatusEffectRemoved]
	SpeedEvts   cardinal.Emit[SpeedBoostApplied]
}

// Run processes every dispatched remove_status_effect hook.
func (s RemoveStatusEffectHookSystem) Run(cardinal.Tick) {
	for evt := range s.Hooks.All() {
		if evt.Kind != HookRemoveStatus {
			continue
		}

		s.removeOne(evt.Context)
	}
}

func (s RemoveStatusEffectHookSystem) removeOne(ctx HookContext) {
	target := resolveHookTarget(ctx)
	if !s.Health.Has(target) || s.heldByAnotherZone(ctx, target) {
		return
	}

	kind := canonicalStatusKind(ctx.Spec.StatusKind)
	effectID := strings.TrimSpace(ctx.Spec.EffectID)

	beforeBL, _ := s.BuffLists.Get(target)
	removed := s.removeECSStatuses(target, kind, effectID)

	afterBL := recomputeBuffList(s.Buffs.Read, s.BuffLists, target)

	if kind == "" || kind == StatusKindBurning {
		s.queueBurningDoTRemovals(target, effectID)
	}

	for _, ev := range removed {
		s.RemovedEvts.Send(ev)
	}

	if beforeBL.MovementSpeedModifierSum != afterBL.MovementSpeedModifierSum {
		s.SpeedEvts.Send(SpeedBoostApplied{
			Target:         target,
			ModifierAmount: afterBL.MovementSpeedModifierSum,
			TotalModifier:  afterBL.MovementSpeedModifierSum,
		})
	}
}

func (s RemoveStatusEffectHookSystem) heldByAnotherZone(ctx HookContext, target cardinal.Entity) bool {
	if ctx.Trigger != TriggerOnExit {
		return false
	}

	for e, zone := range s.AoEs.All() {
		if e != ctx.AuraEntity && zone.AbilityID == ctx.AbilityID && zone.Contains(target) {
			return true
		}
	}

	return false
}

func (s RemoveStatusEffectHookSystem) removeECSStatuses(
	target cardinal.Entity,
	kind, effectID string,
) []StatusEffectRemoved {
	if effectID != "" {
		return s.removeByEffectID(target, kind, effectID)
	}

	return s.removeByKind(target, kind)
}

// removeByEffectID removes the one status that effectID names: the stun, or else the first buff
// whose tag is the ID, with or without the prefix of the kind asked for.
func (s RemoveStatusEffectHookSystem) removeByEffectID(
	target cardinal.Entity,
	kind, effectID string,
) []StatusEffectRemoved {
	if kind == "" || kind == StatusKindStunned {
		if st, ok := s.Stunned.Get(target); ok && st.UntilTick > 0 && st.EffectID == effectID {
			s.Stunned.Delete(target)

			return []StatusEffectRemoved{{EffectID: effectID, Target: target, StatusKind: StatusKindStunned}}
		}
	}

	// target has Health, so it is alive and its buffs are its children.
	for e, b := range s.Buffs.Of(target) {
		removedKind, ok := buffNamedBy(b, kind, effectID)
		if !ok {
			continue
		}

		s.World.Destroy(e)

		return []StatusEffectRemoved{{EffectID: b.Tag, Target: target, StatusKind: removedKind}}
	}

	return nil
}

// buffNamedBy reports whether effectID names buff when a status of kind is asked for, and the kind
// the removal is reported as. With no kind asked for the tag alone decides, whatever the buff does;
// with one, the buff must also be of the type that kind is made of.
func buffNamedBy(buff Buff, kind, effectID string) (string, bool) {
	switch kind {
	case "":
		switch buff.Tag {
		case effectID, statusBuffPrefixSlowed + effectID:
			return StatusKindSlowed, true
		case statusBuffPrefixAtkDebuf + effectID:
			return StatusKindAttackDebuff, true
		}
	case StatusKindSlowed:
		if buff.BuffType == BuffTypeMovementSpeed &&
			(buff.Tag == effectID || buff.Tag == statusBuffPrefixSlowed+effectID) {
			return StatusKindSlowed, true
		}
	case StatusKindAttackDebuff:
		if buff.BuffType == BuffTypeDamage &&
			(buff.Tag == effectID || buff.Tag == statusBuffPrefixAtkDebuf+effectID) {
			return StatusKindAttackDebuff, true
		}
	}

	return "", false
}

// removeByKind removes every status of kind on target, or every one when kind is empty: the stun,
// and the buffs that slow it or weaken its attack.
func (s RemoveStatusEffectHookSystem) removeByKind(target cardinal.Entity, kind string) []StatusEffectRemoved {
	var removed []StatusEffectRemoved

	if kind == "" || kind == StatusKindStunned {
		if st, ok := s.Stunned.Get(target); ok && st.UntilTick > 0 {
			s.Stunned.Delete(target)

			removed = append(removed, StatusEffectRemoved{
				EffectID:   st.EffectID,
				Target:     target,
				StatusKind: StatusKindStunned,
			})
		}
	}

	// target has Health, so it is alive and its buffs are its children.
	for e, b := range s.Buffs.Of(target) {
		bKind := DeriveStatusKindFromBuffType(b.BuffType, b.ModifierAmount)
		if bKind != StatusKindSlowed && bKind != StatusKindAttackDebuff {
			continue
		}

		if kind != "" && kind != bKind {
			continue
		}

		s.World.Destroy(e)

		removed = append(removed, StatusEffectRemoved{
			EffectID:   b.Tag,
			Target:     target,
			StatusKind: bKind,
		})
	}

	return removed
}

func (s RemoveStatusEffectHookSystem) queueBurningDoTRemovals(target cardinal.Entity, effectID string) {
	for e, dot := range s.Dots.Of(target) {
		if dot.StatusKind != StatusKindBurning {
			continue
		}

		if effectID != "" && effectID != DoTEffectID(dot.Tag, dot.StatusKind, e) && effectID != dot.Tag {
			continue
		}

		s.RemoveDoT.Send(RemoveDoTSignal{DoT: e, Target: target})
	}
}
