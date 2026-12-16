package wiregen

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/argus-labs/world-engine/world/wire"
)

// plainEqual reports whether Go's == on the type is the wire's equality: the type holds no
// float, whose NaNs == never equates, and no List or Map, which == cannot compare.
func plainEqual(d *wire.TypeDesc) bool {
	switch shapeOf(d) {
	case shapeBool, shapeSint, shapeUint, shapeString, shapeEntity, shapeFixed, shapeByteArray:
		return true
	case shapeFloat32, shapeFloat64, shapeList, shapeMap, shapeByteList:
		return false
	case shapeArray:
		return plainEqual(d.Elem)
	case shapeStruct:
		for i := range d.Fields {
			f := &d.Fields[i]
			// A field the wire does not carry is left to the field-by-field comparison, which
			// skips it as the encoding does.
			if f.Name == "_" || (f.Type.Kind == reflect.Array && f.Type.Len == 0) || !plainEqual(f.Type) {
				return false
			}
		}

		return true
	}

	return false
}

// equalFn returns the name of the function that compares two values of a type through pointers.
// Two values are equal exactly when they encode to the same bytes.
func (g *gen) equalFn(d *wire.TypeDesc) string {
	name := genPrefix + "Equal" + g.mangle(d)

	return g.need(name, func() string {
		var b body

		switch sh := shapeOf(d); {
		case plainEqual(d):
			b.printf("return *a == *b\n")
		case sh == shapeStruct:
			fields := g.structMessage(d).fields
			terms := make([]string, 0, len(fields))

			for _, f := range fields {
				terms = append(terms, g.equal(f.d, f.in("a"), f.in("b")))
			}

			if len(terms) == 0 {
				terms = []string{"true"}
			}

			b.printf("return %s\n", strings.Join(terms, " &&\n"))
		case sh == shapeArray:
			b.printf(
				"for i := range a {\nif !%s {\nreturn false\n}\n}\n\nreturn true\n",
				g.equal(d.Elem, at("a[i]"), at("b[i]")),
			)
		default:
			b.printf("return %s\n", g.equal(d, behind("a"), behind("b")))
		}

		return fmt.Sprintf("func %s(a, b *%s) bool {\n%s}\n", name, g.goType(d), b.String())
	})
}

// sameFn returns the name of the function that compares two values of a type passed by value.
func (g *gen) sameFn(d *wire.TypeDesc) string {
	name := genPrefix + "Same" + g.mangle(d)

	return g.need(name, func() string {
		return fmt.Sprintf("func %s(x, y %s) bool {\nreturn %s\n}\n", name, g.goType(d), g.equal(d, at("x"), at("y")))
	})
}

// equal returns the expression that compares the values at x and y.
func (g *gen) equal(d *wire.TypeDesc, x, y place) string {
	switch sh := shapeOf(d); {
	case plainEqual(d):
		return fmt.Sprintf("%s == %s", x.expr, y.expr)
	case sh == shapeFloat32:
		return fmt.Sprintf("%s.EqualFloat32(%s, %s)", g.wire, x.expr, y.expr)
	case sh == shapeFloat64:
		return fmt.Sprintf("%s.EqualFloat64(%s, %s)", g.wire, x.expr, y.expr)
	case sh == shapeList, sh == shapeMap, sh == shapeByteList:
		return fmt.Sprintf("%s.EqualFunc(%s, %s)", x.recv, y.expr, g.sameFn(d.Elem))
	default:
		return fmt.Sprintf("%s(%s, %s)", g.equalFn(d), x.ptr, y.ptr)
	}
}
