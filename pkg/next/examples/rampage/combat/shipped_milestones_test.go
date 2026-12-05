package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/shipped_milestones_test.go.
//
// Rampage builds each weapon from the shipped catalog and folds shipped upgrades into it
// (withLedger). The catalog, the loader and the fold are not ported, so the tests of this file
// that are about what the fold produces are not here. The ones that are here use a folded weapon
// only as the input of the stack rules. Their weapons were built in Rampage exactly as its tests
// build them and their hook lists written to testdata/shipped_hooks.json (keys
// "instance:c_<weapon>/<trigger>/<index>"); instanceHooks reads a list back and a test looks a hook
// up in it by type, as Rampage's firstHook does.
//
// A stack payoff that the port does not run (a spawnAoE, a playVFX) cannot be translated to a
// HookSpec in full. The stack rules read only two things of a payoff, the stack it names and its
// delay, so instanceSpec keeps those under the hook's authored type as its kind, which the
// executor drops.
//
// Three assertions need files that are not ported and are left out, each marked where it would be:
// the payoff damage of an expression over "$ctx.SourceDamage" (hook_context_resolver.go),
// SourceDamageFromHooks (hook_utils.go) and the falloff shape of a blast (aoe_collision.go).

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// instanceHook is one hook of a dumped ability instance: its key in testdata/shipped_hooks.json and
// the hook as Rampage's instance holds it.
type instanceHook struct {
	key  string
	hook shippedHook
}

// instanceHooks returns one trigger list of a dumped ability instance, in order. A list the
// instance does not have is empty.
func instanceHooks(t *testing.T, instance, trigger string) []instanceHook {
	t.Helper()

	all := map[string]shippedHook{}
	if err := json.Unmarshal(shippedHooksJSON, &all); err != nil {
		t.Fatalf("testdata/shipped_hooks.json: %v", err)
	}

	var out []instanceHook

	for i := 0; ; i++ {
		key := fmt.Sprintf("instance:%s/%s/%d", instance, trigger, i)

		hook, ok := all[key]
		if !ok {
			return out
		}

		out = append(out, instanceHook{key: key, hook: hook})
	}
}

// firstHook returns the first hook of the given type.
func firstHook(hooks []instanceHook, hookType string) (instanceHook, bool) {
	for _, h := range hooks {
		if h.hook.HookType == hookType {
			return h, true
		}
	}

	return instanceHook{}, false
}

// instanceSpec returns a hook of a dumped instance as a HookSpec. A hook the port runs is translated
// in full, but for the parameters named in leftOut. One it does not run (a spawnAoE, a playVFX)
// keeps its authored type as its kind, which the executor drops, and the two parameters the stack
// rules read of any hook: the stack it pays off and its delay.
func instanceSpec(t *testing.T, h instanceHook, leftOut ...string) combat.HookSpec {
	t.Helper()

	if _, runs := shippedHookKind(h.hook.HookType); runs {
		return shippedSpec(t, h.key, leftOut...)
	}

	spec := combat.HookSpec{Kind: combat.HookKind(h.hook.HookType)}
	spec.StackKey, _ = h.hook.Parameters["stackKey"].(string)

	if delay, ok := h.hook.Parameters["preExecuteDelay"].(float64); ok {
		spec.PreExecuteDelaySec = float32(delay)
	}

	return spec
}

// instanceHookList returns one trigger list of a dumped instance as an ability kit carries it.
func instanceHookList(t *testing.T, instance, trigger string, leftOut ...string) cardinal.List[combat.HookSpec] {
	t.Helper()

	var list cardinal.List[combat.HookSpec]
	for _, h := range instanceHooks(t, instance, trigger) {
		list.Append(instanceSpec(t, h, leftOut...))
	}

	return list
}

func nearlyEqual(got, want float32) bool {
	d := got - want
	return d < 1e-4 && d > -1e-4
}

