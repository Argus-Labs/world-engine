package parity_test

import (
	"math"
	"strconv"
	"strings"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// This file is the bridge: how a value Rampage recorded becomes the value of the port's type that
// stands for it. BOUNDARY.md lists every mapping made here and every field either side has alone.
// Nothing here decides what combat does: a bridge renames, narrows and re-keys, and where Rampage
// keeps a value in another unit (milliseconds, a string of an entity ID) it converts the unit.

// hookKinds are the hook kinds the port handles, by the name Rampage dispatches them under. Any
// other hook keeps Rampage's name as its kind: the port passes it through to systems outside combat.
var hookKinds = map[string]combat.HookKind{
	"applyDamage_hook":        combat.HookApplyDamage,
	"rend_hook":               combat.HookRend,
	"applyStacks_hook":        combat.HookApplyStacks,
	"consumeStacks_hook":      combat.HookConsumeStacks,
	"applyStun_hook":          combat.HookApplyStun,
	"applyDoT_hook":           combat.HookApplyDot,
	"removeDoT_hook":          combat.HookRemoveDot,
	"applyBuff_hook":          combat.HookApplyBuff,
	"removeStatusEffect_hook": combat.HookRemoveStatus,
}

// hookNames are the dispatch names of the hook types whose name is not the type with "_hook" after
// it, as Rampage's MapHookTypeToHookName has them (ability_cast.go:926).
var hookNames = map[string]string{
	"dash":            "dash_hook",
	"playVFX":         "spawn_vfx_hook",
	"spawnVfx":        "spawn_vfx_hook",
	"spawnProjectile": "spawn_projectile_hook",
	"cameraShake":     "camera_shake_hook",
}

func hookKind(dispatchName string) combat.HookKind {
	if kind, ok := hookKinds[dispatchName]; ok {
		return kind
	}

	return combat.HookKind(dispatchName)
}

// hookKindOfType returns the kind of a hook as an ability's hook list names it.
func hookKindOfType(hookType string) combat.HookKind {
	if name, ok := hookNames[hookType]; ok {
		return hookKind(name)
	}

	return hookKind(hookType + "_hook")
}

// params reads a hook's parameters, which the trace holds as the object ability JSON has: a number
// as a float32, a flag as a bool, a name as a string. A parameter the hook does not set reads as
// the zero value, which is what the port's HookSpec holds for it.
type params struct{ r rv }

func (p params) value(key string) rv {
	if p.r.isNil() {
		return rv{}
	}

	return p.r.opt(key)
}

// num reads a number. A number authored as an expression over the hook's context
// ("$ctx.SourceDamage * 0.3") reads as 0, the value a HookSpec holds for a parameter left out:
// Rampage's handlers evaluate the expression when they run (hook_utils.go:264), and the port's
// HookSpec has a float32 and nothing to evaluate. DIVERGENCES.md has what follows from it.
func (p params) num(key string) float32 {
	v := p.value(key)
	if v.isNil() || isExpression(v) {
		return 0
	}

	return v.f32()
}

// isExpression reports whether a parameter's value is an expression over the hook's context.
func isExpression(v rv) bool {
	s, ok := v.v.(string)

	return ok && strings.HasPrefix(s, "$ctx.")
}

func (p params) count(key string) int { return int(p.num(key)) }

func (p params) text(key string) string {
	if v := p.value(key); !v.isNil() {
		return v.str()
	}

	return ""
}

func (p params) flag(key string) bool {
	if v := p.value(key); !v.isNil() {
		return v.boolean()
	}

	return false
}

// targetsSelf reports whether a hook's targetId names its caster. Rampage resolves the parameter in
// ResolveTargetEntityID (hook_context_resolver.go:328): empty or a word for the target means the
// context's target, anything else it knows means the caster.
func targetsSelf(targetID string) bool {
	switch strings.ToLower(targetID) {
	case "", "$ctx.targetentity", "target":
		return false
	}

	return true
}

// hookSpec is the port's typed form of one hook's parameters.
func hookSpec(kind combat.HookKind, raw rv) combat.HookSpec {
	p := params{r: raw}
	spec := combat.HookSpec{
		Kind:                kind,
		OnlyEntityType:      p.text("onlyEntityType"),
		OnlyTriggerType:     combat.TriggerType(p.text("onlyTriggerType")),
		OnlyAoETag:          p.text("onlyAoETag"),
		AoEZone:             p.text("aoeZone"),
		OnlyDamageKind:      p.text("onlyDamageKind"),
		HitsOnTarget:        p.count("hitsOnTarget"),
		MinUniqueTargets:    p.count("minUniqueTargets"),
		ExcludeMobPrefix:    p.text("excludeMobTypePrefix"),
		PreExecuteDelaySec:  p.num("preExecuteDelay"),
		LaunchVFXID:         p.text("launchVfxId"),
		SourceAbilityID:     p.text("sourceAbilityId"),
		TargetSelf:          targetsSelf(p.text("targetId")),
		Damage:              p.num("damage"),
		ModifierAmount:      p.num("powerModifier"),
		DamageMultiplier:    p.num("damageMultiplier"),
		DamageFalloff:       p.num("damageFalloffMultiplier"),
		RoundDamage:         p.flag("roundDamage"),
		CritInnerRadiusOnly: p.flag("critInnerRadiusOnly"),
		Tag:                 p.text("tag"),
		StatusKind:          p.text("statusKind"),
		EffectID:            p.text("effectId"),
		DurationSec:         p.num("duration"),
		TickIntervalSec:     p.num("tickInterval"),
		Potency:             p.num("potency"),
		StackBehavior:       p.text("stackBehavior"),
		IsInfinite:          p.flag("isInfinite"),
		RemoveAllDots:       p.flag("removeAllDoTs"),
		BuffType:            p.text("buffType"),
		ReturnMarkAmplifier: p.num("returnMarkAmplifier"),
		StackKey:            p.text("stackKey"),
		StackCount:          p.count("stacks"),
		MaxStacks:           p.count("maxStacks"),
		StackThreshold:      p.count("threshold"),
		ConsumeOnThreshold:  p.flag("consumeOnThreshold"),
		PrivateStack:        p.flag("private"),
		SlowPerStep:         p.num("slowPerStep"),
		SlowStepSize:        p.count("slowStepSize"),
	}

	// Two hooks keep what the port calls Damage and Tag under a name of their own.
	switch kind { //nolint:exhaustive // only these two differ
	case combat.HookApplyDot:
		spec.Damage = p.num("damagePerTick")
	case combat.HookRemoveDot:
		spec.Tag = p.text("dotTagToRemove")
	}

	return spec
}

// tagList is a hook's tags, which Rampage keeps beside the hook's parameters and the port on the
// HookSpec itself.
func tagList(l rv) cardinal.List[string] {
	if l.isNil() {
		return cardinal.List[string]{}
	}

	var tags []string
	for _, tag := range l.list() {
		tags = append(tags, tag.str())
	}

	return cardinal.ListOf(tags...)
}

func hookList(l rv) cardinal.List[combat.HookSpec] {
	if l.isNil() {
		return cardinal.List[combat.HookSpec]{}
	}

	var specs []combat.HookSpec

	for _, h := range l.list() {
		spec := hookSpec(hookKindOfType(h.get("HookType").str()), h.get("Parameters"))
		spec.Tags = tagList(h.opt("Tags"))
		specs = append(specs, spec)
	}

	return cardinal.ListOf(specs...)
}

// scalingRules are an ability's stat-scaling rules, field for field.
func scalingRules(l rv) cardinal.List[combat.ScalingRule] {
	if l.isNil() {
		return cardinal.List[combat.ScalingRule]{}
	}

	var rules []combat.ScalingRule
	for _, r := range l.list() {
		rules = append(rules, combat.ScalingRule{
			Tag:       r.get("Tag").str(),
			Stat:      r.get("Stat").str(),
			Target:    r.get("Target").str(),
			Operation: r.get("Operation").str(),
			Baseline:  r.get("Baseline").f32(),
			PerPoint:  r.get("PerPoint").f32(),
			RoundUp:   r.get("RoundUp").boolean(),
			Min:       r.get("Min").f32(),
			Max:       r.get("Max").f32(),
			HasMin:    r.get("HasMin").boolean(),
			HasMax:    r.get("HasMax").boolean(),
		})
	}

	return cardinal.ListOf(rules...)
}

// kitOf is the port's AbilityKit for one of Rampage's two forms of an ability's hooks: the ability
// instance, which carries the critical strike settings, and the kill trigger a damage event and a
// DoT carry, which does not.
func kitOf(inst rv) combat.AbilityKit {
	if inst.isNil() {
		return combat.AbilityKit{}
	}

	kit := combat.AbilityKit{
		AbilityID:        inst.get("AbilityID").str(),
		OnProjectileHit:  hookList(inst.opt("OnProjectileHit")),
		OnMeleeHit:       hookList(inst.opt("OnMeleeHit")),
		OnKill:           hookList(inst.opt("OnKill")),
		OnCrit:           hookList(inst.opt("OnCrit")),
		OnStackThreshold: hookList(inst.opt("OnStackThreshold")),
		OnCast:           hookList(inst.opt("OnCast")),
		Scaling:          scalingRules(inst.opt("Scaling")),
	}

	if inst.has("CriticalChance") {
		kit.Crit = combat.CritConfig{
			Chance:         inst.get("CriticalChance").f32(),
			Multiplier:     inst.get("CriticalDamageMultiplier").f32(),
			DotsCanCrit:    inst.get("DoTsCanCrit").boolean(),
			HealingCanCrit: inst.get("HealingCanCrit").boolean(),
		}
	}

	return kit
}

// sourceKinds are the port's SourceKind for each of Rampage's delivery kinds
// (internal/abilities/events/hook_types.go:28). The empty kind is an emitter that set none.
var sourceKinds = map[string]combat.SourceKind{
	"":           combat.SourceKindUnknown,
	"direct":     combat.SourceKindDirect,
	"projectile": combat.SourceKindProjectile,
	"aoe":        combat.SourceKindAoE,
	"arc":        combat.SourceKindArc,
	"orb":        combat.SourceKindOrb,
	"laser":      combat.SourceKindLaser,
}

// sourceKind is the port's SourceKind for Rampage's delivery kind. A kind Rampage does not have
// stops the replay.
func sourceKind(r rv) combat.SourceKind {
	kind, known := sourceKinds[r.str()]
	if !known {
		r.fail("one of Rampage's delivery kinds")
	}

	return kind
}

// whole returns a float32 Rampage sends where the port sends an int. A value with a fraction has no
// counterpart, and stops the replay.
func whole(r rv) int {
	f := r.f32()
	if f != float32(int(f)) {
		r.fail("a whole number")
	}

	return int(f)
}

// deathPos is a death position, which Rampage sends as three coordinates with Y up.
func deathPos(p rv) combat.Position {
	return combat.Position{X: p.get("DeathX").f64(), Y: p.get("DeathZ").f64(), Altitude: p.get("DeathY").f64()}
}

func (o *oracle) ent(r rv) cardinal.Entity { return o.ref(r.u32()) }

// entText is an entity Rampage names by the decimal string of its ID. An empty string is no entity.
func (o *oracle) entText(r rv) cardinal.Entity {
	s := r.str()
	if s == "" {
		return 0
	}

	id, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		r.fail("an entity ID in a string")
	}

	return o.ref(uint32(id))
}

