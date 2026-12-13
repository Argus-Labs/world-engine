package wiregen

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// Names the generated C# uses for its own locals. A field's locals end in its number, so that
// no two of them meet.
const (
	csReader  = "r"
	csCounter = "c"
	csWriterV = "w"
	csValue   = "v"
	csDefault = "default"
)

// csScalar says how C# holds, reads and writes one scalar wire type.
type csScalar struct {
	// typ is the C# type, zero its zero value, and name what the reader's and the writer's
	// methods call the type.
	typ, zero, name string
	// plural names the reader method for a repeated field of the type and count the method that
	// counts the elements one field adds. Both are empty for a type that is never packed.
	plural, count string
}

func csScalarOf(k wire.RefKind) (csScalar, bool) {
	const (
		varints = "CountVarints"
		fixed64 = "CountFixed64"
	)

	switch k {
	case wire.RefBool:
		return csScalar{typ: "bool", zero: "false", name: "Bool", plural: "Bools", count: varints}, true
	case wire.RefSint32:
		return csScalar{typ: "int", zero: "0", name: "SInt32", plural: "SInt32s", count: varints}, true
	case wire.RefSint64:
		return csScalar{typ: "long", zero: "0", name: "SInt64", plural: "SInt64s", count: varints}, true
	case wire.RefUint32:
		return csScalar{typ: "uint", zero: "0", name: "UInt32", plural: "UInt32s", count: varints}, true
	case wire.RefUint64:
		return csScalar{typ: "ulong", zero: "0", name: "UInt64", plural: "UInt64s", count: varints}, true
	case wire.RefFloat:
		return csScalar{typ: "float", zero: "0f", name: "Float", plural: "Floats", count: "CountFixed32"}, true
	case wire.RefDouble:
		return csScalar{typ: "double", zero: "0d", name: "Double", plural: "Doubles", count: fixed64}, true
	case wire.RefString:
		return csScalar{typ: "string", zero: `""`, name: "String"}, true
	case wire.RefEntity:
		return csScalar{
			typ: csRuntime + "Entity", zero: csDefault, name: "Entity", plural: "Entities", count: fixed64,
		}, true
	case wire.RefFixed:
		return csScalar{
			typ: csRuntime + "Fixed", zero: csDefault, name: "Fixed", plural: "Fixeds", count: fixed64,
		}, true
	case wire.RefBytes, wire.RefStruct, wire.RefList, wire.RefArray, wire.RefMap:
	}

	return csScalar{}, false
}

// fixedBytes reports whether the type is a byte array, which travels as a bytes field.
func fixedBytes(r wire.TypeRef) bool {
	return r.Kind == wire.RefBytes && r.Len > 0
}

// typeOf returns the C# type that holds a field type.
func (g *csGen) typeOf(r wire.TypeRef) string {
	if s, ok := csScalarOf(r.Kind); ok {
		return s.typ
	}

	switch r.Kind { //nolint:exhaustive // the scalars are handled above
	case wire.RefStruct:
		return g.byName[r.Name].name
	case wire.RefList, wire.RefArray:
		return csRuntime + "WorldList<" + g.typeOf(*r.Elem) + ">"
	case wire.RefMap:
		return csRuntime + "WorldMap<" + g.typeOf(*r.Key) + ", " + g.typeOf(*r.Elem) + ">"
	default:
		return csRuntime + "WorldList<byte>"
	}
}

// mangle returns a name for a field type that is unique among field types and fits in a C#
// identifier.
func (g *csGen) mangle(r wire.TypeRef) string {
	if s, ok := csScalarOf(r.Kind); ok {
		return s.name
	}

	switch r.Kind { //nolint:exhaustive // the scalars are handled above
	case wire.RefStruct:
		// No scalar's name starts this way, so a struct named after one cannot be taken for it.
		return "T_" + strings.TrimPrefix(g.byName[r.Name].name, "@")
	case wire.RefList:
		return "List_" + g.mangle(*r.Elem)
	case wire.RefArray:
		return "Array" + strconv.Itoa(r.Len) + "_" + g.mangle(*r.Elem)
	case wire.RefMap:
		return "Map_" + g.mangle(*r.Key) + "_" + g.mangle(*r.Elem)
	default:
		if r.Len > 0 {
			return "Bytes" + strconv.Itoa(r.Len)
		}

		return "Bytes"
	}
}

// zeroOf returns the C# expression for the zero value of a field type. For most types that is
// the default value; an array's zero has all its elements, and so needs a value of its own.
func (g *csGen) zeroOf(r wire.TypeRef) string {
	if s, ok := csScalarOf(r.Kind); ok {
		return s.zero
	}

	if r.Kind == wire.RefArray || fixedBytes(r) {
		return g.zeroField(r)
	}

	return csDefault
}

