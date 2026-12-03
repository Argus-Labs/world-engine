package cardinal

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"sync"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/rotisserie/eris"
)

// typeHasMutableRefs reports whether t contains any exported mutable reference type (plain slice,
// map, or pointer) that could alias backing storage across component instances.
// Persistent immutable.Slice / immutable.Map and known value types like [time.Time] are excluded
// because sharing them does not cause post-restore divergence.
func typeHasMutableRefs(t reflect.Type) bool {
	return walkTypeMutableRefs(t, map[reflect.Type]bool{})
}

func walkTypeMutableRefs(t reflect.Type, seen map[reflect.Type]bool) bool {
	if knownValueType(t) || seen[t] {
		return false
	}

	if _, ok := immutable.SliceElem(t); ok {
		return false
	}

	if _, _, ok := immutable.MapTypes(t); ok {
		return false
	}

	seen[t] = true

	switch t.Kind() { //nolint:exhaustive // Only composite kinds can hold mutable references.
	case reflect.Slice, reflect.Map, reflect.Pointer:
		return true
	case reflect.Array:
		return walkTypeMutableRefs(t.Elem(), seen)
	case reflect.Struct:
		for _, f := range storedFields(t) {
			if walkTypeMutableRefs(f.Type, seen) {
				return true
			}
		}
	}

	return false
}

type aliasOwner struct {
	eid  EntityID
	comp string
	path string
}

func (a aliasOwner) String() string {
	if a.path == "" {
		return fmt.Sprintf("entity %s (%s)", a.eid, a.comp)
	}

	return fmt.Sprintf("entity %s (%s.%s)", a.eid, a.comp, a.path)
}

type aliasTracker struct {
	slices []sliceSpan
	maps   map[uintptr]aliasOwner
	ptrs   map[uintptr]aliasOwner
}

// sliceSpan is the memory a slice can reach: its backing array from its first element through its
// capacity, since an append within capacity writes there too.
type sliceSpan struct {
	start, end uintptr
	owner      aliasOwner
}

func newAliasTracker() *aliasTracker {
	return &aliasTracker{
		maps: make(map[uintptr]aliasOwner),
		ptrs: make(map[uintptr]aliasOwner),
	}
}

// checkSlices reports two scanned slices whose spans overlap, such as s[0:3] and s[1:4], or s[:2]
// and s[2:] while the first can still append into the second. Call it after scanning every value.
func (tr *aliasTracker) checkSlices() error {
	slices.SortFunc(tr.slices, func(a, b sliceSpan) int { return cmp.Compare(a.start, b.start) })

	for i := 1; i < len(tr.slices); i++ {
		prev, cur := tr.slices[i-1], tr.slices[i]
		if cur.start < prev.end {
			return eris.Errorf(
				"cardinal: shared slice backing array between %s and %s; "+
					"clone slices before attaching to another entity so snapshot restore cannot diverge",
				prev.owner, cur.owner,
			)
		}

		if prev.end > cur.end {
			tr.slices[i].end = prev.end // keep the widest span so far for the next comparison
			tr.slices[i].owner = prev.owner
		}
	}

	return nil
}

func (tr *aliasTracker) scanValue(v reflect.Value, eid EntityID, comp, path string) error {
	t := v.Type()
	if knownValueType(t) {
		return nil
	}

	if _, ok := immutable.SliceElem(t); ok {
		return nil
	}

	if _, _, ok := immutable.MapTypes(t); ok {
		return nil
	}

	switch t.Kind() { //nolint:exhaustive // Only composite and reference kinds can alias.
	case reflect.Slice:
		return tr.scanSlice(v, eid, comp, path)
	case reflect.Map:
		return tr.scanMap(v, eid, comp, path)
	case reflect.Pointer:
		return tr.scanPointer(v, eid, comp, path)
	case reflect.Array:
		return tr.scanArray(v, eid, comp, path)
	case reflect.Struct:
		return tr.scanStruct(v, eid, comp, path)
	}

	return nil
}

