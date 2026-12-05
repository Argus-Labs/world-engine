package parity_test

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// inc is one life of a Rampage entity ID. Rampage hands a freed ID to the next entity it creates,
// so an ID alone does not name an entity; an ID and the count of entities that had it before does.
type inc struct {
	raw uint32
	n   int
}

// modelEnt is one of Rampage's live entities as the trace has it so far: the components that cross
// the combat boundary, each as last recorded.
type modelEnt struct {
	id    inc
	comps map[string]rv
	// byCombat is set for an entity one of Rampage's combat systems created. The port has to have
	// created its own, and the oracle has to find which one it is.
	byCombat bool
}

// finding is one divergence: something the port holds or sent after a tick that is not what
// Rampage's combat systems held or sent after theirs.
type finding struct {
	tick uint64
	// key is what diverged, without the entity or the place in a list. It is the field a gate
	// file lists.
	key string
	// text is the first difference under the key in the tick, decoded; more counts the others.
	text string
	more int
}

// awaited is a system event or a client event of the tick, in Rampage's order: either as recorded,
// to be bridged once the tick has run, or as a feeder bridged it to send it.
type awaited struct {
	payload rv
	fed     any
}

type projected struct {
	v  any
	ok bool
}

// singleComponents are the Rampage components there is one of in the world. The oracle keeps the
// last value recorded for each, whichever entity holds it.
var singleComponents = map[string]bool{
	derivedComponent: true, "debug_flags": true, "active_contacts": true, "DelayedEvents": true,
	"ContactDamageCooldowns": true, queueComponent: true, contactQueue: true,
}

const queueComponent = "queue_health_intent"

// entityKinds are the tables that say what an entity is, most telling first.
var entityKinds = []string{
	"DoT", "Buff", "AbilityInstance", "AbilityRuntime", "AoEZone", "PlayerTag", "EnemyTag", "ConstructTag",
}

// The registries by what the trace names: the tables and singletons made from each Rampage
// component, and the signal and the event for each of Rampage's.
var (
	tablesBy  = byDep(len(portTables), func(i int) []string { return portTables[i].deps })
	singlesBy = byDep(len(portSingles), func(i int) []string { return portSingles[i].deps })
	tableAt   = byName(len(portTables), func(i int) string { return portTables[i].name })
	signalBy  = byName(len(portSignals), func(i int) string { return portSignals[i].from })
	eventBy   = byName(len(portEvents), func(i int) string { return portEvents[i].from })
)

func byDep(n int, deps func(int) []string) map[string][]int {
	out := map[string][]int{}

	for i := range n {
		for _, dep := range deps(i) {
			out[dep] = append(out[dep], i)
		}
	}

	return out
}

func byName(n int, name func(int) string) map[string]int {
	out := map[string]int{}

	for i := range n {
		if s := name(i); s != "" {
			out[s] = i
		}
	}

	return out
}

// oracle replays one trace through the port. It keeps a model of Rampage's side of the combat
// boundary, advanced segment by segment as the port's tick runs, and a map between Rampage's
// entities and the port's.
type oracle struct {
	t  testing.TB
	tr *trace
	w  *cardinaltest.World
	// adopt makes the port take Rampage's state after every tick, so that each tick is judged on
	// its own: what the port does from Rampage's state with Rampage's inputs.
	adopt bool

	live   map[uint32]*modelEnt
	births map[uint32]int
	single map[string]rv

	// ents maps each of Rampage's entities to the port's. back names the Rampage ID of every port
	// entity the oracle knows, alive or dead. gone is the port entity of the last dead holder of
	// an ID, and stand an entity made to stand for an ID outside the boundary, such as a
	// projectile's.
	ents  map[inc]cardinal.Entity
	back  map[cardinal.Entity]uint32
	gone  map[uint32]cardinal.Entity
	stand map[uint32]cardinal.Entity
	// forgotten is the port entity that stands for the ID Rampage puts in place of a reference to
	// an entity that died: an entity of the port that is dead too.
	forgotten cardinal.Entity

	// The tick being replayed.
	tick    uint64
	slots   [][]traceSeg
	h       *handles
	created []*modelEnt
	signals map[string][]awaited
	events  map[string][]awaited
	// roll is the hits of the tick whose critical strike rolled differently (roll_test.go).
	roll rolls
	// queries are the physics queries Rampage's combat systems made in the tick, in order, and
	// portQueries counts the ones the port has made so far.
	queries     []*recordedQuery
	portQueries int

	found []finding
	dirty map[uint64]bool
	rolls []uint64
}