func (o *oracle) hookContext(kind combat.HookKind, c rv) combat.HookContext {
	x := c.get("ExtraData")
	ctx := combat.HookContext{
		Caster: o.ent(c.get("CasterEntity")),
		Target: o.ent(c.get("TargetEntity")),
		CasterPos: combat.Position{
			X:        c.get("CasterPosition").get("X").f64(),
			Y:        c.get("CasterPosition").get("Y").f64(),
			Altitude: c.get("CasterAltY").f64(),
		},
		TargetPos: combat.TargetPoint{
			X: c.get("TargetX").f32(), Y: c.get("TargetZ").f32(), Altitude: c.get("TargetY").f32(),
		},
		AbilityID:       c.get("AbilityID").str(),
		HasKit:          c.get("HasAbilityInstance").boolean(),
		Spec:            hookSpec(kind, c.get("Parameters")),
		ContextDamage:   c.get("ContextDamage").f64(),
		Trigger:         combat.TriggerType(x.get("TriggerType").str()),
		EntityType:      x.get("EntityType").str(),
		SourceKind:      sourceKind(x.get("SourceKind")),
		IsReturning:     x.get("IsReturning").boolean(),
		AuraEntity:      o.ent(x.get("AuraEntity")),
		AoETag:          x.get("AoETag").str(),
		AoEFalloff:      x.get("AoEFalloffMultiplier").f32(),
		KineticMult:     x.get("KineticDamageMultiplier").f32(),
		OnHitEffectMult: x.get("OnHitEffectMultiplier").f32(),
		DamageMult:      x.get("DamageMultiplier").f32(),
		Projectile:      o.ent(x.get("ProjectileEntityID")),
		UseProjBudget:   x.get("UseProjectileDamageBudget").boolean(),
		ProjBudget:      x.get("ProjectileDamageBudget").f32(),
		OverkillEnabled: x.get("OverkillEnabled").boolean(),
		HitsOnTarget:    x.get("HitsOnTarget").integer(),
		UniqueTargets:   x.get("UniqueTargets").integer(),
		StackCount:      int(x.get("StackCount").f32()),
	}

	ctx.Spec.Tags = tagList(c.opt("HookTags"))

	if ctx.HasKit {
		ctx.Kit = kitOf(c.get("AbilityInstance"))
	}

	// A hook can name its target by entity ID, which the port's HookSpec cannot. Rampage's
	// status-effect command does, with the entity the context already has as its target.
	if id, err := strconv.ParseUint(params{r: c.get("Parameters")}.text("targetId"), 10, 32); err == nil {
		switch uint32(id) {
		case c.get("TargetEntity").u32():
			ctx.Spec.TargetSelf = false
		case c.get("CasterEntity").u32():
			ctx.Spec.TargetSelf = true
		default:
			c.get("Parameters").fail("a targetId that is the context's target or caster")
		}
	}

	return ctx
}

