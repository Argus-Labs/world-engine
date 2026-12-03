package cardinal

import (
	"iter"
	"slices"

	"github.com/rotisserie/eris"
)

var (
	// ErrSingleNoResult is returned by Single when no entity matches.
	ErrSingleNoResult = eris.New("expected exactly 1 result, got 0")
	// ErrSingleMultipleResult is returned by Single when more than one entity matches.
	ErrSingleMultipleResult = eris.New("expected exactly 1 result, got more than 1")
)

// Pair holds mutable component pointers yielded by PairQuery.All.
type Pair[A, B any] struct {
	A *A
	B *B
}

// Unpack returns the pair's component pointers for ergonomic named destructuring inside loops:
//
//	for id, p := range players.All() {
//	    tag, hp := p.Unpack()
//	}
func (p Pair[A, B]) Unpack() (*A, *B) { return p.A, p.B }

// Triple holds mutable component pointers yielded by TripleQuery.All.
type Triple[A, B, C any] struct {
	A *A
	B *B
	C *C
}

// Unpack returns the triple's component pointers for ergonomic named destructuring inside loops.
func (t Triple[A, B, C]) Unpack() (*A, *B, *C) { return t.A, t.B, t.C }

// Quad holds mutable component pointers yielded by QuadQuery.All.
type Quad[A, B, C, D any] struct {
	A *A
	B *B
	C *C
	D *D
}

// Unpack returns the quad's component pointers for ergonomic named destructuring inside loops.
func (q Quad[A, B, C, D]) Unpack() (*A, *B, *C, *D) { return q.A, q.B, q.C, q.D }

//go:noinline
func panicZeroQuery(kind, constructor string) {
	panic(eris.Errorf("cardinal: zero %s; construct with %s", kind, constructor))
}

func unwrapStores(components []AnyComponent) []anyComponentStore {
	stores := make([]anyComponentStore, len(components))
	for i, c := range components {
		if c != nil {
			stores[i] = c.store()
		}
	}

	return stores
}

func mustQuerySpec(ws *ecsState, include, exclude []anyComponentStore, exact bool) querySpec {
	spec, err := newQuerySpec(ws, include, exclude, exact)
	if err != nil {
		panic(err)
	}

	return spec
}

// -------------------------------------------------------------------------------------------------
// EntityQuery
// -------------------------------------------------------------------------------------------------

// EntityQuery matches entities across an arbitrary set of required and excluded components.
// Construct one with Query(c1, c2, ...) or w.Entities(). Modifier methods (With, Without, Exact)
// return a new EntityQuery without mutating the receiver.
type EntityQuery struct {
	ws      *ecsState
	include []anyComponentStore
	exclude []anyComponentStore
	exact   bool
	spec    querySpec
	valid   bool
}

// Query constructs an EntityQuery matching every live entity that holds all given components.
// It panics if no components are given, any handle is zero, or handles belong to different worlds.
func Query(components ...AnyComponent) EntityQuery {
	if len(components) == 0 {
		panic(eris.New("cardinal: Query requires at least one component; use w.Entities() to iterate all entities"))
	}

	inc := unwrapStores(components)
	spec := mustQuerySpec(nil, inc, nil, false)

	return EntityQuery{include: inc, spec: spec, valid: true}
}

// With returns a copy of q that additionally requires entities to hold all given components.
func (q EntityQuery) With(components ...AnyComponent) EntityQuery {
	q.requireValid()

	inc := append(slices.Clone(q.include), unwrapStores(components)...)
	exc := slices.Clone(q.exclude)

	return EntityQuery{
		ws:      q.ws,
		include: inc,
		exclude: exc,
		exact:   q.exact,
		spec:    mustQuerySpec(q.ws, inc, exc, q.exact),
		valid:   true,
	}
}

// Without returns a copy of q that excludes entities holding any of the given components.
func (q EntityQuery) Without(components ...AnyComponent) EntityQuery {
	q.requireValid()

	inc := slices.Clone(q.include)
	exc := append(slices.Clone(q.exclude), unwrapStores(components)...)

	return EntityQuery{
		ws:      q.ws,
		include: inc,
		exclude: exc,
		exact:   q.exact,
		spec:    mustQuerySpec(q.ws, inc, exc, q.exact),
		valid:   true,
	}
}

