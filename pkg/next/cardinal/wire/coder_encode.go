package wire

import (
	"reflect"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// Method names of cardinal.List and cardinal.Map that the reflection codec calls.
const (
	methodLen    = "Len"
	methodAt     = "At"
	methodAll    = "All"
	methodGet    = "Get"
	methodSet    = "Set"
	methodAppend = "Append"
)

// appendBody writes the fields of the struct at p, in field-number order.
func (c *coder) appendBody(b []byte, p unsafe.Pointer) []byte {
	for i := range c.fields {
		f := &c.fields[i]
		b = f.c.appendField(b, f.num, unsafe.Add(p, f.off))
	}

	return b
}

// appendField writes the value at p as field num of a message, and nothing when the value is zero.
func (c *coder) appendField(b []byte, num uint32, p unsafe.Pointer) []byte {
	switch c.kind {
	case coderBool:
		return AppendBool(b, num, *(*bool)(p))
	case coderSint:
		return AppendSint(b, num, loadSint(p, c.size))
	case coderUint:
		return AppendUint(b, num, loadUint(p, c.size))
	case coderFloat32:
		return AppendFloat32(b, num, *(*float32)(p))
	case coderFloat64:
		return AppendFloat64(b, num, *(*float64)(p))
	case coderString:
		return AppendString(b, num, *(*string)(p))
	case coderEntity:
		return AppendFixed64(b, num, *(*uint64)(p))
	case coderFixed:
		return AppendSfixed64(b, num, *(*int64)(p))
	case coderByteList:
		return AppendBytes(b, num, *(*cardinal.List[byte])(p))
	case coderByteArray:
		return AppendByteArray(b, num, unsafe.Slice((*byte)(p), c.n))
	case coderStruct:
		var start int

		b, start = BeginMessage(b, num)

		return EndField(c.appendBody(b, p), num, start)
	case coderList:
		return c.appendList(b, num, p)
	case coderArray:
		return c.appendArray(b, num, p)
	case coderMap:
		return c.appendMap(b, num, p)
	}

	return b
}

// putField writes the value at p as field num whatever its value: as an element of a repeated
// field, or as the key or value of a map entry. A collection is wrapped in a message there.
func (c *coder) putField(b []byte, num uint32, p unsafe.Pointer) []byte {
	switch c.kind {
	case coderBool:
		return PutBool(b, num, *(*bool)(p))
	case coderSint:
		return PutSint(b, num, loadSint(p, c.size))
	case coderUint:
		return PutUint(b, num, loadUint(p, c.size))
	case coderFloat32:
		return PutFloat32(b, num, *(*float32)(p))
	case coderFloat64:
		return PutFloat64(b, num, *(*float64)(p))
	case coderString:
		return PutString(b, num, *(*string)(p))
	case coderEntity:
		return PutFixed64(b, num, *(*uint64)(p))
	case coderFixed:
		return PutSfixed64(b, num, *(*int64)(p))
	case coderByteList:
		return PutBytes(b, num, *(*cardinal.List[byte])(p))
	case coderByteArray:
		return PutByteArray(b, num, unsafe.Slice((*byte)(p), c.n))
	case coderStruct:
		var start int

		b, start = BeginMessage(b, num)

		return EndMessage(c.appendBody(b, p), start)
	case coderList, coderArray, coderMap:
		var start int

		b, start = BeginMessage(b, num)

		return EndMessage(c.appendField(b, wrapperField, p), start)
	}

	return b
}

// wrapperField is the number of the one field of the message that wraps a nested collection.
const wrapperField = 1

// Field numbers of a protobuf map entry.
const (
	mapKeyField   = 1
	mapValueField = 2
)

// pack writes the value at p as one element of a packed field.
func (c *coder) pack(b []byte, p unsafe.Pointer) []byte {
	switch c.kind {
	case coderBool:
		return PackBool(b, *(*bool)(p))
	case coderSint:
		return PackSint(b, loadSint(p, c.size))
	case coderUint:
		return PackUint(b, loadUint(p, c.size))
	case coderFloat32:
		return PackFloat32(b, *(*float32)(p))
	case coderFloat64:
		return PackFloat64(b, *(*float64)(p))
	case coderEntity:
		return PackFixed64(b, *(*uint64)(p))
	case coderFixed:
		return PackSfixed64(b, *(*int64)(p))
	case coderString, coderStruct, coderList, coderArray, coderMap, coderByteList, coderByteArray:
	}

	return b
}

// scratch returns a pointer to a new zero value of the coder's type, for holding an element that
// reflection hands over by value.
func (c *coder) scratch() reflect.Value {
	return reflect.New(c.typ)
}

func (c *coder) appendList(b []byte, num uint32, p unsafe.Pointer) []byte {
	list := reflect.NewAt(c.typ, p).Elem()

	n := int(list.MethodByName(methodLen).Call(nil)[0].Int())
	if n == 0 {
		return b
	}

	at := list.MethodByName(methodAt)
	tmp := c.elem.scratch()
	index := reflect.New(reflect.TypeFor[int]()).Elem()

	start := 0
	if c.elem.packable() {
		b, start = BeginMessage(b, num)
	}

	for i := range n {
		index.SetInt(int64(i))
		tmp.Elem().Set(at.Call([]reflect.Value{index})[0])

		if c.elem.packable() {
			b = c.elem.pack(b, tmp.UnsafePointer())
		} else {
			b = c.elem.putField(b, num, tmp.UnsafePointer())
		}
	}

	if c.elem.packable() {
		b = EndMessage(b, start)
	}

	return b
}

func (c *coder) appendArray(b []byte, num uint32, p unsafe.Pointer) []byte {
	if c.elem.packable() {
		var start int

		b, start = BeginMessage(b, num)
		for i := range c.n {
			b = c.elem.pack(b, unsafe.Add(p, uintptr(i)*c.elem.size))
		}

		return EndPackedArray(b, num, start)
	}

	first := len(b)
	for i := range c.n {
		b = c.elem.putField(b, num, unsafe.Add(p, uintptr(i)*c.elem.size))
	}

	return EndArray(b, num, first, c.n)
}

func (c *coder) appendMap(b []byte, num uint32, p unsafe.Pointer) []byte {
	entries := reflect.NewAt(c.typ, p).Elem().MethodByName(methodAll).Call(nil)[0]
	key, value := c.key.scratch(), c.elem.scratch()

	// All yields the entries in ascending key order, which is the order they are written in.
	for k, v := range entries.Seq2() {
		key.Elem().Set(k)
		value.Elem().Set(v)

		var start int

		b, start = BeginMessage(b, num)
		b = c.key.putField(b, mapKeyField, key.UnsafePointer())
		b = c.elem.putField(b, mapValueField, value.UnsafePointer())
		b = EndMessage(b, start)
	}

	return b
}