func (o *oracle) applyDamage(p rv) combat.ApplyDamageSignal {
	kit := kitOf(p.get("KillTrigger"))

	return combat.ApplyDamageSignal{
		Target:          o.ent(p.get("TargetEntity")),
		Caster:          o.ent(p.get("CasterEntity")),
		Damage:          p.get("Damage").f32(),
		DamageBefore:    p.get("DamageBeforeCrit").f32(),
		Tag:             p.get("Tag").str(),
		EntityType:      p.get("EntityType").str(),
		SourceAbilityID: p.get("SourceAbilityID").str(),
		SourceKind:      sourceKind(p.get("SourceKind")),
		SourceBossID:    p.get("SourceBossID").str(),
		SourceDmgMult:   p.get("SourceDamageMultiplier").f32(),
		Kit:             kit,
		HasKit:          kit.AbilityID != "",
		Crit: combat.CritConfig{
			Chance:         p.get("CriticalStrikeChance").f32(),
			Multiplier:     p.get("CriticalStrikeDamageMultiplier").f32(),
			DotsCanCrit:    p.get("DoTsCanCrit").boolean(),
			HealingCanCrit: p.get("HealingCanCrit").boolean(),
		},
		IsCrit:          p.get("IsCrit").boolean(),
		CritTiers:       p.get("CritTiers").integer(),
		IsDoT:           p.get("IsDoT").boolean(),
		IsHealing:       p.get("IsHealing").boolean(),
		SourceDoT:       o.ent(p.get("SourceDoTEntity")),
		Projectile:      o.ent(p.get("ProjectileEntityID")),
		UseProjBudget:   p.get("UseProjectileDamageBudget").boolean(),
		OverkillEnabled: p.get("OverkillEnabled").boolean(),
	}
}

const msPerSecond = 1000

// ticksCeil is the first tick at or after a time in milliseconds, and ticksFloor the tick a time
// falls in. Rampage stamps delayed work in milliseconds of a clock that moves one tick's length a
// tick; the port counts ticks.
func (o *oracle) ticksCeil(ms int64) cardinal.TickNum {
	step := int64(o.tr.header.TickMS)

	return cardinal.TickNum((ms + step - 1) / step)
}

func (o *oracle) ticksFloor(ms int64) cardinal.TickNum {
	return cardinal.TickNum(ms / int64(o.tr.header.TickMS))
}

func tickNum(r rv) cardinal.TickNum { return cardinal.TickNum(r.u64()) }

// phases maps Rampage's six ability phases to the port's four. The port's cooldown system acts on
// idle, targeting and awaiting a command; the three phases of a cast in progress read as casting.
var phases = map[int]combat.AbilityPhase{
	0: combat.AbilityPhaseIdle,
	1: combat.AbilityPhaseCasting, // waiting for the cast interval
	2: combat.AbilityPhaseCasting, // cooling down
	3: combat.AbilityPhaseAwaitingCommand,
	4: combat.AbilityPhaseTargeting,
	5: combat.AbilityPhaseCasting, // ready to cast
}

// Rampage's collision category bits (system/collision_categories.go:7) for the two the port knows.
// Any other category is moved out of the way of the port's two bits and otherwise kept.
const (
	rampagePlayerBit = 1 << 3
	rampageEnemyBit  = 1 << 4
)

func category(bits uint64) uint32 {
	switch bits {
	case rampagePlayerBit:
		return combat.CollisionCategoryPlayer
	case rampageEnemyBit:
		return combat.CollisionCategoryEnemy
	}

	return uint32(bits<<8) & math.MaxUint32
}

// The rows: one function for each table of the port, from the components Rampage holds on the
// entity. The second result is false when the entity has no such row.

func rowPosition(_ *oracle, m *modelEnt) (combat.Position, bool) {
	tr, ok := m.comps["transform_2d"]
	if !ok {
		return combat.Position{}, false
	}

	pos := combat.Position{X: tr.get("Position").get("X").f64(), Y: tr.get("Position").get("Y").f64()}
	if alt, has := m.comps["altitude"]; has {
		pos.Altitude = alt.get("Height").f64()
	}

	return pos, true
}

func rowVelocity(_ *oracle, m *modelEnt) (combat.Velocity, bool) {
	c, ok := m.comps["velocity_2d"]
	if !ok {
		return combat.Velocity{}, false
	}

	return combat.Velocity{X: c.get("Linear").get("X").f64(), Y: c.get("Linear").get("Y").f64()}, true
}