// zeroField returns the static field that holds the zero value of an array type, declaring it
// the first time it is asked for.
func (g *csGen) zeroField(r wire.TypeRef) string {
	name := "Zero_" + g.mangle(r)

	if _, done := g.zeros[name]; !done {
		var init string

		if r.Kind == wire.RefArray {
			// The element's own zero is declared first: static fields are set in the order they
			// are written.
			init = fmt.Sprintf("%sWorldList.Repeat<%s>(%s, %d)",
				csRuntime, g.typeOf(*r.Elem), g.zeroOf(*r.Elem), r.Len)
		} else {
			init = fmt.Sprintf("new %s(new byte[%d])", g.typeOf(r), r.Len)
		}

		g.zeros[name] = fmt.Sprintf("internal static readonly %s %s = %s;", g.typeOf(r), name, init)
		g.zeroOrder = append(g.zeroOrder, name)
	}

	return g.wireClass() + "." + name
}

// csSlot is one field of a message being read: of a type, or of the wrapper of a nested
// collection.
type csSlot struct {
	num uint32
	ref wire.TypeRef
}

func (s csSlot) local(prefix string) string {
	return prefix + strconv.FormatUint(uint64(s.num), 10)
}

func (s csSlot) scalar() (csScalar, bool) {
	return csScalarOf(s.ref.Kind)
}

// elemScalar returns how the elements of a list or array are read, when they are packed.
func (s csSlot) packed() (csScalar, bool) {
	if s.ref.Kind != wire.RefList && s.ref.Kind != wire.RefArray {
		return csScalar{}, false
	}

	e, ok := csScalarOf(s.ref.Elem.Kind)

	return e, ok && e.plural != ""
}

// readMessage writes the statements that read the fields of the message the reader r is over,
// and returns the expression that holds each field's value once they have run.
func (g *csGen) readMessage(w *csWriter, slots []csSlot) []string {
	counted := false

	for _, s := range slots {
		w.lines(g.readDecl(s)...)

		counted = counted || s.ref.Kind == wire.RefList || s.ref.Kind == wire.RefMap
	}

	if counted {
		// A first pass counts the elements of every list and map, so that each is read straight
		// into an array of its final size.
		w.line("")
		w.line(csRuntime + "WireReader " + csCounter + " = " + csReader + ";")
		g.readLoop(w, csCounter, slots, func(s csSlot) {
			if count := s.readCount(); count != "" {
				w.line(count)
			}
		})

		for _, s := range slots {
			w.lines(g.readAlloc(s)...)
		}
	}

	w.line("")
	g.readLoop(w, csReader, slots, func(s csSlot) { g.readCase(w, s) })

	values := make([]string, 0, len(slots))

	for _, s := range slots {
		if s.ref.Kind == wire.RefArray {
			w.line(fmt.Sprintf("%sWireReader.ArrayDone(%s, %d);", csRuntime, s.local("i"), s.ref.Len))
		}

		values = append(values, g.readValue(s))
	}

	return values
}

// readLoop writes a loop over the fields of the reader rd, with one case for every slot that
// body writes something for.
func (g *csGen) readLoop(w *csWriter, rd string, slots []csSlot, body func(csSlot)) {
	w.lines("while ("+rd+".Next())", "{", "switch ("+rd+".Field)", "{")

	for _, s := range slots {
		if rd == csCounter && s.readCount() == "" {
			continue
		}

		w.line(fmt.Sprintf("case %d:", s.num))
		w.in()
		body(s)
		w.line("break;")
		w.out()
	}

	w.line("default:")
	w.in()
	w.lines(rd+".Skip();", "break;")
	w.out()
	w.lines("}", "}")
}

// readDecl declares what holds a field before it is read.
func (g *csGen) readDecl(s csSlot) []string {
	if sc, ok := s.scalar(); ok {
		return []string{sc.typ + " " + s.local("f") + " = " + sc.zero + ";"}
	}

	switch s.ref.Kind { //nolint:exhaustive // the scalars are handled above
	case wire.RefList, wire.RefMap:
		return []string{"int " + s.local("n") + " = 0;"}
	case wire.RefArray:
		return []string{
			g.typeOf(*s.ref.Elem) + "[]? " + s.local("f") + " = null;",
			"int " + s.local("i") + " = 0;",
		}
	default:
		return []string{g.typeOf(s.ref) + " " + s.local("f") + " = " + g.zeroOf(s.ref) + ";"}
	}
}

// readCount returns the statement that counts what the current field of the counting reader adds
// to a list or a map, or "" for a field that is not one.
func (s csSlot) readCount() string {
	if s.ref.Kind != wire.RefList && s.ref.Kind != wire.RefMap {
		return ""
	}

	if e, ok := s.packed(); ok {
		return s.local("n") + " += " + csCounter + "." + e.count + "();"
	}

	return s.local("n") + "++; " + csCounter + ".Skip();"
}

