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
// A registered type, and every struct one holds, gets functions keyed by (Go type, schema wire
// ref) so that one Go struct held under two structural wire names (which may carry different field
// numbers after schema evolution) gets independent append/decode codecs, while equality and map
// allocation helpers are keyed by Go type alone.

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
	case reflect.Slice:
		if d.Elem.IsPlainByte() {
			return shapeByteList
		}

		return shapeList
	case reflect.Array:
		if d.Elem.IsPlainByte() {
			return shapeByteArray
		}

		return shapeArray
	case reflect.Map:
		return shapeMap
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
	"a", "b", "codecs", "e", "entry", "extra", "first", "i", "items", "k", "n", "num",
	"ok", "other", "r", "reg", "schema", "slot", "sub", "v", "w", "x", "y",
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
	// loop is set for a loop-local variable whose address would escape inside a recursive cycle.
	loop bool
}

// at is the place of an addressable expression, such as v.Health or e.
func at(expr string) place {
	return place{expr: expr, ptr: "&" + expr, recv: expr}
}

// each is the place of a loop-local variable.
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

// codecKey identifies one generated encode/decode helper: a Go type paired with its structural
// wire type reference (wire name for messages/structs, ref.String() for collections).
type codecKey struct {
	d   *wire.TypeDesc
	ref string
}

