package msgpack

import (
	"reflect"
	"unsafe"
)

type sliceHeader struct {
	data unsafe.Pointer
	len  int
	cap  int
}

func (c *Coder) encodePtr(b []byte, ptr unsafe.Pointer) []byte {
	switch c.kind {
	case kBool:
		return AppendBool(b, *(*bool)(ptr))
	case kInt8:
		return AppendInt(b, int64(*(*int8)(ptr)))
	case kInt16:
		return AppendInt(b, int64(*(*int16)(ptr)))
	case kInt32:
		return AppendInt(b, int64(*(*int32)(ptr)))
	case kInt64:
		return AppendInt(b, *(*int64)(ptr))
	case kInt:
		return AppendInt(b, int64(*(*int)(ptr)))
	case kUint8:
		return AppendUint(b, uint64(*(*uint8)(ptr)))
	case kUint16:
		return AppendUint(b, uint64(*(*uint16)(ptr)))
	case kUint32:
		return AppendUint(b, uint64(*(*uint32)(ptr)))
	case kUint64:
		return AppendUint(b, *(*uint64)(ptr))
	case kUint:
		return AppendUint(b, uint64(*(*uint)(ptr)))
	case kFloat32:
		return AppendFloat32(b, *(*float32)(ptr))
	case kFloat64:
		return AppendFloat64(b, *(*float64)(ptr))
	case kString:
		return AppendString(b, *(*string)(ptr))
	case kBytes:
		return AppendBytes(b, *(*[]byte)(ptr))
	case kStruct:
		return c.encodeStruct(b, ptr)
	case kSlice:
		return c.encodeSlice(b, ptr)
	case kArray:
		return c.encodeArray(b, ptr)
	case kMap:
		return c.encodeMap(b, ptr)
	}

	return b
}

func (c *Coder) encodeStruct(b []byte, ptr unsafe.Pointer) []byte {
	b = AppendArrayHeader(b, len(c.fields))
	for i := range c.fields {
		f := &c.fields[i]
		b = f.c.encodePtr(b, unsafe.Add(ptr, f.off))
	}

	return b
}

func (c *Coder) encodeSlice(b []byte, ptr unsafe.Pointer) []byte {
	sh := (*sliceHeader)(ptr)
	b = AppendArrayHeader(b, sh.len)
	elemSize := c.elem.size

	for i := range sh.len {
		b = c.elem.encodePtr(b, unsafe.Add(sh.data, uintptr(i)*elemSize))
	}

	return b
}

func (c *Coder) encodeArray(b []byte, ptr unsafe.Pointer) []byte {
	b = AppendArrayHeader(b, c.arrLen)
	elemSize := c.elem.size

	for i := range c.arrLen {
		b = c.elem.encodePtr(b, unsafe.Add(ptr, uintptr(i)*elemSize))
	}

	return b
}

func (c *Coder) encodeMap(b []byte, ptr unsafe.Pointer) []byte {
	mv := reflect.NewAt(c.typ, ptr).Elem()
	n := mv.Len()

	b = AppendMapHeader(b, n)
	if n == 0 {
		return b
	}

	keys := mv.MapKeys()
	sortReflectKeys(keys)

	kv := reflect.New(c.typ.Key()).Elem()
	vv := reflect.New(c.typ.Elem()).Elem()
	kptr := kv.Addr().UnsafePointer()
	vptr := vv.Addr().UnsafePointer()

	for _, k := range keys {
		kv.Set(k)
		vv.Set(mv.MapIndex(k))

		b = c.key.encodePtr(b, kptr)
		b = c.elem.encodePtr(b, vptr)
	}

	return b
}