func (tr *aliasTracker) scanArray(v reflect.Value, eid EntityID, comp, path string) error {
	if !typeHasMutableRefs(v.Type().Elem()) {
		return nil
	}

	for i := range v.Len() {
		if err := tr.scanValue(v.Index(i), eid, comp, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}

	return nil
}

func (tr *aliasTracker) scanStruct(v reflect.Value, eid EntityID, comp, path string) error {
	for _, f := range storedFields(v.Type()) {
		childPath := f.Name
		if path != "" {
			childPath = path + "." + f.Name
		}

		if err := tr.scanValue(v.FieldByIndex(f.Index), eid, comp, childPath); err != nil {
			return err
		}
	}

	return nil
}

func (tr *aliasTracker) scanSlice(v reflect.Value, eid EntityID, comp, path string) error {
	if v.IsNil() {
		return nil
	}

	elemSize := v.Type().Elem().Size()
	if v.Cap() > 0 && elemSize > 0 {
		start := v.Pointer()
		tr.slices = append(tr.slices, sliceSpan{
			start: start,
			end:   start + uintptr(v.Cap())*elemSize,
			owner: aliasOwner{eid: eid, comp: comp, path: path},
		})
	}

	if !typeHasMutableRefs(v.Type().Elem()) {
		return nil
	}

	for i := range v.Len() {
		if err := tr.scanValue(v.Index(i), eid, comp, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}

	return nil
}

func (tr *aliasTracker) scanMap(v reflect.Value, eid EntityID, comp, path string) error {
	if v.IsNil() {
		return nil
	}

	ptr := v.Pointer()
	cur := aliasOwner{eid: eid, comp: comp, path: path}

	if prev, exists := tr.maps[ptr]; exists {
		return eris.Errorf(
			"cardinal: shared map between %s and %s; "+
				"clone maps before attaching to another entity so snapshot restore cannot diverge",
			prev, cur,
		)
	}

	tr.maps[ptr] = cur

	if !typeHasMutableRefs(v.Type().Elem()) {
		return nil
	}

	iter := v.MapRange()
	for iter.Next() {
		childPath := fmt.Sprintf("%s[%v]", path, iter.Key())
		if err := tr.scanValue(iter.Value(), eid, comp, childPath); err != nil {
			return err
		}
	}

	return nil
}

func (tr *aliasTracker) scanPointer(v reflect.Value, eid EntityID, comp, path string) error {
	if v.IsNil() {
		return nil
	}

	elem := v.Elem()
	if elem.Type().Size() > 0 {
		ptr := v.Pointer()
		cur := aliasOwner{eid: eid, comp: comp, path: path}

		if prev, exists := tr.ptrs[ptr]; exists {
			return eris.Errorf(
				"cardinal: shared pointer between %s and %s; "+
					"do not share pointers across components so snapshot restore cannot diverge",
				prev, cur,
			)
		}

		tr.ptrs[ptr] = cur
	}

	return tr.scanValue(elem, eid, comp, path)
}

// cloneFunc replaces, in an addressable value, every mutable reference the alias check scans with a
// copy: plain slice backing arrays, maps, and pointers, at any depth.
type cloneFunc func(v reflect.Value)

//nolint:gochecknoglobals // A type's cloner depends only on the type, so it is built once per process.
var cloners sync.Map // reflect.Type to cloneFunc

// cloneRefs gives the addressable value v its own copy of every mutable reference the alias check
// scans, so it shares none with the value it was copied from. It copies the same stored fields a
// snapshot does; a type with its own codec, an immutable.Slice or immutable.Map, and a field tagged
// `msgpack:"-"` are left as they are.
func cloneRefs(v reflect.Value) {
	f, ok := cloners.Load(v.Type())
	if !ok {
		f, _ = cloners.LoadOrStore(v.Type(), buildCloner(v.Type(), map[reflect.Type]*cloneFunc{}))
	}

	if clone, _ := f.(cloneFunc); clone != nil {
		clone(v)
	}
}

// buildCloner returns the cloneFunc for t, or nil if t holds no mutable reference. building holds
// the types whose cloner is being built, so a recursive type refers back to its own.
func buildCloner(t reflect.Type, building map[reflect.Type]*cloneFunc) cloneFunc {
	if !typeHasMutableRefs(t) {
		return nil
	}

	if slot, ok := building[t]; ok {
		return func(v reflect.Value) { (*slot)(v) }
	}

	slot := new(cloneFunc)
	building[t] = slot

	switch t.Kind() { //nolint:exhaustive // typeHasMutableRefs is true only for these kinds.
	case reflect.Slice:
		*slot = sliceCloner(t, buildCloner(t.Elem(), building))
	case reflect.Map:
		*slot = mapCloner(t, buildCloner(t.Elem(), building))
	case reflect.Pointer:
		*slot = pointerCloner(t, buildCloner(t.Elem(), building))
	case reflect.Array:
		elem := buildCloner(t.Elem(), building)
		*slot = func(v reflect.Value) {
			for i := range v.Len() {
				elem(v.Index(i))
			}
		}
	case reflect.Struct:
		*slot = structCloner(t, building)
	}

	return *slot
}

// sliceCloner copies a non-nil slice to a new backing array of its length, then clones each element.
func sliceCloner(t reflect.Type, elem cloneFunc) cloneFunc {
	return func(v reflect.Value) {
		if v.IsNil() {
			return
		}

		c := reflect.MakeSlice(t, v.Len(), v.Len())
		reflect.Copy(c, v)

		if elem != nil {
			for i := range c.Len() {
				elem(c.Index(i))
			}
		}

		v.Set(c)
	}
}

// mapCloner copies a non-nil map entry by entry, cloning each value.
func mapCloner(t reflect.Type, elem cloneFunc) cloneFunc {
	return func(v reflect.Value) {
		if v.IsNil() {
			return
		}

		c := reflect.MakeMapWithSize(t, v.Len())
		key, val := reflect.New(t.Key()).Elem(), reflect.New(t.Elem()).Elem()

		var iter reflect.MapIter

		for iter.Reset(v); iter.Next(); {
			key.SetIterKey(&iter)
			val.SetIterValue(&iter)

			if elem != nil {
				elem(val)
			}

			c.SetMapIndex(key, val)
		}

		v.Set(c)
	}
}

// pointerCloner points a non-nil pointer at a new copy of its element, then clones that copy.
func pointerCloner(t reflect.Type, elem cloneFunc) cloneFunc {
	return func(v reflect.Value) {
		if v.IsNil() {
			return
		}

		p := reflect.New(t.Elem())
		p.Elem().Set(v.Elem())

		if elem != nil {
			elem(p.Elem())
		}

		v.Set(p)
	}
}

// structCloner clones each stored field of struct t that holds a mutable reference.
func structCloner(t reflect.Type, building map[reflect.Type]*cloneFunc) cloneFunc {
	type fieldCloner struct {
		index int
		clone cloneFunc
	}

	var fields []fieldCloner

	for _, f := range storedFields(t) {
		if clone := buildCloner(f.Type, building); clone != nil {
			fields = append(fields, fieldCloner{index: f.Index[0], clone: clone})
		}
	}

	return func(v reflect.Value) {
		for _, f := range fields {
			f.clone(v.Field(f.index))
		}
	}
}