// readAlloc declares the arrays a list or a map is read into, at the size the count found.
func (g *csGen) readAlloc(s csSlot) []string {
	array := func(name, elem string) string {
		return fmt.Sprintf("%s[] %s = %s == 0 ? %sArray.Empty<%s>() : new %s;",
			elem, name, s.local("n"), csSystem, elem, csNewArray(elem, s.local("n")))
	}

	switch s.ref.Kind { //nolint:exhaustive // only lists and maps are counted
	case wire.RefList:
		return []string{array(s.local("f"), g.typeOf(*s.ref.Elem)), "int " + s.local("i") + " = 0;"}
	case wire.RefMap:
		return []string{
			array(s.local("k"), g.typeOf(*s.ref.Key)),
			array(s.local("v"), g.typeOf(*s.ref.Elem)),
			"int " + s.local("i") + " = 0;",
		}
	default:
		return nil
	}
}

// csNewArray returns the C# that makes an array of n elements of a type.
func csNewArray(elem, n string) string {
	return elem + "[" + n + "]"
}

// readCase writes the statements that read the current field of the reader into a slot.
func (g *csGen) readCase(w *csWriter, s csSlot) {
	f, i := s.local("f"), s.local("i")

	switch s.ref.Kind { //nolint:exhaustive // every other type is read by one expression
	case wire.RefList:
		if e, ok := s.packed(); ok {
			w.line(fmt.Sprintf("%s.Read%s(%s, ref %s);", csReader, e.plural, f, i))
		} else {
			w.line(fmt.Sprintf("%s[%s++] = %s;", f, i, g.readElem(*s.ref.Elem, csReader)))
		}
	case wire.RefArray:
		w.line(fmt.Sprintf("%s ??= new %s;", f, csNewArray(g.typeOf(*s.ref.Elem), strconv.Itoa(s.ref.Len))))

		if e, ok := s.packed(); ok {
			w.line(fmt.Sprintf("%s.Read%s(%s, ref %s);", csReader, e.plural, f, i))
		} else {
			elem := g.readElem(*s.ref.Elem, csReader)
			w.line(fmt.Sprintf("%s[%s.Slot(%d, ref %s)] = %s;", f, csReader, s.ref.Len, i, elem))
		}
	case wire.RefMap:
		g.readEntry(w, s)
	default:
		w.line(f + " = " + g.readElem(s.ref, csReader) + ";")
	}
}

// readEntry writes the statements that read one entry of a map field.
func (g *csGen) readEntry(w *csWriter, s csSlot) {
	const entry = "e"

	key, value := *s.ref.Key, *s.ref.Elem

	w.lines(
		"{",
		csRuntime+"WireReader "+entry+" = "+csReader+".ReadMessage();",
		g.typeOf(key)+" key = "+g.zeroOf(key)+";",
		g.typeOf(value)+" value = "+g.zeroOf(value)+";",
		"while ("+entry+".Next())",
		"{",
		"switch ("+entry+".Field)",
		"{",
		"case 1:",
	)
	w.in()
	w.lines("key = "+g.readElem(key, entry)+";", "break;")
	w.out()
	w.line("case 2:")
	w.in()
	w.lines("value = "+g.readElem(value, entry)+";", "break;")
	w.out()
	w.line("default:")
	w.in()
	w.lines(entry+".Skip();", "break;")
	w.out()
	w.lines(
		"}",
		"}",
		"",
		s.local("k")+"["+s.local("i")+"] = key;",
		s.local("v")+"["+s.local("i")+"] = value;",
		s.local("i")+"++;",
		"}",
	)
}

// readElem returns the expression that reads the current field of the reader rd as one value: a
// field of a message, an element of a repeated field, or the key or value of a map entry. A
// collection in that place is inside a wrapper message.
func (g *csGen) readElem(r wire.TypeRef, rd string) string {
	if s, ok := csScalarOf(r.Kind); ok {
		return rd + ".Read" + s.name + "()"
	}

	switch r.Kind { //nolint:exhaustive // the scalars are handled above
	case wire.RefStruct:
		return g.wireClass() + ".Field" + g.codecName(r.Name) + "(ref " + rd + ")"
	case wire.RefList, wire.RefArray, wire.RefMap:
		return g.wireClass() + "." + g.unwrapFn(r) + "(ref " + rd + ")"
	default:
		if r.Len > 0 {
			return fmt.Sprintf("%s.ReadByteArray(%d, %s)", rd, r.Len, g.zeroField(r))
		}

		return rd + ".ReadBytes()"
	}
}

// readValue returns the expression for a slot's value once the message is read.
func (g *csGen) readValue(s csSlot) string {
	f := s.local("f")

	switch s.ref.Kind { //nolint:exhaustive // every other type is held as its value
	case wire.RefList:
		return "new " + g.typeOf(s.ref) + "(" + f + ")"
	case wire.RefArray:
		return f + " == null ? " + g.zeroField(s.ref) + " : new " + g.typeOf(s.ref) + "(" + f + ")"
	case wire.RefMap:
		return g.typeOf(s.ref) + ".FromWire(" + s.local("k") + ", " + s.local("v") + ")"
	default:
		return f
	}
}