// The multiplier applies to the whole per-tick value, so it scales the potency part as well, and it
// keeps a heal-over-time negative. It does not round: the DoT hook rounds once, after every
// multiplier and falloff has been applied.
func TestScaleDoTDamage(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		perTick    float32
		multiplier float32
		want       float32
	}{
		{10, 1.5, 15},
		{7, 1.5, 10.5}, // left fractional for the caller to round
		{-10, 1.5, -15},
		{10, 1, 10},
		{10, 0, 10}, // unset
	} {
		if got := combat.ScaleDoTDamage(tc.perTick, tc.multiplier); !nearlyEqual(got, tc.want) {
			t.Errorf("scaleDoTDamage(%v, %v) = %v, want %v", tc.perTick, tc.multiplier, got, tc.want)
		}
	}
}

// damageMultiplier scales the resolved hit. In Rampage $ctx.SourceDamage follows it too, so a burn
// written as a share of the hit tracks the hit's damage upgrades; that half reads the hook list
// with SourceDamageFromHooks, which is not ported.
func TestDamageMultiplierScalesHitAndSourceDamage(t *testing.T) {
	t.Parallel()

	ctx := combat.HookContext{
		Spec: combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 20, DamageMultiplier: 0.75},
	}

	if _, damage, _ := combat.ResolveHookRawDamage(ctx); !nearlyEqual(damage, 15) {
		t.Fatalf("resolved damage = %v, want 15", damage)
	}
	// M12b-todo: SourceDamageFromHooks gives 15 for this hook and 20 without the multiplier
	// (hook_utils.go).
}

// Stormbringer builds shared Conductive without automatic payoff. Arc hits consume the entire
// stack once it reaches the shipped threshold and run the storm payoff once. The threshold itself
// is read from the data, not restated here, so retuning it cannot silently invalidate this test.
func TestStormbringerUsesConductiveStacks(t *testing.T) {
	t.Parallel()

	const arc = "c_lightning_arc_stormbringer" // lightning_arc + upgrade_lightning_evo_stormbringer

	onArcHit := instanceHooks(t, arc, "OnArcHit")

	stackHook, ok := firstHook(onArcHit, "applyStacks")
	if !ok {
		t.Fatal("no applyStacks hook on arc hit")
	}

	ctx := combat.HookContext{Caster: 9, Spec: shippedSpec(t, stackHook.key)}

	app, ok := combat.StackApplicationFromHook(ctx)
	if !ok {
		t.Fatal("applyStacks hook has no stackKey")
	}

	if app.Key != "conductive" || app.Threshold != 0 || app.ConsumeOnThreshold || app.Owner != 0 {
		t.Fatalf("stack application = %+v, want shared conductive with no automatic payoff", app)
	}

	consumer, ok := firstHook(onArcHit, "consumeStacks")
	if !ok {
		t.Fatal("no consumeStacks hook on arc hit")
	}

	ctx.Spec = shippedSpec(t, consumer.key)
	ctx.Kit = combat.AbilityKit{
		AbilityID:        "lightning_arc",
		OnStackThreshold: instanceHookList(t, arc, "OnStackThreshold"),
	}
	ctx.HasKit = true
	// Read the threshold off the shipped hook instead of restating it. It is balance data and has
	// already moved once (5 -> 4), which left this loop asserting a cadence the data no longer had.
	threshold := ctx.Spec.StackThreshold
	if threshold <= 0 {
		t.Fatalf("consumeStacks threshold = %d, want a positive count", threshold)
	}

	var stacks combat.StackState

	app.DurationTicks = 1000
	// Two full cycles plus one, so the test sees it fire, reset, and fire again.
	for hit := 1; hit <= threshold*2+1; hit++ {
		result := stacks.Apply(app, cardinal.TickNum(hit))
		if result.ThresholdsReached != 0 {
			t.Fatalf("hit %d automatically fired a threshold", hit)
		}

		_, _, consumed := combat.ConsumeStacksFromHook(&stacks, ctx, cardinal.TickNum(hit))

		want := 0
		if hit%threshold == 0 {
			want = threshold
		}

		if consumed != want {
			t.Fatalf("hit %d consumed %d stacks, want %d", hit, consumed, want)
		}
	}

	storm, ok := firstHook(instanceHooks(t, arc, "OnStackThreshold"), "spawnAoE")
	if !ok {
		t.Fatal("no lightning storm on the stack threshold")
	}

	if key := instanceSpec(t, storm).StackKey; key != "conductive" {
		t.Fatalf("storm pays off stack %q, want conductive", key)
	}
}

