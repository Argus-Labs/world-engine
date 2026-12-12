package wiregen

import (
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/types/typeutil"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// ErrSource reports Go source the generator cannot derive a schema from.
var ErrSource = errors.New("wiregen: cannot read the manifest from source")

// GenFileName is the name of the Go file the generator writes into each package.
const GenFileName = "wire.gen.go"

// The names in the cardinal package the generator looks for.
const (
	fnModule    = "Module"
	fnComponent = "Component"
	fnSingleton = "Singleton"
	fnQueue     = "Queue"
	fnOutbox    = "Outbox"
	fnSignal    = "Signal"
	fnCommand   = "Command"
	fnEvent     = "Event"
	nameExt     = "External"
	nameEntity  = "Entity"
	nameFixed   = "Fixed"
	nameList    = "Slice"
	nameMap     = "Map"
	methodEqual = "Equal"
)

// Source is what the generator read from a set of Go packages: every type their modules
// register, described the same way wire.Reflect describes a running shard's types.
//
// The generator reads source and does not run it. It can therefore run before the package's
// generated code exists or while that code is out of date, it never executes game code, and it
// sees what only source shows: which receiver a type's methods use, and whether a type already
// has an Equal method. The price is that a manifest must be written so that it can be read:
// cardinal.Module called with a constant name, and every cardinal.Component, Singleton, Queue,
// Outbox, Command, Event and Signal call either inside that Module call or in a function reached
// from the function that makes it. A component's or singleton's visibility, and whether a signal
// is External, must be written out in the call as constants.
type Source struct {
	// Decls are the registered types, sorted by wire name.
	Decls []wire.Decl
	// Packages are the packages that register at least one type, sorted by import path.
	Packages []*SourcePackage

	types map[*wire.TypeDesc]types.Type
}

// SourcePackage is one Go package that declares modules.
type SourcePackage struct {
	Name string
	Path string
	Dir  string
	// Decls are the types this package's modules register, sorted by wire name.
	Decls []wire.Decl

	pkg *types.Package
}

// registration is one cardinal.Component[T]() call, or one of its siblings.
type registration struct {
	kind   wire.Kind
	typ    types.Type
	pos    token.Pos
	pkg    *packages.Package
	module string
	// visibility is a component's or singleton's.
	visibility wire.Visibility
	// skip is set for a signal that is not External: it never leaves the shard.
	skip bool
}

// Load reads the manifests of the packages matching patterns, as `go list` would resolve them
// from dir.
func Load(dir string, patterns ...string) (*Source, error) {
	pkgs, err := loadPackages(dir, patterns, nil)
	if err != nil {
		return nil, err
	}

	l := &loader{
		source: &Source{types: make(map[*wire.TypeDesc]types.Type)},
		descs:  new(typeutil.Map),
	}

	for _, pkg := range pkgs {
		if err := l.scan(pkg); err != nil {
			return nil, err
		}
	}

	if len(l.source.Decls) == 0 {
		return nil, fmt.Errorf("%w: no cardinal.Module in %s declares a state or message type",
			ErrSource, strings.Join(patterns, " "))
	}

	byName := func(x, y wire.Decl) int { return strings.Compare(x.Name, y.Name) }
	slices.SortFunc(l.source.Decls, byName)
	slices.SortFunc(l.source.Packages, func(x, y *SourcePackage) int { return strings.Compare(x.Path, y.Path) })

	for _, pkg := range l.source.Packages {
		slices.SortFunc(pkg.Decls, byName)
	}

	return l.source, nil
}

// loadPackages type-checks the packages. A generated file from an earlier run is replaced by an
// empty one, so that out-of-date generated code cannot stop the generator from running; overlay
// adds or replaces further files.
func loadPackages(dir string, patterns []string, overlay map[string][]byte) ([]*packages.Package, error) {
	listed, err := packages.Load(&packages.Config{Dir: dir, Mode: packages.NeedName | packages.NeedFiles}, patterns...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSource, err)
	}

	full := make(map[string][]byte, len(listed)+len(overlay))

	for _, pkg := range listed {
		if len(pkg.GoFiles) > 0 && pkg.Name != "" {
			path := filepath.Join(filepath.Dir(pkg.GoFiles[0]), GenFileName)
			full[path] = []byte("package " + pkg.Name + "\n")
		}
	}

	maps.Copy(full, overlay)

	pkgs, err := packages.Load(&packages.Config{
		Dir: dir,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes |
			packages.NeedTypesInfo | packages.NeedImports,
		Overlay: full,
	}, patterns...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSource, err)
	}

	if len(pkgs) == 0 {
		return nil, fmt.Errorf("%w: no packages match %s", ErrSource, strings.Join(patterns, " "))
	}

	for _, pkg := range pkgs {
		if pkg.Types == nil || pkg.TypesInfo == nil {
			return nil, fmt.Errorf("%w: %s did not load: %v", ErrSource, pkg.PkgPath, pkg.Errors)
		}
	}

	return pkgs, nil
}

