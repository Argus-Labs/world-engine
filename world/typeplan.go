package world

import (
	"fmt"
	"reflect"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/immutable"
)

// A typePlan compares and hashes values of one value-closed type by what the wire would carry,
// without reflection or allocation at run time. It is built once per type at registration by
// walking the type, and then executed over raw memory.
//
// What the wire carries: scalars by their bytes, strings by their bytes, Lists by their elements in
// order and Maps by their entries in key order. Floats go by their bits, so +0 differs from -0,
// with one exception: every NaN is the same value. The encoder writes one canonical NaN, and the
// bits of a NaN an operation produces differ between amd64 and arm64, so two values that differ
// only in which NaN they hold must compare equal and hash alike. Padding never decides anything.
type typePlan struct {
	size uintptr
	// flat is set when the whole value is one run of scalar bytes with no padding.
	flat bool
	// pointers is set when the value holds a string, List or Map, so a stale copy pins memory.
	pointers bool
	// done is set once plan has finished walking all fields of this type.
	done bool
	ops  []planOp
}

type opKind uint8

const (
	opMem     opKind = iota // size bytes of scalars
	opFloat32               // one float32
	opFloat64               // one float64
	opString
	opList
	opMap
	opArray // n elements of size bytes each, compared with elem
)

type planOp struct {
	kind opKind
	off  uintptr
	// size is the run's bytes for opMem, one element's for opArray, one stored entry's for opMap.
	size uintptr
	n    int
	elem *typePlan // List element, Map value, array element
	key  *typePlan // Map key, at the start of a stored entry
	// valueOff is where a Map's value sits in a stored entry.
	valueOff uintptr
}

// planBuilder builds and shares plans. A List may hold the type that holds it, so a plan is
// entered in the cache before its fields are walked.
type planBuilder struct {
	plans map[reflect.Type]*typePlan
}

func newPlanBuilder() *planBuilder {
	return &planBuilder{plans: make(map[reflect.Type]*typePlan)}
}

// plan returns the plan for t, which must already have passed checkValueClosed.
func (b *planBuilder) plan(t reflect.Type) (*typePlan, error) {
	if p, ok := b.plans[t]; ok {
		return p, nil
	}

	p := &typePlan{size: t.Size()}
	b.plans[t] = p

	if err := b.collect(p, t, 0); err != nil {
		delete(b.plans, t)
		return nil, err
	}

	switch len(p.ops) {
	case 0:
		p.flat = true
	case 1:
		p.flat = p.ops[0].kind == opMem && p.ops[0].off == 0 && p.ops[0].size == p.size
	}

	p.done = true

	return p, nil
}

// collect appends the ops for a value of type t at offset off.
func (b *planBuilder) collect(p *typePlan, t reflect.Type, off uintptr) error {
	switch t.Kind() { //nolint:exhaustive // every other kind fails checkValueClosed first
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		p.addMem(off, t.Size())
		return nil
	case reflect.Float32:
		p.ops = append(p.ops, planOp{kind: opFloat32, off: off})
		return nil
	case reflect.Float64:
		p.ops = append(p.ops, planOp{kind: opFloat64, off: off})
		return nil
	case reflect.String:
		p.ops = append(p.ops, planOp{kind: opString, off: off})
		p.pointers = true

		return nil
	case reflect.Array:
		return b.collectArray(p, t, off)
	case reflect.Struct:
		return b.collectStruct(p, t, off)
	default:
		return fmt.Errorf("%w: %s cannot be compared", ErrInvalidType, t.String())
	}
}

func (b *planBuilder) collectArray(p *typePlan, t reflect.Type, off uintptr) error {
	if t.Size() == 0 {
		return nil
	}

	elem, err := b.plan(t.Elem())
	if err != nil {
		return err
	}

	if elem.flat {
		p.addMem(off, t.Size())
		return nil
	}

	p.ops = append(p.ops, planOp{kind: opArray, off: off, size: t.Elem().Size(), n: t.Len(), elem: elem})
	// An unfinished elem means t is part of a recursive cycle; in value-closed Go types every
	// recursive cycle must pass through a List or Map, which holds pointers.
	p.pointers = p.pointers || elem.pointers || !elem.done

	return nil
}