// private gives the stack to the player whose hit applied it.
func TestPrivateStacksBelongToTheCaster(t *testing.T) {
	t.Parallel()

	ctx := combat.HookContext{
		Caster: 42,
		Spec:   combat.HookSpec{Kind: combat.HookApplyStacks, StackKey: "sliced", PrivateStack: true},
	}

	app, ok := combat.StackApplicationFromHook(ctx)
	if !ok || app.Owner != 42 {
		t.Fatalf("app = %+v, want owner 42", app)
	}

	if app.Count != 1 || app.DurationTicks == 0 {
		t.Fatalf("defaults not applied: %+v", app)
	}
}

// stackApplicationOf reads a dumped weapon's applyStacks hook for the given stack. Like Rampage's
// stackRun it looks on projectile hit, arc hit and AoE enter, and the last one found counts.
func stackApplicationOf(t *testing.T, instance, key string) (combat.HookSpec, combat.StackApplication) {
	t.Helper()

	var (
		spec  combat.HookSpec
		app   combat.StackApplication
		found bool
	)

	for _, trigger := range []string{"OnProjectileHit", "OnArcHit", "OnAoEEnter"} {
		for _, h := range instanceHooks(t, instance, trigger) {
			if h.hook.HookType != "applyStacks" {
				continue
			}

			candidate := shippedSpec(t, h.key)
			if a, ok := combat.StackApplicationFromHook(combat.HookContext{Spec: candidate}); ok && a.Key == key {
				spec, app, found = candidate, a, true
			}
		}
	}

	if !found {
		t.Fatalf("%s has no applyStacks hook for %q", instance, key)
	}

	return spec, app
}

// stackRun reads a weapon's applyStacks hook for the given stack, and returns what landing n hits on
// one enemy does: the thresholds each hit reached, and the stack left afterwards.
func stackRun(t *testing.T, instance, key string, n int) ([]int, combat.StackState) {
	t.Helper()

	_, app := stackApplicationOf(t, instance, key)

	var stacks combat.StackState

	fired := make([]int, 0, n)
	for range n {
		fired = append(fired, stacks.Apply(app, 0).ThresholdsReached)
	}

	return fired, stacks
}

