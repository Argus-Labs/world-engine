package wiregen

import (
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/types/typeutil"

	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// ErrSource reports Go source the generator cannot derive a schema from.
var ErrSource = errors.New("wiregen: cannot read the manifest from source")

// GenFileName is the name of the Go file the generator writes into each package.
const GenFileName = "wire.gen.go"

// The names in the world package the generator looks for.
const (
	fnModule      = "Module"
	fnComponent   = "Component"
	fnSingleton   = "Singleton"
	fnQueue       = "Queue"
	fnOutbox      = "Outbox"
	fnSignal      = "Signal"
	fnCommand     = "Command"
	fnEvent       = "Event"
	nameExt       = "External"
	nameModuleDef = "ModuleDef"
	nameEntity    = "Entity"
	nameFixed     = "Fixed"
	nameList      = "Slice"
	nameMap       = "Map"
	methodEqual   = "Equal"
)

// Source is what the generator read from a set of Go packages: every type their modules
// register, described the same way wire.Reflect describes a running shard's types.
//
// The generator reads source and does not run it. It can therefore run before the package's
// generated code exists or while that code is out of date, it never executes game code, and it
// sees what only source shows: which receiver a type's methods use, and whether a type already
// has an Equal method. The price is that a manifest must be written so that it can be read:
// world.Module called with a constant name, and every world.Component, Singleton, Queue,
// Outbox, Command, Event and Signal call either inside that Module call or in a function reached
// from the function that makes it. A component's or singleton's visibility, and whether a signal
// is External, must be written out in the call as constants.
type Source struct {
	// Decls are the registered types, sorted by wire name.
	Decls []wire.Decl
	// Packages are the packages that register at least one type, sorted by import path.
	Packages []*SourcePackage
	// Foreign are the packages outside the ones the generator was run on whose modules those
	// packages include, such as the framework's session.Module, sorted by import path. Each
	// holds the types of the included modules only. Those types are in Decls, and so in the
	// lock, but the generator writes no file into a foreign package.
	Foreign []*SourcePackage

	types map[*wire.TypeDesc]types.Type
	// listed is what the patterns of the load named.
	listed *listing
}

// SourcePackage is one Go package that declares modules.
type SourcePackage struct {
	Name string
	Path string
	Dir  string
	// Decls are the types this package's modules register, sorted by wire name.
	Decls []wire.Decl

	pkg  *types.Package
	game *types.Func
}

// registration is one world.Component[T]() call, or one of its siblings.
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
	// owners is set instead of module, in a foreign package, for a registration that no one
	// module owns: the names of the modules that reach it.
	owners []string
}

// Load reads the manifests of the packages matching patterns, as `go list` would resolve them
// from dir, and of the modules those packages include from other packages.
//
// A shard's manifest may include a module that lives outside the game: session.Module,
// intershard.Module, server.DebugModule. The generator finds one by its mention: anywhere in the named
// packages, a use of a function or a package-level variable of another package that yields a
// world.ModuleDef includes the modules that function builds. Such a package is read too, the
// types of the included modules join the schema, and the package is listed in Source.Foreign.
func Load(dir string, patterns ...string) (*Source, error) {
	var extra []string

	listed, err := listPackages(dir, patterns)
	if err != nil {
		return nil, err
	}

	for {
		pkgs, err := loadPackages(dir, patterns, extra, listed)
		if err != nil {
			return nil, err
		}

		source, missing, err := read(pkgs, listed.named, patterns)
		if err != nil {
			return nil, err
		}

		if len(missing) == 0 {
			source.listed = listed

			return source, nil
		}

		// A module the game includes lives in a package that was not read from source. Read
		// everything again with it: one type-check then covers the game and the module, so a
		// type both mention is one type.
		for _, path := range missing {
			if slices.Contains(extra, path) {
				return nil, fmt.Errorf("%w: cannot read %s, a package whose module the shard includes",
					ErrSource, path)
			}
		}

		extra = append(extra, missing...)
	}
}

// listing is what the patterns of a run name: the named packages.
type listing struct {
	// named holds the import paths of the named packages.
	named map[string]struct{}
	// generated maps the path of each named package's generated file, which may not exist, to
	// the package's name.
	generated map[string]string
}

