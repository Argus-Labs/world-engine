package wiregen

import (
	"fmt"
	"strconv"

	"github.com/argus-labs/world-engine/world/wire"
)

// decodeFn returns the name of the function that reads a message's fields.
func (g *gen) decodeFn(msg message) string {
	name := genPrefix + "Decode" + g.mangle(msg.d)

	return g.need(name, func() string {
		var b, finish body

		r := source{name: "r", ptr: "r"}

		if len(msg.fields) == 0 {
			b.printf("for r.Next() {\nr.Skip()\n}\n")
		} else {
			b.printf("for r.Next() {\nswitch r.Num() {\n")

			for _, f := range msg.fields {
				b.printf("case %d:\n", f.num)

				state := g.state(&b, &finish, f.d, f.in("v"), r, strconv.FormatUint(uint64(f.num), 10))
				g.readField(&b, f.d, f.in("v"), r, state)
			}

			b.printf("default:\nr.Skip()\n}\n}\n")
		}

		if finish.Len() > 0 {
			b.printf("\n%s", finish.String())
		}

		return fmt.Sprintf(
			"func %s(r *%s.Reader, v *%s) {\n%s%s}\n",
			name,
			g.wire,
			g.goType(msg.d),
			b.vars(),
			b.String(),
		)
	})
}

// state declares what decoding a list or array field keeps while its message is read, because
// the elements of a repeated field may arrive in several pieces, and writes into finish what
// completes the field once the message is read. It returns the variable's name, which is empty
// for a field that needs none.
func (g *gen) state(b, finish *body, d *wire.TypeDesc, p place, r source, tag string) string {
	switch shapeOf(d) { //nolint:exhaustive // every other shape is read in one piece
	case shapeList:
		name := "items" + tag
		b.decls = append(b.decls, fmt.Sprintf("%s []%s", name, g.goType(d.Elem)))
		finish.printf("if len(%s) > 0 && %s.Err() == nil {\n%s.Append(%s...)\n}\n\n", name, r.name, p.recv, name)

		return name
	case shapeArray:
		name := "n" + tag
		b.decls = append(b.decls, name+" int")
		finish.printf("%s.ArrayDone(%s, len(%s))\n", r.name, name, p.recv)

		return name
	default:
		return ""
	}
}

// readField writes the statements that read one occurrence of the current field of r into the
// value at p.
func (g *gen) readField(b *body, d *wire.TypeDesc, p place, r source, state string) {
	switch shapeOf(d) { //nolint:exhaustive // every other shape is read as an element is
	case shapeList:
		if helper, ok := shapeOf(d.Elem).helper(); ok && shapeOf(d.Elem).packable() {
			b.printf("%s = %s.Read%ss(%s, %s)\n", state, g.wire, helper, r.ptr, state)
			return
		}

		b.printf("%s = %s(%s, %s)\n", state, g.readFn(d), r.ptr, state)
	case shapeArray:
		if helper, ok := shapeOf(d.Elem).helper(); ok && shapeOf(d.Elem).packable() {
			b.printf("%s = %s.Read%ssInto(%s, %s[:], %s)\n", state, g.wire, helper, r.ptr, p.recv, state)
			return
		}

		b.printf("%s = %s(%s, %s, %s)\n", state, g.readFn(d), r.ptr, p.ptr, state)
	case shapeMap:
		b.printf("%s(%s, %s)\n", g.readFn(d), r.ptr, p.ptr)
	default:
		g.readElem(b, d, p, r)
	}
}