func rowPlayerTag(_ *oracle, m *modelEnt) (combat.PlayerTag, bool) {
	c, ok := m.comps["playertag"]
	if !ok {
		return combat.PlayerTag{}, false
	}

	_, bot := m.comps["bot_tag"]

	row := combat.PlayerTag{
		Owner:    cardinal.PlayerIdentity(c.get("PlayerID").str()),
		Nickname: c.get("Nickname").str(),
		IsBot:    bot,
	}

	// Rampage keeps a player's level in a component of its own.
	if level, has := m.comps["level"]; has {
		row.Level = level.get("Level").integer()
	}

	return row, true
}

func rowDashState(_ *oracle, m *modelEnt) (combat.DashState, bool) {
	c, ok := m.comps["dash_state"]
	if !ok {
		return combat.DashState{}, false
	}

	return combat.DashState{
		IsDashing:             c.get("IsDashing").boolean(),
		DamageTakenMultiplier: c.get("DamageTakenMultiplier").f32(),
	}, true
}

// rowLevelUpMode: a player is protected while the level-up screen is open and has not been marked
// unprotected, as Rampage's LevelUpMode.Protected says (level_up_mode.go:42).
func rowLevelUpMode(_ *oracle, m *modelEnt) (combat.LevelUpMode, bool) {
	c, ok := m.comps["level_up_mode"]
	if !ok {
		return combat.LevelUpMode{}, false
	}

	return combat.LevelUpMode{Protected: c.get("IsActive").boolean() && !c.get("Unprotected").boolean()}, true
}

func rowPetShield(_ *oracle, m *modelEnt) (combat.PetShield, bool) {
	c, ok := m.comps["visual_pet_state"]
	if !ok {
		return combat.PetShield{}, false
	}

	s := c.get("Shield")

	return combat.PetShield{
		Active:          s.get("Active").boolean(),
		VisualPetID:     s.get("VisualPetID").str(),
		RemainingAbsorb: s.get("RemainingAbsorb").integer(),
		MaxAbsorb:       s.get("MaxAbsorb").integer(),
	}, true
}

func rowPlayerWildcards(_ *oracle, m *modelEnt) (combat.PlayerWildcards, bool) {
	c, ok := m.comps["player_wildcards"]
	if !ok {
		return combat.PlayerWildcards{}, false
	}

	return combat.PlayerWildcards{
		DamageMultiplier:           c.get("DamageMultiplier").f32(),
		DoTDamageMultiplier:        c.get("DoTMultiplier").f32(),
		ProjectileDamageMultiplier: c.get("ProjectileMultiplier").f32(),
		ArcDamageMultiplier:        c.get("ArcMultiplier").f32(),
		AoEDamageMultiplier:        c.get("AoEMultiplier").f32(),
		NonCritDamageMultiplier:    c.get("NonCritDamageMultiplier").f32(),
		CritDamageBonus:            c.get("CritDamageBonus").f32(),
		DoTTickRate:                c.get("DoTTickRate").f32(),
		DoTDuration:                c.get("DoTDuration").f32(),
		SlowMultiplier:             c.get("SlowMultiplier").f32(),
		FocusMultiplier:            c.get("FocusMultiplier").f32(),
	}, true
}

func rowDownedState(o *oracle, m *modelEnt) (combat.DownedState, bool) {
	c, ok := m.comps["downed_state"]
	if !ok {
		return combat.DownedState{}, false
	}

	row := combat.DownedState{
		IsDowned:               c.get("IsDowned").boolean(),
		DownedAtTick:           tickNum(c.get("DownedAtTick")),
		ConsecutiveDownedCount: c.get("ConsecutiveDownedCount").integer(),
	}

	// The port keeps the bleedout it gave the player on the row; Rampage works it out from the
	// count whenever it needs it. A row written from Rampage's gets the duration its table gives.
	if n := row.ConsecutiveDownedCount; row.IsDowned && n >= 1 && n <= len(o.tr.header.Static.Bleedout) {
		row.BleedoutDuration = o.tr.header.Static.Bleedout[n-1]
	}

	return row, true
}

// rowLastHit: Rampage keeps the component on every player, empty until the first hit; the port has
// a row from the first hit on.
func rowLastHit(_ *oracle, m *modelEnt) (combat.LastHit, bool) {
	c, ok := m.comps["last_hit"]
	if !ok {
		return combat.LastHit{}, false
	}

	row := combat.LastHit{
		Type:      c.get("Type").str(),
		EnemyType: c.get("EnemyType").str(),
		AbilityID: c.get("AbilityID").str(),
		Tag:       c.get("Tag").str(),
	}

	return row, row != combat.LastHit{}
}

func rowMetric(_ *oracle, m *modelEnt) (combat.Metric, bool) {
	c, ok := m.comps["combat_metric"]
	if !ok {
		return combat.Metric{}, false
	}

	return combat.Metric{
		DamageDealt:     c.get("DamageDealt").integer(),
		BossDamageDealt: c.get("BossDamageDealt").integer(),
		DamageReceived:  c.get("DamageReceived").integer(),
		HealingDone:     c.get("HealingDone").integer(),
		MobsDefeated:    c.get("MobsDefeated").integer(),
		EliteKills:      c.get("EliteKills").integer(),
		Deaths:          c.get("Deaths").integer(),
	}, true
}

func rowEnemyTag(_ *oracle, m *modelEnt) (combat.EnemyTag, bool) {
	c, ok := m.comps["enemytag"]
	if !ok {
		return combat.EnemyTag{}, false
	}

	return combat.EnemyTag{
		Type:    c.get("Type").str(),
		IsElite: c.get("IsElite").boolean(),
		IsBoss:  c.get("IsBoss").boolean(),
	}, true
}

func rowEnemyStats(_ *oracle, m *modelEnt) (combat.EnemyStats, bool) {
	c, ok := m.comps["enemy_stats"]
	if !ok {
		return combat.EnemyStats{}, false
	}

	row := combat.EnemyStats{
		ContactDamage: c.get("ContactDamage").f32(),
		PierceValue:   c.get("PierceValue").integer(),
	}

	// The radius Rampage's melee system adds to a swing's reach is the radius of the first shape of
	// the enemy's physics body, 0 when it has none; the recorder writes it beside the enemy.
	if body, has := m.comps[bodyComponent]; has {
		row.BodyRadius = body.get("Radius").f64()
	}

	return row, true
}