// gen writes the generated file of one package.
type gen struct {
	src  *Source
	pkg  *SourcePackage
	lock *wire.Lock

	// imports maps an import path to the name the file gives it, and names holds those names.
	imports map[string]string
	names   map[string]struct{}

	// mangledCodec names encode/decode helpers by (Go type, wire ref).
	mangledCodec map[codecKey]string
	takenCodec   map[string]codecKey

	// mangledType names Go-type-only helpers (equal, same, fillMaps) by Go type alone.
	mangledType map[*wire.TypeDesc]string
	takenType   map[string]*wire.TypeDesc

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

// goFile returns the source of the generated file of one package. isHome is set for the shard's
// root package (which inlines foreign codecs and aggregates other named packages' WireCodecs).
// embedLock is set when world.lock lives in this package's directory.
func (s *Source) goFile(pkg *SourcePackage, lock *wire.Lock, isHome, embedLock bool) ([]byte, error) {
	g := &gen{
		src:          s,
		pkg:          pkg,
		lock:         lock,
		imports:      make(map[string]string),
		names:        make(map[string]struct{}),
		mangledCodec: make(map[codecKey]string),
		takenCodec:   make(map[string]codecKey),
		mangledType:  make(map[*wire.TypeDesc]string),
		takenType:    make(map[string]*wire.TypeDesc),
		funcs:        make(map[string]string),
	}

	g.wire = g.importName(wire.CorePkgPath()+"/wire", "wire")

	var codecs strings.Builder

	for _, decl := range pkg.Decls {
		if err := g.emitCodecEntry(&codecs, decl, false); err != nil {
			return nil, err
		}
	}

	var aggregates []string

	if isHome {
		for _, foreign := range s.Foreign {
			for _, decl := range foreign.Decls {
				if err := g.emitCodecEntry(&codecs, decl, true); err != nil {
					return nil, err
				}
			}
		}

		var err error

		aggregates, err = g.aggregatePackages()
		if err != nil {
			return nil, err
		}
	}

	for len(g.queue) > 0 {
		next := g.queue[0]
		g.queue = g.queue[1:]
		g.funcs[next.name] = next.emit()
	}

	if g.err != nil {
		return nil, g.err
	}

	return g.file(codecs.String(), aggregates, embedLock)
}

func (g *gen) emitCodecEntry(codecs *strings.Builder, decl wire.Decl, foreign bool) error {
	if decl.Kind == wire.KindSnapshotter {
		return nil
	}

	if foreign {
		if err := g.checkAccessible(decl.Type, decl.Name, make(map[*wire.TypeDesc]bool)); err != nil {
			return err
		}
	}

	msg, err := g.message(decl.Type, decl.Name)
	if err != nil {
		return err
	}

	fingerprint, _ := g.lock.Fingerprint(decl.Name)

	fmt.Fprintf(codecs, "%s.GeneratedCodec(0x%016x, %s, %s, %s), // %s\n",
		g.wire, fingerprint, g.appendFn(msg), g.decodeFn(msg), g.equalFn(decl.Type), decl.Name)

	return nil
}

func (g *gen) aggregatePackages() ([]string, error) {
	var aggregates []string

	for _, other := range g.src.Packages {
		if other == g.pkg || !hasCodecDecls(other.Decls) {
			continue
		}

		if other.Name == "main" || importsTransitively(other.pkg, g.pkg.Path) {
			if g.pkg.game != nil {
				return nil, fmt.Errorf(
					"%w: package %s cannot aggregate codecs from %s; put //world:game in the root package",
					ErrSource, g.pkg.Path, other.Path)
			}

			continue
		}

		aggregates = append(aggregates, g.importName(other.Path, other.Name))
	}

	return aggregates, nil
}

func hasCodecDecls(decls []wire.Decl) bool {
	for _, decl := range decls {
		if decl.Kind != wire.KindSnapshotter {
			return true
		}
	}

	return false
}

func importsTransitively(from *types.Package, targetPath string) bool {
	return findPackage(from, targetPath) != nil
}

func (g *gen) checkAccessible(d *wire.TypeDesc, wireName string, seen map[*wire.TypeDesc]bool) error {
	if d == nil || seen[d] {
		return nil
	}

	seen[d] = true

	if t, ok := g.src.types[d]; ok {
		if err := checkNamedAccessible(t, g.pkg.Path, wireName); err != nil {
			return err
		}
	}

	if err := g.checkAccessible(d.Key, wireName, seen); err != nil {
		return err
	}

	if err := g.checkAccessible(d.Elem, wireName, seen); err != nil {
		return err
	}

	for _, f := range wireFields(d) {
		if err := g.checkAccessible(f.Type, wireName, seen); err != nil {
			return err
		}
	}

	return nil
}

func checkNamedAccessible(t types.Type, pkgPath, wireName string) error {
	t = types.Unalias(t)

	switch u := t.(type) {
	case *types.Named:
		obj := u.Obj()
		if obj.Pkg() != nil && obj.Pkg().Path() != pkgPath && !obj.Exported() {
			return fmt.Errorf(
				"%w: %s uses unexported type %s from %s; include %s in patterns or export the type",
				ErrSource, wireName, obj.Name(), obj.Pkg().Path(), obj.Pkg().Path())
		}

		for arg := range u.TypeArgs().Types() {
			if err := checkNamedAccessible(arg, pkgPath, wireName); err != nil {
				return err
			}
		}
	case *types.Slice:
		return checkNamedAccessible(u.Elem(), pkgPath, wireName)
	case *types.Array:
		return checkNamedAccessible(u.Elem(), pkgPath, wireName)
	case *types.Map:
		if err := checkNamedAccessible(u.Key(), pkgPath, wireName); err != nil {
			return err
		}

		return checkNamedAccessible(u.Elem(), pkgPath, wireName)
	}

	return nil
}

// wireFields returns the struct fields carried on the wire (skipping blank fields and zero-length
// arrays).
func wireFields(d *wire.TypeDesc) []wire.FieldDesc {
	var out []wire.FieldDesc

	for i := range d.Fields {
		f := &d.Fields[i]
		if f.Name == "_" || (f.Type.Kind == reflect.Array && f.Type.Len == 0) {
			continue
		}

		out = append(out, *f)
	}

	return out
}

func (g *gen) snapshotterNames() []string {
	var names []string

	for _, decl := range g.src.Decls {
		if decl.Kind == wire.KindSnapshotter {
			names = append(names, decl.Name)
		}
	}

	return names
}

func (g *gen) wireCatalog() string {
	core := g.importName(wire.CorePkgPath(), "world")
	snaps := g.snapshotterNames()

	opts := fmt.Sprintf("%s.WithCodecs(%s()...)", g.wire, genCodecsFn)

	if len(snaps) > 0 {
		quoted := make([]string, len(snaps))
		for i, name := range snaps {
			quoted[i] = strconv.Quote(name)
		}

		opts += fmt.Sprintf(", %s.WithSnapshotters(%s)", g.wire, strings.Join(quoted, ", "))
	}

	return fmt.Sprintf(`// %s binds a world schema to the generated lock and codecs.
func %s(schema []%s.SchemaEntry) (*%s.Catalog, error) {
	return %s.BindText(schema, %s(), %s)
}

`, genCatalog, genCatalog, core, g.wire, g.wire, genWireLockFn, opts)
}

// definition emits Definition(...) for a //world:game constructor, forwarding any extra
// parameters and wrapping concrete Game return types with world.MakeFactory.
func (g *gen) definition() string {
	core := g.importName(wire.CorePkgPath(), "world")
	server := g.importName(wire.CorePkgPath()+"/server", "server")
	spec := g.pkg.game
	fn := spec.fn

	var params, args []string

	startIdx := 0
	if spec.direct {
		// Parameter 0 is *world.Registry.
		startIdx = 1
	}

	sigParams := fn.Signature().Params()
	for i := startIdx; i < sigParams.Len(); i++ {
		param := sigParams.At(i)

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

	var factoryExpr string

	switch {
	case spec.direct && len(args) == 0 && spec.wrap:
		factoryExpr = fmt.Sprintf("%s.MakeFactory(%s)", core, fn.Name())
	case spec.direct && len(args) == 0:
		factoryExpr = fn.Name()
	case spec.direct:
		regName := "reg"
		if regName == fn.Name() {
			regName += "_"
		}

		factoryExpr = fmt.Sprintf("func(%s *%s.Registry) %s.Game {\n\treturn %s(%s, %s)\n}",
			regName, core, core, fn.Name(), regName, strings.Join(args, ", "))
	case spec.wrap:
		factoryExpr = fmt.Sprintf("%s.MakeFactory(%s(%s))", core, fn.Name(), strings.Join(args, ", "))
	default:
		factoryExpr = fmt.Sprintf("%s(%s)", fn.Name(), strings.Join(args, ", "))
	}

	return fmt.Sprintf(`// %s binds the game constructor to its generated protocol.
func %s(%s) %s.Definition {
	return %s.Define(%s, %s(), %s(), %s...)
}

`, genDefinition, genDefinition, strings.Join(params, ", "), core, server, factoryExpr,
		genWireLockFn, genCodecsFn, config)
}

// file assembles the generated file from its parts.
func (g *gen) file(codecs string, aggregates []string, embedLock bool) ([]byte, error) {
	names := slices.Sorted(maps.Keys(g.funcs))

	declared := append([]string{genCodecsFn}, names...)
	catalog := ""

	if embedLock {
		declared = append(declared, genWireLock, genWireLockFn, genCatalog)
		catalog = g.wireCatalog()
	}

	definition := ""

	if g.pkg.game != nil {
		declared = append(declared, genDefinition)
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

	b.WriteString(catalog)
	b.WriteString(definition)

	fmt.Fprintf(&b, "// %s returns the generated wire codecs for this package.\n", genCodecsFn)

	if len(aggregates) == 0 {
		fmt.Fprintf(&b, "func %s() []%s.Generated {\nreturn []%s.Generated{\n%s}\n}\n",
			genCodecsFn, g.wire, g.wire, codecs)
	} else {
		fmt.Fprintf(&b, "func %s() []%s.Generated {\ncodecs := []%s.Generated{\n%s}\n",
			genCodecsFn, g.wire, g.wire, codecs)

		for _, other := range aggregates {
			fmt.Fprintf(&b, "codecs = append(codecs, %s.%s()...)\n", other, genCodecsFn)
		}

		b.WriteString("\nreturn codecs\n}\n")
	}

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

// mangleCodec returns the unique suffix for an encode/decode helper keyed by (Go type, wire ref).
func (g *gen) mangleCodec(d *wire.TypeDesc, ref string) string {
	key := codecKey{d: d, ref: ref}
	if name, ok := g.mangledCodec[key]; ok {
		return name
	}

	base := g.mangleBase(d)
	name := base

	for n := 2; g.takenCodec[name] != (codecKey{}); n++ {
		name = base + strconv.Itoa(n)
	}

	g.mangledCodec[key], g.takenCodec[name] = name, key

	return name
}

// mangleType returns the unique suffix for a Go-type-only helper (equal, same, fillMaps).
func (g *gen) mangleType(d *wire.TypeDesc) string {
	if name, ok := g.mangledType[d]; ok {
		return name
	}

	base := g.mangleBase(d)
	name := base

	for n := 2; g.takenType[name] != nil; n++ {
		name = base + strconv.Itoa(n)
	}

	g.mangledType[d], g.takenType[name] = name, d

	return name
}

func (g *gen) mangleBase(d *wire.TypeDesc) string {
	switch d.Special {
	case wire.SpecialEntity:
		return "Entity"
	case wire.SpecialFixed:
		return "Fixed"
	case wire.NotSpecial:
	}

	switch {
	case d.Name != "" && d.PkgPath == g.pkg.Path:
		return identifier(d.Name)
	case d.Name != "":
		return identifier(d.PkgPath[strings.LastIndexByte(d.PkgPath, '/')+1:]) + identifier(d.Name)
	case d.Kind == reflect.Slice:
		return "ListOf" + g.mangleBase(d.Elem)
	case d.Kind == reflect.Map:
		return "MapOf" + g.mangleBase(d.Key) + "To" + g.mangleBase(d.Elem)
	case d.Kind == reflect.Array:
		return fmt.Sprintf("Array%dOf%s", d.Len, g.mangleBase(d.Elem))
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
	wireName string
	d        *wire.TypeDesc
	fields   []messageField
}

type messageField struct {
	num uint32
	d   *wire.TypeDesc
	ref wire.TypeRef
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

// message returns the message of a struct or non-struct registered type under wireName.
func (g *gen) message(d *wire.TypeDesc, wireName string) (message, error) {
	msg := message{wireName: wireName, d: d}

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

		msg.fields = []messageField{{num: locked.Fields[0].Number, d: d, ref: locked.Fields[0].Type}}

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

		msg.fields = append(msg.fields, messageField{
			num:  pinned.Number,
			d:    d.Fields[i].Type,
			ref:  pinned.Type,
			name: pinned.Name,
		})
	}

	return msg, nil
}

// structMessage is message for a nested struct identified by its structural wire name ref.Name.
func (g *gen) structMessage(d *wire.TypeDesc, wireName string) message {
	msg, err := g.message(d, wireName)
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