// readElem writes the statements that read the current field of r into the value at p, where p
// is an element of a repeated field or the key or value of a map entry. A collection there
// arrives wrapped in a message.
func (g *gen) readElem(b *body, d *wire.TypeDesc, p place, r source) {
	sh := shapeOf(d)

	if helper, ok := sh.helper(); ok {
		b.printf("%s = %s.Read%s[%s](%s)\n", p.expr, g.wire, helper, g.goType(d), r.ptr)
		return
	}

	switch sh { //nolint:exhaustive // the scalar shapes are handled above
	case shapeByteList:
		b.printf("%s = %s.ListOf(%s.Bytes()...)\n", p.expr, g.importName(wire.CorePkgPath(), "world"), r.name)
	case shapeByteArray:
		b.printf("%s.ReadByteArray(%s, %s[:])\n", g.wire, r.ptr, p.recv)
	case shapeStruct:
		b.printf("sub := %s.Message()\n", r.name)
		b.printf("%s(&sub, %s)\n", g.decodeFn(g.structMessage(d)), p.ptr)
		b.printf("%s.Fail(sub.Err())\n", r.name)
	default:
		b.printf("%s(%s, %s)\n", g.unwrapFn(d), r.ptr, p.ptr)
	}
}

// readFn returns the name of the function that reads one occurrence of a list, array or map
// field: one element, or one map entry.
func (g *gen) readFn(d *wire.TypeDesc) string {
	name := genPrefix + "Read" + g.mangle(d)

	return g.need(name, func() string {
		var b body

		r := source{name: "r", ptr: "r"}

		switch shapeOf(d) { //nolint:exhaustive // only collections have a read function
		case shapeList:
			elem := g.goType(d.Elem)

			b.printf("func %s(r *%s.Reader, items []%s) []%s {\n", name, g.wire, elem, elem)

			if helper, ok := shapeOf(d.Elem).helper(); ok {
				b.printf("return append(items, %s.Read%s[%s](r))\n}\n", g.wire, helper, elem)
				break
			}

			b.printf("var e %s\n\n", elem)
			g.readElem(&b, d.Elem, at("e"), r)
			b.printf("\nreturn append(items, e)\n}\n")
		case shapeArray:
			// An element past the end is read into a spare value, to keep the reader moving;
			// ArrayDone reports the count.
			b.printf(
				"func %s(r *%s.Reader, v *%s, n int) int {\nvar extra %s\n\n",
				name,
				g.wire,
				g.goType(d),
				g.goType(d.Elem),
			)
			b.printf("slot := &extra\nif n < len(v) {\nslot = &v[n]\n}\n\n")
			g.readElem(&b, d.Elem, behind("slot"), r)
			b.printf("\nreturn n + 1\n}\n")
		default:
			g.readMapEntry(&b, d, name)
		}

		return b.String()
	})
}

func (g *gen) readMapEntry(b *body, d *wire.TypeDesc, name string) {
	entry := source{name: "entry", ptr: "&entry"}

	b.printf("func %s(r *%s.Reader, v *%s) {\nentry := r.Message()\n\n", name, g.wire, g.goType(d))
	b.printf("var (\nk %s\ne %s\n)\n\n", g.goType(d.Key), g.goType(d.Elem))
	b.printf("for entry.Next() {\nswitch entry.Num() {\ncase 1:\n")
	g.readElem(b, d.Key, at("k"), entry)
	b.printf("case 2:\n")
	g.readElem(b, d.Elem, at("e"), entry)
	b.printf("default:\nentry.Skip()\n}\n}\n\nr.Fail(entry.Err())\n\n")
	// A key that repeats replaces the entry, as protobuf has it.
	b.printf("if r.Err() != nil {\nreturn\n}\n\nv.Set(k, e)\n}\n")
}

// unwrapFn returns the name of the function that reads a collection held inside another one.
func (g *gen) unwrapFn(d *wire.TypeDesc) string {
	name := genPrefix + "Unwrap" + g.mangle(d)

	return g.need(name, func() string {
		var b, finish body

		w := source{name: "w", ptr: "&w"}
		state := g.state(&b, &finish, d, behind("v"), w, "")

		b.printf("for w.Next() {\nif w.Num() != 1 {\nw.Skip()\ncontinue\n}\n\n")
		g.readField(&b, d, behind("v"), w, state)
		b.printf("}\n\n%s", finish.String())

		return fmt.Sprintf("func %s(r *%s.Reader, v *%s) {\nw := r.Message()\n\n%s%s\nr.Fail(w.Err())\n}\n",
			name, g.wire, g.goType(d), b.vars(), b.String())
	})
}