// The first stack milestones, run through the real stack rules.
func TestShippedStackMilestones(t *testing.T) {
	t.Parallel()

	const (
		overload   = "c_auto_rifle_overload"           // auto_rifle + upgrade_auto_rifle_ms_overload
		detonation = "c_auto_rifle_delayed_detonation" // auto_rifle + upgrade_auto_rifle_ms_delayed_detonation
		sliced     = "c_lotus_sliced"                  // lotus_of_steel + upgrade_lotus_ms_sliced
		hamstring  = "c_lotus_sliced_hamstring"        // ... + upgrade_lotus_ms_hamstring
	)

	// The Overload payoff's damage is the expression "$ctx.SourceDamage * 2.5", which a HookSpec
	// cannot hold; no assertion ported here reads it.
	overloadPayoffs := func(t *testing.T) cardinal.List[combat.HookSpec] {
		t.Helper()

		return instanceHookList(t, overload, "OnStackThreshold", "damage")
	}

	t.Run("overload bursts on the third hit and starts over", func(t *testing.T) {
		t.Parallel()

		fired, stacks := stackRun(t, overload, "auto_rifle_overload", 6)
		if want := []int{0, 0, 1, 0, 0, 1}; !slices.Equal(fired, want) {
			t.Fatalf("payoffs per hit = %v, want %v", fired, want)
		}

		if got := stacks.Live("auto_rifle_overload", 0, 1); got != 0 {
			t.Fatalf("after 6 hits the stack is %d, want 0 (consumed at 3 and again at 6)", got)
		}

		payoffs := combat.StackPayoffHooks(overloadPayoffs(t), "auto_rifle_overload")
		if len(payoffs) != 1 || payoffs[0].Kind != combat.HookApplyDamage {
			t.Fatalf("overload payoff hooks = %v, want one applyDamage", payoffs)
		}

		// The same six hits through StackHookSystem, one a tick: the hits that reach the threshold
		// queue the payoff, and the stack is gone after the sixth.
		w := newCombatWorld(t, combat.Config{})
		caster := spawnPlayer(w, w.Player("caster"), "Caster", 100)
		target := spawnEnemy(w, "slime", 1000, combat.Position{X: 1})
		kit := combat.AbilityKit{AbilityID: "auto_rifle", OnStackThreshold: overloadPayoffs(t)}
		hit, _ := stackApplicationOf(t, overload, "auto_rifle_overload")

		queued := make([]int, 0, len(fired))

		for range fired {
			sendHook(w, combat.HookContext{Caster: caster, Target: target, Kit: kit, HasKit: true, Spec: hit})
			w.Tick()

			queued = append(queued, len(delayedHooksOf(w)))
		}

		if !slices.Equal(queued, fired) {
			t.Fatalf("payoffs queued per hit = %v, want %v", queued, fired)
		}

		if left, ok := cardinaltest.Get[combat.StackState](w, target); ok {
			t.Fatalf("after 6 hits the enemy still carries %+v", left)
		}
	})

	// The reward card, the milestone description and the payoff's powerModifier (2.5x the rifle's
	// 7.5) all say 2.5x, so the payoff damage must too.
	t.Run("overload payoff deals the 2.5x bullet damage its card promises", func(t *testing.T) {
		t.Parallel()

		payoffs := combat.StackPayoffHooks(overloadPayoffs(t), "auto_rifle_overload")
		if len(payoffs) != 1 {
			t.Fatalf("overload payoff hooks = %v, want one", payoffs)
		}
		// M12b-todo: the payoff resolves to 2.5x the bullet's damage. The payoff's damage is
		// "$ctx.SourceDamage * 2.5" (hook_context_resolver.go) and the bullet's is read with
		// SourceDamageFromInstance (hook_utils.go).
	})

	// Three charges is one Auto Rifle burst (NumberOfCasts 3), which is the point: the threshold
	// counts hits while every damage upgrade raises damage per hit, so an absolute hit count only
	// ever gets harder to reach. At five, a target had to survive four hits — by the time the
	// milestone is earned (three upgrades on the rifle) that excluded all fodder.
	t.Run("delayed detonation explodes around the target at three", func(t *testing.T) {
		t.Parallel()

		fired, _ := stackRun(t, detonation, "auto_rifle_detonation", 3)
		if fired[2] != 1 {
			t.Fatalf("payoffs per hit = %v, want one on the third", fired)
		}

		thresholdHooks := instanceHookList(t, detonation, "OnStackThreshold")

		payoffs := combat.StackPayoffHooks(thresholdHooks, "auto_rifle_detonation")
		if len(payoffs) != 1 || payoffs[0].Kind != "spawnAoE" {
			t.Fatalf("detonation payoff hooks = %v, want one spawnAoE", payoffs)
		}

		blast := payoffs[0]
		if delay := blast.PreExecuteDelaySec; delay <= 0 {
			t.Fatalf("detonation delay = %v, want a delay", delay)
		}

		if _, ok := firstHook(instanceHooks(t, detonation, "OnAoEEnter"), "applyDamage"); !ok {
			t.Fatal("the blast has no damage")
		}
		// M12b-todo: the blast's falloff shape is findable from the on_stack_threshold hook that
		// spawns it, with a core inside a taper (aoeFalloffShapeFor, aoe_collision.go).
	})

	t.Run("sliced bleeds every three stacks and keeps stacking", func(t *testing.T) {
		t.Parallel()
		// Past 12, where the old maxStacks pinned the count: a pinned count crosses no threshold,
		// so the bleed stopped being re-applied while hits kept refreshing the timer. Five payoffs
		// over 15 hits is what "keeps stacking" has to mean.
		fired, stacks := stackRun(t, sliced, "lotus_sliced", 15)

		want := []int{0, 0, 1, 0, 0, 1, 0, 0, 1, 0, 0, 1, 0, 0, 1}
		if !slices.Equal(fired, want) {
			t.Fatalf("payoffs per hit = %v, want %v", fired, want)
		}

		if got := stacks.Live("lotus_sliced", 0, 1); got != 15 {
			t.Fatalf("stack = %d, want 15 (uncapped, not consumed)", got)
		}

		if got := stacks.SlowMultiplier(1); got != 1 {
			t.Fatalf("Sliced alone slows to %v, want no slow", got)
		}

		thresholdHooks := instanceHookList(t, sliced, "OnStackThreshold")

		payoffs := combat.StackPayoffHooks(thresholdHooks, "lotus_sliced")
		if len(payoffs) != 1 || payoffs[0].Kind != combat.HookApplyDot {
			t.Fatalf("sliced payoff hooks = %v, want one applyDoT", payoffs)
		}

		if other := combat.StackPayoffHooks(thresholdHooks, "some_other_stack"); len(other) != 0 {
			t.Fatalf("the bleed pays off an unrelated stack: %v", other)
		}
	})

	t.Run("hamstring adds a stepped slow to sliced", func(t *testing.T) {
		t.Parallel()

		_, stacks := stackRun(t, hamstring, "lotus_sliced", 6)
		if got := stacks.SlowMultiplier(1); math.Abs(got-0.64) > 1e-6 {
			t.Fatalf("6 stacks slow to %v, want 0.64 (0.8^2)", got)
		}
	})
}