// Exact returns a copy of q matching only entities whose component set equals q's required
// components with no extra components.
func (q EntityQuery) Exact() EntityQuery {
	q.requireValid()

	inc := slices.Clone(q.include)
	exc := slices.Clone(q.exclude)

	return EntityQuery{
		ws:      q.ws,
		include: inc,
		exclude: exc,
		exact:   true,
		spec:    mustQuerySpec(q.ws, inc, exc, true),
		valid:   true,
	}
}

// All yields every matching live EntityID in ascending index order.
func (q EntityQuery) All() iter.Seq[EntityID] {
	return func(yield func(EntityID) bool) {
		q.iterAll(yield)
	}
}

func (q EntityQuery) iterAll(yield func(EntityID) bool) {
	if !q.valid {
		panicZeroQuery("EntityQuery", "Query(...) or World.Entities()")
	}

	q.spec.Iter(func(eid EntityID, _ uint32) bool {
		return yield(eid)
	})
}

// Has reports whether live entity eid matches q.
func (q EntityQuery) Has(eid EntityID) bool {
	q.requireValid()

	_, ok := q.spec.MatchEntity(eid)

	return ok
}

// Single returns the sole matching EntityID, or ErrSingleNoResult / ErrSingleMultipleResult.
func (q EntityQuery) Single() (EntityID, error) {
	q.requireValid()

	eid, _, err := q.spec.Single()

	return eid, err
}

// Count returns the number of live entities currently matching q.
func (q EntityQuery) Count() int {
	q.requireValid()

	return q.spec.Count()
}

// First returns the first matching live EntityID in ascending index order, or (0, false) if none
// match.
func (q EntityQuery) First() (EntityID, bool) {
	q.requireValid()

	var (
		foundEID EntityID
		found    bool
	)

	q.spec.Iter(func(eid EntityID, _ uint32) bool {
		foundEID = eid
		found = true

		return false
	})

	return foundEID, found
}

// Find returns the first matching live EntityID (in ascending index order) for which pred returns
// true, or (0, false) if none match.
func (q EntityQuery) Find(pred func(EntityID) bool) (EntityID, bool) {
	q.requireValid()

	var (
		foundEID EntityID
		found    bool
	)

	q.spec.Iter(func(eid EntityID, _ uint32) bool {
		if pred(eid) {
			foundEID = eid
			found = true

			return false
		}

		return true
	})

	return foundEID, found
}

func (q EntityQuery) requireValid() {
	if !q.valid {
		panicZeroQuery("EntityQuery", "Query(...) or World.Entities()")
	}
}

func (q EntityQuery) bindFromWorld(w *World, tag string) any {
	exact := parseQueryTag(tag)
	if q.valid {
		requirePopulatedQuery(w, q.spec.ws, exact, q.exact)

		return nil
	}

	bound := w.Entities()
	if exact {
		bound = bound.Exact()
	}

	return bound
}

// -------------------------------------------------------------------------------------------------
// PairQuery (2-component typed join)
// -------------------------------------------------------------------------------------------------

// PairQuery iterates live entities holding both A and B, yielding mutable pointers directly.
// Construct with Query2(a, b). Unfiltered queries run on a zero-allocation fast path.
type PairQuery[A, B any] struct {
	a       *componentStore[A]
	b       *componentStore[B]
	include []anyComponentStore
	exclude []anyComponentStore
	exact   bool
	spec    querySpec
	hasSpec bool
}

// Query2 constructs a typed query over entities holding both a and b.
// Panics if either handle is zero or if they belong to different worlds.
func Query2[A, B any](a Component[A], b Component[B]) PairQuery[A, B] {
	if a.s == nil {
		panicZeroHandle[A]("Component")
	}

	if b.s == nil {
		panicZeroHandle[B]("Component")
	}

	if !sameWorldStores(a.s, b.s) {
		panic(eris.New("cardinal: Query2 component handles belong to different worlds"))
	}

	return PairQuery[A, B]{a: a.s, b: b.s}
}

