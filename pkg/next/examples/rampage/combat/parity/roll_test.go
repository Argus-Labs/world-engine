package parity_test

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// This file is how a tick is judged when a critical strike rolled another way in the port than in
// Rampage. The roll is seeded with entity IDs, which differ between the two, so the outcome cannot
// agree and is not a divergence (BOUNDARY.md, forced difference 3). What the outcome reaches is left
// out of the comparison, and the rest of the tick is judged as any other.
//
// The roll is made in the damage system, for one hit: a source and a target. Nothing that ran
// before the damage system can depend on it. From the damage system on, the outcome changes the
// damage of that hit, and through it:
//
//   - the target's rows in the tables those systems write (rollTables): its health above all;
//   - whether the target dies in the tick, and with a death every row it has and every entity that
//     belongs to it, its DoTs, buffs and abilities, which are destroyed with it;
//   - the source's Metric row, which counts the damage and the critical strike;
//   - what those systems send about the target (rollStreams), the on-crit and on-kill hooks they
//     queue for it, the death they queue for broadcast, and the health intents they push for it.
//
// So in such a tick the oracle leaves exactly that out. It does not judge the target's rows in
// rollTables nor the source's Metric row. When the target is dead on either side after the tick, it
// does not judge that the target and what belongs to it are alive or dead. It takes every item that
// names the target out of both sides of the lists in rollStreams and of the health intent queue, and
// the target's on-crit and on-kill hooks and its death out of both sides of the delayed queue,
// before it compares them.
//
// Everything else is compared: every other entity and row, the target's rows in every other table
// while it lives, the other hooks waiting on the delayed queue, the other singletons, the physics
// queries, and in full every signal and event sent before the damage system runs, which hold the
// tick's hooks and damage requests, the target's among them.
//
// A consequence this rule does not name is reported as a divergence, not hidden: a death that sets
// off an explosion queues hooks that name no target, for one.

// damageOn are the port's systems from the damage system to the end of the tick, in run order.
var damageOn = []reflect.Type{
	reflect.TypeFor[combat.DamageProcessingSystem](), reflect.TypeFor[combat.MobDeathExplosionSystem](),
	reflect.TypeFor[combat.MetricTrackingSystem](), reflect.TypeFor[combat.PlayerHealthSystem](),
	reflect.TypeFor[combat.HealthUpdateEmitterSystem](), reflect.TypeFor[combat.DotRemovalSystem](),
	reflect.TypeFor[combat.EnemyCleanupSystem](),
}

// rollTables are the tables those systems write, and rollStreams the signals and events they send,
// read off the handles the systems declare.
var rollTables, rollStreams = func() (map[string]bool, map[string]bool) {
	tables, streams := map[string]bool{}, map[string]bool{}

	for _, sys := range damageOn {
		for field := range sys.Fields() {
			switch handle, of := handleOf(field.Type); handle {
			case "Write":
				tables[of] = true
			case "Send", "Emit":
				streams[of] = true
			}
		}
	}

	return tables, streams
}()

// handleOf splits the type of a system's field into the handle and the type it is a handle on:
// cardinal.Write[combat.Health] is "Write" and "Health". A field that is no handle gives "".
func handleOf(t reflect.Type) (string, string) {
	name := t.Name()

	open := strings.IndexByte(name, '[')
	if open < 0 || !strings.HasSuffix(t.PkgPath(), "/cardinal") {
		return "", ""
	}

	of := name[open+1 : len(name)-1]

	return name[:open], of[strings.LastIndexByte(of, '.')+1:]
}

// TestRollReachFollowsTheSchedule holds damageOn to the port's schedule: the systems that run from
// the damage system on are the ones whose writes a differing roll is taken to reach.
func TestRollReachFollowsTheSchedule(t *testing.T) {
	names := make([]string, len(damageOn))
	for i, sys := range damageOn {
		names[i] = sys.Name()
	}

	from := slices.Index(portSystems, damageOn[0].Name())
	require.GreaterOrEqual(t, from, 0)
	require.Equal(t, portSystems[from:], names)

	require.True(t, rollTables["Health"] && rollTables[metricTable], "tables read off the handles: %v", rollTables)
	require.True(t, rollStreams["DamageAppliedSignal"] && rollStreams["DamageApplied"],
		"streams read off the handles: %v", rollStreams)
	require.False(t, rollStreams["ApplyDamageSignal"] || rollStreams["ExecuteHookSignal"],
		"a damage request and a hook are sent before the damage system runs")
}

const (
	// rollKey is the gate line of a tick judged in part.
	rollKey = "forced: critical strike roll"
	// metricTable is the table that counts a player's damage and critical strikes.
	metricTable = "Metric"
)

// rolls are the hits of a tick whose critical strike rolled differently, by the port's entities.
type rolls struct {
	targets map[cardinal.Entity]bool
	sources map[cardinal.Entity]bool
	hits    []string
}

func (r *rolls) any() bool { return len(r.targets) > 0 }