func newOracle(t testing.TB, tr *trace) *oracle {
	t.Helper()

	o := &oracle{
		t: t, tr: tr,
		live: map[uint32]*modelEnt{}, births: map[uint32]int{}, single: map[string]rv{},
		ents: map[inc]cardinal.Entity{}, back: map[cardinal.Entity]uint32{},
		gone: map[uint32]cardinal.Entity{}, stand: map[uint32]cardinal.Entity{},
		dirty: map[uint64]bool{},
	}

	if tr == nil {
		return o
	}

	names := make([]string, len(rampageSystems))
	for i, sys := range rampageSystems {
		names[i] = sys.name
	}

	if !slices.Equal(names, tr.header.Systems) {
		t.Fatalf("the trace lists other combat systems than the oracle knows:\n trace  %v\n oracle %v",
			tr.header.Systems, names)
	}

	return o
}

// configOf is the port's configuration for a trace: the authored data the recorder put in its
// header, and a physics that answers from the trace.
func configOf(tr *trace, o *oracle) combat.Config {
	cfg := combat.Config{
		Physics:           recordedPhysics{o: o},
		BlastMobTypes:     map[string]string{},
		BlastAbilities:    map[string]combat.AbilityKit{},
		BleedoutDurations: tr.header.Static.Bleedout,
	}

	for mob, blast := range tr.header.Static.Blast {
		cfg.BlastMobTypes[mob] = blast.Ability
		cfg.BlastAbilities[blast.Ability] = kitOf(raw(blast.Instance, "static.blast."+mob))
	}

	return cfg
}

// slotFor returns the feeder that runs where Rampage's combat system k is about to run: the one
// before the port's counterpart of k, or of the next system that has one. Past the last it is the
// sink.
func slotFor(k int) int {
	for i := k; i < len(rampageSystems); i++ {
		if p := rampageSystems[i].port; p >= 0 {
			return p
		}
	}

	return len(portSystems)
}

// replay runs the whole trace and returns what it found.
func (o *oracle) replay() {
	o.w = cardinaltest.New(o.t, oracleModule(configOf(o.tr, o), o))
	// The second shard would run every feeder twice, and a feeder spawns entities and keeps the map.
	o.w.DisableShadow()

	var setup []traceSeg

	for i := range o.tr.ticks {
		tick := &o.tr.ticks[i]

		// Rampage's first tick is 0 and the port's is 1. Nothing in combat happens in Rampage's
		// tick 0: it becomes the state the port's first tick starts from.
		if tick.T == 0 {
			setup = tick.Seg

			continue
		}

		o.begin(tick, setup)
		setup = nil

		o.w.Tick()

		if got := uint64(o.w.TickNum()); got != tick.T {
			o.t.Fatalf("the port is at tick %d and the trace at %d", got, tick.T)
		}

		o.settle()
	}
}

