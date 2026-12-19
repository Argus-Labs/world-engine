package msgpack

import (
	"cmp"
	"math"
	"reflect"
	"unsafe"
)

func (c *Coder) decodePtr(r *Reader, ptr unsafe.Pointer) error {
	if r.depth >= MaxDepth {
		return ErrMaxDepth
	}

	r.depth++
	defer func() { r.depth-- }()

	switch c.kind {
	case kBool, kInt8, kInt16, kInt32, kInt64, kInt,
		kUint8, kUint16, kUint32, kUint64, kUint,
		kFloat32, kFloat64, kString, kBytes:
		return c.decodeScalar(r, ptr)
	case kStruct:
		return c.decodeStruct(r, ptr)
	case kSlice:
		return c.decodeSlice(r, ptr)
	case kArray:
		return c.decodeArray(r, ptr)
	case kMap:
		return c.decodeMap(r, ptr)
	}

	return ErrBadType
}

func (c *Coder) decodeScalar(r *Reader, ptr unsafe.Pointer) error {
	switch c.kind { //nolint:exhaustive // composite kinds handled in decodePtr
	case kBool:
		v, err := r.ReadBool()
		if err != nil {
			return err
		}

		*(*bool)(ptr) = v

		return nil
	case kInt8, kInt16, kInt32, kInt64, kInt:
		return c.decodeSigned(r, ptr)
	case kUint8, kUint16, kUint32, kUint64, kUint:
		return c.decodeUnsigned(r, ptr)
	case kFloat32:
		v, err := r.ReadFloat32()
		if err != nil {
			return err
		}

		*(*float32)(ptr) = v

		return nil
	case kFloat64:
		v, err := r.ReadFloat64()
		if err != nil {
			return err
		}

		*(*float64)(ptr) = v

		return nil
	case kString:
		s, err := r.ReadString()
		if err != nil {
			return err
		}

		*(*string)(ptr) = s

		return nil
	case kBytes:
		bs, err := r.ReadBytes()
		if err != nil {
			return err
		}

		*(*[]byte)(ptr) = bs

		return nil
	default:
		return ErrBadType
	}
}

func (c *Coder) decodeSigned(r *Reader, ptr unsafe.Pointer) error {
	v, err := r.ReadInt()
	if err != nil {
		return err
	}

	switch c.kind { //nolint:exhaustive // signed kinds only
	case kInt8:
		if v < math.MinInt8 || v > math.MaxInt8 {
			return ErrOverflow
		}

		*(*int8)(ptr) = int8(v)
	case kInt16:
		if v < math.MinInt16 || v > math.MaxInt16 {
			return ErrOverflow
		}

		*(*int16)(ptr) = int16(v)
	case kInt32:
		if v < math.MinInt32 || v > math.MaxInt32 {
			return ErrOverflow
		}

		*(*int32)(ptr) = int32(v)
	case kInt64:
		*(*int64)(ptr) = v
	case kInt:
		*(*int)(ptr) = int(v)
	default:
		return ErrBadType
	}

	return nil
}

func (c *Coder) decodeUnsigned(r *Reader, ptr unsafe.Pointer) error {
	v, err := r.ReadUint()
	if err != nil {
		return err
	}

	switch c.kind { //nolint:exhaustive // unsigned kinds only
	case kUint8:
		if v > math.MaxUint8 {
			return ErrOverflow
		}

		*(*uint8)(ptr) = uint8(v)
	case kUint16:
		if v > math.MaxUint16 {
			return ErrOverflow
		}

		*(*uint16)(ptr) = uint16(v)
	case kUint32:
		if v > math.MaxUint32 {
			return ErrOverflow
		}

		*(*uint32)(ptr) = uint32(v)
	case kUint64:
		*(*uint64)(ptr) = v
	case kUint:
		*(*uint)(ptr) = uint(v)
	default:
		return ErrBadType
	}

	return nil
}

func (c *Coder) decodeStruct(r *Reader, ptr unsafe.Pointer) error {
	n, err := r.ReadArrayLen()
	if err != nil {
		return err
	}

	known := len(c.fields)
	limit := min(n, known)

	for i := range limit {
		f := &c.fields[i]
		if err := f.c.decodePtr(r, unsafe.Add(ptr, f.off)); err != nil {
			return err
		}
	}

	// Zero-fill missing trailing fields (ensuring maps are non-nil).
	for i := limit; i < known; i++ {
		f := &c.fields[i]
		zeroField(f.c, unsafe.Add(ptr, f.off))
	}

	// Tolerantly skip extra trailing fields from a newer sender.
	for i := limit; i < n; i++ {
		if err := r.Skip(); err != nil {
			return err
		}
	}

	return nil
}