// codecName returns the part of a type's reader, writer and JSON function names that names the
// type.
func (g *csGen) codecName(wireName string) string {
	return strings.TrimPrefix(g.byName[wireName].name, "@")
}

// unwrapFn returns the name of the function that reads a collection nested in another
// collection out of its wrapper message, writing the function the first time it is asked for.
func (g *csGen) unwrapFn(r wire.TypeRef) string {
	name := "Unwrap_" + g.mangle(r)
	if _, done := g.unwrap[name]; done {
		return name
	}

	// Entered before it is written: writing it may ask for others.
	g.unwrap[name] = ""
	g.unwrapOrder = append(g.unwrapOrder, name)

	w := &csWriter{depth: 2}
	w.lines(
		fmt.Sprintf("internal static %s %s(ref %sWireReader outer)", g.typeOf(r), name, csRuntime),
		"{",
		csRuntime+"WireReader "+csReader+" = outer.ReadMessage();",
	)

	values := g.readMessage(w, []csSlot{{num: 1, ref: r}})

	w.lines("", "return "+values[0]+";", "}")

	g.unwrap[name] = w.b.String()

	return name
}

// tmp returns a name for a local of a writer or JSON function that no other local of the
// function has.
func (g *csGen) tmp(n *int, prefix string) string {
	*n++

	return prefix + strconv.Itoa(*n)
}

// appendField writes the statements that write the value x as field num of a message, and write
// nothing when the value is zero.
func (g *csGen) appendField(w *csWriter, n *int, num string, r wire.TypeRef, x string) {
	if s, ok := csScalarOf(r.Kind); ok {
		w.line(fmt.Sprintf("%s.Append%s(%s, %s);", csWriterV, s.name, num, x))
		return
	}

	switch r.Kind { //nolint:exhaustive // the scalars are handled above
	case wire.RefStruct:
		start := g.tmp(n, "s")
		w.lines(
			fmt.Sprintf("int %s = %s.BeginMessage(%s);", start, csWriterV, num),
			fmt.Sprintf("%s.Write%s(%s, %s);", g.wireClass(), g.codecName(r.Name), csWriterV, x),
			fmt.Sprintf("%s.EndField(%s, %s);", csWriterV, num, start),
		)
	case wire.RefList:
		g.appendList(w, n, num, r, x)
	case wire.RefArray:
		g.appendArray(w, n, num, r, x)
	case wire.RefMap:
		g.appendMap(w, n, num, r, x)
	default:
		if r.Len > 0 {
			w.line(fmt.Sprintf("%s.AppendByteArray(%s, %s.AsSpan(), %d);", csWriterV, num, x, r.Len))
		} else {
			w.line(fmt.Sprintf("%s.AppendBytes(%s, %s.AsSpan());", csWriterV, num, x))
		}
	}
}

// span declares a span over the elements of the list x and returns its name.
func (g *csGen) span(w *csWriter, n *int, elem wire.TypeRef, x string) string {
	name := g.tmp(n, "l")
	w.line(fmt.Sprintf("%sReadOnlySpan<%s> %s = %s.AsSpan();", csSystem, g.typeOf(elem), name, x))

	return name
}

// each opens a loop over a span and returns the expression for the element.
func (g *csGen) each(w *csWriter, n *int, span string) string {
	i := g.tmp(n, "i")
	w.lines(fmt.Sprintf("for (int %s = 0; %s < %s.Length; %s++)", i, i, span, i), "{")

	return span + "[" + i + "]"
}

func (g *csGen) appendList(w *csWriter, n *int, num string, r wire.TypeRef, x string) {
	list := g.span(w, n, *r.Elem, x)
	w.lines("if ("+list+".Length != 0)", "{")

	if e, ok := csScalarOf(r.Elem.Kind); ok && e.plural != "" {
		start := g.tmp(n, "s")
		w.line(fmt.Sprintf("int %s = %s.BeginMessage(%s);", start, csWriterV, num))
		w.line(fmt.Sprintf("%s.Pack%s(%s);", csWriterV, e.name, g.each(w, n, list)))
		w.lines("}", "", fmt.Sprintf("%s.EndMessage(%s);", csWriterV, start))
	} else {
		g.putField(w, n, num, *r.Elem, g.each(w, n, list))
		w.line("}")
	}

	w.line("}")
}

