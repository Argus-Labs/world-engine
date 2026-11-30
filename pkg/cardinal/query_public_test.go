package cardinal_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type qpA struct{ V int }
type qpB struct{ V int }
type qpC struct{ V int }
type qpD struct{ V int }
type qpE struct{ V int }

const qpNumComponents = 5

// qpModel is the reference: live entity -> component index (0..4 for A..E) -> value.
type qpModel map[cardinal.EntityID]map[int]int

// qpFilter describes one query variant over required components plus With/Without/Exact.
type qpFilter struct {
	name     string
	required []int
	without  []int
	exact    bool
}

func (f qpFilter) matches(comps map[int]int) bool {
	for _, c := range f.required {
		if _, ok := comps[c]; !ok {
			return false
		}
	}

	for _, c := range f.without {
		if _, ok := comps[c]; ok {
			return false
		}
	}

	return !f.exact || len(comps) == len(f.required)
}

func (f qpFilter) expected(model qpModel) []cardinal.EntityID {
	var ids []cardinal.EntityID

	for eid, comps := range model {
		if f.matches(comps) {
			ids = append(ids, eid)
		}
	}

	slices.Sort(ids)

	return ids
}

// qpView adapts each typed query arity to one shape so a single checker covers all of them.
type qpView struct {
	filter qpFilter
	arity  int // Typed components the view returns values for (0 for EntityQuery)
	all    func() ([]cardinal.EntityID, [][]int)
	each   func(bump int) []cardinal.EntityID // Visits via Each, adding bump to every component
	get    func(cardinal.EntityID) ([]int, bool)
	single func() (cardinal.EntityID, error)
	count  func() int
	first  func() (cardinal.EntityID, bool)
	find   func(target cardinal.EntityID) (cardinal.EntityID, bool)
}

type qpHandles struct {
	a cardinal.Component[qpA]
	b cardinal.Component[qpB]
	c cardinal.Component[qpC]
	d cardinal.Component[qpD]
	e cardinal.Component[qpE]
}

func (h qpHandles) any(i int) cardinal.AnyComponent {
	return [...]cardinal.AnyComponent{h.a, h.b, h.c, h.d, h.e}[i]
}

func (h qpHandles) set(eid cardinal.EntityID, i, v int) {
	switch i {
	case 0:
		h.a.Set(eid, qpA{v})
	case 1:
		h.b.Set(eid, qpB{v})
	case 2:
		h.c.Set(eid, qpC{v})
	case 3:
		h.d.Set(eid, qpD{v})
	default:
		h.e.Set(eid, qpE{v})
	}
}

func (h qpHandles) remove(eid cardinal.EntityID, i int) {
	switch i {
	case 0:
		h.a.Remove(eid)
	case 1:
		h.b.Remove(eid)
	case 2:
		h.c.Remove(eid)
	case 3:
		h.d.Remove(eid)
	default:
		h.e.Remove(eid)
	}
}

func (h qpHandles) extras(f qpFilter, base int) ([]cardinal.AnyComponent, []cardinal.AnyComponent) {
	var with, without []cardinal.AnyComponent

	for _, c := range f.required[base:] {
		with = append(with, h.any(c))
	}

	for _, c := range f.without {
		without = append(without, h.any(c))
	}

	return with, without
}

func qpPair(h qpHandles, f qpFilter) qpView {
	with, without := h.extras(f, 2)

	q := cardinal.Query2(h.a, h.b)
	if len(with) > 0 {
		q = q.With(with...)
	}

	if len(without) > 0 {
		q = q.Without(without...)
	}

	if f.exact {
		q = q.Exact()
	}

	vals := func(a *qpA, b *qpB) []int { return []int{a.V, b.V} }

	return qpView{
		filter: f,
		arity:  2,
		all: func() ([]cardinal.EntityID, [][]int) {
			var (
				ids []cardinal.EntityID
				vs  [][]int
			)

			for eid, p := range q.All() {
				a, b := p.Unpack()

				ids = append(ids, eid)
				vs = append(vs, vals(a, b))
			}

			return ids, vs
		},
		each: func(bump int) []cardinal.EntityID {
			var ids []cardinal.EntityID

			q.Each(func(eid cardinal.EntityID, a *qpA, b *qpB) {
				ids = append(ids, eid)
				a.V += bump
				b.V += bump
			})

			return ids
		},
		get: func(eid cardinal.EntityID) ([]int, bool) {
			a, b, ok := q.Get(eid)
			if !ok {
				return nil, false
			}

			return vals(a, b), true
		},
		single: func() (cardinal.EntityID, error) { eid, _, _, err := q.Single(); return eid, err },
		count:  q.Count,
		first:  func() (cardinal.EntityID, bool) { eid, _, _, ok := q.First(); return eid, ok },
		find: func(target cardinal.EntityID) (cardinal.EntityID, bool) {
			eid, _, _, ok := q.Find(func(eid cardinal.EntityID, _ *qpA, _ *qpB) bool { return eid == target })
			return eid, ok
		},
	}
}