// With returns a copy of q that additionally requires entities to hold all given components.
func (q PairQuery[A, B]) With(components ...AnyComponent) PairQuery[A, B] {
	q.requireValid()

	inc := q.baseInclude()
	inc = append(inc, unwrapStores(components)...)
	exc := slices.Clone(q.exclude)

	return PairQuery[A, B]{
		a:       q.a,
		b:       q.b,
		include: inc,
		exclude: exc,
		exact:   q.exact,
		spec:    mustQuerySpec(nil, inc, exc, q.exact),
		hasSpec: true,
	}
}

// Without returns a copy of q that excludes entities holding any of the given components.
func (q PairQuery[A, B]) Without(components ...AnyComponent) PairQuery[A, B] {
	q.requireValid()

	inc := q.baseInclude()
	exc := append(slices.Clone(q.exclude), unwrapStores(components)...)

	return PairQuery[A, B]{
		a:       q.a,
		b:       q.b,
		include: inc,
		exclude: exc,
		exact:   q.exact,
		spec:    mustQuerySpec(nil, inc, exc, q.exact),
		hasSpec: true,
	}
}

// Exact returns a copy of q matching only entities with exactly q's required components.
func (q PairQuery[A, B]) Exact() PairQuery[A, B] {
	q.requireValid()

	inc := q.baseInclude()
	exc := slices.Clone(q.exclude)

	return PairQuery[A, B]{
		a:       q.a,
		b:       q.b,
		include: inc,
		exclude: exc,
		exact:   true,
		spec:    mustQuerySpec(nil, inc, exc, true),
		hasSpec: true,
	}
}

// All yields every matching entity with mutable pointers to A and B in ascending index order.
func (q PairQuery[A, B]) All() iter.Seq2[EntityID, Pair[A, B]] {
	return func(yield func(EntityID, Pair[A, B]) bool) {
		q.iterAll(yield)
	}
}

func (q PairQuery[A, B]) iterAll(yield func(EntityID, Pair[A, B]) bool) {
	if q.a == nil || q.b == nil {
		panicZeroQuery("PairQuery", "Query2")
	}

	if !q.hasSpec {
		iter2(q.a, q.b, func(eid EntityID, a *A, b *B) bool {
			return yield(eid, Pair[A, B]{A: a, B: b})
		})

		return
	}

	q.spec.Iter(func(eid EntityID, idx uint32) bool {
		return yield(eid, Pair[A, B]{
			A: q.a.slotPtrUnchecked(idx),
			B: q.b.slotPtrUnchecked(idx),
		})
	})
}

// Each invokes fn for every matching entity in ascending index order with direct *A, *B parameters.
func (q PairQuery[A, B]) Each(fn func(EntityID, *A, *B)) {
	q.requireValid()

	if !q.hasSpec {
		iter2(q.a, q.b, func(eid EntityID, a *A, b *B) bool {
			fn(eid, a, b)
			return true
		})

		return
	}

	q.spec.Iter(func(eid EntityID, idx uint32) bool {
		fn(eid, q.a.slotPtrUnchecked(idx), q.b.slotPtrUnchecked(idx))
		return true
	})
}

// Get returns mutable pointers to A and B if live entity eid matches q.
func (q PairQuery[A, B]) Get(eid EntityID) (*A, *B, bool) {
	q.requireValid()

	if !q.hasSpec {
		return get2(q.a, q.b, eid)
	}

	idx, ok := q.spec.MatchEntity(eid)
	if !ok {
		return nil, nil, false
	}

	return q.a.slotPtrUnchecked(idx), q.b.slotPtrUnchecked(idx), true
}

// Single returns the sole matching entity and its A, B pointers, or ErrSingleNoResult /
// ErrSingleMultipleResult.
func (q PairQuery[A, B]) Single() (EntityID, *A, *B, error) {
	q.requireValid()

	if !q.hasSpec {
		return single2(q.a, q.b)
	}

	eid, idx, err := q.spec.Single()
	if err != nil {
		return 0, nil, nil, err
	}

	return eid, q.a.slotPtrUnchecked(idx), q.b.slotPtrUnchecked(idx), nil
}