func (g *csGen) appendArray(w *csWriter, n *int, num string, r wire.TypeRef, x string) {
	array := g.span(w, n, *r.Elem, x)
	start := g.tmp(n, "s")

	// An array with no elements at all is one that was never set, which is all zero.
	w.lines(fmt.Sprintf("if (%sWireWriter.CheckArray(%s.Length, %d))", csRuntime, array, r.Len), "{")

	if e, ok := csScalarOf(r.Elem.Kind); ok && e.plural != "" {
		w.line(fmt.Sprintf("int %s = %s.BeginMessage(%s);", start, csWriterV, num))
		w.line(fmt.Sprintf("%s.Pack%s(%s);", csWriterV, e.name, g.each(w, n, array)))
		w.lines("}", "", fmt.Sprintf("%s.EndPackedArray(%s, %s);", csWriterV, num, start))
	} else {
		w.line(fmt.Sprintf("int %s = %s.Length;", start, csWriterV))
		g.putField(w, n, num, *r.Elem, g.each(w, n, array))
		w.lines("}", "", fmt.Sprintf("%s.EndArray(%s, %s, %d);", csWriterV, num, start, r.Len))
	}

	w.line("}")
}

func (g *csGen) appendMap(w *csWriter, n *int, num string, r wire.TypeRef, x string) {
	entries, keys, values, i, start := g.tmp(n, "m"), g.tmp(n, "k"), g.tmp(n, "v"), g.tmp(n, "i"), g.tmp(n, "s")

	w.lines(
		fmt.Sprintf("%s %s = %s;", g.typeOf(r), entries, x),
		fmt.Sprintf("%sReadOnlySpan<%s> %s = %s.Keys;", csSystem, g.typeOf(*r.Key), keys, entries),
		fmt.Sprintf("%sReadOnlySpan<%s> %s = %s.Values;", csSystem, g.typeOf(*r.Elem), values, entries),
		fmt.Sprintf("for (int %s = 0; %s < %s.Length; %s++)", i, i, keys, i),
		"{",
		fmt.Sprintf("int %s = %s.BeginMessage(%s);", start, csWriterV, num),
	)
	g.putField(w, n, "1", *r.Key, keys+"["+i+"]")
	g.putField(w, n, "2", *r.Elem, values+"["+i+"]")
	w.lines(fmt.Sprintf("%s.EndMessage(%s);", csWriterV, start), "}")
}

// putField writes the statements that write the value x as field num whatever its value: as an
// element of a repeated field, or as the key or value of a map entry. A collection is wrapped in
// a message there.
func (g *csGen) putField(w *csWriter, n *int, num string, r wire.TypeRef, x string) {
	if s, ok := csScalarOf(r.Kind); ok {
		w.line(fmt.Sprintf("%s.Put%s(%s, %s);", csWriterV, s.name, num, x))
		return
	}

	if r.Kind == wire.RefBytes {
		if r.Len > 0 {
			w.line(fmt.Sprintf("%s.PutByteArray(%s, %s.AsSpan(), %d);", csWriterV, num, x, r.Len))
		} else {
			w.line(fmt.Sprintf("%s.PutBytes(%s, %s.AsSpan());", csWriterV, num, x))
		}

		return
	}

	start := g.tmp(n, "s")
	w.line(fmt.Sprintf("int %s = %s.BeginMessage(%s);", start, csWriterV, num))

	if r.Kind == wire.RefStruct {
		w.line(fmt.Sprintf("%s.Write%s(%s, %s);", g.wireClass(), g.codecName(r.Name), csWriterV, x))
	} else {
		g.appendField(w, n, "1", r, x)
	}

	w.line(fmt.Sprintf("%s.EndMessage(%s);", csWriterV, start))
}

// jsonValue writes the statements that write the value x as canonical JSON.
func (g *csGen) jsonValue(w *csWriter, n *int, r wire.TypeRef, x string) {
	if _, ok := csScalarOf(r.Kind); ok {
		w.line(csWriterV + ".Value(" + x + ");")
		return
	}

	switch r.Kind { //nolint:exhaustive // the scalars are handled above
	case wire.RefStruct:
		w.line(fmt.Sprintf("%s.Json%s(%s, %s);", g.wireClass(), g.codecName(r.Name), csWriterV, x))
	case wire.RefList, wire.RefArray:
		list := g.span(w, n, *r.Elem, x)
		w.line(csWriterV + ".BeginArray();")
		g.jsonValue(w, n, *r.Elem, g.each(w, n, list))
		w.lines("}", "", csWriterV+".EndArray();")
	case wire.RefMap:
		entries, keys, values, i := g.tmp(n, "m"), g.tmp(n, "k"), g.tmp(n, "v"), g.tmp(n, "i")

		w.lines(
			fmt.Sprintf("%s %s = %s;", g.typeOf(r), entries, x),
			fmt.Sprintf("%sReadOnlySpan<%s> %s = %s.Keys;", csSystem, g.typeOf(*r.Key), keys, entries),
			fmt.Sprintf("%sReadOnlySpan<%s> %s = %s.Values;", csSystem, g.typeOf(*r.Elem), values, entries),
			csWriterV+".BeginObject();",
			fmt.Sprintf("for (int %s = 0; %s < %s.Length; %s++)", i, i, keys, i),
			"{",
			fmt.Sprintf("%s.Name(%s[%s]);", csWriterV, keys, i),
		)
		g.jsonValue(w, n, *r.Elem, values+"["+i+"]")
		w.lines("}", "", csWriterV+".EndObject();")
	default:
		w.line(csWriterV + ".Bytes(" + x + ".AsSpan());")
	}
}