func rowBossMetadata(_ *oracle, m *modelEnt) (combat.BossMetadata, bool) {
	c, ok := m.comps["boss_metadata"]
	if !ok {
		return combat.BossMetadata{}, false
	}

	row := combat.BossMetadata{
		BossID:            c.get("BossID").str(),
		DefenseMultiplier: c.get("DefenseMultiplier").f32(),
	}

	// Rampage asks its swarm director whether a boss's death is the round's featured encounter when
	// the boss dies; the recorder writes the answer beside the boss whenever it reads the state.
	if derived, has := m.comps[bossComponent]; has {
		row.Featured = derived.get("Featured").boolean()
	}

	return row, true
}

// rowConstructTag: the damage system clears IsAlive on the hit that takes a construct's last health
// (damage_processing.go:548), and a system outside combat destroys the entity afterwards.
func rowConstructTag(_ *oracle, m *modelEnt) (combat.ConstructTag, bool) {
	c, ok := m.comps["construct"]
	if !ok {
		return combat.ConstructTag{}, false
	}

	return combat.ConstructTag{IsAlive: c.get("IsAlive").boolean()}, true
}

func rowRoomBound(_ *oracle, m *modelEnt) (combat.RoomBound, bool) {
	c, ok := m.comps["enemy_room_bound"]
	if !ok {
		return combat.RoomBound{}, false
	}

	return combat.RoomBound{RoomID: c.get("RoomID").integer(), Active: c.get("Active").boolean()}, true
}

func rowMobAbilityState(_ *oracle, m *modelEnt) (combat.MobAbilityState, bool) {
	c, ok := m.comps["mob_ability_state"]
	if !ok {
		return combat.MobAbilityState{}, false
	}

	return combat.MobAbilityState{
		CastLockUntilTick:     tickNum(c.get("CastLockUntilTick")),
		CastLockDurationTicks: tickNum(c.get("CastLockDurationTicks")),
	}, true
}

func rowAoEZone(o *oracle, m *modelEnt) (combat.AoEZone, bool) {
	c, ok := m.comps["aoe"]
	if !ok {
		return combat.AoEZone{}, false
	}

	var members []cardinal.Entity
	for _, e := range c.get("EntitiesInside").list() {
		members = append(members, o.ent(e))
	}

	return combat.AoEZone{AbilityID: c.get("AbilityID").str(), Members: cardinal.ListOf(members...)}, true
}

func rowHealth(_ *oracle, m *modelEnt) (combat.Health, bool) {
	c, ok := m.comps["health"]
	if !ok {
		return combat.Health{}, false
	}

	return combat.Health{
		HP:        c.get("HP").integer(),
		MaxHP:     c.get("MaxHP").integer(),
		BaseMaxHP: c.get("BaseMaxHP").integer(),
	}, true
}

func rowStats(_ *oracle, m *modelEnt) (combat.Stats, bool) {
	c, ok := m.comps["combat_stats"]
	if !ok {
		return combat.Stats{}, false
	}

	return combat.Stats{
		Power:                 c.get("Power").f32(),
		Focus:                 c.get("Focus").f32(),
		OffensivePotency:      c.get("OffensivePotency").f32(),
		SupportivePotency:     c.get("SupportivePotency").f32(),
		DamageDealtMultiplier: c.get("DamageDealtMultiplier").f32(),
	}, true
}

// The four rows below are components Rampage keeps on an entity for its whole life and empties,
// where the port deletes the row. An empty component is no row.

func rowStunned(_ *oracle, m *modelEnt) (combat.Stunned, bool) {
	c, ok := m.comps["stunned"]
	if !ok {
		return combat.Stunned{}, false
	}

	row := combat.Stunned{UntilTick: tickNum(c.get("UntilTick")), EffectID: c.get("EffectID").str()}

	return row, row != combat.Stunned{}
}

func rowRendMark(_ *oracle, m *modelEnt) (combat.RendMark, bool) {
	c, ok := m.comps["rend_mark"]
	if !ok {
		return combat.RendMark{}, false
	}

	row := combat.RendMark{UntilTick: tickNum(c.get("UntilTick"))}

	return row, row != combat.RendMark{}
}

func rowInvulnerable(_ *oracle, m *modelEnt) (combat.Invulnerable, bool) {
	c, ok := m.comps["invulnerable"]
	if !ok {
		return combat.Invulnerable{}, false
	}

	row := combat.Invulnerable{
		Source:        combat.InvulnerableSource(c.get("Source").str()),
		ExpiresAtTick: tickNum(c.get("ExpiresAtTick")),
	}

	return row, row != combat.Invulnerable{}
}

func rowStackState(o *oracle, m *modelEnt) (combat.StackState, bool) {
	c, ok := m.comps["stack_state"]
	if !ok {
		return combat.StackState{}, false
	}

	var entries []combat.StackEntry
	for _, e := range c.get("Entries").list() {
		entries = append(entries, combat.StackEntry{
			Key:          e.get("Key").str(),
			Owner:        o.ent(e.get("Owner")),
			Count:        e.get("Count").integer(),
			UntilTick:    tickNum(e.get("UntilTick")),
			SlowPerStep:  e.get("SlowPerStep").f32(),
			SlowStepSize: e.get("SlowStepSize").integer(),
		})
	}

	return combat.StackState{Entries: cardinal.ListOf(entries...)}, len(entries) > 0
}

func rowBuffList(_ *oracle, m *modelEnt) (combat.BuffList, bool) {
	c, ok := m.comps["buff_list"]
	if !ok {
		return combat.BuffList{}, false
	}

	row := combat.BuffList{
		MovementSpeedModifierSum: c.get("MovementSpeedModifierSum").f32(),
		DamageModifierSum:        c.get("DamageModifierSum").f32(),
		CooldownModifierSum:      c.get("CooldownModifierSum").f32(),
		PickupRangeModifierSum:   c.get("PickupRangeModifierSum").f32(),
	}

	return row, row != combat.BuffList{}
}

