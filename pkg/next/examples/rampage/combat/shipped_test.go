package combat_test

// Rampage's tests of shipped abilities read the hooks from the game's data files. The hooks those
// tests need are in testdata/shipped_hooks.json, each copied as authored from Rampage's
// pkg/datadef/data at the commit testdata/manifest.tsv names, under the key
// "<data file>:<ability id>/<trigger>/<index>". shippedSpec turns one into the typed HookSpec the
// port runs.

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

//go:embed testdata/shipped_hooks.json
var shippedHooksJSON []byte

// shippedHook is one hook as Rampage's data files author it.
type shippedHook struct {
	HookType   string         `json:"hookType"`
	Parameters map[string]any `json:"parameters"`
}

// shippedSpec returns the shipped hook under key as a HookSpec. It is strict, so that a hook cannot
// lose a parameter on the way: a hook type the port does not run fails the test, and so does a
// parameter the port's HookSpec has no field for, unless the test names it in leftOut because it
// does not depend on it. A parameter written as a "$ctx." expression always needs leaving out: the
// port has no hook_context_resolver.go.
func shippedSpec(t *testing.T, key string, leftOut ...string) combat.HookSpec {
	t.Helper()

	hooks := map[string]shippedHook{}
	if err := json.Unmarshal(shippedHooksJSON, &hooks); err != nil {
		t.Fatalf("testdata/shipped_hooks.json: %v", err)
	}

	hook, ok := hooks[key]
	if !ok {
		t.Fatalf("testdata/shipped_hooks.json has no hook %q", key)
	}

	spec, err := translateShippedHook(hook, leftOut)
	if err != nil {
		t.Fatalf("shipped hook %q: %v", key, err)
	}

	return spec
}

// shippedHookKind maps the hook types the port runs to their HookKind.
func shippedHookKind(hookType string) (combat.HookKind, bool) {
	switch hookType {
	case "applyDamage":
		return combat.HookApplyDamage, true
	case "applyDoT":
		return combat.HookApplyDot, true
	case "removeDoT":
		return combat.HookRemoveDot, true
	case "applyBuff":
		return combat.HookApplyBuff, true
	case "removeStatusEffect":
		return combat.HookRemoveStatus, true
	case "applyStun":
		return combat.HookApplyStun, true
	case "applyStacks":
		return combat.HookApplyStacks, true
	case "consumeStacks":
		return combat.HookConsumeStacks, true
	case "rend":
		return combat.HookRend, true
	}

	return "", false
}

func translateShippedHook(hook shippedHook, leftOut []string) (combat.HookSpec, error) {
	kind, ok := shippedHookKind(hook.HookType)
	if !ok {
		return combat.HookSpec{}, fmt.Errorf("the port does not run hook type %q", hook.HookType)
	}

	spec := combat.HookSpec{Kind: kind}

	// Rampage reads a buff's duration with a default of -1, which is forever. A HookSpec cannot say
	// that a duration was left out, so the default is written in.
	if kind == combat.HookApplyBuff {
		spec.DurationSec = -1
	}

	names := make([]string, 0, len(hook.Parameters))
	for name := range hook.Parameters {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		if slices.Contains(leftOut, name) {
			continue
		}

		if err := setShippedParam(&spec, name, hook.Parameters[name]); err != nil {
			return combat.HookSpec{}, fmt.Errorf("parameter %q: %w", name, err)
		}
	}

	return spec, nil
}

// setShippedParam writes one authored parameter into the HookSpec field the port reads it from.
func setShippedParam(spec *combat.HookSpec, name string, value any) error {
	if s, isString := value.(string); isString && strings.HasPrefix(s, "$ctx.") && !isTargetParam(name) {
		return fmt.Errorf("is the expression %q, which needs hook_context_resolver.go", s)
	}

	if field := shippedNumberField(spec, name); field != nil {
		return setNumber(field, value)
	}

	if field := shippedIntField(spec, name); field != nil {
		number, ok := value.(float64)
		if !ok || number != float64(int(number)) {
			return fmt.Errorf("want a whole number, got %v", value)
		}

		*field = int(number)

		return nil
	}

	if field := shippedStringField(spec, name); field != nil {
		return setString(field, value)
	}

	if field := shippedBoolField(spec, name); field != nil {
		flag, ok := value.(bool)
		if !ok {
			return fmt.Errorf("want true or false, got %v", value)
		}

		*field = flag

		return nil
	}

	switch name {
	case "onlyTriggerType":
		var trigger string
		if err := setString(&trigger, value); err != nil {
			return err
		}

		spec.OnlyTriggerType = combat.TriggerType(trigger)

		return nil
	case "targetId", "buffTarget":
		// The hook's own target is what the port aims at unless the hook targets its caster.
		switch value {
		case "$ctx.TargetEntity":
			spec.TargetSelf = false
		case "$ctx.CasterEntity":
			spec.TargetSelf = true
		default:
			return fmt.Errorf("want $ctx.TargetEntity or $ctx.CasterEntity, got %v", value)
		}

		return nil
	case "damageType":
		// Read by no handler among the files the port covers.
		return nil
	}

	return fmt.Errorf("the port's HookSpec has no field for it (hook kind %s)", spec.Kind)
}