// codec writes the reader, the writer when a client encodes the type, and the JSON writer of
// one type.
func (g *csGen) codec(w *csWriter, ct *csType) {
	name := strings.TrimPrefix(ct.name, "@")
	reader := csRuntime + "WireReader"

	w.lines(
		"",
		fmt.Sprintf("internal static %s Read%s(ref %s %s)", ct.name, name, reader, csReader),
		"{",
	)

	slots := make([]csSlot, 0, len(ct.fields))
	for _, f := range ct.fields {
		slots = append(slots, csSlot{num: f.f.Number, ref: f.f.Type})
	}

	values := g.readMessage(w, slots)

	w.lines(
		"",
		"return new "+ct.name+"("+strings.Join(values, ", ")+");",
		"}",
		"",
		fmt.Sprintf("internal static %s Field%s(ref %s outer)", ct.name, name, reader),
		"{",
		reader+" "+csReader+" = outer.ReadMessage();",
		"return Read"+name+"(ref "+csReader+");",
		"}",
	)

	if ct.writes {
		w.lines(
			"",
			fmt.Sprintf("internal static void Write%s(%sWireWriter %s, in %s %s)",
				name, csRuntime, csWriterV, ct.name, csValue),
			"{",
		)

		n := 0
		for _, f := range ct.fields {
			g.appendField(w, &n, strconv.FormatUint(uint64(f.f.Number), 10), f.f.Type, csValue+"."+f.prop)
		}

		w.line("}")
	}

	w.lines(
		"",
		fmt.Sprintf("internal static void Json%s(%sJsonWriter %s, in %s %s)",
			name, csRuntime, csWriterV, ct.name, csValue),
		"{",
		csWriterV+".BeginObject();",
	)

	n := 0

	for _, f := range ct.fields {
		w.line(csWriterV + ".Name(" + csString(f.f.Name) + ");")
		g.jsonValue(w, &n, f.f.Type, csValue+"."+f.prop)
	}

	w.lines(csWriterV+".EndObject();", "}")
}

// structDecl writes the struct that holds one type.
func (g *csGen) structDecl(w *csWriter, ct *csType) {
	what := fmt.Sprintf("The %s %s.", ct.t.Kind, ct.t.Name)
	if ct.t.Kind.Registered() {
		what = fmt.Sprintf("The %s %s, type ID %d.", ct.t.Kind, ct.t.Name, ct.t.ID)
	}

	w.lines("", "/// <summary>"+what+"</summary>", "public readonly struct "+ct.name, "{")

	if len(ct.fields) == 0 {
		w.line("}")
		return
	}

	params := make([]string, 0, len(ct.fields))
	backed := false

	for _, f := range ct.fields {
		params = append(params, g.typeOf(f.f.Type)+" "+f.param)

		if backing := g.backing(f); backing != "" {
			w.line(backing)

			backed = true
		}
	}

	if backed {
		w.line("")
	}

	w.lines("public "+ct.name+"("+strings.Join(params, ", ")+")", "{")

	for _, f := range ct.fields {
		if g.backing(f) != "" {
			w.line("_" + strings.TrimPrefix(f.param, "@") + " = " + f.param + ";")
		} else {
			w.line(f.prop + " = " + f.param + ";")
		}
	}

	w.line("}")

	for _, f := range ct.fields {
		w.lines("", g.property(f))
	}

	w.line("}")
}

// backing returns the declaration of the field behind a property whose zero value is not the
// default value of its C# type: a string, which is never null, and an array, which always has
// all its elements. It returns "" for any other field.
func (g *csGen) backing(f csField) string {
	r := f.f.Type
	name := "_" + strings.TrimPrefix(f.param, "@")

	switch {
	case r.Kind == wire.RefString:
		return "private readonly string? " + name + ";"
	case r.Kind == wire.RefArray, fixedBytes(r):
		return "private readonly " + g.typeOf(r) + " " + name + ";"
	}

	return ""
}

// property returns the declaration of the property that holds a field.
func (g *csGen) property(f csField) string {
	r := f.f.Type
	name := "_" + strings.TrimPrefix(f.param, "@")
	head := "public " + g.typeOf(r) + " " + f.prop

	switch {
	case r.Kind == wire.RefString:
		return head + " => " + name + ` ?? "";`
	case r.Kind == wire.RefArray, fixedBytes(r):
		return head + " => " + name + ".Count == 0 ? " + g.zeroField(r) + " : " + name + ";"
	}

	return head + " { get; }"
}

