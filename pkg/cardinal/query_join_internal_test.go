package cardinal

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"sort"
	"testing"

	"github.com/argus-labs/world-engine/pkg/testutils"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type fuzzA struct{ V int }
type fuzzB struct{ V int }
type fuzzC struct{ V int }
type fuzzD struct{ V int }
type fuzzF struct{ V int }

const (
	fkA = iota
	fkB
	fkC
	fkD
	fkF5
	fkF64
	fkN
)

type fuzzModelWorld struct {
	w   *World
	a   *componentStore[fuzzA]
	b   *componentStore[fuzzB]
	c   *componentStore[fuzzC]
	d   *componentStore[fuzzD]
	f5  *componentStore[fuzzF]
	f64 *componentStore[fuzzF]

	model map[EntityID][fkN]bool
}

func newFuzzModelWorld(t *testing.T) *fuzzModelWorld {
	t.Helper()

	w := newBareWorld()
	r := &fuzzModelWorld{w: w, model: make(map[EntityID][fkN]bool)}

	var err error

	r.a, err = registerComponentStore[fuzzA](w.state, "a")
	require.NoError(t, err)
	r.b, err = registerComponentStore[fuzzB](w.state, "b")
	require.NoError(t, err)

	for i := 2; i <= 64; i++ {
		s, regErr := registerComponentStore[fuzzF](w.state, fmt.Sprintf("f%02d", i))
		require.NoError(t, regErr)

		if i == 5 {
			r.f5 = s
		}

		if i == 64 {
			r.f64 = s
		}
	}

	r.c, err = registerComponentStore[fuzzC](w.state, "c")
	require.NoError(t, err)
	r.d, err = registerComponentStore[fuzzD](w.state, "d")
	require.NoError(t, err)

	require.Equal(t, componentID(64), r.f64.cid)
	require.Equal(t, componentID(65), r.c.cid)

	return r
}

func (r *fuzzModelWorld) query2() PairQuery[fuzzA, fuzzB] {
	return Query2(Component[fuzzA]{r.a}, Component[fuzzB]{r.b})
}

func (r *fuzzModelWorld) query3() TripleQuery[fuzzA, fuzzB, fuzzC] {
	return Query3(Component[fuzzA]{r.a}, Component[fuzzB]{r.b}, Component[fuzzC]{r.c})
}

func (r *fuzzModelWorld) query4() QuadQuery[fuzzA, fuzzB, fuzzC, fuzzD] {
	return Query4(Component[fuzzA]{r.a}, Component[fuzzB]{r.b}, Component[fuzzC]{r.c}, Component[fuzzD]{r.d})
}

func (r *fuzzModelWorld) set(t *testing.T, eid EntityID, k int) {
	t.Helper()

	var err error

	switch k {
	case fkA:
		_, err = r.a.Set(eid, fuzzA{V: int(eid)})
	case fkB:
		_, err = r.b.Set(eid, fuzzB{V: int(eid)})
	case fkC:
		_, err = r.c.Set(eid, fuzzC{V: int(eid)})
	case fkD:
		_, err = r.d.Set(eid, fuzzD{V: int(eid)})
	case fkF5:
		_, err = r.f5.Set(eid, fuzzF{V: int(eid)})
	case fkF64:
		_, err = r.f64.Set(eid, fuzzF{V: int(eid)})
	}

	require.NoError(t, err)

	m := r.model[eid]
	m[k] = true
	r.model[eid] = m
}

func (r *fuzzModelWorld) remove(t *testing.T, eid EntityID, k int) {
	t.Helper()

	var err error

	switch k {
	case fkA:
		err = r.a.Remove(eid)
	case fkB:
		err = r.b.Remove(eid)
	case fkC:
		err = r.c.Remove(eid)
	case fkD:
		err = r.d.Remove(eid)
	case fkF5:
		err = r.f5.Remove(eid)
	case fkF64:
		err = r.f64.Remove(eid)
	}

	require.NoError(t, err)

	m := r.model[eid]
	m[k] = false
	r.model[eid] = m
}

func (r *fuzzModelWorld) create(t *testing.T, rng *rand.Rand, density float64) {
	t.Helper()

	eid := r.w.Create()
	_, dup := r.model[eid]
	require.False(t, dup, "Create returned a live id %v", eid)

	r.model[eid] = [fkN]bool{}

	for k := range fkN {
		p := density
		if k >= fkF5 {
			p = 0.1
		}

		if rng.Float64() < p {
			r.set(t, eid, k)
		}
	}
}

func (r *fuzzModelWorld) destroy(t *testing.T, eid EntityID) {
	t.Helper()

	require.True(t, r.w.Destroy(eid))
	delete(r.model, eid)
}