func (b *planBuilder) collectStruct(p *typePlan, t reflect.Type, off uintptr) error {
	if elemType, ok := immutable.SliceElem(t); ok {
		return b.collectList(p, elemType, off)
	}

	if keyType, valueType, ok := immutable.MapTypes(t); ok {
		return b.collectMap(p, t, keyType, valueType, off)
	}

	for f := range t.Fields() {
		if f.Name == "_" {
			continue
		}

		if err := b.collect(p, f.Type, off+f.Offset); err != nil {
			return err
		}
	}

	return nil
}

func (b *planBuilder) collectList(p *typePlan, elemType reflect.Type, off uintptr) error {
	p.pointers = true

	elem, err := b.plan(elemType)
	if err != nil {
		return err
	}

	p.ops = append(p.ops, planOp{kind: opList, off: off, elem: elem})

	return nil
}

func (b *planBuilder) collectMap(p *typePlan, t, keyType, valueType reflect.Type, off uintptr) error {
	entrySize, valueOff, ok := immutable.MapEntryLayout(t)
	if !ok {
		return fmt.Errorf("%w: %s is not a Map", ErrInvalidType, t.String())
	}

	p.pointers = true

	key, err := b.plan(keyType)
	if err != nil {
		return err
	}

	value, err := b.plan(valueType)
	if err != nil {
		return err
	}

	p.ops = append(p.ops, planOp{kind: opMap, off: off, size: entrySize, key: key, elem: value, valueOff: valueOff})

	return nil
}

// addMem records size scalar bytes at off, extending the previous run when they touch.
func (p *typePlan) addMem(off, size uintptr) {
	if size == 0 {
		return
	}

	if n := len(p.ops); n > 0 {
		if last := &p.ops[n-1]; last.kind == opMem && last.off+last.size == off {
			last.size += size
			return
		}
	}

	p.ops = append(p.ops, planOp{kind: opMem, off: off, size: size})
}

// equal reports whether the values at a and b are the same.
func (p *typePlan) equal(a, b unsafe.Pointer) bool {
	// The same bytes are the same value, whatever the type holds: this settles the common case, a
	// row that was written and not changed, in one pass. Different bytes settle it only for a type
	// that is nothing but scalar bytes; otherwise they may be padding, a NaN, or other storage with
	// the same contents.
	if memEqual(a, b, p.size) {
		return true
	}

	if p.flat {
		return false
	}

	for i := range p.ops {
		op := &p.ops[i]
		if !op.equal(unsafe.Add(a, op.off), unsafe.Add(b, op.off)) {
			return false
		}
	}

	return true
}

func (op *planOp) equal(a, b unsafe.Pointer) bool {
	switch op.kind {
	case opMem:
		return memEqual(a, b, op.size)
	case opFloat32:
		x, y := *(*uint32)(a), *(*uint32)(b)
		return x == y || (isNaN32(x) && isNaN32(y))
	case opFloat64:
		x, y := *(*uint64)(a), *(*uint64)(b)
		return x == y || (isNaN64(x) && isNaN64(y))
	case opString:
		return *(*string)(a) == *(*string)(b)
	case opList:
		return listEqual(a, b, op.elem)
	case opMap:
		return op.mapEqual(a, b)
	case opArray:
		for i := range op.n {
			at := uintptr(i) * op.size
			if !op.elem.equal(unsafe.Add(a, at), unsafe.Add(b, at)) {
				return false
			}
		}
	}

	return true
}

// hash absorbs the value at v into h.
func (p *typePlan) hash(h uint64, v unsafe.Pointer) uint64 {
	if p.flat {
		return hashBytes(h, v, p.size)
	}

	for i := range p.ops {
		op := &p.ops[i]
		h = op.hash(h, unsafe.Add(v, op.off))
	}

	return h
}

func (op *planOp) hash(h uint64, v unsafe.Pointer) uint64 {
	switch op.kind {
	case opMem:
		return hashBytes(h, v, op.size)
	case opFloat32:
		x := *(*uint32)(v)
		if isNaN32(x) {
			x = canonicalNaN32
		}

		return mix(h, uint64(x))
	case opFloat64:
		x := *(*uint64)(v)
		if isNaN64(x) {
			x = canonicalNaN64
		}

		return mix(h, x)
	case opString:
		return hashString(h, *(*string)(v))
	case opList:
		return listHash(h, v, op.elem)
	case opMap:
		return op.mapHash(h, v)
	case opArray:
		for i := range op.n {
			h = op.elem.hash(h, unsafe.Add(v, uintptr(i)*op.size))
		}
	}

	return h
}