// Count returns the number of live entities currently matching q.
func (q PairQuery[A, B]) Count() int {
	q.requireValid()

	if !q.hasSpec {
		return count2(q.a, q.b)
	}

	return q.spec.Count()
}

// First returns the first matching entity and its mutable A, B pointers in ascending index order,
// or (0, nil, nil, false) if none match.
func (q PairQuery[A, B]) First() (EntityID, *A, *B, bool) {
	q.requireValid()

	var (
		foundEID EntityID
		foundA   *A
		foundB   *B
		found    bool
	)

	q.iterAll(func(eid EntityID, p Pair[A, B]) bool {
		foundEID = eid
		foundA = p.A
		foundB = p.B
		found = true

		return false
	})

	return foundEID, foundA, foundB, found
}

// Find returns the first matching entity and its mutable A, B pointers (in ascending index order)
// for which pred returns true, or (0, nil, nil, false) if none match.
func (q PairQuery[A, B]) Find(pred func(EntityID, *A, *B) bool) (EntityID, *A, *B, bool) {
	q.requireValid()

	var (
		foundEID EntityID
		foundA   *A
		foundB   *B
		found    bool
	)

	q.iterAll(func(eid EntityID, p Pair[A, B]) bool {
		if pred(eid, p.A, p.B) {
			foundEID = eid
			foundA = p.A
			foundB = p.B
			found = true

			return false
		}

		return true
	})

	return foundEID, foundA, foundB, found
}

func (q PairQuery[A, B]) baseInclude() []anyComponentStore {
	if q.hasSpec {
		return slices.Clone(q.include)
	}

	return []anyComponentStore{q.a, q.b}
}

func (q PairQuery[A, B]) requireValid() {
	if q.a == nil || q.b == nil {
		panicZeroQuery("PairQuery", "Query2")
	}
}

func (q PairQuery[A, B]) bindFromWorld(w *World, tag string) any {
	exact := parseQueryTag(tag)
	if q.a != nil && q.b != nil {
		requirePopulatedQuery(w, q.a.ownerState(), exact, q.exact)

		return nil
	}

	bound := Query2(w.Component[A](), w.Component[B]())
	if exact {
		bound = bound.Exact()
	}

	return bound
}

// -------------------------------------------------------------------------------------------------
// TripleQuery (3-component typed join)
// -------------------------------------------------------------------------------------------------

// TripleQuery iterates live entities holding A, B, and C, yielding mutable pointers directly.
// Construct with Query3(a, b, c). Unfiltered queries run on a zero-allocation fast path.
type TripleQuery[A, B, C any] struct {
	a       *componentStore[A]
	b       *componentStore[B]
	c       *componentStore[C]
	include []anyComponentStore
	exclude []anyComponentStore
	exact   bool
	spec    querySpec
	hasSpec bool
}

// Query3 constructs a typed query over entities holding a, b, and c.
// Panics if any handle is zero or if handles belong to different worlds.
func Query3[A, B, C any](a Component[A], b Component[B], c Component[C]) TripleQuery[A, B, C] {
	if a.s == nil {
		panicZeroHandle[A]("Component")
	}

	if b.s == nil {
		panicZeroHandle[B]("Component")
	}

	if c.s == nil {
		panicZeroHandle[C]("Component")
	}

	if !sameWorldStores(a.s, b.s) || !sameWorldStores(a.s, c.s) {
		panic(eris.New("cardinal: Query3 component handles belong to different worlds"))
	}

	return TripleQuery[A, B, C]{a: a.s, b: b.s, c: c.s}
}

// With returns a copy of q that additionally requires entities to hold all given components.
func (q TripleQuery[A, B, C]) With(components ...AnyComponent) TripleQuery[A, B, C] {
	q.requireValid()

	inc := q.baseInclude()
	inc = append(inc, unwrapStores(components)...)
	exc := slices.Clone(q.exclude)

	return TripleQuery[A, B, C]{
		a:       q.a,
		b:       q.b,
		c:       q.c,
		include: inc,
		exclude: exc,
		exact:   q.exact,
		spec:    mustQuerySpec(nil, inc, exc, q.exact),
		hasSpec: true,
	}
}