func (o *oracle) begin(tick *traceTick, setup []traceSeg) {
	o.tick = tick.T
	o.slots = make([][]traceSeg, len(portSystems)+1)
	o.slots[0] = append(o.slots[0], setup...)
	o.created = nil
	o.signals = map[string][]awaited{}
	o.events = map[string][]awaited{}
	o.roll = rolls{}
	o.queries, o.portQueries = nil, 0

	for _, seg := range tick.Seg {
		slot := 0

		switch {
		case seg.G != nil:
			slot = slotFor(*seg.G)
		case seg.P != nil:
			slot = slotFor(*seg.P + 1)

			for _, q := range seg.Q {
				o.queries = append(o.queries, parseQuery(*seg.P, q))
			}
		default:
			o.t.Fatalf("tick %d has a segment that is neither a gap nor a combat system", tick.T)
		}

		for _, cmd := range seg.Cmd {
			o.command(cmd)
		}

		o.slots[slot] = append(o.slots[slot], seg)
	}
}

// command queues one of the two commands combat takes for the tick about to run, from the player
// who sent it to Rampage. Rampage names a sender by the player's ID, which is the identity the
// bridge gives the player's tag.
func (o *oracle) command(cmd []any) {
	name, _ := cmd[0].(string)
	sender, _ := cmd[1].(string)
	p := raw(cmd[2], name)

	var body any

	switch name {
	case "attack_player":
		body = combat.AttackPlayerCommand{TargetNickname: p.get("Target").str(), Damage: p.get("Damage").u32()}
	case "inflict_status_effect":
		body = combat.InflictStatusEffectCommand{
			Target:              o.entText(p.get("TargetEntityID")),
			TargetSelector:      p.get("TargetSelector").str(),
			StatusKind:          p.get("StatusKind").str(),
			DurationSeconds:     p.get("DurationSeconds").f32(),
			DPS:                 p.get("DPS").f32(),
			MovementSpeedFactor: p.get("MovementSpeedFactor").f32(),
			AttackDamageFactor:  p.get("AttackDamageFactor").f32(),
			StackBehavior:       p.get("StackBehavior").str(),
		}
	default:
		o.t.Fatalf("tick %d: the trace carries the command %s, which has no bridge", o.tick, name)
	}

	o.w.Send(cardinal.PlayerIdentity(sender), body)
}

// feed runs inside the port's tick, as feeder slot or as the sink: it replays every segment Rampage
// ran at that point. A gap is input, and goes into the port. What a combat system did is what the
// port is expected to do itself, and goes into the model only.
func (o *oracle) feed(slot int, h *handles, s *sends, _ cardinal.Tick) {
	o.h = h
	defer func() { o.h = nil }()

	for i := range o.slots[slot] {
		seg := &o.slots[slot][i]
		if seg.G != nil {
			o.gap(seg, s)
		} else {
			o.ported(seg)
		}
	}

	// The port's melee system runs next: it is sent the swings Rampage's is about to take.
	if slot == rampageSystems[meleeSystem].port {
		o.feedContacts(s)
	}
}

func (o *oracle) ported(seg *traceSeg) {
	o.apply(seg.St, false)

	for _, se := range seg.Se {
		name, _ := se[0].(string)
		if unbridgedSystemEvents[name] {
			continue
		}

		if _, ok := signalBy[name]; !ok {
			o.t.Fatalf("tick %d: Rampage's combat sent the system event %s, which has no bridge", o.tick, name)
		}

		o.signals[name] = append(o.signals[name], awaited{payload: raw(se[len(se)-1], name)})
	}

	for _, ev := range seg.Ev {
		name, _ := ev[0].(string)
		if _, ok := eventBy[name]; !ok {
			o.t.Fatalf("tick %d: Rampage's combat sent the event %s, which has no bridge", o.tick, name)
		}

		o.events[name] = append(o.events[name], awaited{payload: raw(ev[len(ev)-1], name)})
	}
}