func (r *fuzzModelWorld) liveIDs() []EntityID {
	ids := make([]EntityID, 0, len(r.model))
	for eid := range r.model {
		ids = append(ids, eid)
	}

	sort.Slice(ids, func(i, j int) bool { return ids[i].index() < ids[j].index() })

	return ids
}

func (r *fuzzModelWorld) storeOf(k int) anyComponentStore {
	switch k {
	case fkA:
		return r.a
	case fkB:
		return r.b
	case fkC:
		return r.c
	case fkD:
		return r.d
	case fkF5:
		return r.f5
	default:
		return r.f64
	}
}

type fuzzQuery struct {
	name    string
	include [fkN]bool
	exclude [fkN]bool
	exact   bool
	run     func(t *testing.T, r *fuzzModelWorld, yield func(EntityID) bool)
}

func (q fuzzQuery) matches(m [fkN]bool) bool {
	for k := range fkN {
		if q.include[k] && !m[k] {
			return false
		}

		if q.exclude[k] && m[k] {
			return false
		}

		if q.exact && m[k] != q.include[k] {
			return false
		}
	}

	return true
}

func fuzzSpecQuery(name string, inc, exc []int, exact bool) fuzzQuery {
	q := fuzzQuery{name: name, exact: exact}
	for _, k := range inc {
		q.include[k] = true
	}

	for _, k := range exc {
		q.exclude[k] = true
	}

	q.run = func(t *testing.T, r *fuzzModelWorld, yield func(EntityID) bool) {
		incS := make([]anyComponentStore, 0, len(inc))
		for _, k := range inc {
			incS = append(incS, r.storeOf(k))
		}

		excS := make([]anyComponentStore, 0, len(exc))
		for _, k := range exc {
			excS = append(excS, r.storeOf(k))
		}

		spec, err := newQuerySpec(r.w.state, incS, excS, exact)
		require.NoError(t, err)
		spec.Iter(func(eid EntityID, idx uint32) bool {
			require.Equal(t, eid.index(), idx)
			return yield(eid)
		})
	}

	return q
}

func allFuzzQueries() []fuzzQuery {
	return []fuzzQuery{
		{
			name:    "store",
			include: [fkN]bool{fkA: true},
			run: func(t *testing.T, r *fuzzModelWorld, yield func(EntityID) bool) {
				r.a.Iter(func(eid EntityID, p *fuzzA) bool {
					got, ok := r.a.Get(eid)
					require.True(t, ok)
					require.Same(t, got, p)
					require.Equal(t, int(eid), p.V)

					return yield(eid)
				})
			},
		},
		{
			name:    "storeC65",
			include: [fkN]bool{fkC: true},
			run: func(t *testing.T, r *fuzzModelWorld, yield func(EntityID) bool) {
				r.c.Iter(func(eid EntityID, p *fuzzC) bool {
					got, ok := r.c.Get(eid)
					require.True(t, ok)
					require.Same(t, got, p)

					return yield(eid)
				})
			},
		},
		{
			name:    "Query2",
			include: [fkN]bool{fkA: true, fkB: true},
			run: func(t *testing.T, r *fuzzModelWorld, yield func(EntityID) bool) {
				for eid, p := range r.query2().All() {
					ga, gb, ok := r.query2().Get(eid)
					require.True(t, ok)
					require.Same(t, ga, p.A)
					require.Same(t, gb, p.B)

					if !yield(eid) {
						return
					}
				}
			},
		},
		{
			name:    "Query3",
			include: [fkN]bool{fkA: true, fkB: true, fkC: true},
			run: func(t *testing.T, r *fuzzModelWorld, yield func(EntityID) bool) {
				for eid, p := range r.query3().All() {
					ga, gb, gc, ok := r.query3().Get(eid)
					require.True(t, ok)
					require.Same(t, ga, p.A)
					require.Same(t, gb, p.B)
					require.Same(t, gc, p.C)

					if !yield(eid) {
						return
					}
				}
			},
		},
		{
			name:    "Query4",
			include: [fkN]bool{fkA: true, fkB: true, fkC: true, fkD: true},
			run: func(t *testing.T, r *fuzzModelWorld, yield func(EntityID) bool) {
				for eid, p := range r.query4().All() {
					ga, gb, gc, gd, ok := r.query4().Get(eid)
					require.True(t, ok)
					require.Same(t, ga, p.A)
					require.Same(t, gb, p.B)
					require.Same(t, gc, p.C)
					require.Same(t, gd, p.D)

					if !yield(eid) {
						return
					}
				}
			},
		},
		fuzzSpecQuery("spec[A]", []int{fkA}, nil, false),
		fuzzSpecQuery("spec[A,C]", []int{fkA, fkC}, nil, false),
		fuzzSpecQuery("spec[A]-B", []int{fkA}, []int{fkB}, false),
		fuzzSpecQuery("spec[C]-F64", []int{fkC}, []int{fkF64}, false),
		fuzzSpecQuery("spec exact[A]", []int{fkA}, nil, true),
		fuzzSpecQuery("spec exact[A,C]", []int{fkA, fkC}, nil, true),
		fuzzSpecQuery("spec exact[A,F64]", []int{fkA, fkF64}, nil, true),
		fuzzSpecQuery("spec all", nil, nil, false),
		fuzzSpecQuery("spec all-A", nil, []int{fkA}, false),
		fuzzSpecQuery("spec exact none", nil, nil, true),
	}
}

