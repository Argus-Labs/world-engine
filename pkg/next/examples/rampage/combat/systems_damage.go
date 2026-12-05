package combat

import (
	"math"
	"strconv"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// Constants mirrored from Rampage's damage_processing.go and player_health.go.
const (
	enemyDeathEventDelaySeconds float32 = 0.05 // one tick at 20 Hz
	defaultBleedoutSec          float64 = 30.0
	damageKindDoT                       = "dot"

	// manualCombatDamageMult is what a Combat Dungeon multiplies a player's damage by, once, before
	// wildcards and critical strikes (Rampage's combatmovecomp.DamageMultiplier,
	// internal/combatmove/components/state.go:23).
	manualCombatDamageMult float32 = 2.0
)

// ApplyDamageHookSystem consumes dispatched apply_damage hooks, scales raw damage by power,
// buffs, kinetic/rend/falloff multipliers, and emits ApplyDamageSignal into DamageProcessingSystem.
type ApplyDamageHookSystem struct {
	Hooks cardinal.Recv[DispatchedHookSignal]
	Stats cardinal.Read[Stats]
	Buffs cardinal.Read[BuffList]
	Out   cardinal.Send[ApplyDamageSignal]
}

// Run resolves every dispatched apply_damage hook in dispatch order.
func (s ApplyDamageHookSystem) Run(cardinal.Tick) {
	for evt := range s.Hooks.All() {
		if evt.Kind != HookApplyDamage {
			continue
		}

		ctx := evt.Context
		target := resolveHookTarget(ctx)
		tag := ctx.Spec.Tag

		if tag == "" && ctx.Trigger == TriggerOnMeleeHit {
			tag = ctx.AbilityID
		}

		_, damage, _ := resolveHookRawDamage(ctx, s.owner(ctx.Caster))
		if ctx.Trigger == TriggerOnMeleeHit {
			damage = float32(math.Round(float64(damage)))
		}

		crit := ctx.Kit.Crit

		if ctx.Spec.CritInnerRadiusOnly && !isFullStrengthAoEHit(ctx) {
			crit.Chance = 0
		}

		s.Out.Send(ApplyDamageSignal{
			Target:          target,
			Caster:          ctx.Caster,
			Damage:          damage,
			Tag:             tag,
			EntityType:      ctx.EntityType,
			SourceAbilityID: damageSourceAbility(ctx),
			SourceKind:      ctx.SourceKind,
			Kit:             carriedKit(ctx.Kit),
			HasKit:          ctx.HasKit,
			Crit:            crit,
			IsDoT:           false,
			IsHealing:       damage < 0,
			Projectile:      ctx.Projectile,
			UseProjBudget:   ctx.UseProjBudget,
			OverkillEnabled: ctx.OverkillEnabled,
		})
	}
}

// damageSourceAbility is the ability an apply-damage hook's damage is attributed to: the one the
// hook names, or else the hook's own (Rampage's apply_damage_hook_system.go:90). Each move of a
// manual weapon is an ability of its own and names the weapon, so a spear's jab and its lunge both
// count as the spear's damage.
func damageSourceAbility(ctx HookContext) string {
	if ctx.Spec.SourceAbilityID != "" {
		return ctx.Spec.SourceAbilityID
	}

	return ctx.AbilityID
}

// owner reads what a damage hook needs of its caster.
func (s ApplyDamageHookSystem) owner(caster cardinal.Entity) hookOwner {
	owner := hookOwner{attackMult: 1}

	if cs, ok := s.Stats.Get(caster); ok {
		owner.power, owner.hasStats = cs.Power, true
	}

	if bl, ok := s.Buffs.Get(caster); ok {
		owner.attackMult = float32(bl.AttackDamageMultiplier())
	}

	return owner
}

func resolveHookTarget(ctx HookContext) cardinal.Entity {
	if ctx.Spec.TargetSelf {
		return ctx.Caster
	}

	if !ctx.Target.IsZero() {
		return ctx.Target
	}

	return ctx.Caster
}

// DamageProcessingSystem is the single convergence point for all damage and healing sources:
// manual attacks, contact damage, DoTs, ability hits, and mob explosions.
type DamageProcessingSystem struct {
	BlastMobTypes map[string]string // mob types whose lethal blow lights a fuse instead of killing immediately

	Incoming      cardinal.Recv[ApplyDamageSignal]
	Health        cardinal.Write[Health]
	RoomBounds    cardinal.Write[RoomBound]
	Constructs    cardinal.Write[ConstructTag]
	PetShields    cardinal.Write[PetShield]
	LastHits      cardinal.Write[LastHit]
	MobAbilities  cardinal.Write[MobAbilityState]
	Runtimes      cardinal.Write[AbilityRuntime]
	Delayed       cardinal.WriteSingleton[DelayedQueue]
	HealthIntents cardinal.Push[HealthIntent]

	Positions    cardinal.Read[Position]
	Instances    cardinal.Read[AbilityInstance]
	Enemies      cardinal.Read[EnemyTag]
	EnemyStats   cardinal.Read[EnemyStats]
	Bosses       cardinal.Read[BossMetadata]
	Players      cardinal.Read[PlayerTag]
	Downed       cardinal.Read[DownedState]
	DashStates   cardinal.Read[DashState]
	LevelUps     cardinal.Read[LevelUpMode]
	Invulnerable cardinal.Read[Invulnerable]
	Wildcards    cardinal.Read[PlayerWildcards]
	Stats        cardinal.Read[Stats]
	Debug        cardinal.ReadSingleton[DebugFlags]
	Phase        cardinal.ReadSingleton[GamePhase]

	EnemyDeaths   cardinal.Send[EnemyDeathSignal]
	BossDeaths    cardinal.Send[BossDeathSignal]
	MetricsDamage cardinal.Send[DamageAppliedSignal]
	ProjResolved  cardinal.Send[ProjectileDamageResolvedSignal]
	DamageEvents  cardinal.Emit[DamageApplied]
	EnemyHPEvents cardinal.Emit[EnemyHealthUpdate]
	BossHPEvents  cardinal.Emit[BossHealthUpdate]
	BossDeathEvts cardinal.Emit[BossDeath]
	ConstructEvts cardinal.Emit[ConstructHealthUpdate]
	ShieldEvents  cardinal.Emit[ShieldStateChanged]
}

// Run resolves every ApplyDamageSignal emitted earlier this tick.
func (s DamageProcessingSystem) Run(t cardinal.Tick) {
	manualCombat := s.Phase.Get().ManualCombat

	for evt := range s.Incoming.All() {
		entityType := s.resolveEntityType(evt.Target, evt.EntityType)
		if entityType == "" {
			continue
		}

		if manualCombat && s.dealtByManualPlayer(evt, entityType) {
			evt.Damage *= manualCombatDamageMult
		}

		held, holdsWildcards := s.applyWildcards(&evt)

		evt.DamageBefore = evt.Damage
		switch crit := ResolveCriticalStrike(t.Number, evt); {
		case crit.IsCrit:
			evt.Damage = crit.Damage
			evt.IsCrit = true
			evt.CritTiers = crit.Tiers
		case holdsWildcards:
			evt.Damage *= WildcardStat(held.NonCritDamageMultiplier)
		}

		switch entityType {
		case EntityTypeEnemy:
			s.applyToEnemy(t, evt)
		case EntityTypePlayer:
			s.applyToPlayer(t, evt)
		case EntityTypeBoss:
			s.applyToBoss(t, evt)
		case EntityTypeConstruct:
			s.applyToConstruct(t, evt)
		}
	}
}

func (s DamageProcessingSystem) resolveEntityType(target cardinal.Entity, hint string) string {
	if hint == "" {
		return s.inferEntityType(target)
	}

	if hint == EntityTypeEnemy && s.Bosses.Has(target) {
		return EntityTypeBoss
	}

	return hint
}

func (s DamageProcessingSystem) inferEntityType(target cardinal.Entity) string {
	if s.Bosses.Has(target) {
		return EntityTypeBoss
	}

	if s.Players.Has(target) {
		return EntityTypePlayer
	}

	if s.Enemies.Has(target) {
		return EntityTypeEnemy
	}

	if s.Constructs.Has(target) {
		return EntityTypeConstruct
	}

	return ""
}

func (s DamageProcessingSystem) applyWildcards(evt *ApplyDamageSignal) (PlayerWildcards, bool) {
	if evt.Damage <= 0 || evt.IsHealing || evt.Caster.IsZero() {
		return PlayerWildcards{}, false
	}

	if !s.Players.Has(evt.Caster) {
		return PlayerWildcards{}, false
	}

	held, _ := s.Wildcards.Get(evt.Caster)
	evt.Damage *= held.DamageMultiplierFor(evt.IsDoT, evt.SourceKind)
	evt.Damage *= s.Debug.Get().EffectivePlayerDamageMultiplier()

	if held.CritDamageBonus > 0 && evt.Crit.Multiplier > 1 {
		evt.Crit.Multiplier += held.CritDamageBonus
	}

	return held, true
}

func (s DamageProcessingSystem) applyToEnemy(t cardinal.Tick, evt ApplyDamageSignal) {
	enemyTag, ok := s.Enemies.Get(evt.Target)
	if !ok {
		return
	}

	curHP, ok := s.Health.Get(evt.Target)
	if !ok || curHP.HP <= 0 {
		return
	}

	hpBefore := curHP.HP
	effective := calculateDamage(evt.Damage, 0)
	pos, _ := s.Positions.Get(evt.Target)

	hp := s.Health.Mut(evt.Target)
	hp.HP = clampHP(hp.HP-effective, hp.MaxHP)

	if hp.HP <= 0 && s.tryLightFuse(t.Number, evt.Target, enemyTag.Type) {
		hp.HP = 1
	}

	if rb, hasRB := s.RoomBounds.Get(evt.Target); hasRB && rb.RoomID > 0 && !rb.Active {
		s.RoomBounds.Mut(evt.Target).Active = true
	}

	s.EnemyHPEvents.Send(EnemyHealthUpdate{
		Enemy:  evt.Target,
		HP:     hp.HP,
		MaxHP:  hp.MaxHP,
		Damage: effective,
	})

	if hp.HP <= 0 {
		s.scheduleOnKillHooks(t.Number, evt, pos, EntityTypeEnemy, effective)
		scheduleEnemyDeath(
			s.Delayed.Mut(), t.Number, enemyDeathEventDelaySeconds, EnemyDeath{Enemy: evt.Target, Pos: pos},
		)
		s.EnemyDeaths.Send(EnemyDeathSignal{
			Enemy:           evt.Target,
			EnemyType:       enemyTag.Type,
			IsElite:         enemyTag.IsElite,
			KilledBy:        evt.Caster,
			Pos:             pos,
			SourceAbilityID: resolveSourceAbility(evt),
		})
	}

	s.emitDamageApplied(t.Number, evt, effective, EntityTypeEnemy, hpBefore)

	// The enemy's own pierce value, as authored: Rampage substitutes no default for an enemy.
	stats, _ := s.EnemyStats.Get(evt.Target)

	s.emitProjResolved(evt, EntityTypeEnemy, hpBefore, 0, false, stats.PierceValue)
}

// dealtByManualPlayer reports whether a damage of a Combat Dungeon is one the mode doubles: dealt
// by a player, who in that mode attacks by hand, to an enemy, a boss or a construct. Whatever the
// player's damage comes from counts, a swing, a DoT's tick or a hook that follows a kill: the rule
// reads the caster and the target, not the hit (Rampage's damage_processing.go:50 and
// combatmovequery.IsManualPlayer, internal/combatmove/query/query.go:25).
func (s DamageProcessingSystem) dealtByManualPlayer(evt ApplyDamageSignal, targetType string) bool {
	if evt.Damage <= 0 || !s.Players.Has(evt.Caster) {
		return false
	}

	return targetType == EntityTypeEnemy || targetType == EntityTypeBoss || targetType == EntityTypeConstruct
}

// tryLightFuse is an exploding mob's death sequence: a killing blow does not kill it, it lights its
// fuse, and only the fuse running out removes it (MobFuseDetonationSystem). It reports whether the
// mob survives the blow. A blow that lands while the fuse burns is absorbed and changes nothing.
//
// The fuse is lit the way the mob's own trigger lights it: the mob's fuse ability is started, which
// is what gives a client the countdown and the telegraph, and the cast lock is stamped. The lock is
// stamped whether or not the ability could be started, so the mob always goes off after the fuse
// (Rampage's LightFuseOnLethalDamage, internal/enemies/systems/enemy_death_fuse.go:48).
func (s DamageProcessingSystem) tryLightFuse(tick cardinal.TickNum, target cardinal.Entity, mobType string) bool {
	if _, fuses := s.BlastMobTypes[mobType]; !fuses {
		return false
	}

	mobState, ok := s.MobAbilities.Get(target)
	if !ok {
		return false
	}

	if mobState.CastLockUntilTick != 0 {
		return true // fuse already burning
	}

	s.startMobAbility(target, explodingMobFuseAbilityID)
	s.MobAbilities.Mut(target).CastLockUntilTick = tick + mobState.CastLockDurationTicks

	return true
}

// startMobAbility starts mob's ability abilityID as the mob's own trigger would, and reports whether
// it did. An ability that is idle or awaits a command, and is not cooling down, starts targeting.
// One that is already under way or cooling down is left alone (Rampage's triggerMobAbilityByOwner,
// internal/enemies/systems/mob_ability.go:428).
func (s DamageProcessingSystem) startMobAbility(mob cardinal.Entity, abilityID string) bool {
	for e, inst := range s.Instances.Of(mob) {
		if inst.Kit.AbilityID != abilityID {
			continue
		}

		rt, ok := s.Runtimes.Get(e)
		if !ok {
			return false
		}

		switch rt.Phase {
		case AbilityPhaseIdle, AbilityPhaseAwaitingCommand:
			if rt.CooldownStarted && rt.CooldownRemaining > 0 {
				return false
			}

			started := s.Runtimes.Mut(e)
			started.Phase = AbilityPhaseTargeting
			started.HasTarget = false

			return true
		case AbilityPhaseTargeting, AbilityPhaseCasting:
			return false
		}

		return false
	}

	return false
}

func (s DamageProcessingSystem) applyToPlayer(t cardinal.Tick, evt ApplyDamageSignal) {
	if !s.Players.Has(evt.Target) {
		return
	}

	if evt.Damage < 0 {
		s.applyHealToPlayer(t.Number, evt)
		return
	}

	if s.isPlayerDamageBlocked(evt.Target) {
		s.emitProjResolved(evt, EntityTypePlayer, 0, 0, false, DefaultPierceValue)
		return
	}

	hpCur, ok := s.Health.Get(evt.Target)
	if !ok {
		return
	}

	hpBefore := hpCur.HP
	dmg := evt.Damage

	if evt.SourceBossID != "" && evt.SourceDmgMult > 0 {
		dmg *= evt.SourceDmgMult
	} else {
		dmg = s.applyCasterDamageDealtMult(evt.Caster, dmg)
	}

	if dash, hasDash := s.DashStates.Get(evt.Target); hasDash && dash.IsDashing && dash.DamageTakenMultiplier > 0 {
		dmg *= dash.DamageTakenMultiplier
	}

	effective := calculateDamage(dmg, 0)
	effective = s.absorbPetShield(evt.Target, effective)

	if effective <= 0 {
		s.emitProjResolved(evt, EntityTypePlayer, hpBefore, 0, false, DefaultPierceValue)
		return
	}

	s.noteDownCause(evt)

	s.HealthIntents.Push(HealthIntent{Player: evt.Target, DeltaHP: -effective})

	s.emitDamageApplied(t.Number, evt, effective, EntityTypePlayer, hpBefore)
	s.emitProjResolved(evt, EntityTypePlayer, hpBefore, 0, false, DefaultPierceValue)
}

func (s DamageProcessingSystem) applyHealToPlayer(tick cardinal.TickNum, evt ApplyDamageSignal) {
	heal := calculateDamage(evt.Damage, 0)
	if heal >= 0 {
		return
	}

	s.HealthIntents.Push(HealthIntent{Player: evt.Target, DeltaHP: -heal})
	s.emitDamageApplied(tick, evt, heal, EntityTypePlayer, 0)
}

func (s DamageProcessingSystem) isPlayerDamageBlocked(target cardinal.Entity) bool {
	if s.Debug.Get().InvulnerabilityEnabled {
		return true
	}

	if lum, ok := s.LevelUps.Get(target); ok && lum.Protected {
		return true
	}

	if iv, ok := s.Invulnerable.Get(target); ok && iv.Source != InvulnerableSourceNone {
		return true
	}

	return false
}

func (s DamageProcessingSystem) applyCasterDamageDealtMult(caster cardinal.Entity, dmg float32) float32 {
	if dmg <= 0 || caster.IsZero() {
		return dmg
	}

	if !s.Enemies.Has(caster) && !s.Bosses.Has(caster) {
		return dmg
	}

	if cs, ok := s.Stats.Get(caster); ok && cs.DamageDealtMultiplier > 0 {
		return dmg * cs.DamageDealtMultiplier
	}

	return dmg
}

func (s DamageProcessingSystem) absorbPetShield(target cardinal.Entity, dmg int) int {
	cur, ok := s.PetShields.Get(target)
	if !ok || !cur.Active || cur.RemainingAbsorb <= 0 || dmg <= 0 {
		return dmg
	}

	shield := s.PetShields.Mut(target)
	absorbed := min(dmg, shield.RemainingAbsorb)
	shield.RemainingAbsorb -= absorbed

	if shield.RemainingAbsorb <= 0 {
		shield.RemainingAbsorb = 0
		shield.Active = false
	}

	s.ShieldEvents.Send(ShieldStateChanged{
		Owner:           target,
		VisualPetID:     shield.VisualPetID,
		Active:          shield.Active,
		RemainingAbsorb: shield.RemainingAbsorb,
		MaxAbsorb:       shield.MaxAbsorb,
	})

	return dmg - absorbed
}

func (s DamageProcessingSystem) noteDownCause(evt ApplyDamageSignal) {
	tag, ok := s.Players.Get(evt.Target)
	if !ok || tag.IsBot {
		return
	}

	if ds, hasDS := s.Downed.Get(evt.Target); hasDS && ds.IsDowned {
		return
	}

	src := LastHit{
		Type:      CauseOther,
		AbilityID: resolveSourceAbility(evt),
		Tag:       evt.Tag,
	}

	if evt.Caster.IsZero() && evt.SourceBossID != "" {
		src.Type = CauseBoss
		src.EnemyType = evt.SourceBossID
	} else if !evt.Caster.IsZero() {
		if et, isEnemy := s.Enemies.Get(evt.Caster); isEnemy {
			src.EnemyType = et.Type
			switch {
			case et.IsBoss:
				src.Type = CauseBoss
			case et.IsElite:
				src.Type = CauseElite
			default:
				src.Type = CauseEnemy
			}
		} else if s.Players.Has(evt.Caster) {
			src.Type = CausePlayer
		}
	}

	if cur, hasCur := s.LastHits.Get(evt.Target); !hasCur || cur != src {
		s.LastHits.Set(evt.Target, src)
	}
}

func (s DamageProcessingSystem) applyToBoss(t cardinal.Tick, evt ApplyDamageSignal) {
	bossMeta, ok := s.Bosses.Get(evt.Target)
	if !ok {
		return
	}

	curHP, ok := s.Health.Get(evt.Target)
	if !ok || curHP.HP <= 0 {
		return
	}

	hpBefore := curHP.HP
	effective := calculateDamage(evt.Damage, bossMeta.DefenseMultiplier)

	if evt.Damage >= 0 && effective < 1 {
		effective = 1
	}

	hp := s.Health.Mut(evt.Target)
	hp.HP = clampHP(hp.HP-effective, hp.MaxHP)

	s.BossHPEvents.Send(BossHealthUpdate{
		Boss:      evt.Target,
		BossID:    bossMeta.BossID,
		CurrentHP: hp.HP,
		MaxHP:     hp.MaxHP,
		Change:    -effective,
		Reason:    "ability_damage",
	})

	if hp.HP <= 0 {
		pos, _ := s.Positions.Get(evt.Target)
		s.scheduleOnKillHooks(t.Number, evt, pos, EntityTypeBoss, effective)
		s.BossDeathEvts.Send(BossDeath{Boss: evt.Target})
		s.BossDeaths.Send(BossDeathSignal{
			Boss:            evt.Target,
			BossID:          bossMeta.BossID,
			Featured:        bossMeta.Featured,
			KilledBy:        evt.Caster,
			Pos:             pos,
			SourceAbilityID: resolveSourceAbility(evt),
		})
	}

	s.emitDamageApplied(t.Number, evt, effective, EntityTypeBoss, hpBefore)
	s.emitProjResolved(evt, EntityTypeBoss, hpBefore, bossMeta.DefenseMultiplier, true, DefaultPierceValue)
}

func (s DamageProcessingSystem) applyToConstruct(t cardinal.Tick, evt ApplyDamageSignal) {
	if !s.Constructs.Has(evt.Target) {
		return
	}

	curHP, ok := s.Health.Get(evt.Target)
	if !ok || curHP.HP <= 0 {
		return
	}

	hpBefore := curHP.HP
	effective := calculateDamage(evt.Damage, 0)

	hp := s.Health.Mut(evt.Target)
	hp.HP = clampHP(hp.HP-effective, hp.MaxHP)

	if hp.HP <= 0 {
		s.Constructs.Mut(evt.Target).IsAlive = false
		pos, _ := s.Positions.Get(evt.Target)
		s.scheduleOnKillHooks(t.Number, evt, pos, EntityTypeConstruct, effective)
	} else {
		s.ConstructEvts.Send(ConstructHealthUpdate{
			Construct: evt.Target,
			CurrentHP: hp.HP,
			MaxHP:     hp.MaxHP,
			Change:    -effective,
		})
	}

	s.emitDamageApplied(t.Number, evt, effective, EntityTypeConstruct, hpBefore)
	s.emitProjResolved(evt, EntityTypeConstruct, hpBefore, 0, false, DefaultPierceValue)
}

func (s DamageProcessingSystem) emitDamageApplied(
	tick cardinal.TickNum,
	evt ApplyDamageSignal,
	actual int,
	targetType string,
	hpBefore int,
) {
	effective, overkill := splitEffectiveDamage(actual, hpBefore)

	s.DamageEvents.Send(DamageApplied{
		Target:             evt.Target,
		Source:             evt.Caster,
		Damage:             actual,
		Tag:                evt.Tag,
		IsCrit:             evt.IsCrit,
		IsStatusEffectTick: evt.IsDoT,
	})

	if evt.IsCrit && actual != 0 {
		s.scheduleOnCritHooks(tick, evt, targetType, actual)
	}

	if !evt.Target.IsZero() && actual != 0 {
		s.MetricsDamage.Send(DamageAppliedSignal{
			Source:          evt.Caster,
			Target:          evt.Target,
			Amount:          actual,
			EffectiveAmount: effective,
			OverkillAmount:  overkill,
			TargetHPBefore:  hpBefore,
			TargetType:      targetType,
			SourceAbilityID: resolveSourceAbility(evt),
			Tag:             evt.Tag,
			IsCrit:          evt.IsCrit,
			CritTiers:       evt.CritTiers,
		})
	}
}

// killSnapshotKit returns the kit an on_kill or on_crit follow-up runs on. Rampage rebuilds a
// follow-up's ability instance from the hit's kill snapshot (KillTriggerSnapshot.ToAbilityInstance),
// which keeps the ability's ID and the hook lists a follow-up hands on, and has no crit settings, no
// stack payoffs and no melee hooks: a follow-up's own damage and DoTs cannot crit. The kit is
// copied, not edited: its Lists are values.
func killSnapshotKit(kit AbilityKit) AbilityKit {
	kit.Crit = CritConfig{}
	kit.OnMeleeHit.Reset()
	kit.OnStackThreshold.Reset()

	return kit
}

func (s DamageProcessingSystem) scheduleOnKillHooks(
	tick cardinal.TickNum,
	evt ApplyDamageSignal,
	pos Position,
	targetType string,
	actual int,
) {
	if actual <= 0 || !evt.HasKit || evt.Kit.OnKill.Len() == 0 {
		return
	}

	casterPos, _ := s.Positions.Get(evt.Caster)
	followUpKit := killSnapshotKit(evt.Kit)
	q := s.Delayed.Mut()

	for hook := range evt.Kit.OnKill.Values() {
		if !damageKindAllows(hook.OnlyDamageKind, evt) {
			continue
		}

		enqueuePostDamageHook(q, tick, HookContext{
			Caster:        evt.Caster,
			Target:        evt.Target,
			CasterPos:     casterPos,
			TargetPos:     TargetPointOf(pos),
			AbilityID:     evt.Kit.AbilityID,
			Kit:           followUpKit,
			HasKit:        true,
			Spec:          hook,
			ContextDamage: float64(actual),
			Trigger:       TriggerOnKill,
			EntityType:    targetType,
			SourceKind:    evt.SourceKind,
			Projectile:    evt.Projectile,
		})
	}
}

func (s DamageProcessingSystem) scheduleOnCritHooks(
	tick cardinal.TickNum,
	evt ApplyDamageSignal,
	targetType string,
	actual int,
) {
	if !evt.HasKit || evt.Kit.OnCrit.Len() == 0 {
		return
	}

	targetPos, ok := s.Positions.Get(evt.Target)
	if !ok {
		return
	}

	casterPos, _ := s.Positions.Get(evt.Caster)
	// Strip OnCrit from descendant kit to prevent recursive OnCrit loops. Assigning a kit copies
	// it: its Lists are values.
	descendantKit := killSnapshotKit(evt.Kit)
	descendantKit.OnCrit.Reset()

	q := s.Delayed.Mut()

	for hook := range evt.Kit.OnCrit.Values() {
		if !damageKindAllows(hook.OnlyDamageKind, evt) {
			continue
		}

		enqueuePostDamageHook(q, tick, HookContext{
			Caster:        evt.Caster,
			Target:        evt.Target,
			CasterPos:     casterPos,
			TargetPos:     TargetPointOf(targetPos),
			AbilityID:     evt.Kit.AbilityID,
			Kit:           descendantKit,
			HasKit:        true,
			Spec:          hook,
			ContextDamage: float64(actual),
			Trigger:       TriggerOnCrit,
			EntityType:    targetType,
			SourceKind:    evt.SourceKind,
			Projectile:    evt.Projectile,
		})
	}
}

func (s DamageProcessingSystem) emitProjResolved(
	evt ApplyDamageSignal,
	targetType string,
	hpBefore int,
	resistance float32,
	minFloor bool,
	pierce int,
) {
	if !evt.UseProjBudget || evt.Projectile.IsZero() {
		return
	}

	budget := evt.Damage
	if evt.IsCrit {
		budget = evt.DamageBefore
	}

	resolved := calculateDamage(budget, resistance)
	if minFloor && resolved < 1 && budget > 0 {
		resolved = 1
	}

	s.ProjResolved.Send(ProjectileDamageResolvedSignal{
		Projectile:       evt.Projectile,
		Target:           evt.Target,
		TargetType:       targetType,
		TargetHPBefore:   hpBefore,
		TargetResistance: resistance,
		TargetPierce:     pierce,
		MinDamageFloor:   minFloor,
		DamageBudget:     budget,
		WasLethal:        resolved > 0 && resolved >= hpBefore,
		OverkillEnabled:  evt.OverkillEnabled,
	})
}

func damageKindAllows(onlyKind string, evt ApplyDamageSignal) bool {
	switch onlyKind {
	case "":
		return true
	case damageKindDoT:
		return evt.IsDoT
	default:
		return !evt.IsDoT && sourceKindString(evt.SourceKind) == onlyKind
	}
}

// sourceKindString is Rampage's name for a delivery kind, which is what a hook's onlyDamageKind
// names (internal/abilities/events/hook_types.go:28).
func sourceKindString(k SourceKind) string {
	switch k {
	case SourceKindProjectile:
		return "projectile"
	case SourceKindAoE:
		return "aoe"
	case SourceKindArc:
		return "arc"
	case SourceKindDirect:
		return "direct"
	case SourceKindOrb:
		return "orb"
	case SourceKindLaser:
		return "laser"
	case SourceKindUnknown:
		return ""
	}

	return ""
}

func resolveSourceAbility(evt ApplyDamageSignal) string {
	if evt.SourceAbilityID != "" {
		return evt.SourceAbilityID
	}

	return evt.Kit.AbilityID
}

func clampHP(hp, maxHP int) int {
	if hp < 0 {
		return 0
	}

	if hp > maxHP {
		return maxHP
	}

	return hp
}

// PlayerHealthSystem drains the queue of HealthIntents, updates player HP, and transitions players
// to DownedState at 0 HP instead of destroying them. While GamePhase.Paused is true it takes
// nothing, and the intents wait in the queue, in order.
type PlayerHealthSystem struct {
	BleedoutDurations []float64 // indexed by ConsecutiveDownedCount-1

	Phase      cardinal.ReadSingleton[GamePhase]
	Intents    cardinal.Drain[HealthIntent]
	Health     cardinal.Write[Health]
	Downed     cardinal.Write[DownedState]
	Metrics    cardinal.Write[Metric]
	Velocities cardinal.Write[Velocity]
	Dashes     cardinal.Write[DashState]
	LastHits   cardinal.Write[LastHit]
	Players    cardinal.Read[PlayerTag]
	Positions  cardinal.Read[Position]

	HealthReqs cardinal.Send[HealthUpdateRequestSignal]
	DownedEvts cardinal.Emit[PlayerDowned]
}

// Run applies queued player health deltas when gameplay is not paused.
func (s PlayerHealthSystem) Run(t cardinal.Tick) {
	if s.Phase.Get().Paused {
		return
	}

	for intent := range s.Intents.All() {
		s.applyIntent(t.Number, intent)
	}
}

func (s PlayerHealthSystem) applyIntent(tick cardinal.TickNum, intent HealthIntent) {
	playerTag, ok := s.Players.Get(intent.Player)
	if !ok {
		return
	}

	if ds, hasDS := s.Downed.Get(intent.Player); hasDS && ds.IsDowned {
		return
	}

	curHP, ok := s.Health.Get(intent.Player)
	if !ok {
		return
	}

	oldHP := curHP.HP
	hp := s.Health.Mut(intent.Player)
	hp.HP = clampHP(hp.HP+intent.DeltaHP, hp.MaxHP)

	if hp.HP == 0 {
		s.enterDowned(tick, intent.Player, playerTag, oldHP, hp.MaxHP)
		return
	}

	change := hp.HP - oldHP

	reason := "heal"
	if change < 0 {
		reason = "damage"
	}

	s.HealthReqs.Send(HealthUpdateRequestSignal{
		Entity:        intent.Player,
		Nickname:      playerTag.Nickname,
		CurrentHP:     hp.HP,
		MaxHP:         hp.MaxHP,
		Change:        change,
		DisplayChange: intent.DeltaHP,
		Reason:        reason,
	})
}

func (s PlayerHealthSystem) enterDowned(
	tick cardinal.TickNum,
	player cardinal.Entity,
	tag PlayerTag,
	oldHP, maxHP int,
) {
	if m := s.Metrics.Mut(player); m != nil {
		m.Deaths++
	} else {
		s.Metrics.Set(player, Metric{Deaths: 1})
	}

	prev, _ := s.Downed.Get(player)
	count := prev.ConsecutiveDownedCount + 1
	bleedout := s.bleedoutFor(count)

	s.Downed.Set(player, DownedState{
		IsDowned:               true,
		DownedAtTick:           tick,
		ConsecutiveDownedCount: count,
		BleedoutDuration:       bleedout,
	})

	if v := s.Velocities.Mut(player); v != nil {
		*v = Velocity{}
	}

	if d := s.Dashes.Mut(player); d != nil && d.IsDashing {
		d.IsDashing = false
	}

	// Consume LastHit so the next down records fresh causes.
	s.LastHits.Delete(player)

	s.HealthReqs.Send(HealthUpdateRequestSignal{
		Entity:    player,
		Nickname:  tag.Nickname,
		CurrentHP: 0,
		MaxHP:     maxHP,
		Change:    -oldHP,
		Reason:    "downed",
	})

	pos, _ := s.Positions.Get(player)
	s.DownedEvts.Send(PlayerDowned{
		Player:           player,
		Nickname:         tag.Nickname,
		Pos:              pos,
		BleedoutDuration: bleedout,
	})
}

func (s PlayerHealthSystem) bleedoutFor(consecutive int) float64 {
	if s.Phase.Get().TowerMode {
		return 0
	}

	if len(s.BleedoutDurations) == 0 {
		return defaultBleedoutSec
	}

	idx := min(max(consecutive-1, 0), len(s.BleedoutDurations)-1)

	return s.BleedoutDurations[idx]
}

// HealthUpdateEmitterSystem assigns unique per-tick EventIDs to HealthUpdate client events.
type HealthUpdateEmitterSystem struct {
	Requests cardinal.Recv[HealthUpdateRequestSignal]
	Updates  cardinal.Emit[HealthUpdate]
}

// Run emits deduplicated HealthUpdate events for every request received this tick.
func (s HealthUpdateEmitterSystem) Run(t cardinal.Tick) {
	var seq uint64

	for req := range s.Requests.All() {
		seq++
		s.Updates.Send(HealthUpdate{
			Entity:        req.Entity,
			Nickname:      req.Nickname,
			CurrentHP:     req.CurrentHP,
			MaxHP:         req.MaxHP,
			Change:        req.Change,
			DisplayChange: req.DisplayChange,
			Reason:        req.Reason,
			EventID:       healthEventID(t.Number, seq, req.Entity),
		})
	}
}

// healthEventID returns "hp_<tick>_<seq>_<entity>", unique within a shard's history.
func healthEventID(tick cardinal.TickNum, seq uint64, e cardinal.Entity) string {
	// The longest ID is 65 bytes: "hp_", three 20-digit numbers and two separators. It fits the
	// buffer, so the string is the only allocation.
	var scratch [72]byte

	id := append(scratch[:0], "hp_"...)
	id = strconv.AppendUint(id, uint64(tick), 10)
	id = append(id, '_')
	id = strconv.AppendUint(id, seq, 10)
	id = append(id, '_')
	id = strconv.AppendUint(id, uint64(e), 10)

	return string(id)
}

// MetricTrackingSystem records per-player damage dealt, received, ally healing, and kills.
type MetricTrackingSystem struct {
	Phase       cardinal.ReadSingleton[GamePhase]
	DamageEvts  cardinal.Recv[DamageAppliedSignal]
	EnemyDeaths cardinal.Recv[EnemyDeathSignal]
	BossDeaths  cardinal.Recv[BossDeathSignal]
	Metrics     cardinal.Write[Metric]
}

// Run updates player combat metrics for every damage and death signal in this tick.
func (s MetricTrackingSystem) Run(cardinal.Tick) {
	if s.Phase.Get().Paused {
		return
	}

	for evt := range s.DamageEvts.All() {
		s.trackDamage(evt)
	}

	for evt := range s.EnemyDeaths.All() {
		s.creditKill(evt.KilledBy, evt.IsElite)
	}

	for evt := range s.BossDeaths.All() {
		if evt.Featured {
			s.creditKill(evt.KilledBy, true)
		}
	}
}

func (s MetricTrackingSystem) trackDamage(evt DamageAppliedSignal) {
	if evt.Target.IsZero() || evt.Amount == 0 {
		return
	}

	if evt.Amount < 0 {
		if !evt.Source.IsZero() && evt.Source != evt.Target {
			if m := s.Metrics.Mut(evt.Source); m != nil {
				m.HealingDone += -evt.Amount
			}
		}

		return
	}

	if !evt.Source.IsZero() {
		if m := s.Metrics.Mut(evt.Source); m != nil {
			m.DamageDealt += evt.Amount
			if evt.TargetType == EntityTypeBoss {
				m.BossDamageDealt += evt.Amount
			}
		}
	}

	if m := s.Metrics.Mut(evt.Target); m != nil {
		m.DamageReceived += evt.Amount
	}
}

func (s MetricTrackingSystem) creditKill(killer cardinal.Entity, isElite bool) {
	if killer.IsZero() {
		return
	}

	if m := s.Metrics.Mut(killer); m != nil {
		m.MobsDefeated++
		if isElite {
			m.EliteKills++
		}
	}
}