// findRolls finds the hits on which the port's roll came out another way than Rampage's. Only a
// hit whose chance has a fraction rolls. The two sides' reports are paired in order, which they can
// be only when both reported as many hits; when they did not, no roll is looked for and the tick is
// judged whole.
func (o *oracle) findRolls() {
	o.roll = rolls{targets: map[cardinal.Entity]bool{}, sources: map[cardinal.Entity]bool{}}

	recorded := o.signals["damage_applied_system_event"]
	if len(recorded) != len(cardinaltest.Signals[combat.DamageAppliedSignal](o.w)) {
		return
	}

	i := 0

	for _, got := range cardinaltest.Signals[combat.DamageAppliedSignal](o.w) {
		p := recorded[i].payload
		i++

		if p.isNil() || (p.get("IsCrit").boolean() == got.IsCrit && p.get("CritTiers").integer() == got.CritTiers) {
			continue
		}

		chance := p.get("CriticalStrikeChance").f32()
		if chance == float32(int(chance)) || !p.get("CritEligible").boolean() {
			continue
		}

		o.roll.targets[got.Target], o.roll.sources[got.Source] = true, true
		o.roll.hits = append(o.roll.hits, fmt.Sprintf("%s to %s", o.rawOf(got.Source), o.rawOf(got.Target)))
	}
}

// noteRolls lists the tick under rollKey, ahead of whatever else the tick was found to differ in.
func (o *oracle) noteRolls(start int) {
	if !o.roll.any() {
		return
	}

	note := finding{
		tick: o.tick, key: rollKey,
		text: "the roll is seeded with entity IDs, which differ between Rampage and the port: hit " +
			strings.Join(o.roll.hits, ", ") + "; what the damage system and the systems after it did " +
			"to the target and for it is not judged, nor the source's Metric",
		more: len(o.found) - start,
	}

	o.found = slices.Insert(o.found, start, note)
	o.dirty[o.tick] = true
	o.rolls = append(o.rolls, o.tick)
}

// names reports whether a value of a port type holds one of the entities, at any depth.
func names(v reflect.Value, set map[cardinal.Entity]bool) bool {
	t := v.Type()

	switch {
	case t == entityType:
		return set[cardinal.Entity(v.Uint())]
	case isList(t):
		for _, item := range listItems(v) {
			if names(item, set) {
				return true
			}
		}
	case t.Kind() == reflect.Struct:
		for i := range t.NumField() {
			if names(v.Field(i), set) {
				return true
			}
		}
	}

	return false
}

// sparesRow reports whether a differing roll takes the row of a table out of the comparison for
// the port's entity e: a target's row in a table the damage system or a later one writes, and a
// source's Metric.
func (o *oracle) sparesRow(table string, e cardinal.Entity) bool {
	return (o.roll.targets[e] && rollTables[table]) || (o.roll.sources[e] && table == metricTable)
}

// fallen are the targets of a differing roll that are dead after the tick on at least one side.
func (o *oracle) fallen() map[cardinal.Entity]bool {
	out := map[cardinal.Entity]bool{}

	for e := range o.roll.targets {
		m := o.live[o.back[e]]
		if !o.w.Alive(e) || m == nil || o.ents[m.id] != e {
			out[e] = true
		}
	}

	return out
}

// sparesLife reports whether a differing roll takes the liveness of one of Rampage's entities out
// of the comparison: a target that is dead on either side, or an entity that belongs to one.
func (o *oracle) sparesLife(m *modelEnt) bool {
	if !o.roll.any() {
		return false
	}

	fallen := o.fallen()
	if e, ok := o.ents[m.id]; ok && fallen[e] {
		return true
	}

	if parent := o.parentRaw(m); parent != 0 {
		return fallen[o.ref(parent)]
	}

	return false
}

// sparesOwnLife is sparesLife for an entity only the port has: such a target, or an entity with a
// row that names one, as a DoT names what it burns.
func (o *oracle) sparesOwnLife(e cardinal.Entity) bool {
	if !o.roll.any() {
		return false
	}

	fallen := o.fallen()
	if fallen[e] {
		return true
	}

	for _, tb := range portTables {
		if _, rows := tb.rows(o.w); rows[e] != nil && names(reflect.ValueOf(rows[e]), fallen) {
			return true
		}
	}

	return false
}

// unreached returns the items of a list that name no target of a differing roll.
func (o *oracle) unreached(items []any) []any {
	if !o.roll.any() {
		return items
	}

	var out []any

	for _, item := range items {
		if !names(reflect.ValueOf(item), o.roll.targets) {
			out = append(out, item)
		}
	}

	return out
}

// unreachedSingle is unreached for the delayed queue, the one singleton that holds lists a roll
// reaches: without the hooks the damage system queued for a target, which are its on-crit and
// on-kill hooks, and without a target's death. Any other singleton is returned as it is.
func (o *oracle) unreachedSingle(v any) any {
	q, ok := v.(combat.DelayedQueue)
	if !ok || !o.roll.any() {
		return v
	}

	var out combat.DelayedQueue

	for hook := range q.Hooks.Values() {
		trigger := hook.Context.Trigger
		if (trigger == combat.TriggerOnCrit || trigger == combat.TriggerOnKill) && o.roll.targets[hook.Context.Target] {
			continue
		}

		out.Hooks.Append(hook)
	}

	for death := range q.Deaths.Values() {
		if !names(reflect.ValueOf(death), o.roll.targets) {
			out.Deaths.Append(death)
		}
	}

	return out
}
