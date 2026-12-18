package wiregen

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/argus-labs/world-engine/world/wire"
)

// plainEqual reports whether Go's == on the type is the wire's equality: the type holds no
// float, whose NaNs == never equates, and no slice or map, which == cannot compare.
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
	name := genPrefix + "Equal" + g.mangleType(d)

	return g.need(name, func() string {
		var b body

		switch sh := shapeOf(d); {
		case plainEqual(d):
			b.printf("return *a == *b\n")
		case sh == shapeStruct:
			fields := wireFields(d)
			terms := make([]string, 0, len(fields))

			for _, f := range fields {
				terms = append(terms, g.equal(f.Type, at("a."+f.Name), at("b."+f.Name)))
			}

			if len(terms) == 0 {
				terms = []string{"true"}
			}

			b.printf("return %s\n", strings.Join(terms, " &&\n"))
		case sh == shapeArray:
			b.printf(
				"for i := range a {\nif %s {\nreturn false\n}\n}\n\nreturn true\n",
				g.notEqual(d.Elem, at("a[i]"), at("b[i]")),
			)
		case sh == shapeList:
			b.printf("x, y := *a, *b\nif len(x) != len(y) {\nreturn false\n}\n\n")
			b.printf("for i := range x {\nif %s {\nreturn false\n}\n}\n\nreturn true\n",
				g.notEqual(d.Elem, at("x[i]"), at("y[i]")))
		case sh == shapeMap:
			b.printf("x, y := *a, *b\nif len(x) != len(y) {\nreturn false\n}\n\n")
			b.printf("for k, e := range x {\nother, ok := y[k]\nif !ok || %s {\nreturn false\n}\n}\n\nreturn true\n",
				g.notEqual(d.Elem, each("e"), each("other")))
		default:
			b.printf("return %s\n", g.equal(d, behind("a"), behind("b")))
		}

		return fmt.Sprintf("func %s(a, b *%s) bool {\n%s}\n", name, g.goType(d), b.String())
	})
}

// sameFn returns the name of a noinline by-value equality helper, avoiding heap escapes when
// comparing map-loop variables of a recursive type.
func (g *gen) sameFn(d *wire.TypeDesc) string {
	name := genPrefix + "Same" + g.mangleType(d)

	return g.need(name, func() string {
		return fmt.Sprintf("//go:noinline\nfunc %s(x, y %s) bool {\nreturn %s(&x, &y)\n}\n",
			name, g.goType(d), g.equalFn(d))
	})
}

// equal returns the expression that compares the values at x and y for equality.
func (g *gen) equal(d *wire.TypeDesc, x, y place) string {
	switch sh := shapeOf(d); {
	case plainEqual(d):
		return fmt.Sprintf("%s == %s", x.expr, y.expr)
	case sh == shapeFloat32:
		return fmt.Sprintf("%s.EqualFloat32(%s, %s)", g.wire, x.expr, y.expr)
	case sh == shapeFloat64:
		return fmt.Sprintf("%s.EqualFloat64(%s, %s)", g.wire, x.expr, y.expr)
	case sh == shapeByteList:
		bytesPkg := g.importName("bytes", "bytes")
		return fmt.Sprintf("%s.Equal(%s, %s)", bytesPkg, x.expr, y.expr)
	case x.loop && g.recursive(d):
		return fmt.Sprintf("%s(%s, %s)", g.sameFn(d), x.expr, y.expr)
	default:
		return fmt.Sprintf("%s(%s, %s)", g.equalFn(d), x.ptr, y.ptr)
	}
}

// notEqual returns the expression that reports whether the values at x and y differ.
func (g *gen) notEqual(d *wire.TypeDesc, x, y place) string {
	if plainEqual(d) {
		return fmt.Sprintf("%s != %s", x.expr, y.expr)
	}

	return "!" + g.equal(d, x, y)
}
