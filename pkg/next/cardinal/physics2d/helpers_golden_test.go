package physics2d_test

import (
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// A trace is what one run of a scene computed, as one line of text per tick of the shard:
//
//	<tick number> <state digest, 16 hex digits> <observation hash, 16 hex digits>
//
// The digest covers everything the shard holds as state. The observation hash covers what a tick
// produces that is not state: the contact signals of a physics tick with their normals and points,
// and the results of the queries of a query tick. Two runs computed the same thing exactly when
// their traces are the same text, so a trace is what the golden files pin and what the
// determinism tests compare between runs, worker counts and architectures.

// Tags that open each query result in a goldenObs. Contact signals open with their eventKind,
// which stays below these.
const (
	goldenTagRaycast uint64 = iota + 0x10
	goldenTagSweep
	goldenTagOverlap
)

// goldenObs is what a test observed in one tick beyond the shard's state, as 64-bit words in the
// order it observed them: integers as they are and floats as their exact bits, never as decimal
// text. Its hash therefore changes with the last bit of any number in it.
type goldenObs []uint64

func (o *goldenObs) word(v uint64) { *o = append(*o, v) }

func (o *goldenObs) int(v int) { o.word(uint64(int64(v))) }

func (o *goldenObs) float(v float64) { o.word(math.Float64bits(v)) }

func (o *goldenObs) flag(v bool) {
	if v {
		o.word(1)
		return
	}

	o.word(0)
}

func (o *goldenObs) vec(v physics.Vec2) {
	o.float(v.X)
	o.float(v.Y)
}

func (o *goldenObs) filter(f physics.ShapeFilter) {
	o.word(f.CategoryBits)
	o.word(f.MaskBits)
	o.int(int(f.GroupIndex))
}

// contact appends one contact signal, every field of its payload.
func (o *goldenObs) contact(kind eventKind, c physics.Contact) {
	o.word(uint64(kind))
	o.word(uint64(c.EntityA))
	o.int(c.ShapeA)
	o.word(uint64(c.EntityB))
	o.int(c.ShapeB)
	o.flag(c.SensorA)
	o.flag(c.SensorB)
	o.filter(c.FilterA)
	o.filter(c.FilterB)
	o.vec(c.Normal)
	o.vec(c.Point)
	o.flag(c.HasPoint)
}

func (o *goldenObs) cast(tag uint64, r physics.RaycastResult) {
	o.word(tag)
	o.flag(r.Hit)
	o.word(uint64(r.Entity))
	o.int(r.Shape)
	o.vec(r.Point)
	o.vec(r.Normal)
	o.float(r.Fraction)
}

// raycast appends the result of a Raycast.
func (o *goldenObs) raycast(r physics.RaycastResult) { o.cast(goldenTagRaycast, r) }

// sweep appends the result of a CircleSweep.
func (o *goldenObs) sweep(r physics.CircleSweepResult) {
	o.cast(goldenTagSweep, physics.RaycastResult(r))
}

// overlap appends the result of an OverlapAABB, in the order the module returned it: that order is
// part of the module's contract.
func (o *goldenObs) overlap(hits []physics.OverlapHit) {
	o.word(goldenTagOverlap)
	o.int(len(hits))

	for _, hit := range hits {
		o.word(uint64(hit.Entity))
		o.int(hit.Shape)
	}
}

// sum is the FNV-1a 64 hash of the words, each as eight little-endian bytes.
func (o *goldenObs) sum() uint64 {
	h := fnv.New64a()

	var buf [8]byte
	for _, w := range *o {
		binary.LittleEndian.PutUint64(buf[:], w)
		_, _ = h.Write(buf[:])
	}

	return h.Sum64()
}

// goldenTrace records the trace of one run. Every tick of the shard must go through step or
// query, so that the trace has a line for each.
type goldenTrace struct {
	h     *worldHelper
	lines []string
	// seen counts the entries of h.events that are in a line already.
	seen int
}

func newGoldenTrace(h *worldHelper) *goldenTrace {
	return &goldenTrace{h: h, seen: len(h.events)}
}

// step runs one physics tick and records its line. The observation is the tick's contact signals
// as the helper logs them: ContactBegin, ContactEnd, TriggerBegin, TriggerEnd, each in the order
// the module sent them. The order between the four types is the helper's; the module defines none.
func (tr *goldenTrace) step() {
	tr.h.t.Helper()

	tr.h.tick()

	var obs goldenObs
	for _, e := range tr.h.events[tr.seen:] {
		obs.contact(e.kind, e.payload)
	}

	tr.seen = len(tr.h.events)
	tr.record(obs)
}

// query runs sample in a query tick, a tick of its own in which nothing is stepped, and records
// that tick's line. The observation is what sample appended, which the harness's two shards must
// agree on to the bit.
func (tr *goldenTrace) query(sample func(q physics.Query, obs *goldenObs)) {
	tr.h.t.Helper()

	tr.record(queryBoth(tr.h, func(q physics.Query) goldenObs {
		var obs goldenObs

		sample(q, &obs)

		return obs
	}))
}

func (tr *goldenTrace) record(obs goldenObs) {
	tr.lines = append(tr.lines,
		fmt.Sprintf("%d %016x %016x", tr.h.w.TickNum(), tr.h.w.Digest(), obs.sum()))
}

// goldenDiff says where two traces first differ, in a few lines, or returns "" when they are the
// same. Two runs that diverge rarely agree again, so only the first differing line is shown, with
// a count of the rest.
func goldenDiff(want, got []string) string {
	first, differing := -1, 0

	for i := range max(len(want), len(got)) {
		if i < len(want) && i < len(got) && want[i] == got[i] {
			continue
		}

		if first < 0 {
			first = i
		}

		differing++
	}

	if first < 0 {
		return ""
	}

	return fmt.Sprintf("first difference at %s (line %d of %d; %d differing in all)\n    want: %s\n    got:  %s",
		goldenWhere(want, got, first), first+1, max(len(want), len(got)), differing,
		goldenLine(want, first), goldenLine(got, first))
}

func goldenLine(lines []string, i int) string {
	if i < len(lines) {
		return lines[i]
	}

	return fmt.Sprintf("(nothing: this trace has %d lines)", len(lines))
}

// goldenWhere names the tick of line i and which of its columns differ.
func goldenWhere(want, got []string, i int) string {
	if i >= len(want) || i >= len(got) {
		return "the end of the shorter trace"
	}

	w, g := strings.Fields(want[i]), strings.Fields(got[i])
	if len(w) != 3 || len(g) != 3 {
		return "a malformed line"
	}

	switch {
	case w[0] != g[0]:
		return fmt.Sprintf("ticks %s and %s: the tick numbers differ", w[0], g[0])
	case w[1] != g[1] && w[2] != g[2]:
		return fmt.Sprintf("tick %s: the state digest and the observations differ", g[0])
	case w[1] != g[1]:
		return fmt.Sprintf("tick %s: the state digest differs", g[0])
	default:
		return fmt.Sprintf("tick %s: the observations differ (contact signals or query results)", g[0])
	}
}

// requireSameTrace fails the test, naming the first differing tick, unless got is the trace want.
// what says which two traces are compared, and hint, if any, what to do about a difference.
func requireSameTrace(t testing.TB, want, got []string, what, hint string) {
	t.Helper()

	diff := goldenDiff(want, got)
	if diff == "" {
		return
	}

	if hint != "" {
		diff += "\n" + hint
	}

	require.Fail(t, what+": "+diff)
}