func (o *oracle) gap(seg *traceSeg, s *sends) {
	o.apply(seg.St, true)

	for _, se := range seg.Se {
		name, _ := se[0].(string)
		// A system event the port has no signal for cannot be given to it. From outside combat that
		// would be an input dropped without a word, so it stops the replay.
		at, ok := signalBy[name]
		if !ok {
			o.t.Fatalf("tick %d: a system outside combat sent the system event %s, which has no bridge", o.tick, name)
		}

		sig := &portSignals[at]

		// After the last combat system nothing in combat is left to receive it.
		if s == nil {
			continue
		}

		v := sig.bridge(o, raw(se[len(se)-1], name))
		sig.send(s, v)
		o.signals[name] = append(o.signals[name], awaited{fed: v})
	}
}

type cell struct {
	raw   uint32
	table int
}

func opID(op []any) uint32 { return raw(op[1], "op entity").u32() }

// apply moves the model through one segment's state changes. With feed set the changes come from
// outside combat, and the port is given every row they change.
func (o *oracle) apply(ops [][]any, feed bool) {
	if len(ops) == 0 {
		return
	}

	var was before
	if feed {
		was = o.snapshot(ops)
	}

	var born []*modelEnt

	for _, op := range ops {
		kind, _ := op[0].(string)
		id := opID(op)

		switch kind {
		case "new":
			if o.live[id] != nil {
				o.t.Fatalf("tick %d: entity %d is created while it is alive", o.tick, id)
			}

			m := &modelEnt{id: inc{raw: id, n: o.births[id]}, comps: map[string]rv{}, byCombat: !feed}
			o.births[id]++
			o.live[id] = m
			born = append(born, m)

			if !feed {
				o.created = append(o.created, m)
			}
		case "gone":
			o.retire(id, feed)
		case "set", "del":
			m := o.live[id]
			if m == nil {
				o.t.Fatalf("tick %d: a component of entity %d changes while it is not alive", o.tick, id)
			}

			comp, _ := op[2].(string)
			if kind == "del" {
				delete(m.comps, comp)

				continue
			}

			m.comps[comp] = raw(op[3], comp+"#"+strconv.FormatUint(uint64(id), 10))
			if singleComponents[comp] {
				o.single[comp] = m.comps[comp]
			}
		default:
			o.t.Fatalf("tick %d: unknown state change %q", o.tick, kind)
		}
	}

	if !feed {
		return
	}

	o.feedBorn(born)
	o.feedCells(was.cells, was.rows)
	o.feedSingles(was.singles)

	if was.queued {
		o.feedQueue(was.queue)
	}

	if touchesHistory(ops) {
		o.feedHistories()
	}
}

// before is what the port's rows, singletons and queue should hold just before a segment, for
// everything the segment's changes can reach.
type before struct {
	cells   []cell
	rows    map[cell]projected
	singles map[int]projected
	queue   []combat.HealthIntent
	queued  bool
}

func (o *oracle) snapshot(ops [][]any) before {
	was := before{rows: map[cell]projected{}, singles: map[int]projected{}}

	for _, op := range ops {
		kind, _ := op[0].(string)
		if kind != "set" && kind != "del" {
			continue
		}

		comp, _ := op[2].(string)
		m := o.live[opID(op)]

		for _, ti := range tablesBy[comp] {
			c := cell{raw: opID(op), table: ti}
			if _, seen := was.rows[c]; seen || m == nil {
				continue
			}

			v, ok := portTables[ti].project(o, m)
			was.rows[c] = projected{v: v, ok: ok}
			was.cells = append(was.cells, c)
		}

		for _, si := range singlesBy[comp] {
			if _, seen := was.singles[si]; !seen {
				v, ok := portSingles[si].project(o)
				was.singles[si] = projected{v: v, ok: ok}
			}
		}

		if comp == queueComponent && !was.queued {
			was.queue, was.queued = o.healthIntents(), true
		}
	}

	return was
}

func (o *oracle) retire(id uint32, feed bool) {
	m := o.live[id]
	if m == nil {
		return
	}

	delete(o.live, id)

	e, ok := o.ents[m.id]
	if !ok {
		return
	}

	o.gone[id] = e

	// Outside combat the entity is destroyed for the port. Inside, the port has to do it.
	if feed {
		o.destroy(e)
	}
}

