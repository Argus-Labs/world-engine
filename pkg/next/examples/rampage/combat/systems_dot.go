package combat

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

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
		// Rampage counts down an unsigned number and removes the DoT when it reaches 0. A DoT
		// whose duration came to 0 ticks, a negative one, wraps instead and so never ends.
		dot.DurationTicks--
		if dot.DurationTicks == 0 {
			s.RemoveOut.Send(RemoveDoTSignal{DoT: e, Target: dot.Target})

			return
		}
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

	// A hook that leaves its damage per tick out deals 1. Rampage also lets a hook author a
	// damage per tick of 0 to mean the damage of the hit that raised it; a typed HookSpec cannot
	// tell that 0 from a missing value, and no shipped ability authors it.
	dpt := ctx.Spec.Damage
	if dpt == 0 {
		dpt = 1
	}

	dpt = scaleDoTDamage(s.applyPotency(ctx.Caster, dpt, ctx.Spec.Potency), ctx.Spec.DamageMultiplier)
	dpt = scaleDoTDamage(dpt, ctx.OnHitEffectMult)
	dpt = scaleDoTDamage(dpt, ctx.AoEFalloff)
	dpt = scaleDoTDamage(dpt, ctx.Spec.DamageFalloff)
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
		params := dotParams{
			finalDamagePT:   finalDPT,
			tickInterval:    interval,
			duration:        duration,
			sourceAbilityID: ctx.AbilityID,
			crit:            ctx.Kit.Crit,
		}

		if refreshedID, ok := s.tryRefresh(ctx, target, params); ok {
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
		IsInfinite:          ctx.Spec.IsInfinite,
		Source:              ctx.Caster,
		Target:              target,
		SourceAbilityID:     ctx.AbilityID,
		Kit:                 carriedKit(ctx.Kit),
		Tag:                 ctx.Spec.Tag,
		StackBehavior:       behavior,
		StatusKind:          ctx.Spec.StatusKind,
		Crit:                ctx.Kit.Crit,
	})

	s.emitBurnApplied(target, ctx.Spec.Tag, ctx.Spec.StatusKind, duration, dotEntity)
}

// dotParams is what an apply_dot hook resolved to and a refresh writes over an existing DoT: the
// final damage per tick, the DoT's shape in seconds, and the ability it is attributed to with that
// ability's crit rules.
type dotParams struct {
	finalDamagePT   int
	tickInterval    float32
	duration        float32
	sourceAbilityID string
	crit            CritConfig
}

func (s ApplyDotHookSystem) tryRefresh(
	ctx HookContext,
	target cardinal.Entity,
	params dotParams,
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

		refreshDoTFields(s.Dots.Mut(e), params)

		return e, true
	}

	return 0, false
}

// refreshDoTFields rewrites the mutable fields of an existing DoT from freshly resolved params, so
// a same-tagged DoT is refreshed in place instead of being re-created. It mirrors the create path,
// including TickInterval: DoTTickSystem uses TickInterval as the cadence threshold and
// ElapsedTickInterval as the running counter, so a refresh that reset the counter but left the
// cadence at the creation value would never let a new tick interval take effect. The crit rules
// follow SourceAbilityID: a refresh re-attributes the DoT to the refreshing ability. Source and
// Kit stay the original owner's.
func refreshDoTFields(existing *DoT, params dotParams) {
	existing.DurationTicks = SecondsToTicks(params.duration)
	existing.DurationSec = params.duration
	existing.DamagePerTick = params.finalDamagePT
	existing.TickInterval = SecondsToTicks(params.tickInterval)
	existing.ElapsedTickInterval = SecondsToTicks(params.tickInterval)
	existing.SourceAbilityID = params.sourceAbilityID
	existing.Crit = params.crit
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

		// A remove_dot hook acts on the context's target and nothing else: it is the one handler
		// that does not resolve a target of its own, so it never falls back to the caster.
		ctx := evt.Context
		target := ctx.Target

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