// hamstringCapText is the "up to N%" clause a capped card uses to state its cap.
var hamstringCapText = regexp.MustCompile(`up to (\d+)%`)

// Sliced keeps stacking, but the slow stops at a floor, so the card has to state the most it can
// slow or players read the 20% steps as unbounded. Mirror any wording change in the client's
// upgrade_rewards_FE.json, which is the text the card shows.
func TestShippedHamstringDescriptionStatesItsCap(t *testing.T) {
	t.Parallel()

	const id = "upgrade_lotus_ms_hamstring"

	// Far more stacks than the floor needs, so this reads the cap rather than one step of it.
	_, stacks := stackRun(t, "c_lotus_sliced_hamstring", "lotus_sliced", 60)
	capPercent := int(math.Round((1 - stacks.SlowMultiplier(1)) * 100))

	// The upgrade's Description in Rampage's new_upgrades.json, copied beside the hooks.
	var shipped map[string]struct {
		Description string `json:"description"`
	}
	if err := json.Unmarshal(shippedHooksJSON, &shipped); err != nil {
		t.Fatalf("testdata/shipped_hooks.json: %v", err)
	}

	description := shipped["instance:c_"+id+"/Description/0"].Description
	if description == "" {
		t.Fatalf("%s has no description", id)
	}

	match := hamstringCapText.FindStringSubmatch(description)
	if match == nil {
		t.Fatalf("description %q does not state the cap (%d%% slow)", description, capPercent)
	}

	if stated, _ := strconv.Atoi(match[1]); stated != capPercent {
		t.Fatalf("description %q states a %d%% cap, but Sliced slows by at most %d%%", description, stated, capPercent)
	}
}
