package schema

import (
	"reflect"
	"slices"
	"strings"

	"github.com/argus-labs/world-engine/pkg/immutable"
)

// dynamicWalk prepares the type of every value a payload holds behind an interface, before msgpack
// encodes the payload. msgpack picks a codec by a value's concrete type, and registerTypes reaches
// only the types a payload declares, so without this a map in an `any` field would encode in Go's
// random map order. msgpack.Register cannot target an interface type itself: it takes the type of a
// value, and no value has an interface as its type.
//
// It follows a walkPlan, so it reads only where an interface can be, and only fields and types
// msgpack encodes through its default codecs. That is still more than msgpack may read: it can omit
// a field through omitempty and IsZero, drop one shadowed by an inline embed, or encode a type
// through a codec registered with msgpack.Register. A cycle or shared value there would make an
// unguarded walk loop or repeat itself, so the walk visits each pointer, map and slice once.
type dynamicWalk struct {
	// few records the first pointers, maps and slices walked, and many the rest, so most payloads
	// never allocate a map to find cycles in.
	few  [8]visit
	nFew int
	many map[visit]bool

	// last and lastPlan cache the most recent type found behind an interface, which saves a
	// prepare lookup per element in a run of values of one type, such as a []any of ints.
	last     reflect.Type
	lastPlan *walkPlan
}

// visit identifies a pointer, map or slice by its type, address and, for a slice, its length. The
// type tells apart a pointer to a struct from a pointer to its first field.
type visit struct {
	t reflect.Type
	p uintptr
	n int
}

// value walks v, a value of the type p was planned for.
func (w *dynamicWalk) value(v reflect.Value, p *walkPlan) {
	switch v.Kind() { //nolint:exhaustive // A plan exists only for these kinds.
	case reflect.Interface:
		if !v.IsNil() {
			w.dynamic(v.Elem())
		}
	case reflect.Pointer:
		if w.first(v, 0) {
			w.value(v.Elem(), p.elem)
		}
	case reflect.Slice:
		if w.first(v, v.Len()) {
			w.elems(v, p.elem)
		}
	case reflect.Array:
		w.elems(v, p.elem)
	case reflect.Map:
		if w.first(v, 0) {
			w.entries(v, p)
		}
	case reflect.Struct:
		for _, f := range p.fields {
			w.value(v.Field(f.index), f.plan)
		}
	}
}

// dynamic prepares the type of v, a value found behind an interface, and walks v if it can hold an
// interface itself.
func (w *dynamicWalk) dynamic(v reflect.Value) {
	if t := v.Type(); t != w.last {
		w.last, w.lastPlan = t, prepare(t)
	}

	if plan := w.lastPlan; plan != nil {
		w.value(v, plan)
	}
}

// first reports whether the pointer, map or slice v is non-nil and not yet walked, and records it.
func (w *dynamicWalk) first(v reflect.Value, n int) bool {
	if v.IsNil() {
		return false
	}

	at := visit{t: v.Type(), p: v.Pointer(), n: n}
	if slices.Contains(w.few[:w.nFew], at) || w.many[at] {
		return false
	}

	switch {
	case w.nFew < len(w.few):
		w.few[w.nFew] = at
		w.nFew++
	case w.many == nil:
		w.many = map[visit]bool{at: true}
	default:
		w.many[at] = true
	}

	return true
}

func (w *dynamicWalk) elems(v reflect.Value, elem *walkPlan) {
	for i := range v.Len() {
		w.value(v.Index(i), elem)
	}
}

func (w *dynamicWalk) entries(v reflect.Value, p *walkPlan) {
	for iter := v.MapRange(); iter.Next(); {
		if p.key != nil {
			w.value(iter.Key(), p.key)
		}

		if p.elem != nil {
			w.value(iter.Value(), p.elem)
		}
	}
}

// walkPlan says where a value of one type can hold an interface. A nil *walkPlan means nowhere, and
// the walk skips the value. An interface type's plan is empty, since its contents are found at run
// time.
type walkPlan struct {
	elem   *walkPlan   // a pointer's, slice's or array's element, or a map's value
	key    *walkPlan   // a map's key
	fields []fieldPlan // a struct's fields
}

type fieldPlan struct {
	index int
	plan  *walkPlan
}

