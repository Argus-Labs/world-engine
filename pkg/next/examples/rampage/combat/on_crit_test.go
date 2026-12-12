package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/on_crit_test.go.
//
// Rampage calls buildOnCritHookContexts with a hand-made damage event and reads the hooks and
// contexts it returns. The port builds those contexts inside DamageProcessingSystem
// (scheduleOnCritHooks) and puts them straight on the delayed queue, so here a real critical hit
// goes through the system and the contexts are read off the queue. The first hit arrives as the
// ability's own applyDamage hook, so that the damage event is the one ApplyDamageHookSystem builds
// from the kit: Rampage's damage snapshot. The amounts come out as the test's: 11.5 doubled by the
// crit is 23, and a heal of 11.5 doubled is 23 healed.
//
// The port runs neither playVFX nor playSound, so those two hooks ride in the kit under Rampage's
// names for their kinds.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

const (
	// The caster and projectile are IDs of nothing, as in Rampage's test: the contexts only
	// carry them.
	onCritCaster     cardinal.Entity = 12
	onCritProjectile cardinal.Entity = 77
)

// onCritTargetPos is Rampage's target position (X 3, altitude 4, Z 5).
func onCritTargetPos() combat.Position { return combat.Position{X: 3, Y: 5, Altitude: 4} }

// onCritContexts ticks once and returns the contexts of the hooks the tick's damage left on the
// delayed queue.
func onCritContexts(w *cardinaltest.World) []combat.HookContext {
	w.Tick()

	return queuedPostDamageHooks(w)
}