func isTargetParam(name string) bool { return name == "targetId" || name == "buffTarget" }

// shippedNumberField returns the float field of spec that the parameter name is read into, for the
// kind of hook spec is, or nil.
func shippedNumberField(spec *combat.HookSpec, name string) *float32 {
	switch name {
	case "damage":
		if spec.Kind == combat.HookApplyDamage {
			return &spec.Damage
		}
	case "damagePerTick":
		if spec.Kind == combat.HookApplyDot {
			return &spec.Damage
		}
	case "powerModifier", "modifierAmount":
		return &spec.ModifierAmount
	case "damageMultiplier":
		return &spec.DamageMultiplier
	case "damageFalloffMultiplier":
		return &spec.DamageFalloff
	case "duration":
		return &spec.DurationSec
	case "tickInterval":
		return &spec.TickIntervalSec
	case "potency":
		return &spec.Potency
	case "preExecuteDelay":
		return &spec.PreExecuteDelaySec
	case "returnMarkAmplifier":
		return &spec.ReturnMarkAmplifier
	case "slowPerStep":
		return &spec.SlowPerStep
	}

	return nil
}

func shippedIntField(spec *combat.HookSpec, name string) *int {
	switch name {
	case "stacks":
		return &spec.StackCount
	case "maxStacks":
		return &spec.MaxStacks
	case "threshold":
		return &spec.StackThreshold
	case "slowStepSize":
		return &spec.SlowStepSize
	case "hitsOnTarget":
		return &spec.HitsOnTarget
	case "minUniqueTargets":
		return &spec.MinUniqueTargets
	}

	return nil
}

func shippedStringField(spec *combat.HookSpec, name string) *string {
	switch name {
	case "tag":
		// The stun handler reads no tag, and a removeDoT names its DoT with dotTagToRemove.
		if spec.Kind != combat.HookApplyStun && spec.Kind != combat.HookRemoveDot {
			return &spec.Tag
		}
	case "dotTagToRemove":
		if spec.Kind == combat.HookRemoveDot {
			return &spec.Tag
		}
	case "statusKind":
		return &spec.StatusKind
	case "effectId":
		return &spec.EffectID
	case "stackBehavior":
		return &spec.StackBehavior
	case "buffType":
		return &spec.BuffType
	case "stackKey":
		// On a stack hook it names the stack; on any other it names the stack whose threshold the
		// hook is the payoff of.
		return &spec.StackKey
	case "onlyEntityType":
		return &spec.OnlyEntityType
	case "onlyAoETag":
		return &spec.OnlyAoETag
	case "aoeZone":
		return &spec.AoEZone
	case "onlyDamageKind":
		return &spec.OnlyDamageKind
	case "excludeMobTypePrefix":
		return &spec.ExcludeMobPrefix
	}

	return nil
}

func shippedBoolField(spec *combat.HookSpec, name string) *bool {
	switch name {
	case "roundDamage":
		return &spec.RoundDamage
	case "critInnerRadiusOnly":
		return &spec.CritInnerRadiusOnly
	case "isInfinite":
		return &spec.IsInfinite
	case "removeAllDoTs":
		return &spec.RemoveAllDots
	case "consumeOnThreshold":
		return &spec.ConsumeOnThreshold
	case "private":
		return &spec.PrivateStack
	}

	return nil
}

func setNumber(field *float32, value any) error {
	number, ok := value.(float64)
	if !ok {
		return fmt.Errorf("want a number, got %v", value)
	}

	*field = float32(number)

	return nil
}

func setString(field *string, value any) error {
	s, ok := value.(string)
	if !ok {
		return fmt.Errorf("want a string, got %v", value)
	}

	*field = s

	return nil
}