func qpTriple(h qpHandles, f qpFilter) qpView {
	with, without := h.extras(f, 3)

	q := cardinal.Query3(h.a, h.b, h.c)
	if len(with) > 0 {
		q = q.With(with...)
	}

	if len(without) > 0 {
		q = q.Without(without...)
	}

	if f.exact {
		q = q.Exact()
	}

	vals := func(a *qpA, b *qpB, c *qpC) []int { return []int{a.V, b.V, c.V} }

	return qpView{
		filter: f,
		arity:  3,
		all: func() ([]cardinal.EntityID, [][]int) {
			var (
				ids []cardinal.EntityID
				vs  [][]int
			)

			for eid, t := range q.All() {
				a, b, c := t.Unpack()

				ids = append(ids, eid)
				vs = append(vs, vals(a, b, c))
			}

			return ids, vs
		},
		each: func(bump int) []cardinal.EntityID {
			var ids []cardinal.EntityID

			q.Each(func(eid cardinal.EntityID, a *qpA, b *qpB, c *qpC) {
				ids = append(ids, eid)
				a.V += bump
				b.V += bump
				c.V += bump
			})

			return ids
		},
		get: func(eid cardinal.EntityID) ([]int, bool) {
			a, b, c, ok := q.Get(eid)
			if !ok {
				return nil, false
			}

			return vals(a, b, c), true
		},
		single: func() (cardinal.EntityID, error) { eid, _, _, _, err := q.Single(); return eid, err },
		count:  q.Count,
		first:  func() (cardinal.EntityID, bool) { eid, _, _, _, ok := q.First(); return eid, ok },
		find: func(target cardinal.EntityID) (cardinal.EntityID, bool) {
			eid, _, _, _, ok := q.Find(func(eid cardinal.EntityID, _ *qpA, _ *qpB, _ *qpC) bool {
				return eid == target
			})

			return eid, ok
		},
	}
}

func qpQuad(h qpHandles, f qpFilter) qpView {
	with, without := h.extras(f, 4)

	q := cardinal.Query4(h.a, h.b, h.c, h.d)
	if len(with) > 0 {
		q = q.With(with...)
	}

	if len(without) > 0 {
		q = q.Without(without...)
	}

	if f.exact {
		q = q.Exact()
	}

	vals := func(a *qpA, b *qpB, c *qpC, d *qpD) []int { return []int{a.V, b.V, c.V, d.V} }

	return qpView{
		filter: f,
		arity:  4,
		all: func() ([]cardinal.EntityID, [][]int) {
			var (
				ids []cardinal.EntityID
				vs  [][]int
			)

			for eid, t := range q.All() {
				a, b, c, d := t.Unpack()

				ids = append(ids, eid)
				vs = append(vs, vals(a, b, c, d))
			}

			return ids, vs
		},
		each: func(bump int) []cardinal.EntityID {
			var ids []cardinal.EntityID

			q.Each(func(eid cardinal.EntityID, a *qpA, b *qpB, c *qpC, d *qpD) {
				ids = append(ids, eid)
				a.V += bump
				b.V += bump
				c.V += bump
				d.V += bump
			})

			return ids
		},
		get: func(eid cardinal.EntityID) ([]int, bool) {
			a, b, c, d, ok := q.Get(eid)
			if !ok {
				return nil, false
			}

			return vals(a, b, c, d), true
		},
		single: func() (cardinal.EntityID, error) { eid, _, _, _, _, err := q.Single(); return eid, err },
		count:  q.Count,
		first:  func() (cardinal.EntityID, bool) { eid, _, _, _, _, ok := q.First(); return eid, ok },
		find: func(target cardinal.EntityID) (cardinal.EntityID, bool) {
			eid, _, _, _, _, ok := q.Find(func(eid cardinal.EntityID, _ *qpA, _ *qpB, _ *qpC, _ *qpD) bool {
				return eid == target
			})

			return eid, ok
		},
	}
}