// Without returns a copy of q that excludes entities holding any of the given components.
func (q TripleQuery[A, B, C]) Without(components ...AnyComponent) TripleQuery[A, B, C] {
	q.requireValid()

	inc := q.baseInclude()
	exc := append(slices.Clone(q.exclude), unwrapStores(components)...)

	return TripleQuery[A, B, C]{
		a:       q.a,
		b:       q.b,
		c:       q.c,
		include: inc,
		exclude: exc,
		exact:   q.exact,
		spec:    mustQuerySpec(nil, inc, exc, q.exact),
		hasSpec: true,
	}
}

// Exact returns a copy of q matching only entities with exactly q's required components.
func (q TripleQuery[A, B, C]) Exact() TripleQuery[A, B, C] {
	q.requireValid()

	inc := q.baseInclude()
	exc := slices.Clone(q.exclude)

	return TripleQuery[A, B, C]{
		a:       q.a,
		b:       q.b,
		c:       q.c,
		include: inc,
		exclude: exc,
		exact:   true,
		spec:    mustQuerySpec(nil, inc, exc, true),
		hasSpec: true,
	}
}

// All yields every matching entity with mutable pointers to A, B, and C in ascending index order.
func (q TripleQuery[A, B, C]) All() iter.Seq2[EntityID, Triple[A, B, C]] {
	return func(yield func(EntityID, Triple[A, B, C]) bool) {
		q.iterAll(yield)
	}
}

func (q TripleQuery[A, B, C]) iterAll(yield func(EntityID, Triple[A, B, C]) bool) {
	if q.a == nil || q.b == nil || q.c == nil {
		panicZeroQuery("TripleQuery", "Query3")
	}

	if !q.hasSpec {
		iter3(q.a, q.b, q.c, func(eid EntityID, a *A, b *B, c *C) bool {
			return yield(eid, Triple[A, B, C]{A: a, B: b, C: c})
		})

		return
	}

	q.spec.Iter(func(eid EntityID, idx uint32) bool {
		return yield(eid, Triple[A, B, C]{
			A: q.a.slotPtrUnchecked(idx),
			B: q.b.slotPtrUnchecked(idx),
			C: q.c.slotPtrUnchecked(idx),
		})
	})
}

// Each invokes fn for every matching entity in ascending index order with direct *A, *B, *C parameters.
func (q TripleQuery[A, B, C]) Each(fn func(EntityID, *A, *B, *C)) {
	q.requireValid()

	if !q.hasSpec {
		iter3(q.a, q.b, q.c, func(eid EntityID, a *A, b *B, c *C) bool {
			fn(eid, a, b, c)
			return true
		})

		return
	}

	q.spec.Iter(func(eid EntityID, idx uint32) bool {
		fn(eid, q.a.slotPtrUnchecked(idx), q.b.slotPtrUnchecked(idx), q.c.slotPtrUnchecked(idx))
		return true
	})
}

// Get returns mutable pointers to A, B, and C if live entity eid matches q.
func (q TripleQuery[A, B, C]) Get(eid EntityID) (*A, *B, *C, bool) {
	q.requireValid()

	if !q.hasSpec {
		return get3(q.a, q.b, q.c, eid)
	}

	idx, ok := q.spec.MatchEntity(eid)
	if !ok {
		return nil, nil, nil, false
	}

	return q.a.slotPtrUnchecked(idx), q.b.slotPtrUnchecked(idx), q.c.slotPtrUnchecked(idx), true
}

// Single returns the sole matching entity and its A, B, C pointers, or ErrSingleNoResult /
// ErrSingleMultipleResult.
func (q TripleQuery[A, B, C]) Single() (EntityID, *A, *B, *C, error) {
	q.requireValid()

	if !q.hasSpec {
		return single3(q.a, q.b, q.c)
	}

	eid, idx, err := q.spec.Single()
	if err != nil {
		return 0, nil, nil, nil, err
	}

	return eid, q.a.slotPtrUnchecked(idx), q.b.slotPtrUnchecked(idx), q.c.slotPtrUnchecked(idx), nil
}