func (r *fuzzModelWorld) expected(q fuzzQuery) []EntityID {
	var out []EntityID

	for _, eid := range r.liveIDs() {
		if q.matches(r.model[eid]) {
			out = append(out, eid)
		}
	}

	return out
}

func (r *fuzzModelWorld) collect(t *testing.T, q fuzzQuery) []EntityID {
	t.Helper()

	var got []EntityID

	q.run(t, r, func(eid EntityID) bool {
		got = append(got, eid)
		return true
	})

	return got
}

func (r *fuzzModelWorld) randomLive(rng *rand.Rand) (EntityID, bool) {
	ids := r.liveIDs()
	if len(ids) == 0 {
		return 0, false
	}

	return ids[rng.IntN(len(ids))], true
}

func (r *fuzzModelWorld) mutate(
	t *testing.T, rng *rand.Rand, cur EntityID, snap *cardinalv1.WorldState,
	snapModel map[EntityID][fkN]bool, allowReset bool,
) bool {
	t.Helper()

	pick := func() (EntityID, bool) {
		if rng.IntN(4) == 0 {
			if _, ok := r.model[cur]; ok {
				return cur, true
			}
		}

		return r.randomLive(rng)
	}

	switch op := rng.IntN(100); {
	case op < 22:
		r.create(t, rng, 0.7)
	case op < 44:
		if eid, ok := pick(); ok {
			r.destroy(t, eid)
		}
	case op < 52:
		if eid, ok := pick(); ok {
			r.destroy(t, eid)
			r.create(t, rng, 1.0)
		}
	case op < 72:
		if eid, ok := pick(); ok {
			r.set(t, eid, rng.IntN(fkN))
		}
	case op < 92:
		if eid, ok := pick(); ok {
			r.remove(t, eid, rng.IntN(fkN))
		}
	case op < 95:
		if eid, ok := pick(); ok {
			k := rng.IntN(fkN)
			r.remove(t, eid, k)
			r.set(t, eid, k)
		}
	case op < 96:
		// Releases slabs empty since the previous sweep, so later creates reallocate them.
		r.w.state.releaseIdleSlabs()
	case op < 98:
		if allowReset {
			r.w.resetECS()
			r.w.initECS()
			clear(r.model)

			return true
		}
	default:
		if allowReset {
			require.NoError(t, r.w.state.fromProto(snap))
			clear(r.model)
			maps.Copy(r.model, snapModel)

			return true
		}
	}

	return false
}

// TestJoinAndQuery_DifferentialMutationFuzz compares Store.Iter, Iter2-4 (fast and slow paths),
// pooled snapshot buffers (>16 bitset words), querySpec, Count2-4, and Single1-4 against a
// reference map model under structural mutations, nested iteration, early break, Reset, and Restore.
func TestJoinAndQuery_DifferentialMutationFuzz(t *testing.T) {
	t.Parallel()

	rng := testutils.NewRand(t)
	queries := allFuzzQueries()
	// Covers empty, single, slab edges (63/64/65), sparse-page edges (1023/1024/1025 -> wordPool
	// spill beyond 16 bitset words), and summary-word edges (4096).
	sizes := []int{0, 1, 2, 63, 64, 65, 200, 1025, 2200, 4100}

	for trial, n := range sizes {
		r := newFuzzModelWorld(t)
		r.w.initECS()

		density := []float64{0.1, 0.4, 0.75, 1.0}[trial%4]
		for range n {
			r.create(t, rng, density)
		}

		for range n / 4 {
			if eid, ok := r.randomLive(rng); ok && rng.IntN(2) == 0 {
				r.destroy(t, eid)
			}
		}

		// Destroy a contiguous run so whole slabs empty, then sweep twice to release them. Refilling
		// part of the run drains the freelist and reallocates released slabs; creates during the
		// query trials reallocate the rest.
		destroyed := 0

		if live := r.liveIDs(); len(live) > 0 {
			start := rng.IntN(len(live))
			for _, eid := range live[start:min(len(live), start+len(live)/2)] {
				r.destroy(t, eid)

				destroyed++
			}
		}

		r.w.state.releaseIdleSlabs()
		r.w.state.releaseIdleSlabs()

		for range rng.IntN(destroyed + 1) {
			r.create(t, rng, density)
		}

		for _, q := range queries {
			runFuzzQueryTrial(t, rng, r, queries, q, trial)
		}

		checkFuzzCountsAndSingles(t, r, trial)
	}
}

