package wiregen

import (
	"fmt"
	"strconv"

	"github.com/argus-labs/world-engine/world/wire"
)

// appendFn returns the name of the function that writes a message's fields.
func (g *gen) appendFn(msg message) string {
	name := genPrefix + "Append" + g.mangleCodec(msg.d, msg.wireName)

	return g.need(name, func() string {
		var b body

		for _, f := range msg.fields {
			g.appendField(&b, f.d, f.ref, strconv.FormatUint(uint64(f.num), 10), f.in("v"), 0)
		}

		return fmt.Sprintf(
			"func %s(b []byte, v *%s) []byte {\n%s%s\nreturn b\n}\n",
			name,
			g.goType(msg.d),
			b.vars(),
			b.String(),
		)
	})
}

// appendField writes the statements that write the value at p as field num of a message, and
// nothing when the value is zero.
func (g *gen) appendField(b *body, d *wire.TypeDesc, ref wire.TypeRef, num string, p place, depth int) {
	sh := shapeOf(d)

	if helper, ok := sh.helper(); ok {
		b.printf("b = %s.Append%s(b, %s, %s)\n", g.wire, helper, num, p.expr)
		return
	}

	switch sh { //nolint:exhaustive // the scalar shapes are handled above
	case shapeByteList:
		b.printf("b = %s.AppendBytes(b, %s, %s)\n", g.wire, num, p.expr)
	case shapeByteArray:
		b.printf("b = %s.AppendByteArray(b, %s, %s[:])\n", g.wire, num, p.recv)
	case shapeStruct:
		s := b.start(depth)
		b.printf("b, %s = %s.BeginMessage(b, %s)\n", s, g.wire, num)
		b.printf("b = %s(b, %s)\n", g.appendFn(g.structMessage(d, ref.Name)), p.ptr)
		b.printf("b = %s.EndField(b, %s, %s)\n", g.wire, num, s)
	case shapeArray:
		b.printf("b = %s(b, %s, %s)\n", g.fieldFn(d, ref), num, p.ptr)
	default:
		// Slices and maps are small headers passed by value.
		b.printf("b = %s(b, %s, %s)\n", g.fieldFn(d, ref), num, p.expr)
	}
}

// putField writes the statements that write the value at p as field num whatever its value: an
// element of a repeated field, or the key or value of a map entry.
func (g *gen) putField(b *body, d *wire.TypeDesc, ref wire.TypeRef, num string, p place, depth int) {
	sh := shapeOf(d)

	if helper, ok := sh.helper(); ok {
		b.printf("b = %s.Put%s(b, %s, %s)\n", g.wire, helper, num, p.expr)
		return
	}

	switch sh { //nolint:exhaustive // the scalar shapes are handled above
	case shapeByteList:
		b.printf("b = %s.PutBytes(b, %s, %s)\n", g.wire, num, p.expr)
	case shapeByteArray:
		b.printf("b = %s.PutByteArray(b, %s, %s[:])\n", g.wire, num, p.recv)
	case shapeStruct:
		s := b.start(depth)
		b.printf("b, %s = %s.BeginMessage(b, %s)\n", s, g.wire, num)

		if p.loop && g.recursive(d) {
			b.printf("b = %s(b, %s)\n", g.appendValueFn(d, ref.Name), p.expr)
		} else {
			b.printf("b = %s(b, %s)\n", g.appendFn(g.structMessage(d, ref.Name)), p.ptr)
		}

		b.printf("b = %s.EndMessage(b, %s)\n", g.wire, s)
	case shapeArray:
		if p.loop && g.recursive(d) {
			b.printf("b = %s(b, %s, %s)\n", g.wrapValueFn(d, ref), num, p.expr)
		} else {
			b.printf("b = %s(b, %s, %s)\n", g.wrapFn(d, ref), num, p.ptr)
		}
	default:
		b.printf("b = %s(b, %s, %s)\n", g.wrapFn(d, ref), num, p.expr)
	}
}

// recursive reports whether a type holds itself, as a struct can through a slice or a map.
//
// Inside a recursive call cycle, the compiler cannot prove that a pointer to a loop variable does
// not outlive the loop, which would move the variable to the heap on every iteration. Handing the
// value to a noinline helper that takes its address avoids per-element heap allocation.
func (g *gen) recursive(d *wire.TypeDesc) bool {
	seen := map[*wire.TypeDesc]struct{}{}

	var reaches func(from *wire.TypeDesc) bool

	reaches = func(from *wire.TypeDesc) bool {
		for _, next := range parts(from) {
			if next == d {
				return true
			}

			if _, done := seen[next]; done {
				continue
			}

			seen[next] = struct{}{}

			if reaches(next) {
				return true
			}
		}

		return false
	}

	return reaches(d)
}

// parts returns the types a type holds directly.
func parts(d *wire.TypeDesc) []*wire.TypeDesc {
	var out []*wire.TypeDesc

	if d.Key != nil {
		out = append(out, d.Key)
	}

	if d.Elem != nil {
		out = append(out, d.Elem)
	}

	for i := range d.Fields {
		out = append(out, d.Fields[i].Type)
	}

	return out
}

