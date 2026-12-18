package wire

import (
	"reflect"
	"unsafe"
)

// collState is what a decoder keeps for one list or array while the message holding it is read:
// the elements of a repeated field may arrive in several pieces.
type collState struct {
	// items collects a list's elements, as a slice of the element type.
	items reflect.Value
	// scratch holds one lazily allocated element buffer reused across decoded elements
	// (each list item, or oversized array elements past the end).
	scratch reflect.Value
	// count is how many elements an array has received.
	count int
}

// decodeBody reads the fields r holds into the struct at p. Fields it does not know are skipped;
// fields that are absent keep the value p already has. Errors are left in r.
func (c *coder) decodeBody(r *Reader, p unsafe.Pointer) {
	var states []collState

	for r.Next() {
		i := c.fieldIndex(r.Num())
		if i < 0 {
			r.Skip()
			continue
		}

		f := &c.fields[i]

		var st *collState

		if f.c.kind == coderList || f.c.kind == coderArray {
			if states == nil {
				states = make([]collState, len(c.fields))
			}

			st = &states[i]
		}

		f.c.read(r, unsafe.Add(p, f.off), st)
	}

	for i := range states {
		f := &c.fields[i]
		f.c.finish(r, unsafe.Add(p, f.off), &states[i])
	}

	c.fillMaps(p)
}

// fillMaps allocates every map of the value at p that is nil: the value itself when it is a map,
// and the maps its struct fields and array elements hold, however deep. Decoded state never holds
// a nil map, so that a write to one after a restore cannot panic. Maps in slices and in other maps
// are left to the decoding of each element.
func (c *coder) fillMaps(p unsafe.Pointer) {
	if !c.maps {
		return
	}

	switch c.kind {
	case coderMap:
		// A map value is one pointer, nil for a nil map.
		if *(*unsafe.Pointer)(p) == nil {
			reflect.NewAt(c.typ, p).Elem().Set(reflect.MakeMap(c.typ))
		}
	case coderStruct:
		for i := range c.fields {
			f := &c.fields[i]
			f.c.fillMaps(unsafe.Add(p, f.off))
		}
	case coderArray:
		for i := range c.n {
			c.elem.fillMaps(unsafe.Add(p, uintptr(i)*c.elem.size))
		}
	case coderBool, coderSint, coderUint, coderFloat32, coderFloat64, coderString, coderEntity, coderFixed,
		coderList, coderByteList, coderByteArray:
	}
}

func (c *coder) fieldIndex(num uint32) int {
	for i := range c.fields {
		if c.fields[i].num == num {
			return i
		}
	}

	return -1
}

// read decodes one occurrence of the current field of r into p. st is the state of a list or
// array, and nil for every other kind.
func (c *coder) read(r *Reader, p unsafe.Pointer, st *collState) {
	switch c.kind {
	case coderBool:
		*(*bool)(p) = ReadBool[bool](r)
	case coderSint:
		storeSint(r, r.varint(), p, c.size)
	case coderUint:
		storeUint(r, r.varint(), p, c.size)
	case coderFloat32:
		*(*float32)(p) = ReadFloat32[float32](r)
	case coderFloat64:
		*(*float64)(p) = ReadFloat64[float64](r)
	case coderString:
		*(*string)(p) = ReadString[string](r)
	case coderEntity:
		*(*uint64)(p) = ReadFixed64[uint64](r)
	case coderFixed:
		*(*int64)(p) = ReadSfixed64[int64](r)
	case coderByteList:
		// The last occurrence of a bytes field wins, as protobuf has it. Empty is nil.
		*(*[]byte)(p) = append([]byte(nil), r.Bytes()...)
	case coderByteArray:
		ReadByteArray(r, unsafe.Slice((*byte)(p), c.n))
	case coderStruct:
		sub := r.Message()
		c.decodeBody(&sub, p)
		r.Fail(sub.Err())
	case coderList:
		c.readList(r, st)
	case coderArray:
		c.readArray(r, p, st)
	case coderMap:
		c.readMapEntry(r, p)
	}
}

// readPacked decodes one element of a packed field into p.
func (c *coder) readPacked(r *Reader, p unsafe.Pointer) {
	switch c.kind {
	case coderBool:
		*(*bool)(p) = r.rawVarint() != 0
	case coderSint:
		storeSint(r, r.rawVarint(), p, c.size)
	case coderUint:
		storeUint(r, r.rawVarint(), p, c.size)
	case coderFloat32:
		*(*float32)(p) = float32From(r.rawFixed32())
	case coderFloat64:
		*(*float64)(p) = float64From(r.rawFixed64())
	case coderEntity:
		*(*uint64)(p) = r.rawFixed64()
	case coderFixed:
		*(*int64)(p) = int64(r.rawFixed64()) //nolint:gosec // G115: the bits are read as they are
	case coderString, coderStruct, coderList, coderArray, coderMap, coderByteList, coderByteArray:
	}
}

