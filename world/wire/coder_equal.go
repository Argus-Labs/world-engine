package wire

import (
	"reflect"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/world"
)

// equal reports whether the values at a and b are the same, the way the core compares rows: bit
// for bit, with one exception for floats. Scalars are compared by their bytes, strings by their
// bytes, lists element by element, maps entry by entry, and padding is never read. A float is
// compared by its bits, so +0 differs from -0, except that every NaN is the same value. Two
// values are equal exactly when they encode to the same bytes.
func (c *coder) equal(a, b unsafe.Pointer) bool {
	switch c.kind {
	case coderFloat32:
		return EqualFloat32(*(*float32)(a), *(*float32)(b))
	case coderFloat64:
		return EqualFloat64(*(*float64)(a), *(*float64)(b))
	case coderBool, coderSint, coderUint, coderEntity, coderFixed:
		return memEqual(a, b, c.size)
	case coderByteArray:
		return memEqual(a, b, uintptr(c.n))
	case coderString:
		return *(*string)(a) == *(*string)(b)
	case coderByteList:
		return immutable.Equal(*(*world.List[byte])(a), *(*world.List[byte])(b))
	case coderStruct:
		for i := range c.fields {
			f := &c.fields[i]
			if !f.c.equal(unsafe.Add(a, f.off), unsafe.Add(b, f.off)) {
				return false
			}
		}

		return true
	case coderArray:
		for i := range c.n {
			at := uintptr(i) * c.elem.size
			if !c.elem.equal(unsafe.Add(a, at), unsafe.Add(b, at)) {
				return false
			}
		}

		return true
	case coderList:
		return c.equalLists(a, b)
	case coderMap:
		return c.equalMaps(a, b)
	}

	return false
}

func memEqual(a, b unsafe.Pointer, n uintptr) bool {
	return unsafe.String((*byte)(a), int(n)) == unsafe.String((*byte)(b), int(n))
}

func (c *coder) equalLists(a, b unsafe.Pointer) bool {
	listA, listB := reflect.NewAt(c.typ, a).Elem(), reflect.NewAt(c.typ, b).Elem()

	n := listA.MethodByName(methodLen).Call(nil)[0].Int()
	if n != listB.MethodByName(methodLen).Call(nil)[0].Int() {
		return false
	}

	atA, atB := listA.MethodByName(methodAt), listB.MethodByName(methodAt)
	tmpA, tmpB := c.elem.scratch(), c.elem.scratch()
	index := reflect.New(reflect.TypeFor[int]()).Elem()
	args := []reflect.Value{index}

	for i := range n {
		index.SetInt(i)
		tmpA.Elem().Set(atA.Call(args)[0])
		tmpB.Elem().Set(atB.Call(args)[0])

		if !c.elem.equal(tmpA.UnsafePointer(), tmpB.UnsafePointer()) {
			return false
		}
	}

	return true
}

func (c *coder) equalMaps(a, b unsafe.Pointer) bool {
	mapA, mapB := reflect.NewAt(c.typ, a).Elem(), reflect.NewAt(c.typ, b).Elem()

	if mapA.MethodByName(methodLen).Call(nil)[0].Int() != mapB.MethodByName(methodLen).Call(nil)[0].Int() {
		return false
	}

	get := mapB.MethodByName(methodGet)
	tmpA, tmpB := c.elem.scratch(), c.elem.scratch()
	keyArg := make([]reflect.Value, 1)

	// The maps are the same size, so they are equal when every entry of one is in the other.
	for k, v := range mapA.MethodByName(methodAll).Call(nil)[0].Seq2() {
		keyArg[0] = k

		found := get.Call(keyArg)
		if !found[1].Bool() {
			return false
		}

		tmpA.Elem().Set(v)
		tmpB.Elem().Set(found[0])

		if !c.elem.equal(tmpA.UnsafePointer(), tmpB.UnsafePointer()) {
			return false
		}
	}

	return true
}
