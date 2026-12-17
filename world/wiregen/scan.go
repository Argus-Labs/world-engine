package wiregen

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/argus-labs/world-engine/world/wire"
)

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

	for _, fn := range s.funcOrder {
		decl := s.funcs[fn]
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
			if _, exists := s.funcs[obj]; !exists {
				s.funcOrder = append(s.funcOrder, obj)
			}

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
	pkg       *packages.Package
	core      string
	funcs     map[*types.Func]*ast.FuncDecl
	funcOrder []*types.Func
	// vars holds the declaration of every package-level variable.
	vars map[*types.Var]*ast.ValueSpec
	// included holds the names of the modules a shard includes from this package, when it is a
	// foreign one.
	included map[string]struct{}

	modules []*moduleCall
	regs    []*registration
	// loose are the registrations not written inside a Module call, by the function they are in.
	loose      map[*ast.FuncDecl][]*registration
	looseOrder []*ast.FuncDecl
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

		if _, exists := w.loose[w.fn]; !exists {
			w.looseOrder = append(w.looseOrder, w.fn)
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

// isExternal reports whether a world.Signal call passes world.External. Every option argument
// must be written directly as a typed constant (such as world.External or a constant alias) or a
// direct world.From(...) call; runtime variables, variadic spreads, and helper calls are rejected
// because the generator cannot statically tell whether an opaque world.Option carries External.
func (s *scanner) isExternal(call *ast.CallExpr) (bool, error) {
	if call.Ellipsis.IsValid() {
		return false, s.signalOptionErr(call.Pos())
	}

	external := false

	for _, arg := range call.Args {
		if argCall, ok := ast.Unparen(arg).(*ast.CallExpr); ok {
			// world.From(...) restricts senders and never marks a signal External.
			if fnName, _ := s.coreFunc(argCall); fnName == fnFrom {
				continue
			}

			return false, s.signalOptionErr(arg.Pos())
		}

		tv := s.pkg.TypesInfo.Types[arg]
		if tv.Value == nil {
			return false, s.signalOptionErr(arg.Pos())
		}

		if s.isExternalConst(tv) {
			external = true
		}
	}

	return external, nil
}

func (s *scanner) signalOptionErr(pos token.Pos) error {
	return fmt.Errorf("%w: %s: a signal's options must be written directly as world.External "+
		"(or a constant) or world.From(...) rather than variables or helper calls, so that the "+
		"generator can see whether it is External", ErrSource, s.position(pos))
}

// isExternalConst reports whether tv is a typed constant equal to world.External.
func (s *scanner) isExternalConst(tv types.TypeAndValue) bool {
	named, ok := types.Unalias(tv.Type).(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != s.core {
		return false
	}

	extConst, ok := named.Obj().Pkg().Scope().Lookup(nameExt).(*types.Const)
	if !ok || !types.Identical(named, extConst.Type()) {
		return false
	}

	return constant.Compare(tv.Value, token.EQL, extConst.Val())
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

	for _, fn := range s.looseOrder {
		regs := s.loose[fn]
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
