package cardinal

import (
	"fmt"
	"reflect"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/immutable"
)

// A typePlan compares and hashes values of one value-closed type, bit for bit, without reflection
// or allocation at run time. It is built once per type at registration by walking the type, and
// then executed over raw memory.
//
// "Bit for bit" means what the wire would carry: scalars by their bytes (floats by their bits, so
// NaN equals the same NaN and +0 differs from -0), strings by their bytes, Lists by their elements
// in order and Maps by their entries in key order. Padding is never read.
type typePlan struct {
	size uintptr
	// flat is set when the whole value is one run of scalar bytes with no padding.
	flat bool
	// pointers is set when the value holds a string, List or Map, so a stale copy pins memory.
	pointers bool
	ops      []planOp
}

type opKind uint8

const (
	opMem opKind = iota // size bytes of scalars
	opString
	opList
	opMap
	opArray // n elements of size bytes each, compared with elem
)

type planOp struct {
	kind opKind
	off  uintptr
	size uintptr
	n    int
	elem *typePlan // List element, Map value, array element
	key  *typePlan // Map key
	list *listLayout
	dict *mapLayout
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
		return nil, err
	}

	switch len(p.ops) {
	case 0:
		p.flat = true
	case 1:
		p.flat = p.ops[0].kind == opMem && p.ops[0].off == 0 && p.ops[0].size == p.size
	}

	return p, nil
}

// collect appends the ops for a value of type t at offset off.
func (b *planBuilder) collect(p *typePlan, t reflect.Type, off uintptr) error {
	switch t.Kind() { //nolint:exhaustive // every other kind fails checkValueClosed first
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		p.addMem(off, t.Size())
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
	p.pointers = p.pointers || elem.pointers

	return nil
}

func (b *planBuilder) collectStruct(p *typePlan, t reflect.Type, off uintptr) error {
	if elemType, ok := immutable.SliceElem(t); ok {
		return b.collectList(p, t, elemType, off)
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

func (b *planBuilder) collectList(p *typePlan, t, elemType reflect.Type, off uintptr) error {
	layout, err := listLayoutOf(t, elemType)
	if err != nil {
		return err
	}

	elem, err := b.plan(elemType)
	if err != nil {
		return err
	}

	p.ops = append(p.ops, planOp{kind: opList, off: off, elem: elem, list: layout})
	p.pointers = true

	return nil
}

func (b *planBuilder) collectMap(p *typePlan, t, keyType, valueType reflect.Type, off uintptr) error {
	layout, err := mapLayoutOf(t, keyType, valueType)
	if err != nil {
		return err
	}

	key, err := b.plan(keyType)
	if err != nil {
		return err
	}

	value, err := b.plan(valueType)
	if err != nil {
		return err
	}

	p.ops = append(p.ops, planOp{kind: opMap, off: off, key: key, elem: value, dict: layout})
	p.pointers = true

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

// equal reports whether the values at a and b are the same, bit for bit.
func (p *typePlan) equal(a, b unsafe.Pointer) bool {
	if p.flat {
		return memEqual(a, b, p.size)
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
	case opString:
		return *(*string)(a) == *(*string)(b)
	case opList:
		return op.list.equal(a, b, op.elem)
	case opMap:
		return op.dict.equal(a, b, op.key, op.elem)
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
	case opString:
		return hashString(h, *(*string)(v))
	case opList:
		return op.list.hash(h, v, op.elem)
	case opMap:
		return op.dict.hash(h, v, op.key, op.elem)
	case opArray:
		for i := range op.n {
			h = op.elem.hash(h, unsafe.Add(v, uintptr(i)*op.size))
		}
	}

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