type loader struct {
	source *Source
	// descs holds the one description of each Go type.
	descs *typeutil.Map
}

// scan finds the modules a package declares and the types they register.
func (l *loader) scan(pkg *packages.Package) error {
	s := &scanner{pkg: pkg, core: wire.CorePkgPath(), funcs: make(map[*types.Func]*ast.FuncDecl)}

	if err := s.walk(); err != nil {
		return err
	}

	if len(s.regs) == 0 {
		return nil
	}

	out := &SourcePackage{Name: pkg.Name, Path: pkg.PkgPath, Dir: pkg.Dir, pkg: pkg.Types}
	if out.Dir == "" && len(pkg.GoFiles) > 0 {
		out.Dir = filepath.Dir(pkg.GoFiles[0])
	}

	for _, reg := range s.regs {
		if reg.skip {
			continue
		}

		desc, err := l.describe(reg.typ, s.position(reg.pos))
		if err != nil {
			return err
		}

		decl := wire.Decl{
			Name:       reg.module + "." + typeName(reg.typ),
			Kind:       reg.kind,
			Visibility: reg.visibility,
			Type:       desc,
		}
		out.Decls = append(out.Decls, decl)
		l.source.Decls = append(l.source.Decls, decl)
	}

	if len(out.Decls) > 0 {
		l.source.Packages = append(l.source.Packages, out)
	}

	return nil
}

// walk reads every declaration of the package, and then gives each registration its module.
func (s *scanner) walk() error {
	decls := make([]ast.Decl, 0)
	for _, file := range s.pkg.Syntax {
		decls = append(decls, file.Decls...)
	}

	for _, decl := range decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}

		if obj, isFunc := s.pkg.TypesInfo.Defs[fn.Name].(*types.Func); isFunc {
			s.funcs[obj] = fn
		}
	}

	for _, decl := range decls {
		if err := s.scanDecl(decl); err != nil {
			return err
		}
	}

	return s.attribute()
}

// typeName is the name the core gives a registered type: its Go name.
func typeName(t types.Type) string {
	if named, ok := types.Unalias(t).(*types.Named); ok {
		return named.Obj().Name()
	}

	return ""
}

// scanner walks one package.
type scanner struct {
	pkg   *packages.Package
	core  string
	funcs map[*types.Func]*ast.FuncDecl

	modules []*moduleCall
	regs    []*registration
	// loose are the registrations not written inside a Module call, by the function they are in.
	loose map[*ast.FuncDecl][]*registration
	// stray are registrations outside any function and outside any Module call.
	stray []*registration
}

// moduleCall is one cardinal.Module(...) call.
type moduleCall struct {
	name string
	call *ast.CallExpr
	// fn is the function the call is written in, or nil for a package-level variable.
	fn *ast.FuncDecl
}

func (s *scanner) position(pos token.Pos) string {
	p := s.pkg.Fset.Position(pos)
	return fmt.Sprintf("%s:%d", filepath.Base(p.Filename), p.Line)
}