func TestOnCritBuildsAuthoredHookContexts(t *testing.T) {
	t.Parallel()

	kit := combat.AbilityKit{
		AbilityID: "crit_test",
		Crit:      combat.CritConfig{Chance: 1, Multiplier: 2, HealingCanCrit: true},
		OnCrit: cardinal.ListOf(
			combat.HookSpec{Kind: "playVFX"},
			combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 2},
		),
		OnKill: cardinal.ListOf(combat.HookSpec{Kind: "playSound"}),
	}

	// event is the hit of Rampage's test, short of its amount and of whether it crits.
	event := combat.ApplyDamageSignal{
		Caster:     onCritCaster,
		Projectile: onCritProjectile,
		SourceKind: combat.SourceKindProjectile,
		Kit:        kit,
		HasKit:     true,
	}

	w := newCombatWorld(t, combat.Config{})
	target := spawnEnemy(w, "mob", 1000, onCritTargetPos())

	sendHook(w, combat.HookContext{
		Caster:     onCritCaster,
		Target:     target,
		AbilityID:  kit.AbilityID,
		Kit:        kit,
		HasKit:     true,
		Spec:       combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 11.5},
		EntityType: combat.EntityTypeEnemy,
		SourceKind: combat.SourceKindProjectile,
		Projectile: onCritProjectile,
	})

	contexts := onCritContexts(w)

	damage := cardinaltest.Signals[combat.ApplyDamageSignal](w)
	if len(damage) != 1 || !damage[0].HasKit || damage[0].Kit.OnCrit.Len() == 0 || damage[0].Kit.OnKill.Len() == 0 {
		t.Fatal("the damage snapshot lost an authored trigger")
	}

	if len(contexts) != 2 {
		t.Fatalf("got %d contexts, want 2", len(contexts))
	}

	for i, ctx := range contexts {
		if ctx.Trigger != combat.TriggerOnCrit ||
			ctx.Target != target || ctx.TargetPos != combat.TargetPointOf(onCritTargetPos()) ||
			ctx.ContextDamage != 23 || ctx.Projectile != onCritProjectile ||
			ctx.SourceKind != combat.SourceKindProjectile || !sameSpec(ctx.Spec, kit.OnCrit.At(i)) {
			t.Fatalf("incorrect context for hook %d: %+v", i, ctx)
		}

		if ctx.Caster != onCritCaster || ctx.AbilityID != kit.AbilityID || ctx.EntityType != combat.EntityTypeEnemy {
			t.Fatalf("context for hook %d does not name its caster, ability and target type: %+v", i, ctx)
		}

		if !ctx.HasKit || ctx.Kit.OnCrit.Len() != 0 || ctx.Kit.OnKill.Len() != 1 {
			t.Fatal("crit follow-up did not suppress recursive crit hooks or retain kill hooks")
		}
	}

	healWorld := newCombatWorld(t, combat.Config{})
	healed := spawnPlayer(healWorld, healWorld.Player("healed"), "Healed", 100)
	cardinaltest.Set(healWorld, healed, onCritTargetPos())

	heal := event
	heal.Target, heal.EntityType = healed, combat.EntityTypePlayer
	heal.Damage, heal.IsHealing, heal.Crit = -11.5, true, kit.Crit
	cardinaltest.SendSignal(healWorld, heal)

	healingContexts := onCritContexts(healWorld)
	if len(healingContexts) != 2 || healingContexts[0].ContextDamage != -23 {
		t.Fatal("a critical heal did not trigger its authored hooks")
	}

	for _, test := range []struct {
		name   string
		crit   bool
		amount float32
		// wantAmount is the damage the hit resolves to: Rampage's amount.
		wantAmount int
	}{
		{name: "ordinary hit", amount: 23, wantAmount: 23},
		// A crit whose doubled damage still rounds to nothing: the rounding takes off 1e-9.
		{name: "zero damage crit", crit: true, amount: 2.5e-10},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			hitWorld := newCombatWorld(t, combat.Config{})

			hit := event
			hit.Target = spawnEnemy(hitWorld, "mob", 1000, onCritTargetPos())
			hit.EntityType, hit.Damage = combat.EntityTypeEnemy, test.amount

			if test.crit {
				hit.Crit = kit.Crit
			}

			cardinaltest.SendSignal(hitWorld, hit)

			got := onCritContexts(hitWorld)
			if len(got) != 0 {
				t.Fatalf("emitted %d hooks", len(got))
			}

			applied := cardinaltest.Events[combat.DamageApplied](hitWorld)
			if len(applied) != 1 || applied[0].IsCrit != test.crit || applied[0].Damage != test.wantAmount {
				t.Fatalf("the hit resolved as %+v, want crit %v for %d", applied, test.crit, test.wantAmount)
			}
		})
	}

	// Rampage rebuilds a follow-up's instance from the hit's kill snapshot
	// (KillTriggerSnapshot.ToAbilityInstance), which keeps the hook lists a follow-up hands on and
	// has no crit settings, no stack payoffs and no melee hooks. So the follow-up's own damage
	// cannot crit, however certain the ability's crits are: Rampage's ApplyDamageHookSystem forwards
	// a crit chance of 0 for it (TestZZDumpGroupBProbe in the Rampage copy measured it).
	t.Run("follow-up runs on the kill snapshot", func(t *testing.T) {
		t.Parallel()

		snapWorld := newCombatWorld(t, combat.Config{})
		// A live caster, or the queue skips its follow-ups. A mob has no power and no buffs to scale
		// the follow-up's damage by.
		caster := spawnEnemy(snapWorld, "caster", 1000, combat.Position{})
		struck := spawnEnemy(snapWorld, "mob", 1000, onCritTargetPos())

		live := kit
		live.OnStackThreshold = cardinal.ListOf(combat.HookSpec{Kind: combat.HookApplyDamage, StackKey: "mark"})
		live.OnMeleeHit = cardinal.ListOf(combat.HookSpec{Kind: combat.HookApplyDamage})

		sendHook(snapWorld, combat.HookContext{
			Caster:     caster,
			Target:     struck,
			AbilityID:  live.AbilityID,
			Kit:        live,
			HasKit:     true,
			Spec:       combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 11.5},
			EntityType: combat.EntityTypeEnemy,
			SourceKind: combat.SourceKindProjectile,
		})

		// What the kill snapshot keeps of the kit, less the on-crit hooks a crit's follow-up drops.
		snapshot := live
		snapshot.Crit = combat.CritConfig{}
		snapshot.OnCrit.Reset()
		snapshot.OnStackThreshold.Reset()
		snapshot.OnMeleeHit.Reset()

		queued := onCritContexts(snapWorld)
		require.Len(t, queued, 2)

		for _, ctx := range queued {
			require.Equal(t, snapshot, ctx.Kit, "the follow-up carries more than the kill snapshot keeps")
		}

		// The next tick runs the two follow-ups: playVFX is nothing here, and the applyDamage hook
		// deals its 2, not a critical 4.
		snapWorld.Tick()

		followUp := cardinaltest.Signals[combat.ApplyDamageSignal](snapWorld)
		require.Len(t, followUp, 1)
		require.Equal(t, struck, followUp[0].Target)
		require.Equal(t, combat.CritConfig{}, followUp[0].Crit, "a follow-up's damage must not be able to crit")
		require.InDelta(t, 2, followUp[0].Damage, 1e-6)

		applied := cardinaltest.Events[combat.DamageApplied](snapWorld)
		require.Len(t, applied, 1)
		require.False(t, applied[0].IsCrit, "the follow-up's damage crit")
		require.Equal(t, 2, applied[0].Damage)
	})
}
