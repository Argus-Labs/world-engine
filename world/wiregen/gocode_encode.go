package wiregen

import (
	"fmt"
	"strconv"

	"github.com/argus-labs/world-engine/world/wire"
)

// appendFn returns the name of the function that writes a message's fields.
func (g *gen) appendFn(msg message) string {
	name := genPrefix + "Append" + g.mangle(msg.d)

	return g.need(name, func() string {
		var b body

		for _, f := range msg.fields {
			g.appendField(&b, f.d, strconv.FormatUint(uint64(f.num), 10), f.in("v"), 0)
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
func (g *gen) appendField(b *body, d *wire.TypeDesc, num string, p place, depth int) {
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
		b.printf("b = %s(b, %s)\n", g.appendFn(g.structMessage(d)), p.ptr)
		b.printf("b = %s.EndField(b, %s, %s)\n", g.wire, num, s)
	default:
		b.printf("b = %s(b, %s, %s)\n", g.fieldFn(d), num, p.ptr)
	}
}

// putField writes the statements that write the value at p as field num whatever its value: an
// element of a repeated field, or the key or value of a map entry.
func (g *gen) putField(b *body, d *wire.TypeDesc, num string, p place, depth int) {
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
			b.printf("b = %s(b, %s)\n", g.appendValueFn(d), p.expr)
		} else {
			b.printf("b = %s(b, %s)\n", g.appendFn(g.structMessage(d)), p.ptr)
		}

		b.printf("b = %s.EndMessage(b, %s)\n", g.wire, s)
	default:
		if p.loop && g.recursive(d) {
			b.printf("b = %s(b, %s, %s)\n", g.wrapValueFn(d), num, p.expr)
		} else {
			b.printf("b = %s(b, %s, %s)\n", g.wrapFn(d), num, p.ptr)
		}
	}
}

// recursive reports whether a type holds itself, as a struct can through a List or a Map.
//
// It matters for one thing. The functions that encode such a type call each other in a circle,
// and inside that circle the compiler cannot see that a pointer to a loop variable does not
// outlive the loop: it would move the variable to the heap, one allocation per element. So an
// element of such a type is handed on by value, to a function that takes its address there and
// is kept from being inlined back into the loop.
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
func (g *gen) appendValueFn(d *wire.TypeDesc) string {
	name := genPrefix + "AppendValue" + g.mangle(d)

	return g.need(name, func() string {
		return fmt.Sprintf("//go:noinline\nfunc %s(b []byte, v %s) []byte {\nreturn %s(b, &v)\n}\n",
			name, g.goType(d), g.appendFn(g.structMessage(d)))
	})
}

// wrapValueFn returns the name of the function that writes a collection passed by value inside
// another collection: see recursive.
func (g *gen) wrapValueFn(d *wire.TypeDesc) string {
	name := genPrefix + "WrapValue" + g.mangle(d)

	return g.need(name, func() string {
		return fmt.Sprintf("//go:noinline\nfunc %s(b []byte, num uint32, v %s) []byte {\nreturn %s(b, num, &v)\n}\n",
			name, g.goType(d), g.wrapFn(d))
	})
}

// fieldFn returns the name of the function that writes a list, array or map as a field.
func (g *gen) fieldFn(d *wire.TypeDesc) string {
	name := genPrefix + "Field" + g.mangle(d)

	return g.need(name, func() string {
		var b body

		switch shapeOf(d) { //nolint:exhaustive // only collections have a field function
		case shapeList:
			g.fieldList(&b, d)
		case shapeArray:
			g.fieldArray(&b, d)
		default:
			g.fieldMap(&b, d)
		}

		return fmt.Sprintf(
			"func %s(b []byte, num uint32, v *%s) []byte {\n%s%s}\n",
			name,
			g.goType(d),
			b.vars(),
			b.String(),
		)
	})
}

func (g *gen) fieldList(b *body, d *wire.TypeDesc) {
	if helper, ok := shapeOf(d.Elem).helper(); ok && shapeOf(d.Elem).packable() {
		s := b.start(0)
		b.printf("if v.Len() == 0 {\nreturn b\n}\n\n")
		b.printf("b, %s = %s.BeginMessage(b, num)\n", s, g.wire)
		b.printf("for e := range v.Values() {\nb = %s.Pack%s(b, e)\n}\n\n", g.wire, helper)
		b.printf("return %s.EndMessage(b, %s)\n", g.wire, s)

		return
	}

	b.printf("for e := range v.Values() {\n")
	g.putField(b, d.Elem, "num", each("e"), 0)
	b.printf("}\n\nreturn b\n")
}

func (g *gen) fieldArray(b *body, d *wire.TypeDesc) {
	if helper, ok := shapeOf(d.Elem).helper(); ok && shapeOf(d.Elem).packable() {
		s := b.start(0)
		b.printf("b, %s = %s.BeginMessage(b, num)\n", s, g.wire)
		b.printf("for i := range v {\nb = %s.Pack%s(b, v[i])\n}\n\n", g.wire, helper)
		b.printf("return %s.EndPackedArray(b, num, %s)\n", g.wire, s)

		return
	}

	b.printf("first := len(b)\n\nfor i := range v {\n")
	g.putField(b, d.Elem, "num", at("v[i]"), 0)
	b.printf("}\n\nreturn %s.EndArray(b, num, first, len(v))\n", g.wire)
}

func (g *gen) fieldMap(b *body, d *wire.TypeDesc) {
	s := b.start(0)

	// All yields the entries in ascending key order, which is the order they are written in.
	b.printf("for k, e := range v.All() {\n")
	b.printf("b, %s = %s.BeginMessage(b, num)\n", s, g.wire)
	g.putField(b, d.Key, "1", each("k"), 1)
	g.putField(b, d.Elem, "2", each("e"), 1)
	b.printf("b = %s.EndMessage(b, %s)\n}\n\nreturn b\n", g.wire, s)
}

// wrapFn returns the name of the function that writes a collection inside another collection:
// as a message whose field 1 holds it.
func (g *gen) wrapFn(d *wire.TypeDesc) string {
	name := genPrefix + "Wrap" + g.mangle(d)

	return g.need(name, func() string {
		return fmt.Sprintf("func %s(b []byte, num uint32, v *%s) []byte {\nb, s0 := %s.BeginMessage(b, num)\n"+
			"b = %s(b, 1, v)\n\nreturn %s.EndMessage(b, s0)\n}\n", name, g.goType(d), g.wire, g.fieldFn(d), g.wire)
	})
}