// coreFunc returns the name of the cardinal function a call invokes, or "".
func (s *scanner) coreFunc(call *ast.CallExpr) (string, *ast.Ident) {
	fun := ast.Unparen(call.Fun)

	// Component[T] is an index expression around the function's name.
	switch idx := fun.(type) {
	case *ast.IndexExpr:
		fun = idx.X
	case *ast.IndexListExpr:
		fun = idx.X
	}

	var ident *ast.Ident

	switch f := fun.(type) {
	case *ast.SelectorExpr:
		ident = f.Sel
	case *ast.Ident:
		ident = f
	default:
		return "", nil
	}

	obj, ok := s.pkg.TypesInfo.Uses[ident].(*types.Func)
	if !ok || obj.Pkg() == nil || obj.Pkg().Path() != s.core {
		return "", nil
	}

	return obj.Name(), ident
}

// scanDecl finds the Module calls and the registrations in one declaration.
func (s *scanner) scanDecl(decl ast.Decl) error {
	fn, _ := decl.(*ast.FuncDecl)
	w := &declWalk{scanner: s, fn: fn}

	ast.Inspect(decl, w.visit)

	return w.err
}

// declWalk is the walk over one declaration.
type declWalk struct {
	*scanner

	// fn is the function being walked, or nil for another kind of declaration.
	fn *ast.FuncDecl
	// stack holds the Module calls the walk is inside of, innermost last, and ends where each one
	// ends.
	stack []*moduleCall
	ends  []token.Pos
	err   error
}

func (w *declWalk) visit(n ast.Node) bool {
	if n == nil || w.err != nil {
		return false
	}

	for len(w.ends) > 0 && n.Pos() >= w.ends[len(w.ends)-1] {
		w.stack, w.ends = w.stack[:len(w.stack)-1], w.ends[:len(w.ends)-1]
	}

	call, ok := n.(*ast.CallExpr)
	if !ok {
		return true
	}

	name, ident := w.coreFunc(call)

	switch name {
	case fnModule:
		w.err = w.enterModule(call)
	case fnComponent, fnSingleton, fnQueue, fnOutbox, fnSignal, fnCommand, fnEvent:
		w.err = w.register(name, ident, call)
	}

	return w.err == nil
}

func (w *declWalk) enterModule(call *ast.CallExpr) error {
	mod, err := w.moduleCall(call, w.fn)
	if err != nil {
		return err
	}

	w.modules = append(w.modules, mod)
	w.stack, w.ends = append(w.stack, mod), append(w.ends, call.End())

	return nil
}

// register records one registration: under the Module call it is written in, or else under the
// function it is written in, for attribute to place.
func (w *declWalk) register(name string, ident *ast.Ident, call *ast.CallExpr) error {
	reg, err := w.registration(name, ident, call)
	if err != nil {
		return err
	}

	w.regs = append(w.regs, reg)

	switch {
	case len(w.stack) > 0:
		reg.module = w.stack[len(w.stack)-1].name
	case w.fn != nil:
		if w.loose == nil {
			w.loose = make(map[*ast.FuncDecl][]*registration)
		}

		w.loose[w.fn] = append(w.loose[w.fn], reg)
	default:
		w.stray = append(w.stray, reg)
	}

	return nil
}

func (s *scanner) moduleCall(call *ast.CallExpr, fn *ast.FuncDecl) (*moduleCall, error) {
	if len(call.Args) == 0 {
		return nil, fmt.Errorf("%w: %s: cardinal.Module has no name", ErrSource, s.position(call.Pos()))
	}

	value := s.pkg.TypesInfo.Types[call.Args[0]].Value
	if value == nil || value.Kind() != constant.String {
		return nil, fmt.Errorf("%w: %s: the name passed to cardinal.Module must be a constant string",
			ErrSource, s.position(call.Pos()))
	}

	return &moduleCall{name: constant.StringVal(value), call: call, fn: fn}, nil
}