// Count returns the number of live entities currently matching q.
func (q TripleQuery[A, B, C]) Count() int {
	q.requireValid()

	if !q.hasSpec {
		return count3(q.a, q.b, q.c)
	}

	return q.spec.Count()
}

// First returns the first matching entity and its mutable A, B, C pointers in ascending index
// order, or (0, nil, nil, nil, false) if none match.
func (q TripleQuery[A, B, C]) First() (EntityID, *A, *B, *C, bool) {
	q.requireValid()

	var (
		foundEID EntityID
		foundA   *A
		foundB   *B
		foundC   *C
		found    bool
	)

	q.iterAll(func(eid EntityID, t Triple[A, B, C]) bool {
		foundEID = eid
		foundA = t.A
		foundB = t.B
		foundC = t.C
		found = true

		return false
	})

	return foundEID, foundA, foundB, foundC, found
}

// Find returns the first matching entity and its mutable A, B, C pointers (in ascending index
// order) for which pred returns true, or (0, nil, nil, nil, false) if none match.
func (q TripleQuery[A, B, C]) Find(pred func(EntityID, *A, *B, *C) bool) (EntityID, *A, *B, *C, bool) {
	q.requireValid()

	var (
		foundEID EntityID
		foundA   *A
		foundB   *B
		foundC   *C
		found    bool
	)

	q.iterAll(func(eid EntityID, t Triple[A, B, C]) bool {
		if pred(eid, t.A, t.B, t.C) {
			foundEID = eid
			foundA = t.A
			foundB = t.B
			foundC = t.C
			found = true

			return false
		}

		return true
	})

	return foundEID, foundA, foundB, foundC, found
}

func (q TripleQuery[A, B, C]) baseInclude() []anyComponentStore {
	if q.hasSpec {
		return slices.Clone(q.include)
	}

	return []anyComponentStore{q.a, q.b, q.c}
}

func (q TripleQuery[A, B, C]) requireValid() {
	if q.a == nil || q.b == nil || q.c == nil {
		panicZeroQuery("TripleQuery", "Query3")
	}
}

func (q TripleQuery[A, B, C]) bindFromWorld(w *World, tag string) any {
	exact := parseQueryTag(tag)
	if q.a != nil && q.b != nil && q.c != nil {
		requirePopulatedQuery(w, q.a.ownerState(), exact, q.exact)

		return nil
	}

	bound := Query3(w.Component[A](), w.Component[B](), w.Component[C]())
	if exact {
		bound = bound.Exact()
	}

	return bound
}

// -------------------------------------------------------------------------------------------------
// QuadQuery (4-component typed join)
// -------------------------------------------------------------------------------------------------

// QuadQuery iterates live entities holding A, B, C, and D, yielding mutable pointers directly.
// Construct with Query4(a, b, c, d). Unfiltered queries run on a zero-allocation fast path.
type QuadQuery[A, B, C, D any] struct {
	a       *componentStore[A]
	b       *componentStore[B]
	c       *componentStore[C]
	d       *componentStore[D]
	include []anyComponentStore
	exclude []anyComponentStore
	exact   bool
	spec    querySpec
	hasSpec bool
}

// Query4 constructs a typed query over entities holding a, b, c, and d.
// Panics if any handle is zero or if handles belong to different worlds.
func Query4[A, B, C, D any](
	a Component[A], b Component[B], c Component[C], d Component[D],
) QuadQuery[A, B, C, D] {
	if a.s == nil {
		panicZeroHandle[A]("Component")
	}

	if b.s == nil {
		panicZeroHandle[B]("Component")
	}

	if c.s == nil {
		panicZeroHandle[C]("Component")
	}

	if d.s == nil {
		panicZeroHandle[D]("Component")
	}

	if !sameWorldStores(a.s, b.s) || !sameWorldStores(a.s, c.s) || !sameWorldStores(a.s, d.s) {
		panic(eris.New("cardinal: Query4 component handles belong to different worlds"))
	}

	return QuadQuery[A, B, C, D]{a: a.s, b: b.s, c: c.s, d: d.s}
}