// The NaN every NaN is hashed as: the quiet NaN with no payload and the sign bit clear, which is
// what the wire encoder writes.
const (
	canonicalNaN32 uint32 = 0x7fc00000
	canonicalNaN64 uint64 = 0x7ff8000000000000
)

// isNaN32 and isNaN64 report whether the bits are a NaN: all exponent bits set, and a mantissa
// that is not zero.
func isNaN32(x uint32) bool { return x&0x7f800000 == 0x7f800000 && x&0x007fffff != 0 }

func isNaN64(x uint64) bool {
	return x&0x7ff0000000000000 == 0x7ff0000000000000 && x&0x000fffffffffffff != 0
}

// The four functions below walk a List or a Map through pkg/immutable's untyped walkers, which hand
// back runs of elements. Their closures capture only locals and are not kept, so they stay on the
// stack: comparing and hashing allocate nothing.

// listEqual compares two Lists element by element. Storage both share is equal without a look.
func listEqual(a, b unsafe.Pointer, elem *typePlan) bool {
	return immutable.WalkSlicePair(a, b, func(runA, runB unsafe.Pointer, n int) bool {
		return equalItems(runA, runB, n, elem)
	})
}

// listHash absorbs a List's length and its elements in order. Where a run of elements ends depends
// only on the List's length, so equal Lists hash alike.
func listHash(h uint64, v unsafe.Pointer, elem *typePlan) uint64 {
	h = mix(h, uint64(immutable.SliceLenAt(v))) //nolint:gosec // G115: a length is non-negative.

	immutable.WalkSlice(v, func(run unsafe.Pointer, n int) bool {
		h = hashItems(h, run, n, elem)
		return true
	})

	return h
}

// mapEqual compares two Maps entry by entry. Where a Map cuts its entries into runs depends only
// on its keys (and a per-process seed), so two Maps with the same keys are laid out alike, and a
// difference in layout is a difference in keys.
func (op *planOp) mapEqual(a, b unsafe.Pointer) bool {
	return immutable.WalkMapPair(a, b, func(runA, runB unsafe.Pointer, n int) bool {
		for i := range n {
			at := uintptr(i) * op.size
			entryA, entryB := unsafe.Add(runA, at), unsafe.Add(runB, at)

			if !op.key.equal(entryA, entryB) ||
				!op.elem.equal(unsafe.Add(entryA, op.valueOff), unsafe.Add(entryB, op.valueOff)) {
				return false
			}
		}

		return true
	})
}

// mapHash absorbs a Map's size and its entries in key order. It absorbs entries one by one and
// nothing about the runs that hold them: run boundaries follow a seed drawn per process, and the
// digest must be the same in every process.
func (op *planOp) mapHash(h uint64, v unsafe.Pointer) uint64 {
	h = mix(h, uint64(immutable.MapLenAt(v))) //nolint:gosec // G115: a size is non-negative.

	immutable.WalkMap(v, func(run unsafe.Pointer, n int) bool {
		for i := range n {
			entry := unsafe.Add(run, uintptr(i)*op.size)
			h = op.key.hash(h, entry)
			h = op.elem.hash(h, unsafe.Add(entry, op.valueOff))
		}

		return true
	})

	return h
}

// equalItems compares two runs of n elements each.
func equalItems(a, b unsafe.Pointer, n int, elem *typePlan) bool {
	if n == 0 || a == b || elem.size == 0 {
		return true
	}

	if elem.flat {
		return memEqual(a, b, uintptr(n)*elem.size)
	}

	for i := range n {
		at := uintptr(i) * elem.size
		if !elem.equal(unsafe.Add(a, at), unsafe.Add(b, at)) {
			return false
		}
	}

	return true
}

// hashItems absorbs a run of n elements.
func hashItems(h uint64, data unsafe.Pointer, n int, elem *typePlan) uint64 {
	if n == 0 || elem.size == 0 {
		return h
	}

	if elem.flat {
		return hashBytes(h, data, uintptr(n)*elem.size)
	}

	for i := range n {
		h = elem.hash(h, unsafe.Add(data, uintptr(i)*elem.size))
	}

	return h
}