func rowDoT(o *oracle, m *modelEnt) (combat.DoT, bool) {
	c, ok := m.comps["dot"]
	if !ok {
		return combat.DoT{}, false
	}

	return combat.DoT{
		DamagePerTick:       c.get("DamagePerTick").integer(),
		DurationSec:         c.get("Duration").f32(),
		DurationTicks:       c.get("DurationTicks").u32(),
		TickInterval:        c.get("TickInterval").u32(),
		ElapsedTickInterval: c.get("ElapsedTickInterval").u32(),
		IsInfinite:          c.get("IsInfinite").boolean(),
		Source:              o.ent(c.get("SourceEntity")),
		Target:              o.ent(c.get("TargetEntity")),
		SourceAbilityID:     c.get("SourceAbilityID").str(),
		Kit:                 kitOf(c.get("KillTrigger")),
		Tag:                 c.get("Tag").str(),
		StackBehavior:       c.get("StackBehavior").str(),
		StatusKind:          c.get("StatusKind").str(),
		Crit: combat.CritConfig{
			Chance:         c.get("CriticalStrikeChance").f32(),
			Multiplier:     c.get("CriticalStrikeDamageMultiplier").f32(),
			DotsCanCrit:    c.get("DoTsCanCrit").boolean(),
			HealingCanCrit: c.get("HealingCanCrit").boolean(),
		},
	}, true
}

// rowBuff: Rampage times a buff by the clock, from StartTime in milliseconds; the port by the tick
// it expires at. A buff that lasts Duration seconds from StartTime expires at the first tick at or
// after that time.
func rowBuff(o *oracle, m *modelEnt) (combat.Buff, bool) {
	c, ok := m.comps["buff"]
	if !ok {
		return combat.Buff{}, false
	}

	row := combat.Buff{
		BuffType:       c.get("BuffType").str(),
		ModifierAmount: c.get("ModifierAmount").f32(),
		DurationSec:    c.get("Duration").f32(),
		Tag:            c.get("Tag").str(),
		Source:         o.entText(c.get("Source")),
		Target:         o.ent(c.get("TargetEntity")),
	}

	if row.DurationSec < 0 {
		row.Infinite = true
	} else {
		row.ExpiresAtTick = o.ticksCeil(c.get("StartTime").i64() + int64(float64(row.DurationSec)*msPerSecond))
	}

	return row, true
}

func rowAbilityInstance(o *oracle, m *modelEnt) (combat.AbilityInstance, bool) {
	c, ok := m.comps["ability_instance"]
	if !ok {
		return combat.AbilityInstance{}, false
	}

	return combat.AbilityInstance{
		Owner:         o.ent(c.get("OwnerEntity")),
		Kit:           kitOf(c),
		NumberOfCasts: int(c.get("NumberOfCasts").f32()),
	}, true
}

func rowAbilityRuntime(o *oracle, m *modelEnt) (combat.AbilityRuntime, bool) {
	c, ok := m.comps["ability_runtime"]
	if !ok {
		return combat.AbilityRuntime{}, false
	}

	phase, known := phases[c.get("Phase").integer()]
	if !known {
		c.get("Phase").fail("one of Rampage's six ability phases")
	}

	return combat.AbilityRuntime{
		OwnerEntity:           o.ent(c.get("OwnerEntity")),
		IsAutoCast:            c.get("IsAutoCast").boolean(),
		Suspended:             c.get("Suspended").boolean(),
		Phase:                 phase,
		CooldownRemaining:     c.get("CooldownRemaining").f32(),
		CooldownStarted:       c.get("CooldownStarted").boolean(),
		CooldownReducedUnsent: c.get("CooldownReducedUnsent").boolean(),
		HasTarget:             c.get("HasTarget").boolean(),
		RemainingCasts:        c.get("RemainingCasts").integer(),
	}, true
}

// The singletons: each from the one component of that name, wherever Rampage keeps it. The second
// result is false until Rampage has created the component.

func (o *oracle) oneGamePhase() (combat.GamePhase, bool) {
	c, ok := o.single[derivedComponent]
	if !ok {
		return combat.GamePhase{}, false
	}

	// ManualCombat is Rampage's combatmovequery.Enabled: the match is a Combat Dungeon. The port's
	// damage system reads it to double what a player deals (damage_processing.go:50), and its melee
	// system to resolve contacts at all (internal/melee/internal/systems/system.go:27).
	return combat.GamePhase{
		Paused:       c.get("Paused").boolean(),
		TowerMode:    c.get("TowerMode").boolean(),
		ManualCombat: c.get("ManualCombat").boolean(),
	}, true
}

func (o *oracle) oneDebugFlags() (combat.DebugFlags, bool) {
	c, ok := o.single[derivedComponent]
	if !ok {
		return combat.DebugFlags{}, false
	}

	flags := combat.DebugFlags{
		EnableDebugCommands: c.get("DebugCommands").boolean(),
		ImmortalPlayers:     c.get("ImmortalPlayers").boolean(),
	}

	if d, has := o.single["debug_flags"]; has {
		flags.InvulnerabilityEnabled = d.get("InvulnerabilityEnabled").boolean()
		flags.PlayerDamageMultiplier = d.get("PlayerDamageMultiplier").f32()
	}

	return flags, true
}

func (o *oracle) oneActiveContacts() (combat.ActiveContacts, bool) {
	c, ok := o.single["active_contacts"]
	if !ok {
		return combat.ActiveContacts{}, false
	}

	var pairs []combat.ContactPair
	for _, p := range c.get("Pairs").list() {
		pairs = append(pairs, combat.ContactPair{
			EntityA:   o.ent(p.get("EntityA")),
			EntityB:   o.ent(p.get("EntityB")),
			CategoryA: category(p.get("FilterACategoryBits").u64()),
			CategoryB: category(p.get("FilterBCategoryBits").u64()),
		})
	}

	return combat.ActiveContacts{Pairs: cardinal.ListOf(pairs...)}, true
}

