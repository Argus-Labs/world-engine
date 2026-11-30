package cardinal

import (
	"fmt"
	"reflect"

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
	slices map[uintptr]aliasOwner
	maps   map[uintptr]aliasOwner
	ptrs   map[uintptr]aliasOwner
}

func newAliasTracker() *aliasTracker {
	return &aliasTracker{
		slices: make(map[uintptr]aliasOwner),
		maps:   make(map[uintptr]aliasOwner),
		ptrs:   make(map[uintptr]aliasOwner),
	}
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
	t := v.Type()

	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}

		childPath := f.Name
		if path != "" {
			childPath = path + "." + f.Name
		}

		if err := tr.scanValue(v.Field(i), eid, comp, childPath); err != nil {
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
		ptr := v.Pointer()
		cur := aliasOwner{eid: eid, comp: comp, path: path}

		if prev, exists := tr.slices[ptr]; exists {
			return eris.Errorf(
				"cardinal: shared slice backing array between %s and %s; "+
					"clone slices before attaching to another entity so snapshot restore cannot diverge",
				prev, cur,
			)
		}

		tr.slices[ptr] = cur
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
		childPath := fmt.Sprintf("%s[%v]", path, iter.Key().Interface())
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
