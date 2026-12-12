package parity_test

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// This file is what the oracle does for melee: the swings Rampage's melee system took from its
// queue become the port's MeleeContactSignal, the physics queries the port's melee system makes
// are answered from the ones Rampage's made, and Rampage's strike history, which it keeps on an
// entity of its own, becomes the port's row on the swinging player.

const (
	// contactQueue is the queue Rampage's move system fills with the tick's swing intervals and its
	// melee system drains. Its items are the port's MeleeContactSignal.
	contactQueue = "queue_melee_contact_interval"
	// historyComponent is Rampage's record of which enemies a swing has hit.
	historyComponent = "melee_strike_history"

	// meleeSystem is the place of the melee system in the trace's list of Rampage's combat systems.
	// The port's MeleeContactSystem is the only one of its systems that is given physics.
	meleeSystem = 0

	// The two queries of Rampage's melee system, by the plugin's name for them.
	queryOverlap = "OverlapAABB"
	querySweep   = "CircleSweep"

	// Rampage's collision category for a wall (system/collision_categories.go). Its melee system
	// asks for enemies in a box (mask rampageEnemyBit, sensors included) and for a wall on a line
	// (mask rampageObstacleBit, a circle of sightSweepRadius swept the whole way).
	rampageObstacleBit = 1 << 2
	sightSweepRadius   = .01
)

// recordedQuery is one physics query one of Rampage's combat systems made in the tick, with the
// answer it got. The four numbers are the box's corners (min, max) or the line's ends (start, end).
type recordedQuery struct {
	system int
	kind   string
	args   [4]float64
	// portable says the query is one the port's PhysicsQuery can ask: an enemy overlap or a wall
	// sweep with Rampage's fixed filter and radius.
	portable bool
	hits     []uint32
	hit      bool
	// asked is the place of the port's query that this one answered among the port's queries of
	// the tick, or -1 while the port has not asked it.
	asked int
}

func (q *recordedQuery) String() string {
	return fmt.Sprintf("%s(%s, %s, %s, %s)", q.kind, num(q.args[0]), num(q.args[1]), num(q.args[2]), num(q.args[3]))
}

