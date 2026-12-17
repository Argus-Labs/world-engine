package wiregen

import (
	"fmt"
	"go/format"
	"go/types"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/argus-labs/world-engine/world/wire"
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
		if d.Elem.IsPlainByte() {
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
		if d.Elem.IsPlainByte() {
			return shapeByteArray
		}

		return shapeArray
	default:
		return shapeStruct
	}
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
	names := slices.Sorted(maps.Keys(g.funcs))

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

	for _, path := range slices.Sorted(maps.Keys(g.imports)) {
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