func (s *scanner) registration(name string, ident *ast.Ident, call *ast.CallExpr) (*registration, error) {
	instance, ok := s.pkg.TypesInfo.Instances[ident]
	if !ok || instance.TypeArgs.Len() != 1 {
		return nil, fmt.Errorf("%w: %s: cannot tell which type cardinal.%s registers",
			ErrSource, s.position(call.Pos()), name)
	}

	reg := &registration{typ: instance.TypeArgs.At(0), pos: call.Pos(), pkg: s.pkg}

	switch name {
	case fnComponent:
		reg.kind = wire.KindComponent
	case fnSingleton:
		reg.kind = wire.KindSingleton
	case fnQueue:
		reg.kind = wire.KindQueue
	case fnOutbox:
		reg.kind = wire.KindOutbox
	case fnCommand:
		reg.kind = wire.KindCommand
	case fnEvent:
		reg.kind = wire.KindEvent
	case fnSignal:
		reg.kind = wire.KindSignal

		external, err := s.isExternal(call)
		if err != nil {
			return nil, err
		}

		reg.skip = !external
	}

	if reg.kind.HasVisibility() {
		visibility, err := s.visibility(call)
		if err != nil {
			return nil, err
		}

		reg.visibility = visibility
	}

	return reg, nil
}

// isExternal reports whether a cardinal.Signal call passes cardinal.External.
func (s *scanner) isExternal(call *ast.CallExpr) (bool, error) {
	if call.Ellipsis.IsValid() {
		return false, fmt.Errorf("%w: %s: a signal's options must be written out, so that the generator can see "+
			"whether it is External", ErrSource, s.position(call.Pos()))
	}

	for _, arg := range call.Args {
		var ident *ast.Ident

		switch a := ast.Unparen(arg).(type) {
		case *ast.SelectorExpr:
			ident = a.Sel
		case *ast.Ident:
			ident = a
		default:
			// A call such as cardinal.From(...): not External.
			if _, isCall := a.(*ast.CallExpr); isCall {
				continue
			}

			return false, fmt.Errorf("%w: %s: a signal's options must be written out, so that the generator can "+
				"see whether it is External", ErrSource, s.position(arg.Pos()))
		}

		obj := s.pkg.TypesInfo.Uses[ident]
		if obj == nil {
			continue
		}

		if _, isConst := obj.(*types.Const); !isConst {
			return false, fmt.Errorf("%w: %s: a signal's options must be written out, so that the generator can "+
				"see whether it is External", ErrSource, s.position(arg.Pos()))
		}

		if obj.Pkg() != nil && obj.Pkg().Path() == s.core && obj.Name() == nameExt {
			return true, nil
		}
	}

	return false, nil
}

// nameVisibility is the name of the core's visibility type.
const nameVisibility = "Visibility"

// visibility returns the visibility a cardinal.Component or Singleton call passes: the last
// cardinal.Visibility among its options, as the core takes it, or private when it passes none.
// A visibility must be a constant. Other options, such as cardinal.SyncEvery(n) or a variable
// holding one, are not the generator's concern; a visibility hidden in an Option variable is not
// seen, and the boot check then refuses the lock.
func (s *scanner) visibility(call *ast.CallExpr) (wire.Visibility, error) {
	if call.Ellipsis.IsValid() {
		return 0, fmt.Errorf("%w: %s: the options of a component or singleton must be written out, so that "+
			"the generator can see its visibility", ErrSource, s.position(call.Pos()))
	}

	visibility := wire.VisibilityPrivate

	for _, arg := range call.Args {
		tv := s.pkg.TypesInfo.Types[arg]

		named, ok := types.Unalias(tv.Type).(*types.Named)
		if !ok || named.Obj().Name() != nameVisibility || named.Obj().Pkg() == nil ||
			named.Obj().Pkg().Path() != s.core {
			continue
		}

		if tv.Value == nil {
			return 0, fmt.Errorf("%w: %s: a visibility must be a constant such as cardinal.Public, so that the "+
				"generator can see it", ErrSource, s.position(arg.Pos()))
		}

		v, exact := constant.Uint64Val(tv.Value)
		if !exact || v > uint64(wire.VisibilityOwner) {
			return 0, fmt.Errorf("%w: %s: %s is not a visibility", ErrSource, s.position(arg.Pos()), tv.Value)
		}

		visibility = wire.Visibility(v)
	}

	return visibility, nil
}