func (o *oracle) oneDelayedQueue() (combat.DelayedQueue, bool) {
	c, ok := o.single["DelayedEvents"]
	if !ok {
		return combat.DelayedQueue{}, false
	}

	var hooks []combat.DelayedHook

	for _, h := range c.get("Hooks").list() {
		ev := h.get("Event")
		hooks = append(hooks, combat.DelayedHook{
			ExecuteAt: o.ticksCeil(h.get("ExecuteAt").i64()),
			CreatedAt: o.ticksFloor(h.get("CreatedAt").i64()),
			SkipDelay: ev.get("SkipDelay").boolean(),
			Context:   o.hookContext(hookKind(ev.get("HookName").str()), ev.get("HookContext")),
		})
	}

	var deaths []combat.DelayedDeath

	for _, d := range c.get("Deaths").list() {
		ev := d.get("Event")
		deaths = append(deaths, combat.DelayedDeath{
			ExecuteAt: o.ticksCeil(d.get("ExecuteAt").i64()),
			CreatedAt: o.ticksFloor(d.get("CreatedAt").i64()),
			Event:     combat.EnemyDeath{Enemy: o.ent(ev.get("EnemyID")), Pos: deathPos(ev)},
		})
	}

	return combat.DelayedQueue{Hooks: cardinal.ListOf(hooks...), Deaths: cardinal.ListOf(deaths...)}, true
}

func (o *oracle) oneContactCooldowns() (combat.ContactCooldowns, bool) {
	c, ok := o.single["ContactDamageCooldowns"]
	if !ok {
		return combat.ContactCooldowns{}, false
	}

	var hits []combat.ContactHit
	for _, h := range c.get("Hits").list() {
		hits = append(hits, combat.ContactHit{
			Player: o.ent(h.get("Player")),
			Enemy:  o.ent(h.get("Enemy")),
			Tick:   tickNum(h.get("Tick")),
		})
	}

	return combat.ContactCooldowns{Hits: cardinal.ListOf(hits...)}, true
}

// healthIntents is what Rampage's health intent queue holds.
func (o *oracle) healthIntents() []combat.HealthIntent {
	c, ok := o.single["queue_health_intent"]
	if !ok {
		return nil
	}

	var items []combat.HealthIntent
	for _, it := range c.get("Items").list() {
		items = append(items, combat.HealthIntent{
			Player:  o.ent(it.get("PlayerEntityID")),
			DeltaHP: it.get("DeltaHP").integer(),
		})
	}

	return items
}

// The signals: the port's signal for each of Rampage's system events.

func (o *oracle) sigExecuteHook(p rv) combat.ExecuteHookSignal {
	return combat.ExecuteHookSignal{
		SkipDelay: p.get("SkipDelay").boolean(),
		Context:   o.hookContext(hookKind(p.get("HookName").str()), p.get("HookContext")),
	}
}

// consumeBehavior is the stack behaviour by which Rampage marks a consume-stacks hook once it has
// dispatched it under the apply-stacks kind (stack_hook_system.go:76).
const consumeBehavior = "consume"

// sigDispatchedHook: Rampage has one dispatch kind for the two stack hooks and tells them apart by
// the mark above, which its executor writes; the port keeps the hook's own kind. An apply-stacks
// hook authored with that behaviour would read here as a consume too, and the port, which
// dispatches it as it was authored, would be reported.
func (o *oracle) sigDispatchedHook(p rv) combat.DispatchedHookSignal {
	kind := hookKind(p.get("Kind").str())
	ctx := o.hookContext(kind, p.get("HookContext"))

	if kind == combat.HookApplyStacks && ctx.Spec.StackBehavior == consumeBehavior {
		kind = combat.HookConsumeStacks
		ctx.Spec.Kind, ctx.Spec.StackBehavior = kind, ""
	}

	return combat.DispatchedHookSignal{Kind: kind, Context: ctx}
}

func (o *oracle) sigRemoveDoT(p rv) combat.RemoveDoTSignal {
	return combat.RemoveDoTSignal{DoT: o.ent(p.get("DoTID")), Target: o.ent(p.get("TargetEntity"))}
}

func (o *oracle) sigEnemyDeath(p rv) combat.EnemyDeathSignal {
	return combat.EnemyDeathSignal{
		Enemy:           o.ent(p.get("EnemyID")),
		EnemyType:       p.get("EnemyType").str(),
		IsElite:         p.get("IsElite").boolean(),
		KilledBy:        o.ent(p.get("KilledBy")),
		Pos:             deathPos(p),
		SourceAbilityID: p.get("SourceAbilityID").str(),
	}
}

func (o *oracle) sigBossDeath(p rv) combat.BossDeathSignal {
	return combat.BossDeathSignal{
		Boss:            o.ent(p.get("EntityID")),
		BossID:          p.get("BossID").str(),
		KilledBy:        o.ent(p.get("KilledBy")),
		Pos:             deathPos(p),
		SourceAbilityID: p.get("SourceAbilityID").str(),
	}
}

func (o *oracle) sigDamageApplied(p rv) combat.DamageAppliedSignal {
	return combat.DamageAppliedSignal{
		Source:          o.ent(p.get("SourceEntityID")),
		Target:          o.ent(p.get("TargetEntityID")),
		Amount:          p.get("Amount").integer(),
		EffectiveAmount: p.get("EffectiveAmount").integer(),
		OverkillAmount:  p.get("OverkillAmount").integer(),
		TargetHPBefore:  p.get("TargetHPBefore").integer(),
		TargetType:      p.get("TargetEntityType").str(),
		SourceAbilityID: p.get("SourceAbilityID").str(),
		Tag:             p.get("Tag").str(),
		IsCrit:          p.get("IsCrit").boolean(),
		CritTiers:       p.get("CritTiers").integer(),
	}
}

func (o *oracle) sigProjectileResolved(p rv) combat.ProjectileDamageResolvedSignal {
	return combat.ProjectileDamageResolvedSignal{
		Projectile:       o.ent(p.get("ProjectileEntityID")),
		Target:           o.ent(p.get("TargetEntityID")),
		TargetType:       p.get("TargetEntityType").str(),
		TargetHPBefore:   p.get("TargetHPBefore").integer(),
		TargetResistance: p.get("TargetResistance").f32(),
		TargetPierce:     p.get("TargetPierceValue").integer(),
		MinDamageFloor:   p.get("MinDamageFloor").boolean(),
		DamageBudget:     p.get("DamageBudget").f32(),
		WasLethal:        p.get("WasLethal").boolean(),
		OverkillEnabled:  p.get("OverkillEnabled").boolean(),
	}
}

