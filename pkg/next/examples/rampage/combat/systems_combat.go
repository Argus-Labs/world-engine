package combat

import (
	"cmp"
	"slices"
	"strings"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

const (
	contactDamageIntervalTicks       cardinal.TickNum = 10 // 0.5s at 20 Hz
	maxContactDamageSourcesPerPlayer                  = 10
	maxDelayedEventTTLTicks          cardinal.TickNum = 30 * ServerTickRateHz // 30s
	targetSelectorAllMobs                             = "all_mobs"
	targetSelectorAllPlayers                          = "all_players"
	aoeZoneCore                                       = "core"
	explodingMobFuseAbilityID                         = "exploding_mob_fuse"
)

// AttackPlayerSystem handles the debug AttackPlayerCommand with verified sender ownership,
// nickname disambiguation, and proper cardinal.Reject replies instead of silent log drops.
type AttackPlayerSystem struct {
	Cmds         cardinal.Cmds[AttackPlayerCommand]
	Phase        cardinal.ReadSingleton[GamePhase]
	Debug        cardinal.ReadSingleton[DebugFlags]
	Players      cardinal.Read[PlayerTag]
	LevelUps     cardinal.Read[LevelUpMode]
	Invulnerable cardinal.Read[Invulnerable]
	DamageOut    cardinal.Send[ApplyDamageSignal]
}

// Run validates and routes AttackPlayerCommands into ApplyDamageSignal.
func (s AttackPlayerSystem) Run(cardinal.Tick) {
	debug := s.Debug.Get()
	paused := s.Phase.Get().Paused

	s.Cmds.Each(func(c cardinal.Cmd[AttackPlayerCommand]) error {
		if !debug.EnableDebugCommands {
			return cardinal.Reject("debug commands disabled")
		}

		if paused {
			return cardinal.Reject("gameplay paused")
		}

		target, err := s.resolveOwnedTarget(c.Sender, c.Body.TargetNickname)
		if err != nil {
			return err
		}

		s.DamageOut.Send(ApplyDamageSignal{
			Target:     target,
			Damage:     float32(c.Body.Damage),
			Tag:        "attack_player",
			EntityType: EntityTypePlayer,
		})

		return nil
	})
}

func (s AttackPlayerSystem) resolveOwnedTarget(sender cardinal.Identity, nickname string) (cardinal.Entity, error) {
	var viable cardinal.Entity

	matchCount, ownedCount, viableCount := 0, 0, 0
	hadLevelUp := false

	for e, tag := range s.Players.All() {
		if tag.Nickname != nickname {
			continue
		}

		matchCount++

		if sender == "" || tag.Owner != sender {
			continue
		}

		ownedCount++

		if lum, ok := s.LevelUps.Get(e); ok && lum.Protected {
			hadLevelUp = true
			continue
		}

		if iv, ok := s.Invulnerable.Get(e); ok && iv.Source != InvulnerableSourceNone {
			continue
		}

		viableCount++
		if viableCount == 1 {
			viable = e
		}
	}

	switch {
	case viableCount == 1:
		return viable, nil
	case matchCount == 0:
		return 0, cardinal.Reject("target_not_found")
	case ownedCount == 0:
		return 0, cardinal.Reject("target_not_owned")
	case viableCount == 0 && hadLevelUp:
		return 0, cardinal.Reject("target_in_level_up_mode")
	case viableCount == 0:
		return 0, cardinal.Reject("all_matches_invulnerable")
	default:
		return 0, cardinal.Reject("ambiguous_nickname")
	}
}

// InflictStatusEffectCommandSystem handles InflictStatusEffectCommand with verified sender
// ownership checks (dropping non-owned player targets) and real savepoint rejection on errors.
type InflictStatusEffectCommandSystem struct {
	Cmds       cardinal.Cmds[InflictStatusEffectCommand]
	Debug      cardinal.ReadSingleton[DebugFlags]
	Players    cardinal.Read[PlayerTag]
	Enemies    cardinal.Read[EnemyTag]
	Dispatched cardinal.Send[DispatchedHookSignal]
}

// Run validates status infliction commands and dispatches them into the status hook pipeline.
func (s InflictStatusEffectCommandSystem) Run(t cardinal.Tick) {
	debug := s.Debug.Get()
	seq := 0 // numbers this tick's effect IDs

	s.Cmds.Each(func(c cardinal.Cmd[InflictStatusEffectCommand]) error {
		if !debug.EnableDebugCommands {
			return cardinal.Reject("debug commands disabled")
		}

		// The kind as sent: Rampage's command takes only the four canonical names.
		if !isSupportedInflictStatus(c.Body.StatusKind) {
			return cardinal.Rejectf("unsupported status kind: %s", c.Body.StatusKind)
		}

		targets := s.resolveTargets(c.Sender, c.Body)
		if len(targets) == 0 {
			return cardinal.Reject("no authorized targets")
		}

		for _, target := range targets {
			s.dispatchInflict(t.Number, target, c.Body, &seq)
		}

		return nil
	})
}

func isSupportedInflictStatus(kind string) bool {
	switch kind {
	case StatusKindStunned, StatusKindBurning, StatusKindSlowed, StatusKindAttackDebuff:
		return true
	default:
		return false
	}
}

func (s InflictStatusEffectCommandSystem) resolveTargets(
	sender cardinal.Identity,
	cmd InflictStatusEffectCommand,
) []cardinal.Entity {
	var raw []cardinal.Entity

	if !cmd.Target.IsZero() {
		raw = []cardinal.Entity{cmd.Target}
	} else {
		switch cmd.TargetSelector {
		case targetSelectorAllMobs:
			for e := range s.Enemies.All() {
				raw = append(raw, e)
			}
		case targetSelectorAllPlayers:
			for e := range s.Players.All() {
				raw = append(raw, e)
			}
		}
	}

	// A player may be targeted only by the sender whose avatar it is; anything else is fair game.
	senderEntity := s.avatarOf(sender)

	out := make([]cardinal.Entity, 0, len(raw))
	for _, target := range raw {
		if !inflictTargetAllowed(s.Players.Has(target), target, senderEntity) {
			continue
		}

		out = append(out, target)
	}

	return out
}

// avatarOf returns the player entity sender owns, or 0 when it owns none. The empty identity owns
// nothing, so no sender can claim a bot.
func (s InflictStatusEffectCommandSystem) avatarOf(sender cardinal.Identity) cardinal.Entity {
	if sender == "" {
		return 0
	}

	for e, tag := range s.Players.All() {
		if tag.Owner == sender {
			return e
		}
	}

	return 0
}

// inflictTargetAllowed reports whether a sender whose avatar is senderEntity may inflict a status
// on targetEntity: always when it is not a player, and only on its own avatar when it is.
func inflictTargetAllowed(isPlayer bool, targetEntity, senderEntity cardinal.Entity) bool {
	if !isPlayer {
		return true
	}

	return targetEntity != 0 && targetEntity == senderEntity
}

func (s InflictStatusEffectCommandSystem) dispatchInflict(
	tick cardinal.TickNum,
	target cardinal.Entity,
	cmd InflictStatusEffectCommand,
	seq *int,
) {
	kind := cmd.StatusKind
	ctx := HookContext{Target: target, AbilityID: "command"}

	// A stun shorter than a tick is dropped before it is named, so it takes no ordinal.
	if kind == StatusKindStunned && (cmd.DurationSeconds < 0 || wholeTicks(cmd.DurationSeconds) == 0) {
		return
	}

	effectID := nextStatusEffectID(tick, "inflict", kind, target, seq)

	switch kind {
	case StatusKindStunned:
		ctx.Spec = HookSpec{Kind: HookApplyStun, DurationSec: cmd.DurationSeconds, EffectID: effectID}
		s.Dispatched.Send(DispatchedHookSignal{Kind: HookApplyStun, Context: ctx})
	case StatusKindBurning:
		dur := cmd.DurationSeconds
		if dur < 0 {
			dur = 5.0
		}

		behavior := cmd.StackBehavior
		if behavior == "" {
			behavior = StackBehaviorRefresh
		}

		ctx.Spec = HookSpec{
			Kind:            HookApplyDot,
			Damage:          float32(CeilPositiveAtLeast1(float64(cmd.DPS))),
			DurationSec:     dur,
			TickIntervalSec: 1.0,
			StackBehavior:   behavior,
			StatusKind:      StatusKindBurning,
		}
		// Rampage's command also announces the burn itself, under effectID
		// (inflict_status_effect_command_system.go:245), and nothing ever removes that effect: the
		// DoT announces and removes itself under its own ID. The port sends only the DoT's event.
		// This is divergence 5 of parity/DIVERGENCES.md, kept on purpose.
		s.Dispatched.Send(DispatchedHookSignal{Kind: HookApplyDot, Context: ctx})
	case StatusKindSlowed:
		factor := cmd.MovementSpeedFactor
		if factor <= 0 || factor > 1 {
			factor = 0.5
		}

		ctx.Spec = HookSpec{
			Kind:           HookApplyBuff,
			BuffType:       BuffTypeMovementSpeed,
			ModifierAmount: factor - 1.0,
			DurationSec:    cmd.DurationSeconds,
			Tag:            statusBuffPrefixSlowed + effectID,
		}
		s.Dispatched.Send(DispatchedHookSignal{Kind: HookApplyBuff, Context: ctx})
	case StatusKindAttackDebuff:
		factor := cmd.AttackDamageFactor
		if factor <= 0 || factor > 1 {
			factor = 0.7
		}

		ctx.Spec = HookSpec{
			Kind:           HookApplyBuff,
			BuffType:       BuffTypeDamage,
			ModifierAmount: factor - 1.0,
			DurationSec:    cmd.DurationSeconds,
			Tag:            statusBuffPrefixAtkDebuf + effectID,
		}
		s.Dispatched.Send(DispatchedHookSignal{Kind: HookApplyBuff, Context: ctx})
	}
}

// AbilityCooldownSystem decrements per-instance ability cooldowns scaled by the owner's
// BuffList.CooldownTickMultiplier, recovers auto-cast abilities after revive, and destroys
// orphaned ability instances via O(1) Health.Has(owner) checks (no temporary owner maps).
type AbilityCooldownSystem struct {
	Phase       cardinal.ReadSingleton[GamePhase]
	Instances   cardinal.Read[AbilityInstance]
	Health      cardinal.Read[Health]
	Downed      cardinal.Read[DownedState]
	BuffLists   cardinal.Read[BuffList]
	Runtimes    cardinal.Write[AbilityRuntime]
	World       cardinal.Entities
	ReadyEvents cardinal.Emit[ActiveAbilityCooldownFinished]
	RedEvents   cardinal.Emit[AbilityCooldownReduced]
}

// Run advances every ability instance's cooldown by one fixed tick.
func (s AbilityCooldownSystem) Run(t cardinal.Tick) {
	if s.Phase.Get().Paused {
		return
	}

	dt := float32(t.Duration().Seconds())

	for e, cur := range s.Runtimes.All() {
		if !s.Health.Has(cur.OwnerEntity) {
			s.World.Destroy(e) // safe mid-iteration!
			continue
		}

		if s.tryRecoverFromDowned(e, cur) {
			continue
		}

		s.stepCooldown(e, cur, dt)
	}
}

func (s AbilityCooldownSystem) tryRecoverFromDowned(e cardinal.Entity, cur AbilityRuntime) bool {
	if !cur.IsAutoCast || cur.Suspended || cur.Phase != AbilityPhaseAwaitingCommand {
		return false
	}

	if ds, ok := s.Downed.Get(cur.OwnerEntity); ok && ds.IsDowned {
		return false
	}

	rt := s.Runtimes.Mut(e)
	rt.Phase = AbilityPhaseTargeting
	rt.HasTarget = false

	return true
}

func (s AbilityCooldownSystem) stepCooldown(e cardinal.Entity, cur AbilityRuntime, dt float32) {
	if cur.Phase == AbilityPhaseIdle && cur.CooldownRemaining <= 0 && !cur.CooldownStarted {
		if cur.IsAutoCast && cur.Suspended {
			return
		}

		rt := s.Runtimes.Mut(e)
		if rt.IsAutoCast {
			rt.Phase = AbilityPhaseTargeting
		} else {
			rt.Phase = AbilityPhaseAwaitingCommand
		}

		rt.HasTarget = false

		return
	}

	if !cur.CooldownStarted {
		return
	}

	mult := float32(1.0)
	if bl, ok := s.BuffLists.Get(cur.OwnerEntity); ok {
		mult = bl.CooldownTickMultiplier()
	}

	rt := s.Runtimes.Mut(e)
	if rt.CooldownRemaining > 0 {
		rt.CooldownRemaining -= dt * mult
	}

	inst, _ := s.Instances.Get(e)

	if evt, ok := sendCooldownReduced(rt, inst.Kit.AbilityID); ok {
		s.RedEvents.Send(evt)
	}

	if rt.CooldownRemaining <= 0 && (rt.Phase == AbilityPhaseIdle || !rt.IsAutoCast) {
		rt.CooldownRemaining = 0
		rt.CooldownStarted = false
		rt.HasTarget = false
		rt.RemainingCasts = max(inst.NumberOfCasts, 1)

		switch {
		case rt.IsAutoCast && !rt.Suspended:
			rt.Phase = AbilityPhaseTargeting
		case rt.Suspended:
			rt.Phase = AbilityPhaseIdle
		default:
			rt.Phase = AbilityPhaseAwaitingCommand
			s.ReadyEvents.Send(ActiveAbilityCooldownFinished{
				Owner:     rt.OwnerEntity,
				AbilityID: inst.Kit.AbilityID,
			})
		}
	}
}

// sendCooldownReduced is the step that tells the client the cooldown it is counting down was cut,
// once for all the cuts since the last tick. It clears the runtime's pending mark and returns the
// event to send, if any: a cooldown that has just run out needs none, since finishing it tells the
// client.
func sendCooldownReduced(rt *AbilityRuntime, abilityID string) (AbilityCooldownReduced, bool) {
	if !rt.CooldownReducedUnsent {
		return AbilityCooldownReduced{}, false
	}

	rt.CooldownReducedUnsent = false
	if rt.CooldownRemaining <= 0 {
		return AbilityCooldownReduced{}, false
	}

	return AbilityCooldownReduced{
		Owner:             rt.OwnerEntity,
		AbilityID:         abilityID,
		CooldownRemaining: rt.CooldownRemaining,
	}, true
}

// DelayedEventQueueSystem drains due hooks and delayed enemy deaths from DelayedQueue, shifting
// stamps forward during gameplay pauses. Generational 64-bit Entity IDs eliminate Rampage's
// DelayedEventQueueStaleRefsSystem and DelayedEventQueuePreSpawnStaleRefsSystem entirely.
type DelayedEventQueueSystem struct {
	Phase       cardinal.ReadSingleton[GamePhase]
	Queue       cardinal.WriteSingleton[DelayedQueue]
	Health      cardinal.Read[Health]
	ExecuteOut  cardinal.Send[ExecuteHookSignal]
	EnemyDeaths cardinal.Emit[EnemyDeath]
}

// Run defers pending entries when paused, or executes due entries and drops stale ones.
func (s DelayedEventQueueSystem) Run(t cardinal.Tick) {
	cur := s.Queue.Get()
	if cur.Hooks.Len() == 0 && cur.Deaths.Len() == 0 {
		return
	}

	if s.Phase.Get().Paused {
		q := s.Queue.Mut()
		q.Hooks.UpdateFunc(func(_ int, h DelayedHook) DelayedHook {
			h.ExecuteAt++
			h.CreatedAt++

			return h
		})
		q.Deaths.UpdateFunc(func(_ int, d DelayedDeath) DelayedDeath {
			d.ExecuteAt++
			d.CreatedAt++

			return d
		})

		return
	}

	// An entry leaves the queue when it is stale or due; only a due one that is not stale runs.
	stale := func(createdAt cardinal.TickNum) bool { return t.Number-createdAt > maxDelayedEventTTLTicks }
	due := func(executeAt cardinal.TickNum) bool { return t.Number >= executeAt }

	q := s.Queue.Mut()

	for h := range q.Hooks.Values() {
		if stale(h.CreatedAt) || !due(h.ExecuteAt) {
			continue
		}

		// Generational Entity check: dead caster's hook is skipped safely without spawnserial.
		if !h.Context.Caster.IsZero() && !s.Health.Has(h.Context.Caster) {
			continue
		}

		s.ExecuteOut.Send(ExecuteHookSignal{SkipDelay: h.SkipDelay, Context: h.Context})
	}

	q.Hooks.DeleteFunc(func(h DelayedHook) bool { return stale(h.CreatedAt) || due(h.ExecuteAt) })

	for d := range q.Deaths.Values() {
		if !stale(d.CreatedAt) && due(d.ExecuteAt) {
			s.EnemyDeaths.Send(d.Event)
		}
	}

	q.Deaths.DeleteFunc(func(d DelayedDeath) bool { return stale(d.CreatedAt) || due(d.ExecuteAt) })
}

// delayStamps returns the ExecuteAt and CreatedAt of an event that tick delays by delay seconds.
// The event is due on the first tick at or past its ExecuteAt, and stale once its CreatedAt is more
// than maxDelayedEventTTLTicks old.
func delayStamps(tick cardinal.TickNum, delay float32) (cardinal.TickNum, cardinal.TickNum) {
	return tick + delayTicks(delay), tick
}

// scheduleHook queues the hook of ctx to run delay seconds after tick. The executor then skips the
// hook's own pre-execute delay.
func scheduleHook(q *DelayedQueue, tick cardinal.TickNum, delay float32, ctx HookContext) {
	executeAt, createdAt := delayStamps(tick, delay)
	q.Hooks.Append(DelayedHook{ExecuteAt: executeAt, CreatedAt: createdAt, SkipDelay: true, Context: ctx})
}

// enqueuePostDamageHook queues a hook raised once damage is resolved, an on-kill or on-crit hook,
// with no delay. The hook systems have run by then, so it runs at the top of the next tick.
func enqueuePostDamageHook(q *DelayedQueue, tick cardinal.TickNum, ctx HookContext) {
	scheduleHook(q, tick, 0, ctx)
}

// scheduleEnemyDeath queues the public death of an enemy to be sent delay seconds after tick.
func scheduleEnemyDeath(q *DelayedQueue, tick cardinal.TickNum, delay float32, death EnemyDeath) {
	executeAt, createdAt := delayStamps(tick, delay)
	q.Deaths.Append(DelayedDeath{ExecuteAt: executeAt, CreatedAt: createdAt, Event: death})
}

// HookExecutorSystem evaluates hook gates (entity type, AoE zone/tag, activation hit counts,
// mob type exclusions), schedules pre-execute delays, and dispatches passing hooks by HookKind.
type HookExecutorSystem struct {
	Incoming   cardinal.Recv[ExecuteHookSignal]
	Enemies    cardinal.Read[EnemyTag]
	Players    cardinal.Read[PlayerTag]
	Stats      cardinal.Read[Stats]
	Wildcards  cardinal.Read[PlayerWildcards]
	Delayed    cardinal.WriteSingleton[DelayedQueue]
	Dispatched cardinal.Send[DispatchedHookSignal]
}

// Run gates and routes every ExecuteHookSignal emitted earlier this tick.
func (s HookExecutorSystem) Run(t cardinal.Tick) {
	for evt := range s.Incoming.All() {
		ctx := evt.Context
		if !s.passesGates(ctx) {
			continue
		}

		if !evt.SkipDelay && ctx.Spec.PreExecuteDelaySec > 0 {
			s.Delayed.Mut().Hooks.Append(DelayedHook{
				ExecuteAt: t.Number + delayTicks(ctx.Spec.PreExecuteDelaySec),
				CreatedAt: t.Number,
				SkipDelay: true,
				Context:   ctx,
			})

			continue
		}

		// A hook of a kind nothing handles, in combat or outside it, is dropped here, as Rampage's
		// dispatcher drops a hook name it does not know.
		if !ctx.Spec.Kind.dispatched() {
			continue
		}

		s.scaleForCurrentOwner(&ctx)
		s.Dispatched.Send(DispatchedHookSignal{Kind: ctx.Spec.Kind, Context: ctx})
	}
}

// scaleForCurrentOwner rescales the tagged parameters of ctx's hook from its owner's stats as they
// are now, by the scaling rules of the hook's ability. A hook that waited on the delayed queue is
// scaled when it runs, not when it was raised. ctx is the executor's own copy of the context.
func (s HookExecutorSystem) scaleForCurrentOwner(ctx *HookContext) {
	if !ctx.HasKit || ctx.Spec.Tags.Len() == 0 || ctx.Kit.Scaling.Len() == 0 {
		return
	}

	if !hasApplicableScalingRule(ctx) {
		return
	}

	if sc, ok := s.scalingContext(ctx.Caster); ok {
		scaleHookParameters(ctx, sc)
	}
}

// scalingContext reads the stats a scaling rule may use, which are a player's. Any other caster's
// hooks do not scale.
//
// Rampage also scales the hooks of a player's combat pet, from the stats of the pet's owner
// (ResolveScalingContext in stat_scaling.go). The port has no pet component to find the owner by,
// so a pet's hooks are not scaled here.
func (s HookExecutorSystem) scalingContext(caster cardinal.Entity) (scalingContext, bool) {
	player, isPlayer := s.Players.Get(caster)
	if !isPlayer {
		return scalingContext{}, false
	}

	stats, _ := s.Stats.Get(caster)
	held, _ := s.Wildcards.Get(caster)

	// Focus takes its wildcard here. Power does not: a Power wildcard is already in Stats.Power.
	return scalingContext{
		power:             stats.Power,
		offensivePotency:  stats.OffensivePotency,
		supportivePotency: stats.SupportivePotency,
		focus:             stats.Focus * WildcardStat(held.FocusMultiplier),
		playerLevel:       max(player.Level, 1),
	}, true
}

func (s HookExecutorSystem) passesGates(ctx HookContext) bool {
	spec := ctx.Spec
	if spec.OnlyEntityType != "" && !entityTypeListed(spec.OnlyEntityType, ctx.EntityType) {
		return false
	}

	if spec.OnlyTriggerType != "" && spec.OnlyTriggerType != ctx.Trigger {
		return false
	}

	if spec.OnlyAoETag != "" && spec.OnlyAoETag != ctx.AoETag {
		return false
	}

	if spec.AoEZone != "" && (spec.AoEZone == aoeZoneCore) != isFullStrengthAoEHit(ctx) {
		return false
	}

	if spec.HitsOnTarget > 0 && ctx.HitsOnTarget != spec.HitsOnTarget {
		return false
	}

	if spec.MinUniqueTargets > 0 && (ctx.HitsOnTarget != 1 || ctx.UniqueTargets < spec.MinUniqueTargets) {
		return false
	}

	if spec.ExcludeMobPrefix != "" {
		if et, ok := s.Enemies.Get(ctx.Target); ok && strings.HasPrefix(et.Type, spec.ExcludeMobPrefix) {
			return false
		}
	}

	return true
}

// EnemyCollisionSystem converts stubbed physics ActiveContacts into contact damage signals with
// a 10-tick per-(player, enemy) cooldown and distance-sorted cap of 10 attackers per player.
type EnemyCollisionSystem struct {
	Phase        cardinal.ReadSingleton[GamePhase]
	Debug        cardinal.ReadSingleton[DebugFlags]
	Contacts     cardinal.ReadSingleton[ActiveContacts]
	Cooldowns    cardinal.WriteSingleton[ContactCooldowns]
	Players      cardinal.Read[PlayerTag]
	Downed       cardinal.Read[DownedState]
	LevelUps     cardinal.Read[LevelUpMode]
	Invulnerable cardinal.Read[Invulnerable]
	Positions    cardinal.Read[Position]
	Enemies      cardinal.Read[EnemyTag]
	EnemyStats   cardinal.Read[EnemyStats]
	BuffLists    cardinal.Read[BuffList]
	DamageOut    cardinal.Send[ApplyDamageSignal]
}

type contactCandidate struct {
	enemy      cardinal.Entity
	distanceSq float64
	damage     float32
}

// playerContact is one enemy touching one player.
type playerContact struct {
	player cardinal.Entity
	enemy  cardinal.Entity
}

// Run prunes expired contact cooldowns and emits contact damage signals for overlapping mobs.
func (s EnemyCollisionSystem) Run(t cardinal.Tick) {
	if s.Phase.Get().Paused || s.Debug.Get().ImmortalPlayers {
		return
	}

	curCD := s.Cooldowns.Get()

	kept := make([]ContactHit, 0, curCD.Hits.Len())
	for h := range curCD.Hits.Values() {
		if t.Number-h.Tick < contactDamageIntervalTicks {
			kept = append(kept, h)
		}
	}

	changed := len(kept) != curCD.Hits.Len()

	if contacts := contactsByPlayer(s.Contacts.Get().Pairs); len(contacts) > 0 {
		// One buffer serves every player: applyForPlayer is done with it before the next call.
		candidates := make([]contactCandidate, 0, len(contacts))

		// Each run of equal players is one player's contacts, players in ascending order.
		for len(contacts) > 0 {
			player := contacts[0].player

			count := 1
			for count < len(contacts) && contacts[count].player == player {
				count++
			}

			group := contacts[:count]
			contacts = contacts[count:]

			if s.Players.Has(player) && s.applyForPlayer(t.Number, group, candidates, &kept) {
				changed = true
			}
		}
	}

	if changed {
		s.Cooldowns.Set(ContactCooldowns{Hits: cardinal.ListOf(kept...)})
	}
}

// contactsByPlayer returns the player-enemy contacts among pairs, grouped by player in ascending
// order. Within one player they keep the order of pairs.
func contactsByPlayer(pairs cardinal.List[ContactPair]) []playerContact {
	if pairs.Len() == 0 {
		return nil
	}

	out := make([]playerContact, 0, pairs.Len())

	for pair := range pairs.Values() {
		switch {
		case pair.CategoryA == CollisionCategoryPlayer && pair.CategoryB == CollisionCategoryEnemy:
			out = append(out, playerContact{player: pair.EntityA, enemy: pair.EntityB})
		case pair.CategoryB == CollisionCategoryPlayer && pair.CategoryA == CollisionCategoryEnemy:
			out = append(out, playerContact{player: pair.EntityB, enemy: pair.EntityA})
		}
	}

	slices.SortStableFunc(out, func(a, b playerContact) int { return cmp.Compare(a.player, b.player) })

	return out
}

// applyForPlayer deals contact damage to the player that contacts belong to. It builds its
// candidate list in buf, which must be empty.
func (s EnemyCollisionSystem) applyForPlayer(
	tick cardinal.TickNum,
	contacts []playerContact,
	buf []contactCandidate,
	hits *[]ContactHit,
) bool {
	player := contacts[0].player

	pPos, ok := s.eligiblePlayerPos(player)
	if !ok {
		return false
	}

	candidates := s.buildCandidates(contacts, pPos, buf)
	if len(candidates) == 0 {
		return false
	}

	sortContactCandidates(candidates)

	if len(candidates) > maxContactDamageSourcesPerPlayer {
		candidates = candidates[:maxContactDamageSourcesPerPlayer]
	}

	recorded := false

	for _, c := range candidates {
		onCD := slices.ContainsFunc(*hits, func(h ContactHit) bool {
			return h.Player == player && h.Enemy == c.enemy
		})
		if onCD {
			continue
		}

		s.DamageOut.Send(ApplyDamageSignal{
			Target:     player,
			Caster:     c.enemy,
			Damage:     c.damage,
			Tag:        "enemy_collision",
			EntityType: EntityTypePlayer,
		})
		*hits = append(*hits, ContactHit{Player: player, Enemy: c.enemy, Tick: tick})
		recorded = true
	}

	return recorded
}

func (s EnemyCollisionSystem) eligiblePlayerPos(player cardinal.Entity) (Position, bool) {
	if ds, ok := s.Downed.Get(player); ok && ds.IsDowned {
		return Position{}, false
	}

	if lum, ok := s.LevelUps.Get(player); ok && lum.Protected {
		return Position{}, false
	}

	if iv, ok := s.Invulnerable.Get(player); ok && iv.Source != InvulnerableSourceNone {
		return Position{}, false
	}

	return s.Positions.Get(player)
}

func (s EnemyCollisionSystem) buildCandidates(
	contacts []playerContact,
	pPos Position,
	candidates []contactCandidate,
) []contactCandidate {
	for _, contact := range contacts {
		enemy := contact.enemy
		if !s.Enemies.Has(enemy) {
			continue
		}

		st, hasStats := s.EnemyStats.Get(enemy)
		if !hasStats || st.ContactDamage <= 0 {
			continue
		}

		dmg := st.ContactDamage
		if bl, hasBL := s.BuffLists.Get(enemy); hasBL {
			dmg *= float32(bl.AttackDamageMultiplier())
		}

		ePos, _ := s.Positions.Get(enemy)
		dx := ePos.X - pPos.X
		dy := ePos.Y - pPos.Y
		candidates = append(candidates, contactCandidate{
			enemy:      enemy,
			distanceSq: dx*dx + dy*dy,
			damage:     dmg,
		})
	}

	return candidates
}

func sortContactCandidates(candidates []contactCandidate) {
	slices.SortFunc(candidates, func(a, b contactCandidate) int {
		if a.distanceSq < b.distanceSq {
			return -1
		}

		if a.distanceSq > b.distanceSq {
			return 1
		}

		if a.enemy < b.enemy {
			return -1
		}

		if a.enemy > b.enemy {
			return 1
		}

		return 0
	})
}

// MeleeContactSystem resolves manual melee swing contacts via the injected PhysicsQuery stub,
// deduplicating hits per swing via MeleeHistory without spawnserial.
type MeleeContactSystem struct {
	Physics PhysicsQuery

	Contacts   cardinal.Recv[MeleeContactSignal]
	Players    cardinal.Read[PlayerTag]
	Enemies    cardinal.Read[EnemyTag]
	Health     cardinal.Read[Health]
	Positions  cardinal.Read[Position]
	EnemyStats cardinal.Read[EnemyStats]
	Histories  cardinal.Write[MeleeHistory]
	HooksOut   cardinal.Send[ExecuteHookSignal]
}

// Run sweeps each incoming melee contact and emits OnMeleeHit hooks for newly struck enemies.
func (s MeleeContactSystem) Run(cardinal.Tick) {
	if s.Physics == nil {
		return
	}

	for c := range s.Contacts.All() {
		s.resolveSwing(c)
	}
}

func (s MeleeContactSystem) resolveSwing(c MeleeContactSignal) {
	if !s.Players.Has(c.Owner) {
		return
	}

	hist, _ := s.Histories.Get(c.Owner)
	if hist.Sequence != c.Sequence || hist.Index != c.Index {
		hist = MeleeHistory{Sequence: c.Sequence, Index: c.Index}
	}

	candidates := s.Physics.OverlapAABB(
		c.Origin.X-c.Reach, c.Origin.Y-c.Reach,
		c.Origin.X+c.Reach, c.Origin.Y+c.Reach,
	)
	slices.Sort(candidates)
	candidates = slices.Compact(candidates)

	for _, enemy := range candidates {
		pos, ok := s.eligibleTargetPos(c, hist, enemy)
		if !ok {
			continue
		}

		hist.Targets.Append(enemy)
		s.emitMeleeHits(c, enemy, pos)
	}

	s.Histories.Set(c.Owner, hist)
}

func (s MeleeContactSystem) eligibleTargetPos(
	c MeleeContactSignal,
	hist MeleeHistory,
	enemy cardinal.Entity,
) (Position, bool) {
	alreadyHit := hist.Targets.ContainsFunc(func(e cardinal.Entity) bool { return e == enemy })
	if !s.Enemies.Has(enemy) || alreadyHit {
		return Position{}, false
	}

	hp, ok := s.Health.Get(enemy)
	if !ok || hp.HP <= 0 {
		return Position{}, false
	}

	pos, _ := s.Positions.Get(enemy)
	radius := 0.5

	if st, hasStats := s.EnemyStats.Get(enemy); hasStats && st.BodyRadius > 0 {
		radius = st.BodyRadius
	}

	dx, dy := pos.X-c.Origin.X, pos.Y-c.Origin.Y
	maxDist := c.Reach + radius

	if dx*dx+dy*dy > maxDist*maxDist || s.Physics.WallBlocksLOS(c.Origin.X, c.Origin.Y, pos.X, pos.Y) {
		return Position{}, false
	}

	return pos, true
}

func (s MeleeContactSystem) emitMeleeHits(c MeleeContactSignal, enemy cardinal.Entity, pos Position) {
	for hook := range c.Kit.OnMeleeHit.Values() {
		s.HooksOut.Send(ExecuteHookSignal{
			Context: HookContext{
				Caster:     c.Owner,
				Target:     enemy,
				CasterPos:  c.Origin,
				TargetPos:  pos,
				AbilityID:  c.Kit.AbilityID,
				Kit:        c.Kit,
				HasKit:     true,
				Spec:       hook,
				Trigger:    TriggerOnMeleeHit,
				EntityType: EntityTypeEnemy,
				SourceKind: SourceKindMelee,
			},
		})
	}
}

// MobFuseDetonationSystem detonates exploding mobs whose lit fuse has run out, zeroing HP and
// raising EnemyDeathSignal with no damage event (no misleading damage number).
type MobFuseDetonationSystem struct {
	BlastMobTypes map[string]string

	Phase       cardinal.ReadSingleton[GamePhase]
	Enemies     cardinal.Read[EnemyTag]
	MobState    cardinal.Read[MobAbilityState]
	Positions   cardinal.Read[Position]
	Health      cardinal.Write[Health]
	Delayed     cardinal.WriteSingleton[DelayedQueue]
	EnemyDeaths cardinal.Send[EnemyDeathSignal]
}

// Run checks every mob with a lit fuse and emits EnemyDeathSignal once the fuse expires.
func (s MobFuseDetonationSystem) Run(t cardinal.Tick) {
	if s.Phase.Get().Paused {
		return
	}

	for e, st := range s.MobState.All() {
		if st.CastLockUntilTick == 0 || t.Number < st.CastLockUntilTick {
			continue
		}

		tag, ok := s.Enemies.Get(e)
		if !ok {
			continue
		}

		if _, explodes := s.BlastMobTypes[tag.Type]; !explodes {
			continue
		}

		hp, ok := s.Health.Get(e)
		if !ok || hp.HP <= 0 {
			continue
		}

		s.Health.Mut(e).HP = 0
		pos, _ := s.Positions.Get(e)

		scheduleEnemyDeath(s.Delayed.Mut(), t.Number, enemyDeathEventDelaySeconds, EnemyDeath{Enemy: e, Pos: pos})

		s.EnemyDeaths.Send(EnemyDeathSignal{
			Enemy:           e,
			EnemyType:       tag.Type,
			IsElite:         tag.IsElite,
			Pos:             pos,
			SourceAbilityID: explodingMobFuseAbilityID,
		})
	}
}

// MobDeathExplosionSystem schedules an exploding mob's blast kit onto DelayedQueue when it dies.
type MobDeathExplosionSystem struct {
	BlastMobTypes  map[string]string
	BlastAbilities map[string]AbilityKit

	EnemyDeaths cardinal.Recv[EnemyDeathSignal]
	Delayed     cardinal.WriteSingleton[DelayedQueue]
}

// Run queues blast OnCast hooks with Caster=0 (orphan blast hostile to all) for dead exploding mobs.
func (s MobDeathExplosionSystem) Run(t cardinal.Tick) {
	for evt := range s.EnemyDeaths.All() {
		abilityID, explodes := s.BlastMobTypes[evt.EnemyType]
		if !explodes {
			continue
		}

		kit, ok := s.BlastAbilities[abilityID]
		if !ok {
			continue
		}

		q := s.Delayed.Mut()
		for hook := range kit.OnCast.Values() {
			enqueuePostDamageHook(q, t.Number, HookContext{
				CasterPos: evt.Pos,
				TargetPos: evt.Pos,
				AbilityID: abilityID,
				Kit:       kit,
				HasKit:    true,
				Spec:      hook,
				Trigger:   TriggerOnHit,
			})
		}
	}
}

// EnemyCleanupSystem destroys dead enemies and bosses and broadcasts the removal of the statuses
// they carried. One Destroy takes everything: every row keyed by the dead entity (Health, EnemyTag,
// Stunned, RendMark, StackState, BuffList, Position, ...) and every entity spawned as its child,
// which is what its DoTs, Buffs and AbilityInstances are. The system reads the DoTs and Buffs only
// to say which statuses ended, and it reads them through the victim, not by scanning the tables.
type EnemyCleanupSystem struct {
	EnemyDeaths cardinal.Recv[EnemyDeathSignal]
	BossDeaths  cardinal.Recv[BossDeathSignal]
	Dots        cardinal.Read[DoT]
	Buffs       cardinal.Read[Buff]
	Stunned     cardinal.Read[Stunned]
	World       cardinal.Entities
	Removed     cardinal.Emit[StatusEffectRemoved]
}

// Run cleans up dead enemies and bosses and their child entities.
func (s EnemyCleanupSystem) Run(cardinal.Tick) {
	for evt := range s.EnemyDeaths.All() {
		s.cleanupVictim(evt.Enemy)
	}

	for evt := range s.BossDeaths.All() {
		s.cleanupVictim(evt.Boss)
	}
}

func (s EnemyCleanupSystem) cleanupVictim(victim cardinal.Entity) {
	if !s.World.Alive(victim) {
		return
	}

	if st, ok := s.Stunned.Get(victim); ok && st.UntilTick > 0 {
		s.Removed.Send(StatusEffectRemoved{
			EffectID:   st.EffectID,
			Target:     victim,
			StatusKind: StatusKindStunned,
		})
	}

	for dotEnt, dot := range s.Dots.Of(victim) {
		if dot.StatusKind != "" {
			s.Removed.Send(StatusEffectRemoved{
				EffectID:   DoTEffectID(dot.Tag, dot.StatusKind, dotEnt),
				Target:     victim,
				StatusKind: dot.StatusKind,
			})
		}
	}

	for _, b := range s.Buffs.Of(victim) {
		if b.Tag != "" {
			s.Removed.Send(StatusEffectRemoved{
				EffectID:   b.Tag,
				Target:     victim,
				StatusKind: DeriveStatusKindFromBuffType(b.BuffType, b.ModifierAmount),
			})
		}
	}

	// Takes the victim's rows and its children: its DoTs, Buffs and AbilityInstances.
	s.World.Destroy(victim)
}