// appendValueFn returns the name of the function that writes the fields of a struct passed by
// value: see recursive.
func (g *gen) appendValueFn(d *wire.TypeDesc, wireName string) string {
	name := genPrefix + "AppendValue" + g.mangleCodec(d, wireName)

	return g.need(name, func() string {
		return fmt.Sprintf("//go:noinline\nfunc %s(b []byte, v %s) []byte {\nreturn %s(b, &v)\n}\n",
			name, g.goType(d), g.appendFn(g.structMessage(d, wireName)))
	})
}

// wrapValueFn returns the name of the function that writes an array passed by value inside
// another collection: see recursive.
func (g *gen) wrapValueFn(d *wire.TypeDesc, ref wire.TypeRef) string {
	name := genPrefix + "WrapValue" + g.mangleCodec(d, ref.String())

	return g.need(name, func() string {
		return fmt.Sprintf("//go:noinline\nfunc %s(b []byte, num uint32, v %s) []byte {\nreturn %s(b, num, &v)\n}\n",
			name, g.goType(d), g.wrapFn(d, ref))
	})
}

// fieldFn returns the name of the function that writes a slice, array or map as a field.
func (g *gen) fieldFn(d *wire.TypeDesc, ref wire.TypeRef) string {
	name := genPrefix + "Field" + g.mangleCodec(d, ref.String())

	return g.need(name, func() string {
		var b body

		paramType := g.goType(d)

		switch shapeOf(d) { //nolint:exhaustive // only collections have a field function
		case shapeList:
			g.fieldList(&b, d, ref)
		case shapeArray:
			paramType = "*" + paramType

			g.fieldArray(&b, d, ref)
		default:
			g.fieldMap(&b, d, ref)
		}

		return fmt.Sprintf(
			"func %s(b []byte, num uint32, v %s) []byte {\n%s%s}\n",
			name,
			paramType,
			b.vars(),
			b.String(),
		)
	})
}

func (g *gen) fieldList(b *body, d *wire.TypeDesc, ref wire.TypeRef) {
	if helper, ok := shapeOf(d.Elem).helper(); ok && shapeOf(d.Elem).packable() {
		s := b.start(0)
		b.printf("if len(v) == 0 {\nreturn b\n}\n\n")
		b.printf("b, %s = %s.BeginMessage(b, num)\n", s, g.wire)
		b.printf("for _, e := range v {\nb = %s.Pack%s(b, e)\n}\n\n", g.wire, helper)
		b.printf("return %s.EndMessage(b, %s)\n", g.wire, s)

		return
	}

	b.printf("for i := range v {\n")
	g.putField(b, d.Elem, *ref.Elem, "num", at("v[i]"), 0)
	b.printf("}\n\nreturn b\n")
}

func (g *gen) fieldArray(b *body, d *wire.TypeDesc, ref wire.TypeRef) {
	if helper, ok := shapeOf(d.Elem).helper(); ok && shapeOf(d.Elem).packable() {
		s := b.start(0)
		b.printf("b, %s = %s.BeginMessage(b, num)\n", s, g.wire)
		b.printf("for i := range v {\nb = %s.Pack%s(b, v[i])\n}\n\n", g.wire, helper)
		b.printf("return %s.EndPackedArray(b, num, %s)\n", g.wire, s)

		return
	}

	b.printf("first := len(b)\n\nfor i := range v {\n")
	g.putField(b, d.Elem, *ref.Elem, "num", at("v[i]"), 0)
	b.printf("}\n\nreturn %s.EndArray(b, num, first, len(v))\n", g.wire)
}

func (g *gen) fieldMap(b *body, d *wire.TypeDesc, ref wire.TypeRef) {
	s := b.start(0)

	b.printf("if len(v) == 0 {\nreturn b\n}\n\n")
	// Entries are written in ascending key order so the bytes are canonical and deterministic.
	b.printf("for _, k := range %s.SortedKeys(v) {\n", g.wire)
	b.printf("e := v[k]\n")
	b.printf("b, %s = %s.BeginMessage(b, num)\n", s, g.wire)
	g.putField(b, d.Key, *ref.Key, "1", each("k"), 1)
	g.putField(b, d.Elem, *ref.Elem, "2", each("e"), 1)
	b.printf("b = %s.EndMessage(b, %s)\n}\n\nreturn b\n", g.wire, s)
}

// wrapFn returns the name of the function that writes a collection inside another collection:
// as a message whose field 1 holds it.
func (g *gen) wrapFn(d *wire.TypeDesc, ref wire.TypeRef) string {
	name := genPrefix + "Wrap" + g.mangleCodec(d, ref.String())

	return g.need(name, func() string {
		paramType := g.goType(d)
		if shapeOf(d) == shapeArray {
			paramType = "*" + paramType
		}

		return fmt.Sprintf("func %s(b []byte, num uint32, v %s) []byte {\nb, s0 := %s.BeginMessage(b, num)\n"+
			"b = %s(b, 1, v)\n\nreturn %s.EndMessage(b, s0)\n}\n", name, paramType, g.wire, g.fieldFn(d, ref), g.wire)
	})
}