// planWalk returns the walkPlan for t, or nil when no value of type t can hold an interface where
// msgpack would encode it.
func planWalk(t reflect.Type) *walkPlan {
	if t == nil { // a nil Serializable
		return nil
	}

	pl := planner{holds: make(map[reflect.Type]bool), plans: make(map[reflect.Type]*walkPlan)}
	pl.reach(t)
	pl.markHolders()

	return pl.plan(t)
}

// planner builds the walkPlans for one root type.
type planner struct {
	reached []reflect.Type
	holds   map[reflect.Type]bool // whether a reached type can hold an interface
	plans   map[reflect.Type]*walkPlan
}

// reach records every type the walk can reach from t, marking interfaces as holders.
func (pl *planner) reach(t reflect.Type) {
	if _, ok := pl.holds[t]; ok {
		return
	}

	pl.holds[t] = t.Kind() == reflect.Interface && !opaque(t)
	pl.reached = append(pl.reached, t)

	for _, next := range walkedTypes(t) {
		pl.reach(next)
	}
}

// markHolders marks every reached type that reaches an interface, repeating until no mark changes.
// Marking during one depth-first pass would miss some recursive types.
func (pl *planner) markHolders() {
	holds := func(t reflect.Type) bool { return pl.holds[t] }

	for changed := true; changed; {
		changed = false

		for _, t := range pl.reached {
			if !pl.holds[t] && slices.ContainsFunc(walkedTypes(t), holds) {
				pl.holds[t], changed = true, true
			}
		}
	}
}

func (pl *planner) plan(t reflect.Type) *walkPlan {
	if !pl.holds[t] {
		return nil
	}

	if p, ok := pl.plans[t]; ok {
		return p
	}

	p := &walkPlan{}
	pl.plans[t] = p // before recursing, so a recursive type's plan refers to itself

	switch t.Kind() { //nolint:exhaustive // Other kinds hold no interface.
	case reflect.Pointer, reflect.Slice, reflect.Array:
		p.elem = pl.plan(t.Elem())
	case reflect.Map:
		p.key, p.elem = pl.plan(t.Key()), pl.plan(t.Elem())
	case reflect.Struct:
		for _, i := range walkedFields(t) {
			if fp := pl.plan(t.Field(i).Type); fp != nil {
				p.fields = append(p.fields, fieldPlan{index: i, plan: fp})
			}
		}
	}

	return p
}

// walkedTypes returns the types the walk reads inside a t value. It reads nothing inside a type that
// encodes itself, since msgpack calls that type's method instead of reading its contents. A map
// such a method forwards from behind an interface therefore still encodes in random order, as it
// did before the walk existed.
func walkedTypes(t reflect.Type) []reflect.Type {
	if opaque(t) {
		return nil
	}

	switch t.Kind() { //nolint:exhaustive // Other kinds hold no other values.
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return []reflect.Type{t.Elem()}
	case reflect.Map:
		return []reflect.Type{t.Key(), t.Elem()}
	case reflect.Struct:
		var types []reflect.Type
		for _, i := range walkedFields(t) {
			types = append(types, t.Field(i).Type)
		}

		return types
	}

	return nil
}

// opaque reports whether msgpack encodes t through a method of t or *t, other than the containers
// in package immutable and pointers to them, whose storage the walk reads (see walkedFields).
func opaque(t reflect.Type) bool {
	return !inImmutable(t) && (EncodesItself(t) || EncodesItself(reflect.PointerTo(t)))
}

// inImmutable reports whether t, or the type t points to, is declared in package immutable.
func inImmutable(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	return t.PkgPath() == reflect.TypeFor[immutable.Slice[int]]().PkgPath()
}

// walkedFields returns the indices of the struct t's fields that the walk reads: those msgpack
// encodes, exported or embedded and not tagged "-". Other fields may be guarded by a lock the walk
// does not hold, so reading them could race. The containers in package immutable are the exception:
// they encode items they keep in unexported fields, and their storage is never written once shared.
func walkedFields(t reflect.Type) []int {
	all := inImmutable(t)

	var fields []int

	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("msgpack"), ",")

		if all || ((f.IsExported() || f.Anonymous) && name != "-") {
			fields = append(fields, i)
		}
	}

	return fields
}