func qpEntity(h qpHandles, f qpFilter) qpView {
	q := cardinal.Query(h.any(f.required[0]))
	if len(f.required) > 1 {
		with, _ := h.extras(f, 1)
		q = q.With(with...)
	}

	if len(f.without) > 0 {
		_, without := h.extras(f, len(f.required))
		q = q.Without(without...)
	}

	if f.exact {
		q = q.Exact()
	}

	return qpView{
		filter: f,
		all: func() ([]cardinal.EntityID, [][]int) {
			var ids []cardinal.EntityID
			for eid := range q.All() {
				ids = append(ids, eid)
			}

			return ids, nil
		},
		get:    func(eid cardinal.EntityID) ([]int, bool) { return nil, q.Has(eid) },
		single: q.Single,
		count:  q.Count,
		first:  q.First,
		find: func(target cardinal.EntityID) (cardinal.EntityID, bool) {
			return q.Find(func(eid cardinal.EntityID) bool { return eid == target })
		},
	}
}

func qpViews(h qpHandles) []qpView {
	return []qpView{
		qpEntity(h, qpFilter{name: "Query(A,B,C)", required: []int{0, 1, 2}}),
		qpEntity(h, qpFilter{name: "Query(E).Without(A)", required: []int{4}, without: []int{0}}),
		qpEntity(h, qpFilter{name: "Query(A).Exact", required: []int{0}, exact: true}),
		qpPair(h, qpFilter{name: "Pair", required: []int{0, 1}}),
		qpPair(h, qpFilter{name: "Pair.With(C)", required: []int{0, 1, 2}}),
		qpPair(h, qpFilter{name: "Pair.Without(E)", required: []int{0, 1}, without: []int{4}}),
		qpPair(h, qpFilter{name: "Pair.Exact", required: []int{0, 1}, exact: true}),
		qpTriple(h, qpFilter{name: "Triple", required: []int{0, 1, 2}}),
		qpTriple(h, qpFilter{name: "Triple.With(E)", required: []int{0, 1, 2, 4}}),
		qpTriple(h, qpFilter{name: "Triple.Without(D)", required: []int{0, 1, 2}, without: []int{3}}),
		qpTriple(h, qpFilter{name: "Triple.Exact", required: []int{0, 1, 2}, exact: true}),
		qpQuad(h, qpFilter{name: "Quad", required: []int{0, 1, 2, 3}}),
		qpQuad(h, qpFilter{name: "Quad.With(E)", required: []int{0, 1, 2, 3, 4}}),
		qpQuad(h, qpFilter{name: "Quad.Without(E)", required: []int{0, 1, 2, 3}, without: []int{4}}),
		qpQuad(h, qpFilter{name: "Quad.Exact", required: []int{0, 1, 2, 3}, exact: true}),
	}
}

func qpCheck(t *testing.T, v qpView, model qpModel, probe []cardinal.EntityID) {
	t.Helper()

	want := v.filter.expected(model)
	name := v.filter.name

	ids, vals := v.all()
	assert.Equal(t, want, slices.Sorted(slices.Values(ids)), "%s: All matched set", name)
	assert.True(t, slices.IsSortedFunc(ids, func(a, b cardinal.EntityID) int {
		return int(uint32(a)) - int(uint32(b)) // Ascending entity index order
	}), "%s: All order", name)

	for i, eid := range ids {
		for j, c := range v.filter.required[:v.arity] {
			assert.Equal(t, model[eid][c], vals[i][j], "%s: All value for %v component %d", name, eid, c)
		}
	}

	assert.Equal(t, len(want), v.count(), "%s: Count", name)

	eid, ok := v.first()
	if len(ids) == 0 {
		assert.False(t, ok, "%s: First on empty", name)
	} else {
		assert.True(t, ok, "%s: First", name)
		assert.Equal(t, ids[0], eid, "%s: First is the first All result", name)
	}

	single, err := v.single()

	switch len(want) {
	case 0:
		require.ErrorIs(t, err, cardinal.ErrSingleNoResult, "%s: Single on empty", name)
	case 1:
		require.NoError(t, err, "%s: Single", name)
		assert.Equal(t, want[0], single, "%s: Single", name)
	default:
		require.ErrorIs(t, err, cardinal.ErrSingleMultipleResult, "%s: Single on many", name)
	}

	for _, eid := range probe {
		comps, live := model[eid]
		match := live && v.filter.matches(comps)

		got, matched := v.get(eid)
		assert.Equal(t, match, matched, "%s: Get(%v)", name, eid)

		for j, val := range got {
			assert.Equal(t, comps[v.filter.required[j]], val, "%s: Get(%v) value %d", name, eid, j)
		}

		found, hit := v.find(eid)
		assert.Equal(t, match, hit, "%s: Find(%v)", name, eid)

		if hit {
			assert.Equal(t, eid, found, "%s: Find(%v)", name, eid)
		}
	}

	if v.each != nil {
		const bump = 1

		visited := v.each(bump)
		assert.Equal(t, ids, visited, "%s: Each visits the same entities as All", name)

		for _, eid := range visited {
			for _, c := range v.filter.required[:v.arity] {
				model[eid][c] += bump
			}
		}
	}
}