// attribute gives a module to every registration that is not written inside a Module call: the
// module of the one function that both calls cardinal.Module and reaches the registration.
func (s *scanner) attribute() error {
	owners := make(map[*ast.FuncDecl]map[string]struct{})

	for _, mod := range s.modules {
		// A module built in a function owns what the function reaches; one built in a package-level
		// variable owns what its own arguments reach.
		var root ast.Node = mod.call
		if mod.fn != nil {
			root = mod.fn
		}

		for fn := range s.reachable(root) {
			if owners[fn] == nil {
				owners[fn] = make(map[string]struct{})
			}

			owners[fn][mod.name] = struct{}{}
		}
	}

	for _, reg := range s.stray {
		return fmt.Errorf("%w: %s: this registration is in no cardinal.Module call and in no function, so the "+
			"generator cannot tell which module declares %s", ErrSource, s.position(reg.pos), reg.typ)
	}

	for fn, regs := range s.loose {
		names := make([]string, 0, len(owners[fn]))
		for name := range owners[fn] {
			names = append(names, name)
		}

		slices.Sort(names)

		switch len(names) {
		case 1:
			for _, reg := range regs {
				reg.module = names[0]
			}
		case 0:
			return fmt.Errorf("%w: %s: %s registers %s, but no function that calls cardinal.Module reaches it, so "+
				"the generator cannot tell which module declares it",
				ErrSource, s.position(regs[0].pos), fn.Name.Name, regs[0].typ)
		default:
			return fmt.Errorf("%w: %s: %s registers %s and is reached from modules %s; write the registration "+
				"inside one cardinal.Module call",
				ErrSource, s.position(regs[0].pos), fn.Name.Name, regs[0].typ, strings.Join(names, " and "))
		}
	}

	return nil
}

// reachable returns every function of the package that root mentions, directly or through other
// functions, and root itself when it is a function.
func (s *scanner) reachable(root ast.Node) map[*ast.FuncDecl]struct{} {
	seen := map[*ast.FuncDecl]struct{}{}
	if fn, ok := root.(*ast.FuncDecl); ok {
		seen[fn] = struct{}{}
	}

	queue := []ast.Node{root}

	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]

		ast.Inspect(node, func(n ast.Node) bool {
			ident, ok := n.(*ast.Ident)
			if !ok {
				return true
			}

			// Any mention counts, called or passed as a value.
			obj, isFunc := s.pkg.TypesInfo.Uses[ident].(*types.Func)
			if !isFunc {
				return true
			}

			if decl, local := s.funcs[obj.Origin()]; local {
				if _, done := seen[decl]; !done {
					seen[decl] = struct{}{}
					queue = append(queue, decl)
				}
			}

			return true
		})
	}

	return seen
}

// describe returns the description of a Go type. where says where the type is registered.
func (l *loader) describe(t types.Type, where string) (*wire.TypeDesc, error) {
	if found, ok := l.descs.At(t).(*wire.TypeDesc); ok {
		return found, nil
	}

	desc := &wire.TypeDesc{}
	// Entered before its parts are described: a struct may hold itself through a List or a Map.
	l.descs.Set(t, desc)
	l.source.types[desc] = t

	named, isNamed := types.Unalias(t).(*types.Named)
	if isNamed {
		if special, err := l.special(desc, named, where); special || err != nil {
			return desc, err
		}

		desc.Name = named.Obj().Name()
		if named.Obj().Pkg() != nil {
			desc.PkgPath, desc.PkgName = named.Obj().Pkg().Path(), named.Obj().Pkg().Name()
		}

		if named.TypeArgs().Len() > 0 {
			// As reflect names an instantiated type; Build refuses it.
			desc.Name += "[...]"
		}

		if pkg := named.Obj().Pkg(); pkg != nil && named.Obj().Parent() != pkg.Scope() {
			return nil, fmt.Errorf("%w: %s: %s is declared inside a function; declare it at package level",
				ErrSource, where, named.Obj().Name())
		}
	}

	return desc, l.describeUnderlying(desc, t.Underlying(), where)
}