func zeroField(c *Coder, ptr unsafe.Pointer) {
	reflect.NewAt(c.typ, ptr).Elem().SetZero()

	if c.hasMaps {
		c.initZeroMaps(ptr)
	}
}

const (
	// maxInitialSliceBytes bounds upfront slice allocation during decode so a small hostile
	// payload with many 1-byte tolerant elements cannot amplify memory before elements decode.
	maxInitialSliceBytes = 64 << 10
	maxInitialSliceElems = 4096
	maxInitialMapCap     = 1024
)

func initialSliceCap(n int, elemSize uintptr) int {
	if n <= 0 {
		return 0
	}

	limit := maxInitialSliceElems

	if elemSize > 0 {
		byBytes := max(int(maxInitialSliceBytes/elemSize), 1)

		if byBytes < limit {
			limit = byBytes
		}
	}

	if n < limit {
		return n
	}

	return limit
}

func (c *Coder) decodeSlice(r *Reader, ptr unsafe.Pointer) error {
	n, err := r.ReadArrayLen()
	if err != nil {
		return err
	}

	sv := reflect.NewAt(c.typ, ptr).Elem()
	if n == 0 {
		sv.Set(reflect.MakeSlice(c.typ, 0, 0))
		return nil
	}

	initCap := initialSliceCap(n, c.elem.size)
	s := reflect.MakeSlice(c.typ, initCap, initCap)
	elemSize := c.elem.size

	for i := range n {
		if i == s.Len() {
			nextCap := min(s.Cap()*2, n)

			grown := reflect.MakeSlice(c.typ, nextCap, nextCap)
			reflect.Copy(grown, s)
			s = grown
		}

		base := s.UnsafePointer()
		if err := c.elem.decodePtr(r, unsafe.Add(base, uintptr(i)*elemSize)); err != nil {
			return err
		}
	}

	sv.Set(s.Slice(0, n))

	return nil
}

func (c *Coder) decodeArray(r *Reader, ptr unsafe.Pointer) error {
	n, err := r.ReadArrayLen()
	if err != nil {
		return err
	}

	limit := min(n, c.arrLen)
	elemSize := c.elem.size

	for i := range limit {
		if err := c.elem.decodePtr(r, unsafe.Add(ptr, uintptr(i)*elemSize)); err != nil {
			return err
		}
	}

	for i := limit; i < c.arrLen; i++ {
		zeroField(c.elem, unsafe.Add(ptr, uintptr(i)*elemSize))
	}

	for i := limit; i < n; i++ {
		if err := r.Skip(); err != nil {
			return err
		}
	}

	return nil
}

func (c *Coder) decodeMap(r *Reader, ptr unsafe.Pointer) error {
	n, err := r.ReadMapLen()
	if err != nil {
		return err
	}

	mv := reflect.NewAt(c.typ, ptr).Elem()
	m := reflect.MakeMapWithSize(c.typ, min(n, maxInitialMapCap))
	kv := reflect.New(c.typ.Key()).Elem()
	vv := reflect.New(c.typ.Elem()).Elem()
	kptr := kv.Addr().UnsafePointer()
	vptr := vv.Addr().UnsafePointer()

	for range n {
		kv.SetZero()
		vv.SetZero()

		if err := c.key.decodePtr(r, kptr); err != nil {
			return err
		}

		if err := c.elem.decodePtr(r, vptr); err != nil {
			return err
		}

		m.SetMapIndex(kv, vv)
	}

	mv.Set(m)

	return nil
}

func (c *Coder) initZeroMaps(ptr unsafe.Pointer) {
	switch c.kind { //nolint:exhaustive // only maps, structs, and arrays can contain nested maps
	case kMap:
		mv := reflect.NewAt(c.typ, ptr).Elem()
		if mv.IsNil() {
			mv.Set(reflect.MakeMap(c.typ))
		}
	case kStruct:
		for i := range c.fields {
			f := &c.fields[i]
			if f.c.hasMaps {
				f.c.initZeroMaps(unsafe.Add(ptr, f.off))
			}
		}
	case kArray:
		if c.elem.hasMaps {
			for i := range c.arrLen {
				c.elem.initZeroMaps(unsafe.Add(ptr, uintptr(i)*c.elem.size))
			}
		}
	}
}

// CompileTyped compiles a Coder for the Go type parameter T.
func CompileTyped[T any]() (*Coder, error) {
	return Compile(reflect.TypeFor[T]())
}

// ValidateRange checks that v fits in [lo, hi], returning ErrOverflow otherwise.
func ValidateRange(v, lo, hi int64) error {
	if v < lo || v > hi {
		return cmp.Or(ErrOverflow)
	}

	return nil
}