func runFuzzQueryTrial(
	t *testing.T, rng *rand.Rand, r *fuzzModelWorld, queries []fuzzQuery, q fuzzQuery, trial int,
) {
	t.Helper()

	require.Equal(t, r.expected(q), r.collect(t, q), "trial %d query %s plain", trial, q.name)

	snap, err := r.w.state.toProto()
	require.NoError(t, err)

	snap = proto.CloneOf(snap)
	snapModel := make(map[EntityID][fkN]bool, len(r.model))
	maps.Copy(snapModel, r.model)

	start := r.expected(q)
	pos := 0
	mutProb := []float64{0.05, 0.3, 1.0}[rng.IntN(3)]
	allowReset := rng.IntN(3) == 0
	aborted := false
	stopAt := -1

	if rng.IntN(4) == 0 && len(start) > 0 {
		stopAt = rng.IntN(len(start))
	}

	yields := 0

	nextExpected := func() (EntityID, bool) {
		for pos < len(start) {
			eid := start[pos]
			if m, ok := r.model[eid]; ok && q.matches(m) {
				return eid, true
			}

			pos++
		}

		return 0, false
	}

	q.run(t, r, func(eid EntityID) bool {
		require.False(t, aborted, "trial %d query %s: yield after reset/restore", trial, q.name)

		want, ok := nextExpected()
		require.True(t, ok, "trial %d query %s: unexpected extra yield %v", trial, q.name, eid)
		require.Equal(t, want, eid, "trial %d query %s: wrong yield", trial, q.name)

		pos++
		yields++

		if stopAt >= 0 && yields > stopAt {
			stopAt = -2
			return false
		}

		if rng.IntN(60) == 0 {
			nq := queries[rng.IntN(len(queries))]
			require.Equal(t, r.expected(nq), r.collect(t, nq), "trial %d nested %s", trial, nq.name)
		}

		for rng.Float64() < mutProb {
			if r.mutate(t, rng, eid, snap, snapModel, allowReset) {
				aborted = true
				break
			}

			if rng.IntN(3) == 0 {
				break
			}
		}

		return true
	})

	if !aborted && stopAt != -2 {
		_, more := nextExpected()
		require.False(t, more, "trial %d query %s: missed entities from %d", trial, q.name, pos)
	}

	require.NoError(t, r.w.state.checkWorld())
	require.Equal(t, r.expected(q), r.collect(t, q), "trial %d query %s after", trial, q.name)
}

func checkFuzzCountsAndSingles(t *testing.T, r *fuzzModelWorld, trial int) {
	t.Helper()

	want := func(inc ...int) []EntityID {
		q := fuzzQuery{}
		for _, k := range inc {
			q.include[k] = true
		}

		return r.expected(q)
	}
	assertSingle := func(name string, exp []EntityID, eid EntityID, err error) {
		switch len(exp) {
		case 0:
			require.ErrorIs(t, err, ErrSingleNoResult, "trial %d %s", trial, name)
		case 1:
			require.NoError(t, err, "trial %d %s", trial, name)
			require.Equal(t, exp[0], eid, "trial %d %s", trial, name)
		default:
			require.ErrorIs(t, err, ErrSingleMultipleResult, "trial %d %s", trial, name)
		}
	}

	e1, e2, e3, e4 := want(fkA), want(fkA, fkB), want(fkA, fkB, fkC), want(fkA, fkB, fkC, fkD)
	require.Equal(t, len(e1), r.a.Len())
	require.Equal(t, len(e2), r.query2().Count())
	require.Equal(t, len(e3), r.query3().Count())
	require.Equal(t, len(e4), r.query4().Count())

	eid, _, err := r.a.Single()
	assertSingle("Store.Single", e1, eid, err)

	eid, _, _, err = r.query2().Single()
	assertSingle("Single2", e2, eid, err)

	eid, _, _, _, err = r.query3().Single()
	assertSingle("Single3", e3, eid, err)

	eid, _, _, _, _, err = r.query4().Single()
	assertSingle("Single4", e4, eid, err)

	allSpec, err := newQuerySpec(r.w.state, nil, nil, false)
	require.NoError(t, err)
	require.Equal(t, len(r.model), allSpec.Count())

	allSingle, _, err := allSpec.Single()
	assertSingle("allSpec.Single", r.liveIDs(), allSingle, err)

	if len(e3) > 0 {
		specAC, err := newQuerySpec(r.w.state, []anyComponentStore{r.a, r.c}, nil, false)
		require.NoError(t, err)

		idx, ok := specAC.MatchEntity(e3[0])
		require.True(t, ok)
		require.Equal(t, e3[0].index(), idx)
	}
}