// TestTypedQueries_DifferentialModel drives the public EntityQuery, PairQuery, TripleQuery, and
// QuadQuery surface (All, Each, Get, Has, Single, Count, First, Find with With/Without/Exact)
// against a map model across random structural changes, including destroyed and reused IDs.
func TestTypedQueries_DifferentialModel(t *testing.T) {
	t.Parallel()

	prng := testutils.NewRand(t)

	var h qpHandles

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		h = qpHandles{
			a: w.RegisterComponent[qpA](),
			b: w.RegisterComponent[qpB](),
			c: w.RegisterComponent[qpC](),
			d: w.RegisterComponent[qpD](),
			e: w.RegisterComponent[qpE](),
		}
	})

	model := qpModel{}

	var dead []cardinal.EntityID

	const rounds = 60

	for round := range rounds {
		w.RunFunc(func(world *cardinal.World) {
			ops := 1 + prng.IntN(40)
			for range ops {
				live := slices.Sorted(maps.Keys(model))

				switch r := prng.IntN(10); {
				case r < 3 || len(live) == 0:
					eid := world.Create()
					model[eid] = map[int]int{}

					for c := range qpNumComponents {
						if prng.IntN(2) == 0 {
							v := prng.IntN(1000)
							h.set(eid, c, v)
							model[eid][c] = v
						}
					}
				case r < 4:
					eid := live[prng.IntN(len(live))]
					require.True(t, world.Destroy(eid))
					delete(model, eid)
					dead = append(dead, eid)
				case r < 7:
					eid := live[prng.IntN(len(live))]
					c, v := prng.IntN(qpNumComponents), prng.IntN(1000)
					h.set(eid, c, v)
					model[eid][c] = v
				default:
					eid := live[prng.IntN(len(live))]
					c := prng.IntN(qpNumComponents)
					h.remove(eid, c)
					delete(model[eid], c)
				}
			}

			probe := append(slices.Sorted(maps.Keys(model)), dead...)
			for _, v := range qpViews(h) {
				qpCheck(t, v, model, probe)
			}
		})

		if t.Failed() {
			t.Fatalf("model diverged in round %d", round)
		}
	}
}

// TestTypedQueries_SingleOnOneMatch pins Single's success path for every arity, which random
// worlds rarely hit.
func TestTypedQueries_SingleOnOneMatch(t *testing.T) {
	t.Parallel()

	var h qpHandles

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		h = qpHandles{
			a: w.RegisterComponent[qpA](),
			b: w.RegisterComponent[qpB](),
			c: w.RegisterComponent[qpC](),
			d: w.RegisterComponent[qpD](),
			e: w.RegisterComponent[qpE](),
		}
	})

	w.RunFunc(func(world *cardinal.World) {
		eid := world.Spawn(h.a.With(qpA{1}), h.b.With(qpB{2}), h.c.With(qpC{3}), h.d.With(qpD{4}))
		model := qpModel{eid: {0: 1, 1: 2, 2: 3, 3: 4}}

		for _, v := range qpViews(h) {
			qpCheck(t, v, model, []cardinal.EntityID{eid})
		}
	})
}