// apiClass writes the API class of one module: a method for each command and an event for each
// event.
func (g *csGen) apiClass(w *csWriter, mod *csModule) {
	session := csRuntime + "ShardSession"

	w.lines(
		"",
		"/// <summary>The commands and events of the module "+mod.name+".</summary>",
		"public sealed class "+mod.api,
		"{",
		"private readonly "+session+" _session;",
	)

	for i, ev := range mod.events {
		w.line(fmt.Sprintf("private readonly %sEventStream<%s> _event%d;", csRuntime, ev.name, i))
	}

	w.lines(
		"",
		"public "+mod.api+"("+session+" session)",
		"{",
		"_session = session ?? throw new "+csSystem+"ArgumentNullException(nameof(session));",
	)

	for i, ev := range mod.events {
		w.line(fmt.Sprintf("_event%d = session.Events(%s.%s);", i, g.schemaClass(), ev.name))
	}

	w.line("}")

	for _, cmd := range mod.commands {
		params := make([]string, 0, len(cmd.fields))
		args := make([]string, 0, len(cmd.fields))

		for _, f := range cmd.fields {
			params = append(params, g.typeOf(f.f.Type)+" "+f.param)
			args = append(args, f.param)
		}

		body := "default"
		if len(args) > 0 {
			body = "new " + cmd.name + "(" + strings.Join(args, ", ") + ")"
		}

		w.lines(
			"",
			"/// <summary>",
			"/// Sends the command "+cmd.t.Name+". The task completes when the shard's reply arrives, in the",
			"/// frame that carries the command's effects.",
			"/// </summary>",
			fmt.Sprintf("public %sThreading.Tasks.Task<%sResult> %s(%s)",
				csSystem, csRuntime, cmd.bare, strings.Join(params, ", ")),
			"{",
			fmt.Sprintf("return _session.Send<%s>(%s.%s, %s);", cmd.name, g.schemaClass(), cmd.name, body),
			"}",
		)
	}

	for i, ev := range mod.events {
		w.lines(
			"",
			"/// <summary>Raised for each event "+ev.t.Name+" this session receives.</summary>",
			fmt.Sprintf("public event %sAction<%s> %s", csSystem, ev.name, ev.bare),
			"{",
			fmt.Sprintf("add => _event%d.Subscribe(value);", i),
			fmt.Sprintf("remove => _event%d.Unsubscribe(value);", i),
			"}",
		)
	}

	w.line("}")
}

// shardDecl writes the class that holds a session and the API of every module.
func (g *csGen) shardDecl(w *csWriter) {
	session := csRuntime + "ShardSession"
	shard := g.shardClass()

	w.lines(
		"",
		"/// <summary>",
		"/// A session with a shard of this schema: its state, and the API of each of its modules.",
		"/// </summary>",
		"public sealed class "+shard+" : "+csRuntime+"IWorldShard",
		"{",
		"public static "+csRuntime+"WorldProject Project { get; } = new "+csRuntime+"WorldProject("+
			csString(g.project.GameID)+", "+csString(g.project.AuthURL)+");",
		"public string ShardId => "+csString(g.project.ShardID)+";",
		"string "+csRuntime+"IWorldShard.GameId => Project.GameId;",
		"",
		"public "+shard+"()",
		csIndent+": this(new "+session+"("+g.schemaClass()+".Schema))",
		"{",
		"}",
		"",
		"public "+shard+"("+session+" session)",
		"{",
		"Session = session ?? throw new "+csSystem+"ArgumentNullException(nameof(session));",
		"if (!"+csSystem+"Object.ReferenceEquals(session.Schema, "+g.schemaClass()+".Schema))",
		"{",
		"throw new "+csSystem+"ArgumentException(\"the session is of another schema\", nameof(session));",
		"}",
	)

	if len(g.modules) > 0 {
		w.line("")
	}

	for _, mod := range g.modules {
		w.line(mod.prop + " = new " + mod.api + "(session);")
	}

	w.lines(
		"}",
		"",
		"/// <summary>The session: its status, its transport and what it is waiting for.</summary>",
		"public "+session+" Session { get; }",
		"",
		"/// <summary>The state this session may see.</summary>",
		"public "+csRuntime+"StateMirror State => Session.State;",
	)

	for _, mod := range g.modules {
		w.lines(
			"",
			"/// <summary>The commands and events of the module "+mod.name+".</summary>",
			"public "+mod.api+" "+mod.prop+" { get; }",
		)
	}

	w.line("}")
}