// feedBorn gives the port the entities a segment outside combat created: parents before children,
// then every row.
func (o *oracle) feedBorn(born []*modelEnt) {
	alive := func(m *modelEnt) bool { return o.live[m.id.raw] == m }

	for pass := range 2 {
		for _, m := range born {
			if _, placed := o.ents[m.id]; placed || !alive(m) {
				continue
			}

			if pass == 0 && o.parentRaw(m) != 0 && o.parentOf(m).IsZero() {
				continue
			}

			o.place(m)
		}
	}

	for _, m := range born {
		if !alive(m) {
			continue
		}

		e := o.ents[m.id]

		for _, tb := range portTables {
			if v, ok := tb.project(o, m); ok {
				tb.write(o.h, e, v)
			}
		}
	}
}

// feedCells gives the port every row a segment outside combat changed on an entity that was there
// before it. Before a row is overwritten, the port's own is checked against what Rampage had there:
// a difference on it would otherwise be lost before the end of the tick.
func (o *oracle) feedCells(cells []cell, rows map[cell]projected) {
	for _, c := range cells {
		m := o.live[c.raw]
		if m == nil {
			continue
		}

		e, ok := o.ents[m.id]
		if !ok {
			continue
		}

		tb := portTables[c.table]
		was := rows[c]
		v, has := tb.project(o, m)

		if was.ok == has && (!has || len(o.differ(tb.name, tb.name, was.v, v)) == 0) {
			continue
		}

		cur, is := tb.read(o.h, e)
		o.judgeRow(tb.name, c.raw, was, projected{v: cur, ok: is}, " (when a system outside combat next wrote it)")

		switch {
		case has && is:
			tb.write(o.h, e, keepMasked(tb.name, v, cur))
		case has:
			tb.write(o.h, e, v)
		default:
			tb.remove(o.h, e)
		}
	}
}

func (o *oracle) feedSingles(singles map[int]projected) {
	for _, si := range slices.Sorted(maps.Keys(singles)) {
		s := portSingles[si]
		was := singles[si]

		v, ok := s.project(o)
		if !ok {
			continue
		}

		if was.ok {
			if len(o.differ(s.name, s.name, was.v, v)) == 0 {
				continue
			}

			for _, line := range o.differ(s.name, s.name, was.v, s.read(o.h)) {
				o.findf("state "+line.key, "%s: Rampage %s, port %s (when a system outside combat next wrote it)",
					line.path, line.want, line.got)
			}
		}

		s.write(o.h, v)
	}
}

// feedQueue pushes what a segment outside combat added to the health intent queue.
func (o *oracle) feedQueue(before []combat.HealthIntent) {
	after := o.healthIntents()
	if len(after) < len(before) {
		o.t.Fatalf("tick %d: a system outside combat took items off the health intent queue", o.tick)
	}

	for _, item := range after[len(before):] {
		o.h.HealthIntents.Push(item)
	}
}

// The port, inside a tick through a feeder's handles and between ticks through the test world.

func (o *oracle) spawn(owner cardinal.Identity) cardinal.Entity {
	if o.h != nil {
		return o.h.World.Spawn(owner)
	}

	return o.w.Spawn(owner)
}

func (o *oracle) spawnChild(parent cardinal.Entity) cardinal.Entity {
	if o.h != nil {
		return o.h.World.SpawnChild(parent)
	}

	return o.w.SpawnChild(parent)
}

func (o *oracle) destroy(e cardinal.Entity) {
	if o.h != nil {
		o.h.World.Destroy(e)

		return
	}

	o.w.Destroy(e)
}

func (o *oracle) alive(e cardinal.Entity) bool {
	if o.h != nil {
		return o.h.World.Alive(e)
	}

	return o.w.Alive(e)
}