func num(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

func pair(r rv) (float64, float64) {
	l := r.list()
	if len(l) != 2 { //nolint:mnd // a point
		r.fail("a point")
	}

	return l[0].f64(), l[1].f64()
}

// parseQuery reads one recorded query: its kind, its request and its result.
func parseQuery(system int, q []any) *recordedQuery {
	kind, _ := q[0].(string)
	req, res := raw(q[1], kind+" request"), raw(q[2], kind+" result")
	out := &recordedQuery{system: system, kind: kind, asked: -1}

	filter := req.get("filter")
	mask := uint64(0)

	if !filter.isNil() {
		mask = filter.get("mask").u64()
	}

	switch kind {
	case queryOverlap:
		out.args[0], out.args[1] = pair(req.get("min"))
		out.args[2], out.args[3] = pair(req.get("max"))
		out.portable = mask == rampageEnemyBit

		for _, hit := range res.get("hits").list() {
			out.hits = append(out.hits, hit.list()[0].u32())
		}
	case querySweep:
		out.args[0], out.args[1] = pair(req.get("start"))
		out.args[2], out.args[3] = pair(req.get("end"))
		out.portable = mask == rampageObstacleBit && req.get("radius").f64() == sightSweepRadius &&
			req.get("max_fraction").f64() == 1
		out.hit = res.get("hit").boolean()
	default:
		// A raycast, which no combat system of Rampage makes today. It is kept, so that the port
		// not asking it shows as a query only Rampage asked.
		out.args[0], out.args[1] = pair(req.get("origin"))
		out.args[2], out.args[3] = pair(req.get("end"))
	}

	return out
}

// recordedPhysics is the port's PhysicsQuery for a replay. It answers a query only when Rampage's
// melee system asked the same one in the same tick: the same kind with the same numbers, bit for
// bit. A query Rampage did not ask is a divergence, and gets the answer of an empty world: no
// overlap, no wall. Rampage's answer to another box or another line is never handed over.
type recordedPhysics struct{ o *oracle }

func (p recordedPhysics) answer(kind, name string, args [4]float64) *recordedQuery {
	o := p.o
	at := o.portQueries
	o.portQueries++

	for _, q := range o.queries {
		if q.asked >= 0 || q.system != meleeSystem || q.kind != kind || !q.portable {
			continue
		}

		same := true

		for i := range args {
			same = same && math.Float64bits(q.args[i]) == math.Float64bits(args[i])
		}

		if same {
			q.asked = at

			return q
		}
	}

	o.findf("physics "+name+" (asked only by the port)",
		"the port's melee system asked %s(%s, %s, %s, %s), which Rampage's did not ask in this tick; "+
			"Rampage asked %s", name, num(args[0]), num(args[1]), num(args[2]), num(args[3]), o.showQueries())

	return nil
}

// OverlapAABB implements combat.PhysicsQuery.
func (p recordedPhysics) OverlapAABB(minX, minZ, maxX, maxZ float64) []cardinal.Entity {
	q := p.answer(queryOverlap, "OverlapAABB", [4]float64{minX, minZ, maxX, maxZ})
	if q == nil {
		return nil
	}

	out := make([]cardinal.Entity, 0, len(q.hits))
	for _, id := range q.hits {
		out = append(out, p.o.ref(id))
	}

	return out
}

// WallBlocksLOS implements combat.PhysicsQuery.
func (p recordedPhysics) WallBlocksLOS(ax, az, bx, bz float64) bool {
	q := p.answer(querySweep, "WallBlocksLOS", [4]float64{ax, az, bx, bz})

	return q != nil && q.hit
}

func (o *oracle) showQueries() string {
	if len(o.queries) == 0 {
		return "nothing"
	}

	parts := make([]string, len(o.queries))
	for i, q := range o.queries {
		parts[i] = q.String()
	}

	return strings.Join(parts, ", ")
}

// settlePhysics reports the queries Rampage's combat systems made that the port did not, and the
// ones the port made in another order.
func (o *oracle) settlePhysics() {
	last := -1

	for _, q := range o.queries {
		if q.asked < 0 {
			o.findf("physics "+q.kind+" (asked only by Rampage)",
				"Rampage's combat system %d asked %s, which the port did not ask in this tick", q.system, q)

			continue
		}

		if q.asked < last {
			o.findf("physics queries (order)", "the port asked %s earlier than Rampage did", q)
		}

		last = max(last, q.asked)
	}
}

// feedContacts sends the port a MeleeContactSignal for every swing interval in Rampage's queue. It
// runs in the feeder before the port's melee system, which is where Rampage's melee system drains
// the queue.
func (o *oracle) feedContacts(s *sends) {
	queue, ok := o.single[contactQueue]
	if !ok {
		return
	}

	for _, item := range queue.get("Items").list() {
		sig := o.sigMeleeContact(item)
		s.MeleeContact.Send(sig)
		o.signals[contactQueue] = append(o.signals[contactQueue], awaited{fed: sig})
	}
}

// sigMeleeContact is the port's signal for one swing interval: the interval's place, direction and
// two ends, and the shape and delivery kind of its move, field for field. Rampage's interval names
// the ability by ID and its melee system finds the owner's instance of it; the port's signal
// carries the kit. An interval whose owner holds no such instance carries an empty kit, as
// Rampage's system resolves no contact for it.
func (o *oracle) sigMeleeContact(c rv) combat.MeleeContactSignal {
	move := c.get("Move")
	shape := move.get("Shape")
	owner := c.get("Owner").u32()

	sig := combat.MeleeContactSignal{
		Owner:      o.ref(owner),
		Sequence:   c.get("Sequence").u32(),
		Index:      c.get("Index").u32(),
		Origin:     combat.Position{X: c.get("X").f64(), Y: c.get("Z").f64()},
		Direction:  combat.Vec2{X: c.get("DirectionX").f64(), Y: c.get("DirectionZ").f64()},
		Pattern:    shape.get("Pattern").str(),
		Reach:      shape.get("Reach").f64(),
		ArcDegrees: shape.get("ArcDegrees").f64(),
		Radius:     shape.get("Radius").f64(),
		From:       c.get("From").f64(),
		To:         c.get("To").f64(),
		SourceKind: sourceKind(move.get("SourceKind")),
	}

	for _, m := range o.sortedLive() {
		inst, has := m.comps["ability_instance"]
		if has && inst.get("OwnerEntity").u32() == owner && inst.get("AbilityID").str() == move.get("AbilityID").str() {
			sig.Kit = kitOf(inst)

			break
		}
	}

	return sig
}

// historyOf is Rampage's strike history for a player: the history entity that names it as owner.
func (o *oracle) historyOf(owner uint32) (rv, bool) {
	for _, m := range o.sortedLive() {
		if h, has := m.comps[historyComponent]; has && h.get("Owner").u32() == owner {
			return h, true
		}
	}

	return rv{}, false
}

// rowMeleeHistory: Rampage keeps a swing's history on an entity of its own that names the player;
// the port keeps it as a row of the player. The tip is where a thrust's last contact ended.
func rowMeleeHistory(o *oracle, m *modelEnt) (combat.MeleeHistory, bool) {
	if _, player := m.comps["playertag"]; !player {
		return combat.MeleeHistory{}, false
	}

	h, ok := o.historyOf(m.id.raw)
	if !ok {
		return combat.MeleeHistory{}, false
	}

	var targets []cardinal.Entity
	for _, id := range h.get("Targets").list() {
		targets = append(targets, o.ent(id))
	}

	return combat.MeleeHistory{
		Sequence: h.get("Sequence").u32(),
		Index:    h.get("Index").u32(),
		Targets:  cardinal.ListOf(targets...),
		HasTip:   h.get("HasTip").boolean(),
		Tip:      combat.Vec2{X: h.get("TipX").f64(), Y: h.get("TipZ").f64()},
	}, true
}

// touchesHistory reports whether a segment's changes can change a strike history: they set or
// delete the component, or destroy an entity, which may be one that holds it.
func touchesHistory(ops [][]any) bool {
	for _, op := range ops {
		switch kind, _ := op[0].(string); kind {
		case "gone":
			return true
		case "set", "del":
			if comp, _ := op[2].(string); comp == historyComponent {
				return true
			}
		}
	}

	return false
}

// feedHistories gives the port every player's strike history as Rampage has it after a segment
// outside combat changed one. The row is keyed by another entity than the component it is made
// from, so the cell-by-cell feed of the other tables does not reach it.
func (o *oracle) feedHistories() {
	tb := &portTables[tableAt["MeleeHistory"]]

	for _, m := range o.sortedLive() {
		e, ok := o.ents[m.id]
		if !ok || !o.alive(e) {
			continue
		}

		want, has := tb.project(o, m)
		got, is := tb.read(o.h, e)

		switch {
		case has && (!is || len(o.differ(tb.name, tb.name, want, got)) > 0):
			tb.write(o.h, e, want)
		case !has && is:
			tb.remove(o.h, e)
		}
	}
}
