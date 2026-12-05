package combat

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

const (
	defaultStackDurationSec float32 = 5.0
	defaultRendTTLSec       float32 = 5.0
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

		// Named before the duration and the target are looked at, as in Rampage, so a stun that
		// comes to nothing still takes its ordinal.
		effectID := ctx.Spec.EffectID
		if effectID == "" {
			effectID = nextStatusEffectID(t.Number, "hook", "stun", target, &seq)
		}

		// A stun lasts whole ticks, rounded down, and one shorter than a tick does nothing.
		var durTicks cardinal.TickNum
		if ctx.Spec.DurationSec >= 0 {
			durTicks = wholeTicks(ctx.Spec.DurationSec)
		}

		if durTicks == 0 || !s.Health.Has(target) {
			continue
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
	app, ok := stackApplicationFromHook(ctx)
	if !ok {
		return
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
	// A copy of the target's stacks: the row is written only when the hook consumed a stack.
	stacks, ok := s.Stacks.Get(ctx.Target)
	if !ok {
		return
	}

	key, owner, count := consumeStacksFromHook(&stacks, ctx, tick)
	if count == 0 {
		return
	}

	if stacks.Entries.Len() == 0 {
		s.Stacks.Delete(ctx.Target)
	} else {
		s.Stacks.Set(ctx.Target, stacks)
	}

	s.Changed.Send(StacksChanged{Target: ctx.Target, StackKey: key, Owner: owner, Count: 0})
	s.schedulePayoff(tick, ctx, key, count)
}

// stackApplicationFromHook reads an apply_stacks hook's parameters. It reports false when the hook
// names no stack key, since there is then no stack to add to.
func stackApplicationFromHook(ctx HookContext) (StackApplication, bool) {
	key := ctx.Spec.StackKey
	if key == "" {
		return StackApplication{}, false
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

	return app, true
}

// consumeStacksFromHook takes the whole live count of the stack a consume_stacks hook names out of
// stacks, and returns the stack's key and owner and the count taken. It takes nothing, and returns
// a count of 0, when the hook names no stack, when the consuming ability has no payoff for that
// stack (a consumer with no matching payoff cannot erase stacks another ability has built), or when
// the count is below the hook's threshold.
func consumeStacksFromHook(stacks *StackState, ctx HookContext, tick cardinal.TickNum) (string, cardinal.Entity, int) {
	key := ctx.Spec.StackKey
	if key == "" || !ctx.HasKit || len(stackPayoffHooks(ctx.Kit.OnStackThreshold, key)) == 0 {
		return key, 0, 0
	}

	var owner cardinal.Entity
	if ctx.Spec.PrivateStack {
		owner = ctx.Caster
	}

	return key, owner, stacks.Consume(key, owner, max(ctx.Spec.StackThreshold, 1), tick)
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

		// Whole ticks, rounded down, with no minimum: Rampage's rend mark.
		s.Marks.Set(ctx.Target, RendMark{UntilTick: tick + wholeTicks(ttl)})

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