// ref returns the port entity for a Rampage ID as a recorded value holds it: the entity that has
// the ID now, or the last one that had it, or one made to stand for an ID outside the boundary.
func (o *oracle) ref(id uint32) cardinal.Entity {
	if id == 0 {
		return 0
	}

	if id == forgottenID {
		if o.forgotten.IsZero() {
			o.forgotten = o.spawn("")
			o.destroy(o.forgotten)
			o.back[o.forgotten] = forgottenID
		}

		return o.forgotten
	}

	if m := o.live[id]; m != nil {
		if e, ok := o.ents[m.id]; ok {
			return e
		}
	}

	if e, ok := o.gone[id]; ok {
		return e
	}

	if e, ok := o.stand[id]; ok {
		return e
	}

	e := o.spawn("")
	o.stand[id] = e
	o.back[e] = id

	return e
}

// parentRaw is the Rampage ID of the entity the port has m as a child of: an ability belongs to
// its owner, a DoT and a buff to their target. The port finds them through the parent and destroys
// them with it.
func (o *oracle) parentRaw(m *modelEnt) uint32 {
	for _, link := range [][2]string{
		{"ability_instance", "OwnerEntity"}, {"ability_runtime", "OwnerEntity"},
		{"dot", "TargetEntity"}, {"buff", "TargetEntity"},
	} {
		if c, ok := m.comps[link[0]]; ok {
			return c.get(link[1]).u32()
		}
	}

	return 0
}

func (o *oracle) parentOf(m *modelEnt) cardinal.Entity {
	p := o.live[o.parentRaw(m)]
	if p == nil {
		return 0
	}

	if e, ok := o.ents[p.id]; ok && o.alive(e) {
		return e
	}

	return 0
}

// place makes the port entity for m.
func (o *oracle) place(m *modelEnt) cardinal.Entity {
	var e cardinal.Entity

	if parent := o.parentOf(m); !parent.IsZero() {
		e = o.spawnChild(parent)
	} else {
		var owner cardinal.Identity
		if tag, ok := m.comps["playertag"]; ok {
			owner = cardinal.PlayerIdentity(tag.get("PlayerID").str())
		}

		e = o.spawn(owner)
	}

	o.ents[m.id] = e
	o.back[e] = m.id.raw

	return e
}

// findf records a divergence in the tick being replayed.
func (o *oracle) findf(key, format string, args ...any) {
	for i := len(o.found) - 1; i >= 0 && o.found[i].tick == o.tick; i-- {
		if o.found[i].key == key {
			o.found[i].more++

			return
		}
	}

	o.found = append(o.found, finding{tick: o.tick, key: key, text: fmt.Sprintf(format, args...)})
	o.dirty[o.tick] = true
}

// judgeRow compares a row of the port with the row Rampage's components stand for.
func (o *oracle) judgeRow(table string, id uint32, want, got projected, when string) bool {
	path := table + "#" + strconv.FormatUint(uint64(id), 10)

	switch {
	case want.ok && !got.ok:
		o.findf("state "+table+" (row only in Rampage)",
			"%s: Rampage %s, port has no row%s", path, o.show(want.v), when)
	case !want.ok && got.ok:
		o.findf("state "+table+" (row only in the port)",
			"%s: Rampage has no row, port %s%s", path, o.show(got.v), when)
	case want.ok && got.ok:
		lines := o.differ(table, path, want.v, got.v)
		for _, line := range lines {
			o.findf("state "+line.key, "%s: Rampage %s, port %s%s", line.path, line.want, line.got, when)
		}

		return len(lines) == 0
	default:
		return true
	}

	return false
}

func (o *oracle) sortedLive() []*modelEnt {
	out := make([]*modelEnt, 0, len(o.live))
	for _, id := range slices.Sorted(maps.Keys(o.live)) {
		out = append(out, o.live[id])
	}

	return out
}