func (o *oracle) sigHealthUpdate(p rv) combat.HealthUpdateRequestSignal {
	return combat.HealthUpdateRequestSignal{
		Entity:        o.entText(p.get("EntityID")),
		Nickname:      p.get("Nickname").str(),
		CurrentHP:     p.get("CurrentHP").integer(),
		MaxHP:         p.get("MaxHP").integer(),
		Change:        p.get("Change").integer(),
		DisplayChange: p.get("DisplayChange").integer(),
		Reason:        p.get("Reason").str(),
	}
}

// The events: the port's event for each event Rampage's combat systems send to clients.

func (o *oracle) evDamageApplied(p rv) combat.DamageApplied {
	return combat.DamageApplied{
		Target:             o.ent(p.get("TargetEntity")),
		Source:             o.ent(p.get("SourceEntity")),
		Damage:             whole(p.get("Damage")),
		Tag:                p.get("Tag").str(),
		IsCrit:             p.get("IsCrit").boolean(),
		IsStatusEffectTick: p.get("IsStatusEffectTick").boolean(),
	}
}

func (o *oracle) evEnemyHealthUpdate(p rv) combat.EnemyHealthUpdate {
	return combat.EnemyHealthUpdate{
		Enemy:  o.ent(p.get("EnemyID")),
		HP:     p.get("HP").integer(),
		MaxHP:  p.get("MaxHP").integer(),
		Damage: whole(p.get("Damage")),
	}
}

func (o *oracle) evEnemyDeath(p rv) combat.EnemyDeath {
	return combat.EnemyDeath{Enemy: o.ent(p.get("EnemyID")), Pos: deathPos(p)}
}

func (o *oracle) evBossHealthUpdate(p rv) combat.BossHealthUpdate {
	return combat.BossHealthUpdate{
		Boss:      o.ent(p.get("EntityID")),
		BossID:    p.get("BossID").str(),
		CurrentHP: p.get("CurrentHP").integer(),
		MaxHP:     p.get("MaxHP").integer(),
		Change:    p.get("Change").integer(),
		Reason:    p.get("Reason").str(),
	}
}

func (o *oracle) evBossDeath(p rv) combat.BossDeath {
	return combat.BossDeath{Boss: o.ent(p.get("EntityID"))}
}

func (o *oracle) evConstructHealthUpdate(p rv) combat.ConstructHealthUpdate {
	return combat.ConstructHealthUpdate{
		Construct: o.ent(p.get("EntityID")),
		CurrentHP: p.get("CurrentHP").integer(),
		MaxHP:     p.get("MaxHP").integer(),
		Change:    p.get("Change").integer(),
	}
}

// evStacksChanged: Rampage names the stacks' owner by a string that is empty for stacks every
// caster shares, which is no entity in the port.
func (o *oracle) evStacksChanged(p rv) combat.StacksChanged {
	return combat.StacksChanged{
		Target:           o.entText(p.get("EntityID")),
		StackKey:         p.get("StackKey").str(),
		Owner:            o.entText(p.get("OwnerEntityID")),
		Count:            p.get("Count").integer(),
		ExpiresInSeconds: p.get("ExpiresInSeconds").f32(),
		Threshold:        p.get("Threshold").integer(),
	}
}

func (o *oracle) evShieldState(p rv) combat.ShieldStateChanged {
	return combat.ShieldStateChanged{
		Owner:           o.ent(p.get("OwnerID")),
		VisualPetID:     p.get("VisualPetID").str(),
		Active:          p.get("Active").boolean(),
		RemainingAbsorb: p.get("RemainingAbsorb").integer(),
		MaxAbsorb:       p.get("MaxAbsorb").integer(),
	}
}

func (o *oracle) evHealthUpdate(p rv) combat.HealthUpdate {
	return combat.HealthUpdate{
		Entity:        o.entText(p.get("EntityID")),
		Nickname:      p.get("Nickname").str(),
		CurrentHP:     p.get("CurrentHP").integer(),
		MaxHP:         p.get("MaxHP").integer(),
		Change:        p.get("Change").integer(),
		DisplayChange: p.get("DisplayChange").integer(),
		Reason:        p.get("Reason").str(),
		EventID:       p.get("EventID").str(),
	}
}

func (o *oracle) evPlayerDowned(p rv) combat.PlayerDowned {
	return combat.PlayerDowned{
		Player:           o.ent(p.get("EntityID")),
		Nickname:         p.get("Nickname").str(),
		Pos:              combat.Position{X: p.get("X").f64(), Y: p.get("Z").f64()},
		BleedoutDuration: p.get("BleedoutDuration").f64(),
	}
}

func (o *oracle) evStatusApplied(p rv) combat.StatusEffectApplied {
	return combat.StatusEffectApplied{
		EffectID:        p.get("EffectID").str(),
		Target:          o.entText(p.get("EntityID")),
		StatusKind:      p.get("StatusKind").str(),
		DurationSeconds: p.get("DurationSeconds").f32(),
	}
}

func (o *oracle) evStatusRemoved(p rv) combat.StatusEffectRemoved {
	return combat.StatusEffectRemoved{
		EffectID:   p.get("EffectID").str(),
		Target:     o.entText(p.get("EntityID")),
		StatusKind: p.get("StatusKind").str(),
	}
}

func (o *oracle) evSpeedBoost(p rv) combat.SpeedBoostApplied {
	return combat.SpeedBoostApplied{
		Target:         o.entText(p.get("EntityID")),
		ModifierAmount: p.get("ModifierAmount").f32(),
		Duration:       p.get("Duration").f32(),
		TotalModifier:  p.get("TotalModifier").f32(),
		Tag:            p.get("Tag").str(),
	}
}

// evVFXSpawned: Rampage sends a VFX's place as three float32 coordinates with Y up.
func (o *oracle) evVFXSpawned(p rv) combat.VFXSpawned {
	return combat.VFXSpawned{
		VFXID:  p.get("VFXID").str(),
		Source: o.entText(p.get("SourceEntity")),
		Target: o.entText(p.get("TargetEntity")),
		Pos: combat.Position{
			X: p.get("PositionX").widen(), Y: p.get("PositionZ").widen(), Altitude: p.get("PositionY").widen(),
		},
		Tag: p.get("Tag").str(),
	}
}

func (o *oracle) evCooldownFinished(p rv) combat.ActiveAbilityCooldownFinished {
	return combat.ActiveAbilityCooldownFinished{
		Owner:     o.ent(p.get("EntityID")),
		AbilityID: p.get("AbilityID").str(),
	}
}