// special recognises the types the wire treats by name: Entity, Fixed, List and Map.
func (l *loader) special(desc *wire.TypeDesc, named *types.Named, where string) (bool, error) {
	obj := named.Origin().Obj()
	if obj.Pkg() == nil {
		return false, nil
	}

	var err error

	switch path, name := obj.Pkg().Path(), obj.Name(); {
	case path == wire.CorePkgPath() && name == nameEntity:
		desc.Kind, desc.Special = reflect.Uint64, wire.SpecialEntity
		desc.PkgPath, desc.Name, desc.PkgName = path, name, obj.Pkg().Name()
	case path == wire.FixedPkgPath() && name == nameFixed && isBasic(named.Underlying(), types.Int64):
		desc.Kind, desc.Special = reflect.Int64, wire.SpecialFixed
		desc.PkgPath, desc.Name, desc.PkgName = path, name, obj.Pkg().Name()
	case path == wire.ImmutablePkgPath() && name == nameList && named.TypeArgs().Len() == 1:
		desc.Kind, desc.Special = reflect.Struct, wire.SpecialList
		desc.Elem, err = l.describe(named.TypeArgs().At(0), where)
	case path == wire.ImmutablePkgPath() && name == nameMap && named.TypeArgs().Len() == 2:
		desc.Kind, desc.Special = reflect.Struct, wire.SpecialMap

		if desc.Key, err = l.describe(named.TypeArgs().At(0), where); err == nil {
			desc.Elem, err = l.describe(named.TypeArgs().At(1), where)
		}
	default:
		return false, nil
	}

	return true, err
}

func isBasic(t types.Type, kind types.BasicKind) bool {
	basic, ok := t.(*types.Basic)
	return ok && basic.Kind() == kind
}

func (l *loader) describeUnderlying(desc *wire.TypeDesc, under types.Type, where string) error {
	var err error

	switch u := under.(type) {
	case *types.Basic:
		desc.Kind = basicKind(u)
		if desc.Kind == reflect.Invalid {
			return fmt.Errorf("%w: %s: a registered type holds %s, which did not type-check", ErrSource, where, u)
		}
	case *types.Array:
		desc.Kind, desc.Len = reflect.Array, int(u.Len())
		desc.Elem, err = l.describe(u.Elem(), where)
	case *types.Struct:
		desc.Kind = reflect.Struct
		desc.Fields = make([]wire.FieldDesc, 0, u.NumFields())

		for f := range u.Fields() {
			fieldDesc, fieldErr := l.describe(f.Type(), where)
			if fieldErr != nil {
				return fieldErr
			}

			desc.Fields = append(desc.Fields, wire.FieldDesc{Name: f.Name(), Exported: f.Exported(), Type: fieldDesc})
		}
	case *types.Slice:
		desc.Kind = reflect.Slice
	case *types.Map:
		desc.Kind = reflect.Map
	case *types.Pointer:
		desc.Kind = reflect.Pointer
	case *types.Interface:
		desc.Kind = reflect.Interface
	case *types.Chan:
		desc.Kind = reflect.Chan
	case *types.Signature:
		desc.Kind = reflect.Func
	default:
		return fmt.Errorf("%w: %s: unsupported type %s", ErrSource, where, under)
	}

	return err
}

func basicKind(b *types.Basic) reflect.Kind {
	switch b.Kind() { //nolint:exhaustive // untyped kinds cannot be the type of a field
	case types.Bool:
		return reflect.Bool
	case types.Int:
		return reflect.Int
	case types.Int8:
		return reflect.Int8
	case types.Int16:
		return reflect.Int16
	case types.Int32:
		return reflect.Int32
	case types.Int64:
		return reflect.Int64
	case types.Uint:
		return reflect.Uint
	case types.Uint8:
		return reflect.Uint8
	case types.Uint16:
		return reflect.Uint16
	case types.Uint32:
		return reflect.Uint32
	case types.Uint64:
		return reflect.Uint64
	case types.Uintptr:
		return reflect.Uintptr
	case types.Float32:
		return reflect.Float32
	case types.Float64:
		return reflect.Float64
	case types.Complex64:
		return reflect.Complex64
	case types.Complex128:
		return reflect.Complex128
	case types.String:
		return reflect.String
	case types.UnsafePointer:
		return reflect.UnsafePointer
	default:
		return reflect.Invalid
	}
}