// settle compares the port after its tick with Rampage after the same tick, and, when the oracle
// adopts, leaves the port in Rampage's state.
func (o *oracle) settle() {
	start := len(o.found)

	o.bind()
	// A tick in which a critical strike rolled differently is judged but for what the roll
	// reaches: see roll_test.go.
	o.findRolls()

	fresh := o.settleEntities()
	o.settleRows(fresh)
	o.settleSingles()
	o.settleQueue()
	o.settleStreams()
	o.settlePhysics()
	o.noteRolls(start)
}

// bind finds the port's own entity for each entity Rampage's combat systems created this tick: a
// DoT or a buff the port spawned for the same target under the same tag.
func (o *oracle) bind() {
	for _, m := range o.created {
		if o.live[m.id.raw] != m {
			continue
		}

		for _, name := range []string{"DoT", "Buff"} {
			tb := &portTables[tableAt[name]]

			want, ok := tb.project(o, m)
			if !ok {
				continue
			}

			ents, rows := tb.rows(o.w)
			for _, strict := range []bool{true, false} {
				if _, bound := o.ents[m.id]; bound {
					break
				}

				for _, e := range ents {
					if _, known := o.back[e]; known || rows[e] == nil {
						continue
					}

					if o.sameEffect(want, rows[e], strict) {
						o.ents[m.id] = e
						o.back[e] = m.id.raw

						break
					}
				}
			}
		}
	}
}

// sameEffect reports whether two DoT or two Buff rows are on the same target and, when strict,
// under the same tag.
func (o *oracle) sameEffect(want, got any, strict bool) bool {
	target := func(v any) string {
		return o.rawOf(cardinal.Entity(reflect.ValueOf(v).FieldByName("Target").Uint()))
	}
	tag := func(v any) string { return reflect.ValueOf(v).FieldByName("Tag").String() }

	if target(want) != target(got) {
		return false
	}

	return !strict || tag(want) == tag(got)
}

// kindOf names what an entity is by the most telling table it has a row in.
func kindOf(has func(table string) bool) string {
	for _, name := range entityKinds {
		if has(name) {
			return name
		}
	}

	return "other"
}

// settleEntities compares which entities are alive. It returns the port entities it made for
// entities only Rampage had, whose rows are then written without being judged one by one.
func (o *oracle) settleEntities() map[cardinal.Entity]bool {
	fresh := map[cardinal.Entity]bool{}
	bound := map[cardinal.Entity]bool{}

	for _, m := range o.sortedLive() {
		e, ok := o.ents[m.id]
		if ok && o.w.Alive(e) {
			bound[e] = true

			continue
		}

		rows := map[string]bool{}

		for _, tb := range portTables {
			if _, has := tb.project(o, m); has {
				rows[tb.name] = true
			}
		}

		// An entity with no row in any table of the port is nothing the port needs to have.
		if len(rows) == 0 {
			continue
		}

		if !o.sparesLife(m) {
			o.findf("entity "+kindOf(func(t string) bool { return rows[t] })+" (only in Rampage)",
				"entity #%d is alive in Rampage and not in the port", m.id.raw)
		}

		if o.adopt {
			e = o.place(m)
			fresh[e], bound[e] = true, true
		}
	}

	extra := map[cardinal.Entity]map[string]bool{}

	for _, tb := range portTables {
		_, rows := tb.rows(o.w)
		for e := range rows {
			if bound[e] {
				continue
			}

			if extra[e] == nil {
				extra[e] = map[string]bool{}
			}

			extra[e][tb.name] = true
		}
	}

	for _, e := range slices.Sorted(maps.Keys(extra)) {
		if !o.sparesOwnLife(e) {
			o.findf("entity "+kindOf(func(t string) bool { return extra[e][t] })+" (only in the port)",
				"entity %s (%s) is alive in the port and not in Rampage", e, o.rawOf(e))
		}

		if o.adopt {
			o.w.Destroy(e)
		}
	}

	return fresh
}