// readElem decodes the current field of r into p where p is an element of a repeated field or
// the key or value of a map entry. A collection there arrives wrapped in a message.
func (c *coder) readElem(r *Reader, p unsafe.Pointer) {
	if !c.collection() {
		c.read(r, p, nil)
		c.fillMaps(p)

		return
	}

	wrapper := r.Message()

	var st collState

	for wrapper.Next() {
		if wrapper.Num() == wrapperField {
			c.read(&wrapper, p, &st)
		} else {
			wrapper.Skip()
		}
	}

	c.finish(&wrapper, p, &st)
	c.fillMaps(p)
	r.Fail(wrapper.Err())
}

// readElems calls one for every element the current field of r holds: once for a single element,
// and once per element of a packed field.
func (c *coder) readElems(r *Reader, one func(r *Reader, packed bool)) {
	if !c.elem.packable() {
		one(r, false)
		return
	}

	p, ok := r.packed()
	if !ok {
		one(r, false)
		return
	}

	for p.more() {
		one(&p, true)
	}

	r.Fail(p.err)
}

func (c *coder) readList(r *Reader, st *collState) {
	if !st.items.IsValid() {
		st.items = reflect.MakeSlice(c.typ, 0, 0)
	}

	c.readElems(r, func(r *Reader, packed bool) {
		if !st.scratch.IsValid() {
			st.scratch = c.elem.scratch()
		} else {
			st.scratch.Elem().SetZero()
		}

		if packed {
			c.elem.readPacked(r, st.scratch.UnsafePointer())
		} else {
			c.elem.readElem(r, st.scratch.UnsafePointer())
		}

		st.items = reflect.Append(st.items, st.scratch.Elem())
	})
}

func (c *coder) readArray(r *Reader, p unsafe.Pointer, st *collState) {
	c.readElems(r, func(r *Reader, packed bool) {
		// An element past the end is decoded into a single reused scratch value, to keep the
		// reader moving; finish reports the count.
		var slot unsafe.Pointer
		if st.count < c.n {
			slot = unsafe.Add(p, uintptr(st.count)*c.elem.size)
		} else {
			if !st.scratch.IsValid() {
				st.scratch = c.elem.scratch()
			} else {
				st.scratch.Elem().SetZero()
			}

			slot = st.scratch.UnsafePointer()
		}

		st.count++

		if packed {
			c.elem.readPacked(r, slot)
		} else {
			c.elem.readElem(r, slot)
		}
	})
}

func (c *coder) readMapEntry(r *Reader, p unsafe.Pointer) {
	entry := r.Message()
	key, value := c.key.scratch(), c.elem.scratch()

	for entry.Next() {
		switch entry.Num() {
		case mapKeyField:
			c.key.readElem(&entry, key.UnsafePointer())
		case mapValueField:
			c.elem.readElem(&entry, value.UnsafePointer())
		default:
			entry.Skip()
		}
	}

	r.Fail(entry.Err())

	if r.Err() != nil {
		return
	}

	// An entry with no value field holds the zero value, whose maps are allocated all the same.
	c.elem.fillMaps(value.UnsafePointer())

	m := reflect.NewAt(c.typ, p).Elem()
	if m.IsNil() {
		m.Set(reflect.MakeMap(c.typ))
	}

	// A key that repeats replaces the entry, as protobuf has it.
	m.SetMapIndex(key.Elem(), value.Elem())
}

// finish completes a list or array once the message holding it has been read.
func (c *coder) finish(r *Reader, p unsafe.Pointer, st *collState) {
	switch c.kind {
	case coderList:
		if st.items.IsValid() && st.items.Len() > 0 && r.Err() == nil {
			dst := reflect.NewAt(c.typ, p).Elem()
			dst.Set(reflect.AppendSlice(dst, st.items))
		}
	case coderArray:
		r.ArrayDone(st.count, c.n)
	case coderBool, coderSint, coderUint, coderFloat32, coderFloat64, coderString, coderEntity, coderFixed,
		coderStruct, coderMap, coderByteList, coderByteArray:
	}
}