// blank returns the source of an empty generated file for each named package.
func (l *listing) blank() map[string][]byte {
	out := make(map[string][]byte, len(l.generated))
	for path, name := range l.generated {
		out[path] = []byte("package " + name + "\n")
	}

	return out
}

// listPackages resolves the patterns to the named packages.
func listPackages(dir string, patterns []string) (*listing, error) {
	listed, err := packages.Load(&packages.Config{Dir: dir, Mode: packages.NeedName | packages.NeedFiles}, patterns...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSource, err)
	}

	out := &listing{named: make(map[string]struct{}, len(listed)), generated: make(map[string]string, len(listed))}

	for _, pkg := range listed {
		out.named[pkg.PkgPath] = struct{}{}

		if len(pkg.GoFiles) > 0 && pkg.Name != "" {
			out.generated[filepath.Join(filepath.Dir(pkg.GoFiles[0]), GenFileName)] = pkg.Name
		}
	}

	return out, nil
}

// loadPackages type-checks, from source, the packages matching patterns, and beside them the
// packages with the import paths in extra. What they import is read from compiled export data.
//
// A generated file from an earlier run in a named package is read as an empty one, so that
// out-of-date generated code cannot stop the generator from running. It is replaced where the
// file is parsed and not with an overlay: an overlay makes the loader distrust every export
// file and type-check the whole import graph from source, which for a game that includes the
// framework's session service is hundreds of packages.
func loadPackages(dir string, patterns, extra []string, listed *listing) ([]*packages.Package, error) {
	pkgs, err := packages.Load(&packages.Config{
		Dir: dir,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes |
			packages.NeedTypesInfo | packages.NeedImports,
		ParseFile: func(fset *token.FileSet, filename string, src []byte) (*ast.File, error) {
			if name, generated := listed.generated[filename]; generated {
				src = []byte("package " + name + "\n")
			}

			return parser.ParseFile(fset, filename, src, parser.AllErrors|parser.ParseComments)
		},
	}, append(slices.Clone(patterns), extra...)...)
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

// moduleRef is a mention of something in another package that yields a world.ModuleDef: the
// package's import path, and the name of its function or variable.
type moduleRef struct {
	pkg, name string
}

func compareRefs(x, y moduleRef) int {
	if c := strings.Compare(x.pkg, y.pkg); c != 0 {
		return c
	}

	return strings.Compare(x.name, y.name)
}

// read derives the source of one load: the manifests of the named packages, whole, and the
// modules they include from other packages. When it needs a package the load did not read from
// source, it returns the import paths of all such packages instead, for the caller to load again
// with them.
func read(pkgs []*packages.Package, named map[string]struct{}, patterns []string) (*Source, []string, error) {
	l := &loader{
		source: &Source{types: make(map[*wire.TypeDesc]types.Type)},
		descs:  new(typeutil.Map),
	}

	loaded := make(map[string]*packages.Package, len(pkgs))
	for _, pkg := range pkgs {
		loaded[pkg.PkgPath] = pkg
	}

	queue, holder, err := l.readNamed(pkgs, named)
	if err != nil {
		return nil, nil, err
	}

	foreign, missing, err := include(queue, loaded, named)
	if err != nil || len(missing) > 0 {
		return nil, missing, err
	}

	for _, s := range foreign {
		out, err := l.collect(s, s.included)
		if err != nil {
			return nil, nil, err
		}

		if len(out.Decls) > 0 {
			l.source.Foreign = append(l.source.Foreign, out)
		}
	}

	if len(l.source.Decls) == 0 {
		return nil, nil, fmt.Errorf("%w: no world.Module in %s declares a state or message type",
			ErrSource, strings.Join(patterns, " "))
	}

	// A game whose every type comes from elsewhere still needs a home for its lock: the package
	// that includes the modules.
	if len(l.source.Packages) == 0 && holder != nil {
		l.source.Packages = append(l.source.Packages, &SourcePackage{
			Name: holder.Name, Path: holder.PkgPath, Dir: packageDir(holder), pkg: holder.Types,
		})
	}

	byName := func(x, y wire.Decl) int { return strings.Compare(x.Name, y.Name) }
	byPath := func(x, y *SourcePackage) int { return strings.Compare(x.Path, y.Path) }

	slices.SortFunc(l.source.Decls, byName)
	slices.SortFunc(l.source.Packages, byPath)
	slices.SortFunc(l.source.Foreign, byPath)

	for _, pkg := range slices.Concat(l.source.Packages, l.source.Foreign) {
		slices.SortFunc(pkg.Decls, byName)
	}

	return l.source, nil, nil
}

// readNamed reads the named packages whole. It returns the modules of other packages they
// mention, and the first of them, in import-path order, that mentions one.
func (l *loader) readNamed(
	pkgs []*packages.Package, named map[string]struct{},
) ([]moduleRef, *packages.Package, error) {
	var (
		queue  []moduleRef
		holder *packages.Package
	)

	for _, pkg := range pkgs {
		if _, isNamed := named[pkg.PkgPath]; !isNamed {
			continue
		}

		s := newScanner(pkg)
		if err := s.walk(false); err != nil {
			return nil, nil, err
		}

		out, err := l.collect(s, nil)
		if err != nil {
			return nil, nil, err
		}

		out.game, err = s.gameFactory()
		if err != nil {
			return nil, nil, err
		}

		if len(out.Decls) > 0 || out.game != nil {
			l.source.Packages = append(l.source.Packages, out)
		}

		// Only a reference outside the selected packages can supply foreign types.
		// In a bare shard, main calls game.Modules and game includes session.Module.
		// The lock belongs to game even when the pattern also selects main.
		refs := slices.DeleteFunc(s.references(nil), func(ref moduleRef) bool {
			_, selected := named[ref.pkg]

			return selected
		})
		if len(refs) > 0 && (holder == nil || pkg.PkgPath < holder.PkgPath) {
			holder = pkg
		}

		queue = append(queue, refs...)
	}

	return queue, holder, nil
}

// include follows the mentions of other packages' modules. It scans each mentioned package,
// marks the modules the mentioned function builds, and follows what that function mentions in
// turn. It returns the scanners of those packages in import-path order, or else the import paths
// of the mentioned packages that the load did not read from source.
func include(
	queue []moduleRef, loaded map[string]*packages.Package, named map[string]struct{},
) ([]*scanner, []string, error) {
	var (
		scanners = make(map[string]*scanner)
		seen     = make(map[moduleRef]struct{})
		missing  = make(map[string]struct{})
	)

	slices.SortFunc(queue, compareRefs)

	for len(queue) > 0 {
		ref := queue[0]
		queue = queue[1:]

		// A named package is read whole already.
		if _, isNamed := named[ref.pkg]; isNamed {
			continue
		}

		if _, done := seen[ref]; done {
			continue
		}

		seen[ref] = struct{}{}

		pkg, ok := loaded[ref.pkg]
		if !ok || len(pkg.Syntax) == 0 {
			missing[ref.pkg] = struct{}{}

			continue
		}

		s := scanners[ref.pkg]
		if s == nil {
			s = newScanner(pkg)
			if err := s.walk(true); err != nil {
				return nil, nil, fmt.Errorf("%w (in %s, a package whose module the shard includes)", err, ref.pkg)
			}

			scanners[ref.pkg] = s
		}

		queue = append(queue, s.include(ref.name)...)
	}

	if len(missing) > 0 {
		return nil, slices.Sorted(maps.Keys(missing)), nil
	}

	out := make([]*scanner, 0, len(scanners))
	for _, path := range slices.Sorted(maps.Keys(scanners)) {
		out = append(out, scanners[path])
	}

	return out, nil, nil
}

func packageDir(pkg *packages.Package) string {
	if pkg.Dir != "" || len(pkg.GoFiles) == 0 {
		return pkg.Dir
	}

	return filepath.Dir(pkg.GoFiles[0])
}

// collect describes the types a scanned package registers and adds them to the source. only,
// when it is not nil, holds the names of the modules to take: the rest of the package is left
// out.
func (l *loader) collect(s *scanner, only map[string]struct{}) (*SourcePackage, error) {
	pkg := s.pkg
	out := &SourcePackage{Name: pkg.Name, Path: pkg.PkgPath, Dir: packageDir(pkg), pkg: pkg.Types}

	for _, reg := range s.regs {
		if only != nil {
			if err := s.undecided(reg, only); err != nil {
				return nil, err
			}

			if _, taken := only[reg.module]; !taken {
				continue
			}
		}

		if reg.skip {
			continue
		}

		desc, err := l.describe(reg.typ, s.position(reg.pos))
		if err != nil {
			return nil, err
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

	return out, nil
}

func newScanner(pkg *packages.Package) *scanner {
	return &scanner{
		pkg:      pkg,
		core:     wire.CorePkgPath(),
		funcs:    make(map[*types.Func]*ast.FuncDecl),
		vars:     make(map[*types.Var]*ast.ValueSpec),
		included: make(map[string]struct{}),
	}
}

// walk reads every declaration of the package, and then gives each registration its module.
// lenient is set for a foreign package, of which only the included modules matter: a
// registration there that no one module owns is an error only once a module that reaches it is
// included.
func (s *scanner) walk(lenient bool) error {
	decls := make([]ast.Decl, 0)
	for _, file := range s.pkg.Syntax {
		decls = append(decls, file.Decls...)
	}

	for _, decl := range decls {
		s.declare(decl)
	}

	for _, decl := range decls {
		if err := s.scanDecl(decl); err != nil {
			return err
		}
	}

	return s.attribute(lenient)
}

// gameFactory finds the explicitly marked game, independent of the name of
// its manifest function. Regular module packages need no server imports.
func (s *scanner) gameFactory() (*types.Func, error) {
	var game *types.Func

	for fn, decl := range s.funcs {
		if decl.Doc == nil {
			continue
		}

		for _, comment := range decl.Doc.List {
			if strings.TrimSpace(comment.Text) != "//world:game" {
				continue
			}

			if game != nil {
				return nil, fmt.Errorf("%w: %s: only one //world:game per schema", ErrSource, s.position(fn.Pos()))
			}

			sig := fn.Signature()
			if sig.Recv() != nil || sig.TypeParams().Len() != 0 || sig.Variadic() ||
				sig.Results().Len() != 1 || !isManifest(sig.Results().At(0).Type(), s.core) {
				return nil, fmt.Errorf("%w: %s: //world:game requires a non-generic, non-variadic "+
					"function returning []world.ModuleDef", ErrSource, s.position(fn.Pos()))
			}

			game = fn
		}
	}

	return game, nil
}

func isManifest(t types.Type, core string) bool {
	list, ok := types.Unalias(t).(*types.Slice)
	if !ok {
		return false
	}

	elem, ok := types.Unalias(list.Elem()).(*types.Named)

	return ok && isModuleDef(elem, core)
}

// declare records the functions and package-level variables one declaration declares.
func (s *scanner) declare(decl ast.Decl) {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if obj, isFunc := s.pkg.TypesInfo.Defs[d.Name].(*types.Func); isFunc {
			s.funcs[obj] = d
		}
	case *ast.GenDecl:
		for _, spec := range d.Specs {
			value, isValue := spec.(*ast.ValueSpec)
			if !isValue {
				continue
			}

			for _, name := range value.Names {
				if obj, isVar := s.pkg.TypesInfo.Defs[name].(*types.Var); isVar {
					s.vars[obj] = value
				}
			}
		}
	}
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
	// vars holds the declaration of every package-level variable.
	vars map[*types.Var]*ast.ValueSpec
	// included holds the names of the modules a shard includes from this package, when it is a
	// foreign one.
	included map[string]struct{}

	modules []*moduleCall
	regs    []*registration
	// loose are the registrations not written inside a Module call, by the function they are in.
	loose map[*ast.FuncDecl][]*registration
	// stray are registrations outside any function and outside any Module call.
	stray []*registration
}

// moduleCall is one world.Module(...) call.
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

// coreFunc returns the name of the world function a call invokes, or "".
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

	// A method of a core type that shares a name with one of the functions, as StateView.Outbox
	// does, registers nothing.
	if obj.Signature().Recv() != nil {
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
		return nil, fmt.Errorf("%w: %s: world.Module has no name", ErrSource, s.position(call.Pos()))
	}

	value := s.pkg.TypesInfo.Types[call.Args[0]].Value
	if value == nil || value.Kind() != constant.String {
		return nil, fmt.Errorf("%w: %s: the name passed to world.Module must be a constant string",
			ErrSource, s.position(call.Pos()))
	}

	return &moduleCall{name: constant.StringVal(value), call: call, fn: fn}, nil
}

func (s *scanner) registration(name string, ident *ast.Ident, call *ast.CallExpr) (*registration, error) {
	instance, ok := s.pkg.TypesInfo.Instances[ident]
	if !ok || instance.TypeArgs.Len() != 1 {
		return nil, fmt.Errorf("%w: %s: cannot tell which type world.%s registers",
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

// isExternal reports whether a world.Signal call passes world.External.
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
			// A call such as world.From(...): not External.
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

// visibility returns the visibility a world.Component or Singleton call passes: the last
// world.Visibility among its options, as the core takes it, or private when it passes none.
// A visibility must be a constant. Other options, such as world.SyncEvery(n) or a variable
// holding one, are not the generator's concern; a visibility hidden in an Option variable is not
// seen, and the boot check then refuses the lock.
func (s *scanner) visibility(call *ast.CallExpr) (wire.Visibility, error) {
	if call.Ellipsis.IsValid() {
		return 0, fmt.Errorf("%w: %s: the options of a component or singleton must be written out, so that "+
			"the generator can see its visibility", ErrSource, s.position(call.Pos()))
	}

	visibility := wire.VisibilityPrivate
	seen := false

	for _, arg := range call.Args {
		tv := s.pkg.TypesInfo.Types[arg]

		named, ok := types.Unalias(tv.Type).(*types.Named)
		if !ok || named.Obj().Name() != nameVisibility || named.Obj().Pkg() == nil ||
			named.Obj().Pkg().Path() != s.core {
			continue
		}

		if tv.Value == nil {
			return 0, fmt.Errorf("%w: %s: a visibility must be a constant such as world.Public, so that the "+
				"generator can see it", ErrSource, s.position(arg.Pos()))
		}

		v, exact := constant.Uint64Val(tv.Value)
		if !exact || v > uint64(wire.VisibilityOwner) {
			return 0, fmt.Errorf("%w: %s: %s is not a visibility", ErrSource, s.position(arg.Pos()), tv.Value)
		}

		if seen {
			return 0, fmt.Errorf("%w: %s: multiple visibility options", ErrSource, s.position(arg.Pos()))
		}

		seen = true
		visibility = wire.Visibility(v)
	}

	return visibility, nil
}

// attribute gives a module to every registration that is not written inside a Module call: the
// module of the one function that both calls world.Module and reaches the registration.
func (s *scanner) attribute(lenient bool) error {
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

	if len(s.stray) > 0 && !lenient {
		reg := s.stray[0]

		return fmt.Errorf("%w: %s: this registration is in no world.Module call and in no function, so the "+
			"generator cannot tell which module declares %s", ErrSource, s.position(reg.pos), reg.typ)
	}

	for fn, regs := range s.loose {
		names := slices.Sorted(maps.Keys(owners[fn]))

		if len(names) != 1 && !lenient {
			return s.unowned(fn, regs[0], names)
		}

		for _, reg := range regs {
			if len(names) == 1 {
				reg.module = names[0]
			} else {
				reg.owners = names
			}
		}
	}

	return nil
}

// unowned is the error for a registration, written in fn, that no one module owns: names are
// the modules that reach it.
func (s *scanner) unowned(fn *ast.FuncDecl, reg *registration, names []string) error {
	if len(names) == 0 {
		return fmt.Errorf("%w: %s: %s registers %s, but no function that calls world.Module reaches it, so "+
			"the generator cannot tell which module declares it",
			ErrSource, s.position(reg.pos), fn.Name.Name, reg.typ)
	}

	return fmt.Errorf("%w: %s: %s registers %s and is reached from modules %s; write the registration "+
		"inside one world.Module call",
		ErrSource, s.position(reg.pos), fn.Name.Name, reg.typ, strings.Join(names, " and "))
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

// span is a stretch of source: one declaration.
type span struct {
	pos, end token.Pos
}

func inside(spans []span, pos token.Pos) bool {
	for _, sp := range spans {
		if sp.pos <= pos && pos < sp.end {
			return true
		}
	}

	return false
}

// include marks as included the modules that the package's function or variable called name
// builds: those whose world.Module call is in that declaration, or in a function or a
// package-level variable it reaches. It returns the modules of other packages mentioned there.
func (s *scanner) include(name string) []moduleRef {
	var root ast.Node

	switch obj := s.pkg.Types.Scope().Lookup(name).(type) {
	case *types.Func:
		if decl, ok := s.funcs[obj]; ok {
			root = decl
		}
	case *types.Var:
		if spec, ok := s.vars[obj]; ok {
			root = spec
		}
	}

	if root == nil {
		return nil
	}

	spans := s.closure(root)

	for _, mod := range s.modules {
		if inside(spans, mod.call.Pos()) {
			s.included[mod.name] = struct{}{}
		}
	}

	return s.references(spans)
}

// closure returns the declarations root reaches: itself, and every function and package-level
// variable of the package it mentions, directly or through others.
func (s *scanner) closure(root ast.Node) []span {
	seen := map[ast.Node]struct{}{root: {}}
	queue := []ast.Node{root}
	spans := []span{{pos: root.Pos(), end: root.End()}}

	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]

		ast.Inspect(node, func(n ast.Node) bool {
			ident, ok := n.(*ast.Ident)
			if !ok {
				return true
			}

			decl := s.declaration(ident)
			if decl == nil {
				return true
			}

			if _, done := seen[decl]; !done {
				seen[decl] = struct{}{}
				queue = append(queue, decl)
				spans = append(spans, span{pos: decl.Pos(), end: decl.End()})
			}

			return true
		})
	}

	return spans
}

// declaration returns the declaration of the function or package-level variable of this package
// that ident uses, or nil when it uses something else.
func (s *scanner) declaration(ident *ast.Ident) ast.Node {
	switch obj := s.pkg.TypesInfo.Uses[ident].(type) {
	case *types.Func:
		if fn, local := s.funcs[obj.Origin()]; local {
			return fn
		}
	case *types.Var:
		if spec, local := s.vars[obj]; local {
			return spec
		}
	}

	return nil
}

// references returns the modules of other packages the package mentions: every use of a
// function or package-level variable, declared outside this package and outside the core, that
// yields a world.ModuleDef. spans, when not nil, limits the search to those stretches.
func (s *scanner) references(spans []span) []moduleRef {
	found := make(map[moduleRef]struct{})

	for ident, obj := range s.pkg.TypesInfo.Uses {
		pkg := obj.Pkg()
		if pkg == nil || pkg == s.pkg.Types || pkg.Path() == s.core || !yieldsModule(obj, s.core) {
			continue
		}

		if spans != nil && !inside(spans, ident.Pos()) {
			continue
		}

		found[moduleRef{pkg: pkg.Path(), name: obj.Name()}] = struct{}{}
	}

	refs := slices.Collect(maps.Keys(found))
	slices.SortFunc(refs, compareRefs)

	return refs
}

// yieldsModule reports whether obj is a package-level function that returns a
// world.ModuleDef, or several, or a package-level variable that holds one.
func yieldsModule(obj types.Object, core string) bool {
	if obj.Pkg().Scope().Lookup(obj.Name()) != obj {
		return false
	}

	switch o := obj.(type) {
	case *types.Func:
		for result := range o.Signature().Results().Variables() {
			if isModuleDef(result.Type(), core) {
				return true
			}
		}
	case *types.Var:
		return isModuleDef(o.Type(), core)
	}

	return false
}

func isModuleDef(t types.Type, core string) bool {
	switch u := types.Unalias(t).(type) {
	case *types.Slice:
		return isModuleDef(u.Elem(), core)
	case *types.Array:
		return isModuleDef(u.Elem(), core)
	case *types.Named:
		obj := u.Obj()

		return obj.Pkg() != nil && obj.Pkg().Path() == core && obj.Name() == nameModuleDef
	}

	return false
}

// undecided reports a registration of a foreign package that an included module reaches
// together with another module, so that no one module owns it.
func (s *scanner) undecided(reg *registration, included map[string]struct{}) error {
	if reg.module != "" || len(reg.owners) < 2 {
		return nil
	}

	for _, name := range reg.owners {
		if _, taken := included[name]; taken {
			return fmt.Errorf("%w: %s: %s registers %s in a function that modules %s reach, so the generator "+
				"cannot tell which module declares it",
				ErrSource, s.position(reg.pos), s.pkg.PkgPath, reg.typ, strings.Join(reg.owners, " and "))
		}
	}

	return nil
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
