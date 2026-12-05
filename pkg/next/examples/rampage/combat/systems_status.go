package combat

import (
	"fmt"
	"math"
	"slices"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

const (
	defaultStackDurationSec  float32 = 5.0
	defaultRendTTLSec        float32 = 5.0
	modifierEpsilon          float64 = 0.0001
	maxSlowDebuffClamp       float32 = -0.95
	statusBuffPrefixSlowed           = "status_slowed_"
	statusBuffPrefixAtkDebuf         = "status_attack_debuff_"
)

// StunExpirySystem clears expired Stunned rows (sparse table!) and shifts deadlines during pauses.
type StunExpirySystem struct {
	Phase   cardinal.ReadSingleton[GamePhase]
	Stunned cardinal.Write[Stunned]
	Removed cardinal.Emit[StatusEffectRemoved]
}

// Run advances or expires every currently stunned entity.
func (s StunExpirySystem) Run(t cardinal.Tick) {
	if s.Phase.Get().Paused {
		for e := range s.Stunned.All() {
			s.Stunned.Mut(e).UntilTick++
		}

		return
	}

	for e, st := range s.Stunned.All() {
		if t.Number < st.UntilTick {
			continue
		}

		s.Stunned.Delete(e)
		s.Removed.Send(StatusEffectRemoved{
			EffectID:   st.EffectID,
			Target:     e,
			StatusKind: StatusKindStunned,
		})
	}
}

// ApplyStunHookSystem handles dispatched apply_stun hooks with duration-aware reapply logic.
type ApplyStunHookSystem struct {
	Hooks   cardinal.Recv[DispatchedHookSignal]
	Health  cardinal.Read[Health]
	Stunned cardinal.Write[Stunned]
	Applied cardinal.Emit[StatusEffectApplied]
	Removed cardinal.Emit[StatusEffectRemoved]
}

// Run applies incoming stun hooks to live targets.
func (s ApplyStunHookSystem) Run(t cardinal.Tick) {
	seq := 0

	for evt := range s.Hooks.All() {
		if evt.Kind != HookApplyStun {
			continue
		}

		ctx := evt.Context
		target := resolveHookTarget(ctx)

		if !s.Health.Has(target) {
			continue
		}

		durTicks := cardinal.TickNum(SecondsToTicks(ctx.Spec.DurationSec))
		if durTicks == 0 {
			continue
		}

		effectID := ctx.Spec.EffectID
		if effectID == "" {
			seq++
			effectID = fmt.Sprintf("hook_stun_%d_%d_%d", uint64(target), uint64(t.Number), seq)
		}

		until := t.Number + durTicks
		existing, hasExisting := s.Stunned.Get(target)

		replace, emitRemoved := decideStunReapply(existing, hasExisting, t.Number, until, effectID)
		if !replace {
			continue
		}

		if emitRemoved {
			s.Removed.Send(StatusEffectRemoved{
				EffectID:   existing.EffectID,
				Target:     target,
				StatusKind: StatusKindStunned,
			})
		}

		s.Stunned.Set(target, Stunned{UntilTick: until, EffectID: effectID})
		s.Applied.Send(StatusEffectApplied{
			EffectID:        effectID,
			Target:          target,
			StatusKind:      StatusKindStunned,
			DurationSeconds: ctx.Spec.DurationSec,
		})
	}
}

func decideStunReapply(
	existing Stunned,
	hasExisting bool,
	tick, newUntil cardinal.TickNum,
	newEffectID string,
) (bool, bool) {
	if !hasExisting || existing.UntilTick == 0 || tick >= existing.UntilTick {
		return true, false
	}

	if newUntil <= existing.UntilTick {
		return false, false
	}

	if existing.EffectID == "" || existing.EffectID == newEffectID {
		return true, false
	}

	return true, true
}

// StackExpirySystem removes expired stack entries (deleting the row when empty) and delays on pause.
type StackExpirySystem struct {
	Phase   cardinal.ReadSingleton[GamePhase]
	Stacks  cardinal.Write[StackState]
	Changed cardinal.Emit[StacksChanged]
}

// Run advances or expires stack rows.
func (s StackExpirySystem) Run(t cardinal.Tick) {
	if s.Phase.Get().Paused {
		for e, cur := range s.Stacks.All() {
			if cur.Entries.Len() == 0 {
				continue
			}

			s.Stacks.Mut(e).Delay(1)
		}

		return
	}

	for e, cur := range s.Stacks.All() {
		if cur.Entries.Len() == 0 {
			s.Stacks.Delete(e)
			continue
		}

		if !hasExpiredStack(cur.Entries, t.Number) {
			continue
		}

		st := s.Stacks.Mut(e)
		expired := st.TakeExpired(t.Number)

		if st.Entries.Len() == 0 {
			s.Stacks.Delete(e)
		}

		for _, entry := range expired {
			s.Changed.Send(StacksChanged{
				Target:   e,
				StackKey: entry.Key,
				Owner:    entry.Owner,
				Count:    0,
			})
		}
	}
}

func hasExpiredStack(entries cardinal.List[StackEntry], tick cardinal.TickNum) bool {
	return entries.ContainsFunc(func(e StackEntry) bool { return e.UntilTick <= tick })
}

// StackHookSystem handles apply_stacks and consume_stacks hooks and schedules threshold payoffs.
type StackHookSystem struct {
	Hooks   cardinal.Recv[DispatchedHookSignal]
	Enemies cardinal.Read[EnemyTag]
	Bosses  cardinal.Read[BossMetadata]
	Stacks  cardinal.Write[StackState]
	Delayed cardinal.WriteSingleton[DelayedQueue]
	Changed cardinal.Emit[StacksChanged]
}

// Run applies or consumes stacks for dispatched stack hooks.
func (s StackHookSystem) Run(t cardinal.Tick) {
	for evt := range s.Hooks.All() {
		if evt.Kind != HookApplyStacks && evt.Kind != HookConsumeStacks {
			continue
		}

		ctx := evt.Context
		if ctx.Target.IsZero() || (!s.Enemies.Has(ctx.Target) && !s.Bosses.Has(ctx.Target)) {
			continue
		}

		if evt.Kind == HookConsumeStacks {
			s.consume(t.Number, ctx)
			continue
		}

		s.apply(t.Number, ctx)
	}
}

func (s StackHookSystem) apply(tick cardinal.TickNum, ctx HookContext) {
	key := ctx.Spec.StackKey
	if key == "" {
		return
	}

	durSec := ctx.Spec.DurationSec
	if durSec <= 0 {
		durSec = defaultStackDurationSec
	}

	count := ctx.Spec.StackCount
	if count <= 0 {
		count = 1
	}

	stepSize := ctx.Spec.SlowStepSize
	if stepSize <= 0 {
		stepSize = 1
	}

	app := StackApplication{
		Key:                key,
		Count:              count,
		MaxStacks:          ctx.Spec.MaxStacks,
		DurationTicks:      cardinal.TickNum(SecondsToTicks(durSec)),
		Threshold:          ctx.Spec.StackThreshold,
		ConsumeOnThreshold: ctx.Spec.ConsumeOnThreshold,
		SlowPerStep:        ctx.Spec.SlowPerStep,
		SlowStepSize:       stepSize,
	}
	if ctx.Spec.PrivateStack {
		app.Owner = ctx.Caster
	}

	st := s.Stacks.Mut(ctx.Target)
	if st == nil {
		s.Stacks.Set(ctx.Target, StackState{})
		st = s.Stacks.Mut(ctx.Target)
	}

	res := st.Apply(app, tick)
	if st.Entries.Len() == 0 {
		s.Stacks.Delete(ctx.Target)
	}

	expiresIn := float32(0)
	if res.Count > 0 {
		expiresIn = float32(app.DurationTicks) / float32(ServerTickRateHz)
	}

	s.Changed.Send(StacksChanged{
		Target:           ctx.Target,
		StackKey:         app.Key,
		Owner:            app.Owner,
		Count:            res.Count,
		ExpiresInSeconds: expiresIn,
		Threshold:        app.Threshold,
	})

	for range res.ThresholdsReached {
		s.schedulePayoff(tick, ctx, app.Key, res.CountAtThreshold)
	}
}

func (s StackHookSystem) consume(tick cardinal.TickNum, ctx HookContext) {
	key := ctx.Spec.StackKey
	if key == "" || !ctx.HasKit || len(stackPayoffHooks(ctx.Kit.OnStackThreshold, key)) == 0 {
		return
	}

	cur, ok := s.Stacks.Get(ctx.Target)
	if !ok {
		return
	}

	var owner cardinal.Entity
	if ctx.Spec.PrivateStack {
		owner = ctx.Caster
	}

	minimum := max(ctx.Spec.StackThreshold, 1)
	if cur.Live(key, owner, tick) < minimum {
		return
	}

	st := s.Stacks.Mut(ctx.Target)
	count := st.Consume(key, owner, minimum, tick)

	if count == 0 {
		return
	}

	if st.Entries.Len() == 0 {
		s.Stacks.Delete(ctx.Target)
	}

	s.Changed.Send(StacksChanged{Target: ctx.Target, StackKey: key, Owner: owner, Count: 0})
	s.schedulePayoff(tick, ctx, key, count)
}

func (s StackHookSystem) schedulePayoff(tick cardinal.TickNum, ctx HookContext, key string, count int) {
	if !ctx.HasKit {
		return
	}

	q := s.Delayed.Mut()

	for _, hook := range stackPayoffHooks(ctx.Kit.OnStackThreshold, key) {
		hc := ctx
		hc.Spec = hook
		hc.Trigger = TriggerOnStackThreshold
		hc.StackCount = count
		hc.UseProjBudget = false
		hc.ProjBudget = 0
		q.Hooks.Append(DelayedHook{
			ExecuteAt: tick,
			CreatedAt: tick,
			SkipDelay: false, // preserve hook's own PreExecuteDelaySec
			Context:   hc,
		})
	}
}

func stackPayoffHooks(hooks cardinal.List[HookSpec], key string) []HookSpec {
	var out []HookSpec

	for h := range hooks.Values() {
		if h.StackKey == key {
			out = append(out, h)
		}
	}

	return out
}

// RendHookSystem marks enemies on outbound hits and detonates live marks on returning hits,
// echoing the ability's on-hit kit at (ReturnMarkAmplifier - 1).
type RendHookSystem struct {
	Phase   cardinal.ReadSingleton[GamePhase]
	Hooks   cardinal.Recv[DispatchedHookSignal]
	Enemies cardinal.Read[EnemyTag]
	Bosses  cardinal.Read[BossMetadata]
	Marks   cardinal.Write[RendMark]
	Delayed cardinal.WriteSingleton[DelayedQueue]
}

// Run bumps live marks during pauses and handles outbound mark / return detonation hooks.
func (s RendHookSystem) Run(t cardinal.Tick) {
	if s.Phase.Get().Paused {
		s.delayMarks(t.Number)
	}

	for evt := range s.Hooks.All() {
		if evt.Kind != HookRend {
			continue
		}

		s.handleHook(t.Number, evt.Context)
	}
}

func (s RendHookSystem) delayMarks(tick cardinal.TickNum) {
	for e, mark := range s.Marks.All() {
		if mark.UntilTick > tick {
			s.Marks.Mut(e).UntilTick++
		}
	}
}

func (s RendHookSystem) handleHook(tick cardinal.TickNum, ctx HookContext) {
	if ctx.Target.IsZero() || (!s.Enemies.Has(ctx.Target) && !s.Bosses.Has(ctx.Target)) {
		return
	}

	if !ctx.IsReturning {
		ttl := ctx.Spec.DurationSec
		if ttl <= 0 {
			ttl = defaultRendTTLSec
		}

		s.Marks.Set(ctx.Target, RendMark{UntilTick: tick + cardinal.TickNum(SecondsToTicks(ttl))})

		return
	}

	mark, ok := s.Marks.Get(ctx.Target)
	if !ok || mark.UntilTick <= tick {
		return
	}

	s.Marks.Delete(ctx.Target)
	s.detonate(tick, ctx)
}

func (s RendHookSystem) detonate(tick cardinal.TickNum, ctx HookContext) {
	if !ctx.HasKit {
		return
	}

	echo := ctx.Spec.ReturnMarkAmplifier - 1
	if echo <= 0 {
		return
	}

	q := s.Delayed.Mut()

	for hook := range ctx.Kit.OnProjectileHit.Values() {
		if hook.Kind == HookRend {
			continue
		}

		hc := ctx
		hc.Spec = hook
		hc.OnHitEffectMult = echo
		hc.UseProjBudget = false
		hc.ProjBudget = 0
		q.Hooks.Append(DelayedHook{
			ExecuteAt: tick,
			CreatedAt: tick,
			SkipDelay: true,
			Context:   hc,
		})
	}
}

// InvulnerabilityExpirySystem expires timed i-frames (e.g. post-revive), hands off to dash if
// dashing, restores base debug/env source, and preserves remaining ticks during gameplay pauses.
type InvulnerabilityExpirySystem struct {
	Phase        cardinal.ReadSingleton[GamePhase]
	Debug        cardinal.ReadSingleton[DebugFlags]
	Players      cardinal.Read[PlayerTag]
	Dashes       cardinal.Read[DashState]
	Invulnerable cardinal.Write[Invulnerable]
}

// Run advances or expires timed invulnerability rows.
func (s InvulnerabilityExpirySystem) Run(t cardinal.Tick) {
	if s.Phase.Get().Paused {
		for e, iv := range s.Invulnerable.All() {
			if iv.ExpiresAtTick != 0 {
				s.Invulnerable.Mut(e).ExpiresAtTick++
			}
		}

		return
	}

	debugInvuln := s.Debug.Get().InvulnerabilityEnabled

	for e, iv := range s.Invulnerable.All() {
		if !s.Players.Has(e) || iv.ExpiresAtTick == 0 || t.Number < iv.ExpiresAtTick {
			continue
		}

		if dash, ok := s.Dashes.Get(e); ok && dash.IsDashing && dash.DamageTakenMultiplier <= 0 {
			s.Invulnerable.Set(e, Invulnerable{Source: InvulnerableSourceDash})
			continue
		}

		if debugInvuln {
			s.Invulnerable.Set(e, Invulnerable{Source: InvulnerableSourceDebug})
		} else {
			s.Invulnerable.Delete(e)
		}
	}
}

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
		expiresAt = tick + cardinal.TickNum(SecondsToTicks(ctx.Spec.DurationSec))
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

func buffShouldRefresh(existing, incoming Buff, tick cardinal.TickNum) bool {
	if existing.Infinite {
		return false // infinite already >= any finite or infinite duration
	}

	if incoming.Infinite {
		return true
	}

	var existingRem, incomingRem cardinal.TickNum
	if existing.ExpiresAtTick > tick {
		existingRem = existing.ExpiresAtTick - tick
	}

	if incoming.ExpiresAtTick > tick {
		incomingRem = incoming.ExpiresAtTick - tick
	}

	return incomingRem > existingRem
}

// DoTTickSystem ticks all active DoT entities, emitting ApplyDamageSignal on cadence and
// RemoveDoTSignal on expiry or dead target (generational Entity IDs prevent stale aliasing).
type DoTTickSystem struct {
	Phase     cardinal.ReadSingleton[GamePhase]
	Dots      cardinal.Write[DoT]
	Health    cardinal.Read[Health]
	LevelUps  cardinal.Read[LevelUpMode]
	Enemies   cardinal.Read[EnemyTag]
	Positions cardinal.Read[Position]

	DamageOut cardinal.Send[ApplyDamageSignal]
	RemoveOut cardinal.Send[RemoveDoTSignal]
	VFXEvents cardinal.Emit[VFXSpawned]
}

// Run ticks DoT durations and emits periodic damage signals.
func (s DoTTickSystem) Run(cardinal.Tick) {
	if s.Phase.Get().Paused {
		return
	}

	for e, cur := range s.Dots.All() {
		s.tickOne(e, cur)
	}
}

func (s DoTTickSystem) tickOne(e cardinal.Entity, cur DoT) {
	if !s.Health.Has(cur.Target) {
		s.RemoveOut.Send(RemoveDoTSignal{DoT: e, Target: cur.Target})
		return
	}

	dot := s.Dots.Mut(e)
	if !dot.IsInfinite {
		if dot.DurationTicks <= 1 {
			dot.DurationTicks = 0
			s.RemoveOut.Send(RemoveDoTSignal{DoT: e, Target: dot.Target})

			return
		}

		dot.DurationTicks--
	}

	dot.ElapsedTickInterval++
	if dot.ElapsedTickInterval < dot.TickInterval {
		return
	}

	dot.ElapsedTickInterval = 0

	if lum, ok := s.LevelUps.Get(dot.Source); ok && lum.Protected {
		return
	}

	s.emitDoTTick(e, *dot)
}

func (s DoTTickSystem) emitDoTTick(e cardinal.Entity, dot DoT) {
	sourceAbility := dot.SourceAbilityID
	if sourceAbility == "" {
		sourceAbility = dot.Kit.AbilityID
	}

	s.DamageOut.Send(ApplyDamageSignal{
		Target:          dot.Target,
		Caster:          dot.Source,
		Damage:          float32(dot.DamagePerTick),
		Tag:             dot.Tag,
		SourceAbilityID: sourceAbility,
		Kit:             dot.Kit,
		HasKit:          dot.Kit.AbilityID != "",
		Crit:            dot.Crit,
		IsDoT:           true,
		IsHealing:       dot.DamagePerTick < 0,
		SourceDoT:       e,
	})

	if !s.Enemies.Has(dot.Target) {
		return
	}

	if pos, ok := s.Positions.Get(dot.Target); ok {
		s.VFXEvents.Send(VFXSpawned{
			VFXID:  "HitFire",
			Source: dot.Source,
			Target: dot.Target,
			Pos:    pos,
			Tag:    "burn_aura_dot_tick_vfx",
		})
	}
}

// ApplyDotHookSystem creates or refreshes DoT entities with potency, falloff, and wildcard shaping.
// Unlike old Cardinal, a newly spawned DoT is visible to reads at once, in the same system, so
// overlapping same-tick refresh hooks need no manual `created` side-map or DotAddSystem.
//
// A DoT is a child entity of its target: it is found through the target and destroyed with it. A
// hook may be aimed at an entity that is no longer alive, a delayed hook whose target died while
// it waited. Rampage creates that DoT anyway and DoTTickSystem removes it on its next pass. Such a
// DoT has no parent to be a child of, so it is a root, and it is looked for the slow way.
type ApplyDotHookSystem struct {
	Hooks     cardinal.Recv[DispatchedHookSignal]
	Stats     cardinal.Read[Stats]
	Wildcards cardinal.Read[PlayerWildcards]
	Dots      cardinal.Write[DoT]
	World     cardinal.Entities
	Applied   cardinal.Emit[StatusEffectApplied]
}

// Run processes every dispatched apply_dot hook.
func (s ApplyDotHookSystem) Run(cardinal.Tick) {
	for evt := range s.Hooks.All() {
		if evt.Kind != HookApplyDot {
			continue
		}

		s.applyOne(evt.Context)
	}
}

// spawnDoT spawns the entity of a DoT on target: a child of the target, or a root when the target
// is no longer alive.
func (s ApplyDotHookSystem) spawnDoT(target cardinal.Entity) cardinal.Entity {
	if s.World.Alive(target) {
		return s.World.SpawnChild(target)
	}

	return s.World.Spawn("")
}

func (s ApplyDotHookSystem) applyOne(ctx HookContext) {
	target := resolveHookTarget(ctx)

	dpt := ctx.Spec.Damage
	if dpt == 0 && ctx.ContextDamage > 0 {
		dpt = float32(ctx.ContextDamage)
	}

	if dpt == 0 {
		dpt = 1
	}

	dpt = s.applyPotency(ctx.Caster, dpt, ctx.Spec.Potency)
	dpt *= defaultOne(ctx.Spec.DamageMultiplier)
	dpt *= defaultOne(ctx.OnHitEffectMult)
	dpt *= defaultOne(ctx.AoEFalloff)
	dpt *= defaultOne(ctx.Spec.DamageFalloff)
	finalDPT := CeilMagnitude(float64(dpt))

	interval := ctx.Spec.TickIntervalSec
	if interval <= 0 {
		interval = 1.0
	}

	duration := ctx.Spec.DurationSec
	if duration == 0 {
		duration = 5.0
	}

	if wc, ok := s.Wildcards.Get(ctx.Caster); ok {
		if rate := WildcardStat(wc.DoTTickRate); rate != 1.0 && interval > 0 {
			interval *= rate
		}

		if durMult := WildcardStat(wc.DoTDuration); durMult != 1.0 && duration > 0 {
			duration *= durMult
		}
	}

	behavior := ctx.Spec.StackBehavior
	if behavior == "" {
		behavior = StackBehaviorStack
	}

	tickInterval := SecondsToTicks(interval)
	durTicks := SecondsToTicks(duration)

	if behavior == StackBehaviorRefresh && ctx.Spec.Tag != "" {
		if refreshedID, ok := s.tryRefresh(ctx, target, finalDPT, tickInterval, durTicks, duration); ok {
			s.emitBurnApplied(target, ctx.Spec.Tag, ctx.Spec.StatusKind, duration, refreshedID)
			return
		}
	}

	if behavior != StackBehaviorStack && behavior != StackBehaviorRefresh {
		return
	}

	dotEntity := s.spawnDoT(target)

	s.Dots.Set(dotEntity, DoT{
		DamagePerTick:       finalDPT,
		DurationSec:         duration,
		DurationTicks:       durTicks,
		TickInterval:        tickInterval,
		ElapsedTickInterval: tickInterval, // first tick fires immediately on next DoTTickSystem pass
		IsInfinite:          ctx.Spec.IsInfinite || duration < 0,
		Source:              ctx.Caster,
		Target:              target,
		SourceAbilityID:     ctx.AbilityID,
		Kit:                 ctx.Kit,
		Tag:                 ctx.Spec.Tag,
		StackBehavior:       behavior,
		StatusKind:          ctx.Spec.StatusKind,
		Crit:                ctx.Kit.Crit,
	})

	s.emitBurnApplied(target, ctx.Spec.Tag, ctx.Spec.StatusKind, duration, dotEntity)
}

func (s ApplyDotHookSystem) tryRefresh(
	ctx HookContext,
	target cardinal.Entity,
	finalDPT int,
	tickInterval, durTicks uint32,
	duration float32,
) (cardinal.Entity, bool) {
	// The DoTs on a live target are its children. Only one aimed at an entity that was already
	// gone is anywhere else, and only a hook aimed at that same entity can match it.
	dots := s.Dots.Of(target)
	if !s.World.Alive(target) {
		dots = s.Dots.All()
	}

	for e, existing := range dots {
		if existing.Target != target || existing.Tag != ctx.Spec.Tag || existing.Source != ctx.Caster {
			continue
		}

		dot := s.Dots.Mut(e)
		dot.DamagePerTick = finalDPT
		dot.DurationSec = duration
		dot.DurationTicks = durTicks
		dot.TickInterval = tickInterval
		dot.ElapsedTickInterval = tickInterval
		dot.SourceAbilityID = ctx.AbilityID
		dot.Crit = ctx.Kit.Crit

		return e, true
	}

	return 0, false
}

func (s ApplyDotHookSystem) applyPotency(caster cardinal.Entity, raw, potency float32) float32 {
	if potency == 0 {
		return raw
	}

	cs, ok := s.Stats.Get(caster)
	if !ok {
		return raw
	}

	absRaw := raw
	if absRaw < 0 {
		absRaw = -absRaw
	}

	stat := cs.OffensivePotency
	if raw < 0 {
		stat = cs.SupportivePotency
	}

	mag := absRaw + potency*statBonusFraction(stat, PotencyForBaseEffect)
	if raw < 0 {
		return -mag
	}

	return mag
}

func (s ApplyDotHookSystem) emitBurnApplied(
	target cardinal.Entity,
	tag, statusKind string,
	duration float32,
	dotEntity cardinal.Entity,
) {
	if statusKind != StatusKindBurning {
		return
	}

	s.Applied.Send(StatusEffectApplied{
		EffectID:        DoTEffectID(tag, statusKind, dotEntity),
		Target:          target,
		StatusKind:      StatusKindBurning,
		DurationSeconds: duration,
	})
}

// RemoveDotHookSystem handles remove_dot hooks (all DoTs or one matching tag+caster).
type RemoveDotHookSystem struct {
	Hooks     cardinal.Recv[DispatchedHookSignal]
	Health    cardinal.Read[Health]
	Dots      cardinal.Read[DoT]
	RemoveOut cardinal.Send[RemoveDoTSignal]
}

// Run queues RemoveDoTSignal for matching DoT entities.
func (s RemoveDotHookSystem) Run(cardinal.Tick) {
	for evt := range s.Hooks.All() {
		if evt.Kind != HookRemoveDot {
			continue
		}

		ctx := evt.Context
		target := resolveHookTarget(ctx)

		// A target with Health is alive, and the DoTs on a live target are its children. For any
		// other target the table is searched as before: see ApplyDotHookSystem.
		dots := s.Dots.Of(target)
		if !s.Health.Has(target) {
			dots = s.Dots.All()
		}

		for e, dot := range dots {
			if dot.Target != target {
				continue
			}

			if ctx.Spec.RemoveAllDots {
				s.RemoveOut.Send(RemoveDoTSignal{DoT: e, Target: target})
				continue
			}

			if dot.Tag == ctx.Spec.Tag && dot.Source == ctx.Caster {
				s.RemoveOut.Send(RemoveDoTSignal{DoT: e, Target: target})
				break
			}
		}
	}
}

// DotRemovalSystem tears down DoT entities requested by DoTTickSystem, RemoveDotHookSystem, or
// RemoveStatusEffectHookSystem, emitting StatusEffectRemoved before destroying the entity.
type DotRemovalSystem struct {
	Requests cardinal.Recv[RemoveDoTSignal]
	Dots     cardinal.Read[DoT]
	World    cardinal.Entities
	Removed  cardinal.Emit[StatusEffectRemoved]
}

// Run destroys every queued DoT entity and broadcasts its status removal event.
func (s DotRemovalSystem) Run(cardinal.Tick) {
	for req := range s.Requests.All() {
		dot, ok := s.Dots.Get(req.DoT)
		if !ok {
			continue
		}

		if dot.StatusKind != "" {
			s.Removed.Send(StatusEffectRemoved{
				EffectID:   DoTEffectID(dot.Tag, dot.StatusKind, req.DoT),
				Target:     req.Target,
				StatusKind: dot.StatusKind,
			})
		}

		s.World.Destroy(req.DoT)
	}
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
	effectID := ctx.Spec.EffectID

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
	var removed []StatusEffectRemoved

	if st, ok := s.Stunned.Get(target); ok && (kind == "" || kind == StatusKindStunned) {
		if effectID == "" || st.EffectID == effectID {
			s.Stunned.Delete(target)
			removed = append(removed, StatusEffectRemoved{
				EffectID:   st.EffectID,
				Target:     target,
				StatusKind: StatusKindStunned,
			})

			if effectID != "" {
				return removed
			}
		}
	}

	return append(removed, s.removeStatusBuffs(target, kind, effectID)...)
}

func (s RemoveStatusEffectHookSystem) removeStatusBuffs(
	target cardinal.Entity,
	kind, effectID string,
) []StatusEffectRemoved {
	var removed []StatusEffectRemoved

	// target has Health, so it is alive and its buffs are its children.
	for e, b := range s.Buffs.Of(target) {
		bKind := DeriveStatusKindFromBuffType(b.BuffType, b.ModifierAmount)
		if bKind != StatusKindSlowed && bKind != StatusKindAttackDebuff {
			continue
		}

		if (kind != "" && kind != bKind) || (effectID != "" && !matchesBuffEffectID(b.Tag, effectID, bKind)) {
			continue
		}

		s.World.Destroy(e)

		removed = append(removed, StatusEffectRemoved{
			EffectID:   b.Tag,
			Target:     target,
			StatusKind: bKind,
		})

		if effectID != "" {
			return removed
		}
	}

	return removed
}

func matchesBuffEffectID(tag, effectID, kind string) bool {
	if tag == effectID {
		return true
	}

	if kind == StatusKindSlowed && tag == statusBuffPrefixSlowed+effectID {
		return true
	}

	return kind == StatusKindAttackDebuff && tag == statusBuffPrefixAtkDebuf+effectID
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