// With returns a copy of q that additionally requires entities to hold all given components.
func (q QuadQuery[A, B, C, D]) With(components ...AnyComponent) QuadQuery[A, B, C, D] {
	q.requireValid()

	inc := q.baseInclude()
	inc = append(inc, unwrapStores(components)...)
	exc := slices.Clone(q.exclude)

	return QuadQuery[A, B, C, D]{
		a:       q.a,
		b:       q.b,
		c:       q.c,
		d:       q.d,
		include: inc,
		exclude: exc,
		exact:   q.exact,
		spec:    mustQuerySpec(nil, inc, exc, q.exact),
		hasSpec: true,
	}
}

// Without returns a copy of q that excludes entities holding any of the given components.
func (q QuadQuery[A, B, C, D]) Without(components ...AnyComponent) QuadQuery[A, B, C, D] {
	q.requireValid()

	inc := q.baseInclude()
	exc := append(slices.Clone(q.exclude), unwrapStores(components)...)

	return QuadQuery[A, B, C, D]{
		a:       q.a,
		b:       q.b,
		c:       q.c,
		d:       q.d,
		include: inc,
		exclude: exc,
		exact:   q.exact,
		spec:    mustQuerySpec(nil, inc, exc, q.exact),
		hasSpec: true,
	}
}

// Exact returns a copy of q matching only entities with exactly q's required components.
func (q QuadQuery[A, B, C, D]) Exact() QuadQuery[A, B, C, D] {
	q.requireValid()

	inc := q.baseInclude()
	exc := slices.Clone(q.exclude)

	return QuadQuery[A, B, C, D]{
		a:       q.a,
		b:       q.b,
		c:       q.c,
		d:       q.d,
		include: inc,
		exclude: exc,
		exact:   true,
		spec:    mustQuerySpec(nil, inc, exc, true),
		hasSpec: true,
	}
}

// All yields every matching entity with mutable pointers to A, B, C, and D in ascending index order.
func (q QuadQuery[A, B, C, D]) All() iter.Seq2[EntityID, Quad[A, B, C, D]] {
	return func(yield func(EntityID, Quad[A, B, C, D]) bool) {
		q.iterAll(yield)
	}
}

func (q QuadQuery[A, B, C, D]) iterAll(yield func(EntityID, Quad[A, B, C, D]) bool) {
	if q.a == nil || q.b == nil || q.c == nil || q.d == nil {
		panicZeroQuery("QuadQuery", "Query4")
	}

	if !q.hasSpec {
		iter4(q.a, q.b, q.c, q.d, func(eid EntityID, a *A, b *B, c *C, d *D) bool {
			return yield(eid, Quad[A, B, C, D]{A: a, B: b, C: c, D: d})
		})

		return
	}

	q.spec.Iter(func(eid EntityID, idx uint32) bool {
		return yield(eid, Quad[A, B, C, D]{
			A: q.a.slotPtrUnchecked(idx),
			B: q.b.slotPtrUnchecked(idx),
			C: q.c.slotPtrUnchecked(idx),
			D: q.d.slotPtrUnchecked(idx),
		})
	})
}

// Each invokes fn for every matching entity in ascending index order with direct *A, *B, *C, *D parameters.
func (q QuadQuery[A, B, C, D]) Each(fn func(EntityID, *A, *B, *C, *D)) {
	q.requireValid()

	if !q.hasSpec {
		iter4(q.a, q.b, q.c, q.d, func(eid EntityID, a *A, b *B, c *C, d *D) bool {
			fn(eid, a, b, c, d)
			return true
		})

		return
	}

	q.spec.Iter(func(eid EntityID, idx uint32) bool {
		fn(eid,
			q.a.slotPtrUnchecked(idx), q.b.slotPtrUnchecked(idx),
			q.c.slotPtrUnchecked(idx), q.d.slotPtrUnchecked(idx))

		return true
	})
}

