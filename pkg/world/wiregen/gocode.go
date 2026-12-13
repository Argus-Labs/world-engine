package wiregen

import (
	"fmt"
	"go/format"
	"go/types"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// This file writes the Go codecs. The code it emits must do exactly what the reflection codec in
// package wire does, one statement for each of its cases: the tests hold the two to the same
// bytes, the same decoded values and the same equality.
//
// A registered type, and every struct one holds, gets three functions that work on the value as a
// message: wireAppend<T> writes its fields, wireDecode<T> reads them, wireEqual<T> compares two
// values. A list, array or map type gets helpers of its own, shared by every field of that type:
// wireField<T> writes it as a field, wireRead<T> reads one occurrence of the field, and
// wireWrap<T> and wireUnwrap<T> carry it inside another collection. wireSame<T> compares two
// values passed by value, which is what List.EqualFunc and Map.EqualFunc call.

// shape is how the wire carries a described type. It mirrors the kinds of the reflection codec.
type shape uint8

const (
	shapeBool shape = iota + 1
	shapeSint
	shapeUint
	shapeFloat32
	shapeFloat64
	shapeString
	shapeEntity
	shapeFixed
	shapeStruct
	shapeList
	shapeArray
	shapeMap
	shapeByteList
	shapeByteArray
)

func shapeOf(d *wire.TypeDesc) shape {
	switch d.Special {
	case wire.SpecialEntity:
		return shapeEntity
	case wire.SpecialFixed:
		return shapeFixed
	case wire.SpecialList:
		if plainByte(d.Elem) {
			return shapeByteList
		}

		return shapeList
	case wire.SpecialMap:
		return shapeMap
	case wire.NotSpecial:
	}

	switch d.Kind { //nolint:exhaustive // wire.Build has already refused every other kind
	case reflect.Bool:
		return shapeBool
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return shapeSint
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return shapeUint
	case reflect.Float32:
		return shapeFloat32
	case reflect.Float64:
		return shapeFloat64
	case reflect.String:
		return shapeString
	case reflect.Array:
		if plainByte(d.Elem) {
			return shapeByteArray
		}

		return shapeArray
	default:
		return shapeStruct
	}
}

// plainByte reports whether d is the unnamed uint8 type, whose lists and arrays travel as bytes.
func plainByte(d *wire.TypeDesc) bool {
	return d.Kind == reflect.Uint8 && d.Name == "" && d.Special == wire.NotSpecial
}

// helper returns the part of a wire helper's name that says which scalar it handles, as in
// wire.AppendSint, and reports whether the shape is a scalar that has such helpers.
func (s shape) helper() (string, bool) {
	switch s {
	case shapeBool:
		return "Bool", true
	case shapeSint:
		return "Sint", true
	case shapeUint:
		return "Uint", true
	case shapeFloat32:
		return "Float32", true
	case shapeFloat64:
		return "Float64", true
	case shapeString:
		return "String", true
	case shapeEntity:
		return "Fixed64", true
	case shapeFixed:
		return "Sfixed64", true
	case shapeStruct, shapeList, shapeArray, shapeMap, shapeByteList, shapeByteArray:
	}

	return "", false
}

// packable reports whether a list or array of this shape is written as one packed field.
func (s shape) packable() bool {
	switch s {
	case shapeBool, shapeSint, shapeUint, shapeFloat32, shapeFloat64, shapeEntity, shapeFixed:
		return true
	case shapeString, shapeStruct, shapeList, shapeArray, shapeMap, shapeByteList, shapeByteArray:
	}

	return false
}

// Names the generated functions use for their own variables. An import is never given one.
var genLocals = []string{ //nolint:gochecknoglobals // a constant list
	"a", "b", "e", "entry", "extra", "first", "i", "items", "k", "n", "num", "r", "slot", "sub", "v", "w", "x", "y",
}

const (
	genWireLock   = "wireLock"
	genWireLockFn = "WireLock"
	genCodecsFn   = "WireCodecs"
	genDefinition = "Definition"
	genCatalog    = "WireCatalog"
	genPrefix     = "wire"
)

// place is somewhere generated code reads or writes a value: how to name the value, how to name
// a pointer to it, and what to call methods on, index or slice.
type place struct {
	expr, ptr, recv string
	// loop is set for the variable of a range loop over a List or a Map.
	loop bool
}

// at is the place of an addressable expression, such as v.Health or e.
func at(expr string) place {
	return place{expr: expr, ptr: "&" + expr, recv: expr}
}

// each is the place of the variable of a range loop over a List or a Map.
func each(name string) place {
	p := at(name)
	p.loop = true

	return p
}

// behind is the place a pointer variable points at.
func behind(ptr string) place {
	return place{expr: "*" + ptr, ptr: ptr, recv: ptr}
}

// source is the reader generated code reads from: its name, and how to pass it on.
type source struct {
	name, ptr string
}

// gen writes the generated file of one package.
type gen struct {
	src  *Source
	pkg  *SourcePackage
	lock *wire.Lock

	// imports maps an import path to the name the file gives it, and names holds those names.
	imports map[string]string
	names   map[string]struct{}
	// mangled is the name each type has inside function names, and taken the types that own them.
	mangled map[*wire.TypeDesc]string
	taken   map[string]*wire.TypeDesc
	// funcs holds the source of every function by name. queue holds the ones still to be written.
	funcs map[string]string
	queue []pending
	err   error

	// wire is the name the file gives package wire, which every generated file imports.
	wire string
}

type pending struct {
	name string
	emit func() string
}

// goFile returns the source of the generated file of one package: the codecs of the types its
// modules register. embedLock is set for the package world.lock is written next to, which
// then carries the lock in the binary.
func (s *Source) goFile(pkg *SourcePackage, lock *wire.Lock, embedLock bool) ([]byte, error) {
	g := &gen{
		src: s, pkg: pkg, lock: lock,
		imports: make(map[string]string),
		names:   make(map[string]struct{}),
		mangled: make(map[*wire.TypeDesc]string),
		taken:   make(map[string]*wire.TypeDesc),
		funcs:   make(map[string]string),
	}

	g.wire = g.importName(wire.CorePkgPath()+"/wire", "wire")

	var codecs strings.Builder

	for _, decl := range pkg.Decls {
		msg, err := g.message(decl.Type, decl.Name)
		if err != nil {
			return nil, err
		}

		fingerprint, _ := lock.Fingerprint(decl.Name)

		fmt.Fprintf(&codecs, "%s.GeneratedCodec(0x%016x, %s, %s, %s), // %s\n",
			g.wire, fingerprint, g.appendFn(msg), g.decodeFn(msg), g.equalFn(decl.Type), decl.Name)
	}

	for len(g.queue) > 0 {
		next := g.queue[0]
		g.queue = g.queue[1:]
		g.funcs[next.name] = next.emit()
	}

	if g.err != nil {
		return nil, g.err
	}

	return g.file(codecs.String(), embedLock)
}

// definition preserves the manifest's parameter types, including configuration
// from another package. Parameter names are local to the generated file.
func (g *gen) definition() string {
	core := g.importName(wire.CorePkgPath(), "world")
	server := g.importName(wire.CorePkgPath()+"/server", "server")
	fn := g.pkg.game

	var params, args []string

	for param := range fn.Signature().Params().Variables() {
		name := fmt.Sprintf("arg%d", len(args))
		if name == fn.Name() {
			name += "_"
		}

		params = append(params, name+" "+types.TypeString(param.Type(), g.qualifier))
		args = append(args, name)
	}

	config := "configure"
	if config == fn.Name() {
		config += "_"
	}

	params = append(params, config+" ...func(*"+server+".Options)")

	catalog := fmt.Sprintf(`// %s binds a world schema to the generated lock and codecs.
func %s(schema []%s.SchemaEntry) (*%s.Catalog, error) {
	return %s.BindText(schema, %s(), %s()...)
}

`, genCatalog, genCatalog, core, g.wire, g.wire, genWireLockFn, genCodecsFn)

	return catalog + fmt.Sprintf(`// %s binds the game manifest to its generated protocol.
func %s(%s) %s.Definition {
	return %s.Define(%s(%s), %s(), %s(), %s...)
}

`, genDefinition, genDefinition, strings.Join(params, ", "), core, server, fn.Name(), strings.Join(args, ", "),
		genWireLockFn, genCodecsFn, config)
}

// file assembles the generated file from its parts.
func (g *gen) file(codecs string, embedLock bool) ([]byte, error) {
	names := make([]string, 0, len(g.funcs)+3)
	for name := range g.funcs {
		names = append(names, name)
	}

	slices.Sort(names)

	declared := append([]string{genCodecsFn}, names...)
	if embedLock {
		declared = append(declared, genWireLock, genWireLockFn)
	}

	definition := ""

	if g.pkg.game != nil {
		declared = append(declared, genDefinition, genCatalog)
		definition = g.definition()
	}

	for _, name := range declared {
		if g.pkg.pkg.Scope().Lookup(name) != nil {
			return nil, fmt.Errorf("%w: package %s already declares %s, which the generated file needs; rename it",
				ErrSource, g.pkg.Path, name)
		}
	}

	var b strings.Builder

	b.WriteString("// Code generated by `world gen`. DO NOT EDIT.\n\n")
	fmt.Fprintf(&b, "package %s\n\nimport (\n", g.pkg.Name)

	if embedLock {
		b.WriteString("_ \"embed\"\n\n")
	}

	paths := make([]string, 0, len(g.imports))
	for path := range g.imports {
		paths = append(paths, path)
	}

	slices.Sort(paths)

	for _, path := range paths {
		name := g.imports[path]
		if name == path[strings.LastIndexByte(path, '/')+1:] {
			fmt.Fprintf(&b, "%q\n", path)
		} else {
			fmt.Fprintf(&b, "%s %q\n", name, path)
		}
	}

	b.WriteString(")\n\n")

	if embedLock {
		fmt.Fprintf(&b, "//go:embed %s\nvar %s string\n\n", wire.LockFileName, genWireLock)
		fmt.Fprintf(&b, "// %s returns the text of the %s these codecs were generated from. A server passes it to\n",
			genWireLockFn, wire.LockFileName)
		fmt.Fprintf(&b, "// %s.BindText, which refuses to start a shard whose types the lock does not pin.\n", g.wire)
		fmt.Fprintf(&b, "func %s() string {\nreturn %s\n}\n\n", genWireLockFn, genWireLock)
	}

	b.WriteString(definition)

	fmt.Fprintf(
		&b,
		"// %s returns the generated codec of every type this package's modules register. A server\n",
		genCodecsFn,
	)
	fmt.Fprintf(
		&b,
		"// passes them to %s.Bind, which uses each in place of the codec it would build from reflection.\n",
		g.wire,
	)
	fmt.Fprintf(&b, "func %s() []%s.Generated {\nreturn []%s.Generated{\n%s}\n}\n", genCodecsFn, g.wire, g.wire, codecs)

	for _, name := range names {
		b.WriteString("\n" + g.funcs[name])
	}

	out, err := format.Source([]byte(b.String()))
	if err != nil {
		return nil, fmt.Errorf("%w: the generated code for %s does not parse: %w", ErrSource, g.pkg.Path, err)
	}

	// The pieces are joined without regard to where a block starts or ends: drop the blank lines
	// that leaves just inside the braces.
	out = blankAfterOpen.ReplaceAll(out, []byte("{\n"))
	out = blankBeforeClose.ReplaceAll(out, []byte("\n$1}"))

	return out, nil
}

var (
	blankAfterOpen   = regexp.MustCompile(`\{\n\n+`)
	blankBeforeClose = regexp.MustCompile(`\n\n+(\t*)\}`)
)

// importName returns the name the generated file gives an import, choosing one that neither the
// package nor the generated code already uses.
func (g *gen) importName(path, name string) string {
	if have, ok := g.imports[path]; ok {
		return have
	}

	taken := func(candidate string) bool {
		_, used := g.names[candidate]

		return used || slices.Contains(genLocals, candidate) || types.Universe.Lookup(candidate) != nil ||
			g.pkg.pkg.Scope().Lookup(candidate) != nil
	}

	candidate := name
	for n := 2; taken(candidate); n++ {
		candidate = name + strconv.Itoa(n)
	}

	g.imports[path] = candidate
	g.names[candidate] = struct{}{}

	return candidate
}

// goType returns the Go source that names a type inside the generated file.
func (g *gen) goType(d *wire.TypeDesc) string {
	t, ok := g.src.types[d]
	if !ok {
		g.fail(fmt.Errorf("%w: a type of %s was not read from source", ErrSource, g.pkg.Path))
		return "any"
	}

	return types.TypeString(t, g.qualifier)
}

func (g *gen) qualifier(p *types.Package) string {
	if p.Path() == g.pkg.Path {
		return ""
	}

	return g.importName(p.Path(), p.Name())
}

func (g *gen) fail(err error) {
	if g.err == nil {
		g.err = err
	}
}

// mangle returns the name a type has inside the names of generated functions.
func (g *gen) mangle(d *wire.TypeDesc) string {
	if name, ok := g.mangled[d]; ok {
		return name
	}

	base := g.mangleBase(d)
	name := base

	for n := 2; g.taken[name] != nil; n++ {
		name = base + strconv.Itoa(n)
	}

	g.mangled[d], g.taken[name] = name, d

	return name
}

func (g *gen) mangleBase(d *wire.TypeDesc) string {
	switch d.Special {
	case wire.SpecialEntity:
		return "Entity"
	case wire.SpecialFixed:
		return "Fixed"
	case wire.SpecialList:
		return "ListOf" + g.mangle(d.Elem)
	case wire.SpecialMap:
		return "MapOf" + g.mangle(d.Key) + "To" + g.mangle(d.Elem)
	case wire.NotSpecial:
	}

	switch {
	case d.Name != "" && d.PkgPath == g.pkg.Path:
		return identifier(d.Name)
	case d.Name != "":
		return identifier(d.PkgPath[strings.LastIndexByte(d.PkgPath, '/')+1:]) + identifier(d.Name)
	case d.Kind == reflect.Array:
		return fmt.Sprintf("Array%dOf%s", d.Len, g.mangle(d.Elem))
	default:
		return identifier(d.Kind.String())
	}
}

// identifier returns s as the capitalised part of an identifier, without the characters an
// identifier cannot hold.
func identifier(s string) string {
	var b strings.Builder

	for _, r := range s {
		switch {
		case !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_':
		case b.Len() == 0:
			b.WriteRune(unicode.ToUpper(r))
		default:
			b.WriteRune(r)
		}
	}

	return b.String()
}

// need returns the name of a generated function, and queues the function to be written if this
// is the first time it is asked for.
func (g *gen) need(name string, emit func() string) string {
	if _, ok := g.funcs[name]; !ok {
		g.funcs[name] = ""
		g.queue = append(g.queue, pending{name: name, emit: emit})
	}

	return name
}

// message is a type seen as a protobuf message: a struct with its fields, or a registered type
// that is not a struct, which is a message with one field holding the value.
type message struct {
	d      *wire.TypeDesc
	fields []messageField
}

type messageField struct {
	num uint32
	d   *wire.TypeDesc
	// name is the struct field's name. It is empty when the field is the whole value.
	name string
}

// in returns the place of the field in the value the pointer variable ptr points at.
func (f messageField) in(ptr string) place {
	if f.name == "" {
		return behind(ptr)
	}

	return at(ptr + "." + f.name)
}

// message returns the message of a struct, or of the registered type wireName when d is not one.
func (g *gen) message(d *wire.TypeDesc, wireName string) (message, error) {
	msg := message{d: d}

	if shapeOf(d) == shapeStruct {
		wireName = d.WireName
	}

	locked, ok := g.lock.Type(wireName)
	if !ok {
		return msg, fmt.Errorf("%w: %s is not in the lock", ErrSource, wireName)
	}

	if shapeOf(d) != shapeStruct {
		// As wire.Build declares it: one field, named Value.
		if len(locked.Fields) != 1 {
			return msg, fmt.Errorf(
				"%w: %s is not a struct and the lock gives it %d fields",
				ErrSource,
				wireName,
				len(locked.Fields),
			)
		}

		msg.fields = []messageField{{num: locked.Fields[0].Number, d: d}}

		return msg, nil
	}

	// The lock holds fields in number order, which is the order they are written in.
	for _, pinned := range locked.Fields {
		i := slices.IndexFunc(d.Fields, func(f wire.FieldDesc) bool { return f.Name == pinned.Name })
		if i < 0 {
			return msg, fmt.Errorf(
				"%w: the lock pins %s.%s, which the Go type does not have",
				ErrSource,
				wireName,
				pinned.Name,
			)
		}

		msg.fields = append(msg.fields, messageField{num: pinned.Number, d: d.Fields[i].Type, name: pinned.Name})
	}

	return msg, nil
}

// structMessage is message for a struct that a registered type holds.
func (g *gen) structMessage(d *wire.TypeDesc) message {
	msg, err := g.message(d, d.WireName)
	if err != nil {
		g.fail(err)
	}

	return msg
}

// body collects the statements of one generated function, and the variables it needs declared.
type body struct {
	strings.Builder

	// starts is how many nested BeginMessage calls the function holds open at once: each needs a
	// variable for where its body starts.
	starts int
	// decls are the other variables declared at the top, as "name type".
	decls []string
}

func (b *body) start(depth int) string {
	b.starts = max(b.starts, depth+1)

	return "s" + strconv.Itoa(depth)
}

func (b *body) printf(format string, args ...any) {
	fmt.Fprintf(&b.Builder, format, args...)
}

// vars returns the declarations the body needs.
func (b *body) vars() string {
	var out strings.Builder

	if b.starts > 0 {
		names := make([]string, b.starts)
		for i := range names {
			names[i] = "s" + strconv.Itoa(i)
		}

		fmt.Fprintf(&out, "var %s int\n\n", strings.Join(names, ", "))
	}

	switch len(b.decls) {
	case 0:
	case 1:
		fmt.Fprintf(&out, "var %s\n\n", b.decls[0])
	default:
		fmt.Fprintf(&out, "var (\n%s\n)\n\n", strings.Join(b.decls, "\n"))
	}

	return out.String()
}

// ---------------------------------------------------------------------------------------------
// Encoding
// ---------------------------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------------------------
// Decoding
// ---------------------------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------------------------
// Equality
// ---------------------------------------------------------------------------------------------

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
			terms := []string{}
			for _, f := range g.structMessage(d).fields {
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