// schemaDecl writes the class that holds the protocol epoch, the schema hash and the
// registration of every type by its type ID.
func (g *csGen) schemaDecl(w *csWriter) {
	hash := g.lock.Hash()

	literal := make([]string, 0, len(hash))
	for _, b := range hash {
		literal = append(literal, fmt.Sprintf("0x%02x", b))
	}

	w.lines(
		"",
		"/// <summary>",
		"/// The schema this file was generated from: what the client says in its hello, and every type",
		"/// a frame can name, by its type ID.",
		"/// </summary>",
		"public static class "+g.schemaClass(),
		"{",
		"/// <summary>The protocol epoch of the world.lock. A shard serves this client only at that epoch.</summary>",
		fmt.Sprintf("public const uint ProtocolEpoch = %d;", g.lock.Epoch),
		"",
		"/// <summary>The schema hash of the world.lock, in hex.</summary>",
		fmt.Sprintf("public const string SchemaHashHex = \"%x\";", hash),
		"",
		"/// <summary>The schema hash of the world.lock: opaque bytes, compared for equality only.</summary>",
		"public static "+csSystem+"ReadOnlySpan<byte> SchemaHash => new byte[]",
		"{",
	)

	const perLine = 8
	for chunk := range slices.Chunk(literal, perLine) {
		w.line(strings.Join(chunk, ", ") + ",")
	}

	w.line("};")

	registered := make([]string, 0, len(g.types))

	for _, ct := range g.types {
		var kind, extra string

		switch ct.t.Kind { //nolint:exhaustive // a struct is not registered, and queues and signals are left out
		case wire.KindComponent:
			kind = "TableType"
		case wire.KindSingleton:
			kind = "SingletonType"
		case wire.KindEvent:
			kind = "EventType"
		case wire.KindCommand:
			kind, extra = "CommandType", g.wireClass()+".Write"+g.codecName(ct.t.Name)+", "
		default:
			continue
		}

		typ := csRuntime + kind + "<" + ct.name + ">"
		codec := g.codecName(ct.t.Name)

		w.lines(
			"",
			fmt.Sprintf("/// <summary>The %s %s.</summary>", ct.t.Kind, ct.t.Name),
			fmt.Sprintf("public static readonly %s %s =", typ, ct.name),
		)
		w.in()
		w.line(fmt.Sprintf("new %s(%d, %s, %s.Read%s, %s%s.Json%s);",
			typ, ct.t.ID, csString(ct.t.Name), g.wireClass(), codec, extra, g.wireClass(), codec))
		w.out()

		registered = append(registered, ct.name)
	}

	w.lines(
		"",
		"/// <summary>Every registered type. A session is made from it.</summary>",
		"public static readonly "+csRuntime+"Schema Schema = new "+csRuntime+"Schema(",
	)
	w.in()
	w.line("ProtocolEpoch,")

	if len(registered) == 0 {
		w.line("SchemaHash);")
	} else {
		w.line("SchemaHash,")
	}

	for i, name := range registered {
		end := ","
		if i == len(registered)-1 {
			end = ");"
		}

		w.line(name + end)
	}

	w.out()
	w.line("}")
}

// file assembles the generated file.
func (g *csGen) file() []byte {
	body := &csWriter{depth: 1}

	for _, ct := range g.types {
		g.structDecl(body, ct)
	}

	for _, mod := range g.modules {
		g.apiClass(body, mod)
	}

	g.shardDecl(body)
	g.schemaDecl(body)

	codecs := &csWriter{depth: 2}
	for _, ct := range g.types {
		g.codec(codecs, ct)
	}

	hash := g.lock.Hash()

	out := &csWriter{}
	out.lines(
		"// Code generated by world gen. DO NOT EDIT.",
		"//",
		"// The C# client code for the wire schema that world.lock pins, at protocol epoch "+
			strconv.FormatUint(uint64(g.lock.Epoch), 10)+" and",
		fmt.Sprintf("// schema hash %x. It needs the WorldEngine.World runtime and nothing else.", hash[:6]),
		"",
		"#nullable enable",
		"",
		"namespace "+g.ns,
		"{",
	)

	// The first declaration follows the brace with no blank line.
	out.b.WriteString(strings.TrimPrefix(body.b.String(), "\n"))

	out.lines(
		"",
		"/// <summary>The readers and writers of the types above, for the generated code alone.</summary>",
		"internal static class "+g.wireClass(),
		"{",
	)

	for _, name := range g.zeroOrder {
		out.line(g.zeros[name])
	}

	slices.Sort(g.unwrapOrder)

	unwraps := make([]string, 0, len(g.unwrapOrder))
	for _, name := range g.unwrapOrder {
		unwraps = append(unwraps, "\n"+g.unwrap[name])
	}

	members := codecs.b.String() + strings.Join(unwraps, "")
	if len(g.zeroOrder) == 0 {
		members = strings.TrimPrefix(members, "\n")
	}

	out.b.WriteString(members)
	out.lines("}", "}")

	return []byte(out.b.String())
}