// Get returns mutable pointers to A, B, C, and D if live entity eid matches q.
func (q QuadQuery[A, B, C, D]) Get(eid EntityID) (*A, *B, *C, *D, bool) {
	q.requireValid()

	if !q.hasSpec {
		return get4(q.a, q.b, q.c, q.d, eid)
	}

	idx, ok := q.spec.MatchEntity(eid)
	if !ok {
		return nil, nil, nil, nil, false
	}

	return q.a.slotPtrUnchecked(idx), q.b.slotPtrUnchecked(idx),
		q.c.slotPtrUnchecked(idx), q.d.slotPtrUnchecked(idx), true
}

// Single returns the sole matching entity and its A, B, C, D pointers, or ErrSingleNoResult /
// ErrSingleMultipleResult.
func (q QuadQuery[A, B, C, D]) Single() (EntityID, *A, *B, *C, *D, error) {
	q.requireValid()

	if !q.hasSpec {
		return single4(q.a, q.b, q.c, q.d)
	}

	eid, idx, err := q.spec.Single()
	if err != nil {
		return 0, nil, nil, nil, nil, err
	}

	return eid,
		q.a.slotPtrUnchecked(idx), q.b.slotPtrUnchecked(idx),
		q.c.slotPtrUnchecked(idx), q.d.slotPtrUnchecked(idx), nil
}

// Count returns the number of live entities currently matching q.
func (q QuadQuery[A, B, C, D]) Count() int {
	q.requireValid()

	if !q.hasSpec {
		return count4(q.a, q.b, q.c, q.d)
	}

	return q.spec.Count()
}

// First returns the first matching entity and its mutable A, B, C, D pointers in ascending index
// order, or (0, nil, nil, nil, nil, false) if none match.
func (q QuadQuery[A, B, C, D]) First() (EntityID, *A, *B, *C, *D, bool) {
	q.requireValid()

	var (
		foundEID EntityID
		foundA   *A
		foundB   *B
		foundC   *C
		foundD   *D
		found    bool
	)

	q.iterAll(func(eid EntityID, r Quad[A, B, C, D]) bool {
		foundEID = eid
		foundA = r.A
		foundB = r.B
		foundC = r.C
		foundD = r.D
		found = true

		return false
	})

	return foundEID, foundA, foundB, foundC, foundD, found
}

// Find returns the first matching entity and its mutable A, B, C, D pointers (in ascending index
// order) for which pred returns true, or (0, nil, nil, nil, nil, false) if none match.
func (q QuadQuery[A, B, C, D]) Find(pred func(EntityID, *A, *B, *C, *D) bool) (EntityID, *A, *B, *C, *D, bool) {
	q.requireValid()

	var (
		foundEID EntityID
		foundA   *A
		foundB   *B
		foundC   *C
		foundD   *D
		found    bool
	)

	q.iterAll(func(eid EntityID, r Quad[A, B, C, D]) bool {
		if pred(eid, r.A, r.B, r.C, r.D) {
			foundEID = eid
			foundA = r.A
			foundB = r.B
			foundC = r.C
			foundD = r.D
			found = true

			return false
		}

		return true
	})

	return foundEID, foundA, foundB, foundC, foundD, found
}

func (q QuadQuery[A, B, C, D]) baseInclude() []anyComponentStore {
	if q.hasSpec {
		return slices.Clone(q.include)
	}

	return []anyComponentStore{q.a, q.b, q.c, q.d}
}

func (q QuadQuery[A, B, C, D]) requireValid() {
	if q.a == nil || q.b == nil || q.c == nil || q.d == nil {
		panicZeroQuery("QuadQuery", "Query4")
	}
}

func (q QuadQuery[A, B, C, D]) bindFromWorld(w *World, tag string) any {
	exact := parseQueryTag(tag)
	if q.a != nil && q.b != nil && q.c != nil && q.d != nil {
		requirePopulatedQuery(w, q.a.ownerState(), exact, q.exact)

		return nil
	}

	bound := Query4(w.Component[A](), w.Component[B](), w.Component[C](), w.Component[D]())
	if exact {
		bound = bound.Exact()
	}

	return bound
}