func (o *oracle) settleRows(fresh map[cardinal.Entity]bool) {
	live := o.sortedLive()

	for _, tb := range portTables {
		_, rows := tb.rows(o.w)

		for _, m := range live {
			e, ok := o.ents[m.id]
			if !ok || !o.w.Alive(e) {
				continue
			}

			want, has := tb.project(o, m)
			got, is := rows[e]

			if fresh[e] {
				if has {
					tb.set(o.w, e, want)
				}

				continue
			}

			// What a differing roll reaches is adopted without being judged.
			spared := o.sparesRow(tb.name, e)
			if !spared && o.judgeRow(tb.name, m.id.raw, projected{v: want, ok: has}, projected{v: got, ok: is}, "") {
				continue
			}

			if !o.adopt {
				continue
			}

			switch {
			case has && is:
				tb.set(o.w, e, keepMasked(tb.name, want, got))
			case has:
				tb.set(o.w, e, want)
			case is:
				tb.del(o.w, e)
			}
		}
	}
}

func (o *oracle) settleSingles() {
	for _, s := range portSingles {
		want, ok := s.project(o)
		if !ok {
			continue
		}

		lines := o.differ(s.name, s.name, o.unreachedSingle(want), o.unreachedSingle(s.get(o.w)))
		for _, line := range lines {
			o.findf("state "+line.key, "%s: Rampage %s, port %s", line.path, line.want, line.got)
		}

		if (len(lines) > 0 || o.roll.any()) && o.adopt {
			s.set(o.w, want)
		}
	}
}

// settleQueue compares the health intent queue. Nothing outside a tick can take an item off a
// queue, so a difference here stays: the oracle cannot adopt Rampage's.
func (o *oracle) settleQueue() {
	var want, got []any

	for _, item := range o.healthIntents() {
		want = append(want, item)
	}

	for _, item := range cardinaltest.Queued[combat.HealthIntent](o.w) {
		got = append(got, item)
	}

	o.judgeList("queue ", "HealthIntent", o.unreached(want), o.unreached(got))
}

func (o *oracle) settleStreams() {
	for i := range portSignals {
		sig := &portSignals[i]

		var want []any

		for _, a := range o.signals[sig.from] {
			if a.fed == nil {
				a.fed = sig.bridge(o, a.payload)
			}

			want = append(want, a.fed)
		}

		if sig.from == "" {
			want = nil
		}

		got := sig.sent(o.w)
		if rollStreams[sig.name] {
			want, got = o.unreached(want), o.unreached(got)
		}

		o.judgeList("signal ", sig.name, want, got)
	}

	for i := range portEvents {
		ev := &portEvents[i]

		var want []any

		if ev.from != "" {
			for _, a := range o.events[ev.from] {
				want = append(want, ev.bridge(o, a.payload))
			}
		}

		got := ev.emitted(o.w)
		if rollStreams[ev.name] {
			want, got = o.unreached(want), o.unreached(got)
		}

		o.judgeList("event ", ev.name, want, got)
	}
}

// judgeList compares what the port sent of one type in the tick with what Rampage sent, in order.
func (o *oracle) judgeList(prefix, name string, want, got []any) {
	if len(want) != len(got) {
		o.findf(prefix+name+" (count)",
			"Rampage sent %d %s, port %d %s", len(want), o.showAll(want), len(got), o.showAll(got))

		return
	}

	for i := range want {
		for _, line := range o.differ(name, name+"["+strconv.Itoa(i)+"]", want[i], got[i]) {
			o.findf(prefix+line.key, "%s: Rampage %s, port %s", line.path, line.want, line.got)
		}
	}
}

func (o *oracle) showAll(items []any) string {
	parts := make([]string, len(items))
	for i, item := range items {
		parts[i] = o.show(item)
	}

	return "[" + strings.Join(parts, " ") + "]"
}
