package wiregen

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/argus-labs/world-engine/world/wire"
)

type scanner struct {
	pkg  *packages.Package
	core string

	funcOrder []*types.Func
	funcDecls map[*types.Func]*ast.FuncDecl
	varInits  map[*types.Var]ast.Expr
	byKey     map[foreignRef]types.Object
	visited   map[types.Object]bool

	regs    []registration
	foreign []foreignRef
}

func newScanner(pkg *packages.Package) *scanner {
	s := &scanner{
		pkg:       pkg,
		core:      wire.CorePkgPath(),
		funcDecls: make(map[*types.Func]*ast.FuncDecl),
		varInits:  make(map[*types.Var]ast.Expr),
		byKey:     make(map[foreignRef]types.Object),
		visited:   make(map[types.Object]bool),
	}

	for _, file := range pkg.Syntax {
		for _, decl := range file.Decls {
			s.indexDecl(decl)
		}
	}

	return s
}

func (s *scanner) indexDecl(decl ast.Decl) {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		fn, ok := s.pkg.TypesInfo.Defs[d.Name].(*types.Func)
		if !ok {
			return
		}

		s.funcOrder = append(s.funcOrder, fn)
		s.funcDecls[fn] = d
		s.byKey[foreignRef{recv: recvTypeName(fn), name: fn.Name()}] = fn
	case *ast.GenDecl:
		if d.Tok == token.VAR {
			s.indexVarDecl(d)
		}
	}
}

func (s *scanner) indexVarDecl(d *ast.GenDecl) {
	for _, spec := range d.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}

		for i, name := range vs.Names {
			v, isVar := s.pkg.TypesInfo.Defs[name].(*types.Var)
			if !isVar {
				continue
			}

			if i < len(vs.Values) {
				s.varInits[v] = vs.Values[i]
			} else if len(vs.Values) == 1 {
				s.varInits[v] = vs.Values[0]
			}

			s.byKey[foreignRef{name: v.Name()}] = v
		}
	}
}

func (s *scanner) position(pos token.Pos) string {
	return formatPos(s.pkg.Fset, pos)
}

// scanAll scans every declaration in the package.
func (s *scanner) scanAll() error {
	for _, file := range s.pkg.Syntax {
		for _, decl := range file.Decls {
			if err := s.scanNode(decl, nil); err != nil {
				return err
			}
		}
	}

	return nil
}

// scanReachable scans the declaration named by ref and every declaration within the same package
// it reaches, returning any new references into other packages.
func (s *scanner) scanReachable(ref foreignRef) ([]foreignRef, error) {
	start := s.byKey[foreignRef{recv: ref.recv, name: ref.name}]
	if start == nil {
		return nil, nil
	}

	beforeForeign := len(s.foreign)
	work := []types.Object{start}

	for len(work) > 0 {
		obj := work[0]
		work = work[1:]

		if s.visited[obj] {
			continue
		}

		s.visited[obj] = true

		var node ast.Node

		switch o := obj.(type) {
		case *types.Func:
			if decl := s.funcDecls[o]; decl != nil && decl.Body != nil {
				node = decl.Body
			}
		case *types.Var:
			node = s.varInits[o]
		}

		if node == nil {
			continue
		}

		if err := s.scanNode(node, &work); err != nil {
			return nil, err
		}
	}

	return s.foreign[beforeForeign:], nil
}

func (s *scanner) scanNode(root ast.Node, localWork *[]types.Object) error {
	var err error

	directFuns := make(map[*ast.Ident]bool)

	ast.Inspect(root, func(n ast.Node) bool {
		if err != nil || n == nil {
			return false
		}

		switch node := n.(type) {
		case *ast.CallExpr:
			err = s.inspectCall(node, directFuns)
			return err == nil
		case *ast.Ident:
			if directFuns[node] {
				return true
			}

			err = s.inspectIdent(node, localWork)

			return err == nil
		}

		return true
	})

	return err
}

func (s *scanner) inspectCall(call *ast.CallExpr, directFuns map[*ast.Ident]bool) error {
	ident := calleeIdent(call.Fun)
	if ident == nil {
		return nil
	}

	fn, ok := s.pkg.TypesInfo.Uses[ident].(*types.Func)
	if !ok || fn.Pkg() == nil {
		return nil
	}

	if kind, isWorld := worldRegKind(fn, s.core); isWorld {
		directFuns[ident] = true
		return s.scanWorldCall(call, ident, fn, kind)
	}

	if handled, err := s.scanFrameworkCall(call, ident, fn); handled {
		directFuns[ident] = true
		return err
	}

	return nil
}

func (s *scanner) inspectIdent(id *ast.Ident, localWork *[]types.Object) error {
	obj := s.pkg.TypesInfo.Uses[id]
	if obj == nil {
		return nil
	}

	if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil {
		if _, isWorld := worldRegKind(fn, s.core); isWorld || isFrameworkCtor(fn, s.core) {
			return fmt.Errorf("%w: %s: call %s.%s directly rather than as a function value",
				ErrSource, s.position(id.Pos()), fn.Pkg().Name(), fn.Name())
		}
	}

	if localWork != nil && obj.Pkg() == s.pkg.Types {
		switch o := obj.(type) {
		case *types.Func:
			if s.funcDecls[o] != nil {
				*localWork = append(*localWork, o)
			}
		case *types.Var:
			if s.varInits[o] != nil {
				*localWork = append(*localWork, o)
			}
		}

		return nil
	}

	if obj.Pkg() != nil && obj.Pkg() != s.pkg.Types && obj.Pkg().Path() != s.core {
		if isForeignTarget(obj, s.core) {
			s.foreign = append(s.foreign, foreignRef{
				pkg:  obj.Pkg().Path(),
				recv: recvTypeName(obj),
				name: obj.Name(),
			})
		}
	}

	return nil
}

// scanWorldCall records one direct call to world.New* or world.RegisterSnapshotter.
func (s *scanner) scanWorldCall(call *ast.CallExpr, ident *ast.Ident, fn *types.Func, kind wire.Kind) error {
	if kind == wire.KindSnapshotter {
		if len(call.Args) < 3 {
			return fmt.Errorf("%w: %s: %s requires (reg, name, snapshotter)",
				ErrSource, s.position(call.Pos()), fn.Name())
		}

		name, err := s.constString(call.Args[1], fn.Name())
		if err != nil {
			return err
		}

		s.regs = append(s.regs, registration{
			name:  name,
			kind:  wire.KindSnapshotter,
			pos:   call.Pos(),
			fset:  s.pkg.Fset,
			owner: s.pkg.Types,
		})

		return nil
	}

	if len(call.Args) < 2 {
		return fmt.Errorf("%w: %s: %s requires (reg, name, ...)",
			ErrSource, s.position(call.Pos()), fn.Name())
	}

	typ, err := s.singleTypeArg(ident, call.Pos(), fn.Name())
	if err != nil {
		return err
	}

	name, err := s.constString(call.Args[1], fn.Name())
	if err != nil {
		return err
	}

	vis := wire.VisibilityPrivate
	if kind.HasVisibility() {
		vis, err = s.parseVisibilityOpts(call, kind, fn.Name())
		if err != nil {
			return err
		}
	}

	s.regs = append(s.regs, registration{
		name:       name,
		kind:       kind,
		typ:        typ,
		visibility: vis,
		pos:        call.Pos(),
		fset:       s.pkg.Fset,
		owner:      s.pkg.Types,
	})

	return nil
}

func (s *scanner) parseVisibilityOpts(call *ast.CallExpr, kind wire.Kind, fnName string) (wire.Visibility, error) {
	if call.Ellipsis.IsValid() {
		return wire.VisibilityPrivate, fmt.Errorf("%w: %s: %s visibility options cannot use variadic spread",
			ErrSource, s.position(call.Ellipsis), fnName)
	}

	vis := wire.VisibilityPrivate
	seenVis := false

	for _, arg := range call.Args[2:] {
		tv, ok := s.pkg.TypesInfo.Types[arg]
		if !ok {
			return wire.VisibilityPrivate, fmt.Errorf("%w: %s: %s option did not type-check",
				ErrSource, s.position(arg.Pos()), fnName)
		}

		switch {
		case isNamedFrom(tv.Type, s.core, nameVisibility):
			if tv.Value == nil {
				return wire.VisibilityPrivate, fmt.Errorf(
					"%w: %s: %s visibility must be a constant (world.Private, world.Public, or world.Owner)",
					ErrSource, s.position(arg.Pos()), fnName)
			}

			if seenVis {
				return wire.VisibilityPrivate, fmt.Errorf("%w: %s: %s has multiple visibility options",
					ErrSource, s.position(arg.Pos()), fnName)
			}

			v, err := decodeVisibility(tv.Value, s.position(arg.Pos()), fnName)
			if err != nil {
				return wire.VisibilityPrivate, err
			}

			vis = v
			seenVis = true
		case kind == wire.KindVar && isNamedFrom(tv.Type, s.core, nameFlagOption) && tv.Value != nil:
			// world.PerWorld does not affect wire visibility.
		default:
			return wire.VisibilityPrivate, fmt.Errorf(
				"%w: %s: %s visibility option must be a constant (world.Private, world.Public, or world.Owner)",
				ErrSource, s.position(arg.Pos()), fnName)
		}
	}

	return vis, nil
}

func decodeVisibility(val constant.Value, where, fnName string) (wire.Visibility, error) {
	n, ok := constant.Int64Val(val)
	if !ok {
		return wire.VisibilityPrivate, fmt.Errorf("%w: %s: %s visibility %s is not an integer constant",
			ErrSource, where, fnName, val)
	}

	switch n {
	case int64(wire.VisibilityPrivate):
		return wire.VisibilityPrivate, nil
	case int64(wire.VisibilityPublic):
		return wire.VisibilityPublic, nil
	case int64(wire.VisibilityOwner):
		return wire.VisibilityOwner, nil
	default:
		return wire.VisibilityPrivate, fmt.Errorf("%w: %s: %s has unknown visibility %d",
			ErrSource, where, fnName, n)
	}
}

// scanFrameworkCall handles well-known framework constructors from Contract §3.2.
func (s *scanner) scanFrameworkCall(call *ast.CallExpr, ident *ast.Ident, fn *types.Func) (bool, error) {
	path, name := fn.Pkg().Path(), fn.Name()

	switch {
	case path == s.core+"/physics" && name == "NewSpace":
		return true, s.scanPhysicsNewSpace(call, fn)
	case path == s.core+"/session" && name == "NewSignals":
		return true, s.scanSessionSignals(call.Pos(), fn.Pkg())
	case path == s.core+"/session" && name == "NewRoster":
		return true, s.scanSessionRoster(call.Pos(), fn.Pkg())
	case path == s.core+"/session" && name == "NewPlayerCommand":
		return true, s.scanSessionPlayerCommand(call, ident, fn)
	case path == s.core+"/intershard" && name == "NewState":
		return true, s.scanIntershardState(call.Pos(), fn.Pkg())
	default:
		return false, nil
	}
}

func (s *scanner) scanPhysicsNewSpace(call *ast.CallExpr, fn *types.Func) error {
	if call.Ellipsis.IsValid() {
		return fmt.Errorf("%w: %s: physics.NewSpace options cannot use variadic spread",
			ErrSource, s.position(call.Ellipsis))
	}

	motionVis := wire.VisibilityPrivate
	physicsPkg := fn.Pkg()

	for _, arg := range call.Args[1:] {
		optCall, ok := arg.(*ast.CallExpr)
		if !ok {
			return fmt.Errorf("%w: %s: physics.NewSpace option must be a direct physics.With* call",
				ErrSource, s.position(arg.Pos()))
		}

		optIdent := calleeIdent(optCall.Fun)

		optFn, ok := s.pkg.TypesInfo.Uses[optIdent].(*types.Func)
		if !ok || optFn.Pkg() != physicsPkg {
			return fmt.Errorf("%w: %s: physics.NewSpace option must be a direct physics.With* call",
				ErrSource, s.position(arg.Pos()))
		}

		switch optFn.Name() {
		case "WithPublicMotion":
			motionVis = wire.VisibilityPublic
		case "WithGravity", "WithSubSteps", "WithWorkers":
		default:
			return fmt.Errorf("%w: %s: unknown physics.NewSpace option %s",
				ErrSource, s.position(arg.Pos()), optFn.Name())
		}
	}

	return s.addFrameworkTypes(call.Pos(), physicsPkg, []frameworkType{
		{wireName: "physics.Transform2D", typeName: "Transform2D", kind: wire.KindTable, vis: motionVis},
		{wireName: "physics.Velocity2D", typeName: "Velocity2D", kind: wire.KindTable, vis: motionVis},
		{wireName: "physics.Body2D", typeName: "Body2D", kind: wire.KindTable, vis: wire.VisibilityPrivate},
		{
			wireName: "physics.ActiveContacts",
			typeName: "ActiveContacts",
			kind:     wire.KindVar,
			vis:      wire.VisibilityPrivate,
		},
	})
}

func (s *scanner) scanSessionSignals(pos token.Pos, sessionPkg *types.Package) error {
	return s.addFrameworkTypes(pos, sessionPkg, []frameworkType{
		{wireName: "session.Connected", typeName: "Connected", kind: wire.KindInput},
		{wireName: "session.Disconnected", typeName: "Disconnected", kind: wire.KindInput},
	})
}

func (s *scanner) scanSessionRoster(pos token.Pos, sessionPkg *types.Package) error {
	return s.addFrameworkTypes(pos, sessionPkg, []frameworkType{
		{wireName: "session.Connected", typeName: "Connected", kind: wire.KindInput},
		{wireName: "session.Disconnected", typeName: "Disconnected", kind: wire.KindInput},
		{wireName: "session.Roster", typeName: "RosterState", kind: wire.KindVar, vis: wire.VisibilityPrivate},
	})
}

func (s *scanner) scanSessionPlayerCommand(call *ast.CallExpr, ident *ast.Ident, fn *types.Func) error {
	if len(call.Args) < 3 {
		return fmt.Errorf("%w: %s: session.%s requires (reg, roster, name)",
			ErrSource, s.position(call.Pos()), fn.Name())
	}

	typ, err := s.singleTypeArg(ident, call.Pos(), "session."+fn.Name())
	if err != nil {
		return err
	}

	name, err := s.constString(call.Args[2], "session."+fn.Name())
	if err != nil {
		return err
	}

	// The command payload type T belongs to the calling package (and may be unexported there).
	s.regs = append(s.regs, registration{
		name:  name,
		kind:  wire.KindCommand,
		typ:   typ,
		pos:   call.Pos(),
		fset:  s.pkg.Fset,
		owner: s.pkg.Types,
	})

	return nil
}

func (s *scanner) scanIntershardState(pos token.Pos, iscPkg *types.Package) error {
	return s.addFrameworkTypes(pos, iscPkg, []frameworkType{
		{wireName: "isc.Inbox", typeName: "Inbox", kind: wire.KindVar, vis: wire.VisibilityPrivate},
		{wireName: "isc.Outbound", typeName: "Outbound", kind: wire.KindVar, vis: wire.VisibilityPrivate},
		{wireName: "isc.Arrived", typeName: "Arrived", kind: wire.KindInput},
		{wireName: "isc.Buried", typeName: "Buried", kind: wire.KindInput},
		{wireName: "isc.Parking", typeName: "Parking", kind: wire.KindInput},
	})
}

type frameworkType struct {
	wireName string
	typeName string
	kind     wire.Kind
	vis      wire.Visibility
}

func (s *scanner) addFrameworkTypes(pos token.Pos, pkg *types.Package, specs []frameworkType) error {
	for _, spec := range specs {
		obj := pkg.Scope().Lookup(spec.typeName)
		if obj == nil {
			return fmt.Errorf("%w: %s: package %s has no type %s",
				ErrSource, s.position(pos), pkg.Path(), spec.typeName)
		}

		s.regs = append(s.regs, registration{
			name:       spec.wireName,
			kind:       spec.kind,
			typ:        obj.Type(),
			visibility: spec.vis,
			pos:        pos,
			fset:       s.pkg.Fset,
			owner:      pkg,
		})
	}

	return nil
}

func (s *scanner) singleTypeArg(ident *ast.Ident, pos token.Pos, fnName string) (types.Type, error) {
	inst, ok := s.pkg.TypesInfo.Instances[ident]
	if !ok || inst.TypeArgs.Len() != 1 {
		return nil, fmt.Errorf("%w: %s: %s requires one type argument",
			ErrSource, s.position(pos), fnName)
	}

	return inst.TypeArgs.At(0), nil
}

func (s *scanner) constString(expr ast.Expr, fnName string) (string, error) {
	tv, ok := s.pkg.TypesInfo.Types[expr]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", fmt.Errorf("%w: %s: %s wire name must be a constant string",
			ErrSource, s.position(expr.Pos()), fnName)
	}

	return constant.StringVal(tv.Value), nil
}

// gameFactory finds a //world:game constructor function in this package, if any.
func (s *scanner) gameFactory() (*gameSpec, error) {
	var spec *gameSpec

	gameIface := findWorldGameInterface(s.pkg.Types, s.core)

	for _, fn := range s.funcOrder {
		decl := s.funcDecls[fn]
		if decl.Doc == nil {
			continue
		}

		for _, comment := range decl.Doc.List {
			if strings.TrimSpace(comment.Text) != "//world:game" {
				continue
			}

			if spec != nil {
				return nil, fmt.Errorf("%w: %s: only one //world:game per schema",
					ErrSource, s.position(fn.Pos()))
			}

			parsed, err := classifyGameFunc(fn, s.core, gameIface, s.position(fn.Pos()))
			if err != nil {
				return nil, err
			}

			spec = parsed
		}
	}

	return spec, nil
}

func classifyGameFunc(fn *types.Func, core string, gameIface *types.Interface, where string) (*gameSpec, error) {
	sig := fn.Signature()
	if sig.Recv() != nil || sig.TypeParams().Len() != 0 || sig.Variadic() || sig.Results().Len() != 1 ||
		gameIface == nil {
		return nil, invalidGameFuncErr(where)
	}

	res := types.Unalias(sig.Results().At(0).Type())

	// Form 1 & 2: func NewGame(reg *world.Registry, extra...) G  (G implements world.Game)
	if sig.Params().Len() >= 1 && isRegistryPtr(sig.Params().At(0).Type(), core) && implementsGame(res, gameIface) {
		wrap := !isNamedFrom(res, core, nameGame)
		return &gameSpec{fn: fn, direct: true, wrap: wrap}, nil
	}

	// Form 3: func NewGame(extra...) world.Factory
	if isNamedFrom(res, core, nameFactory) {
		return &gameSpec{fn: fn, direct: false, wrap: false}, nil
	}

	// Form 4: func NewGame(extra...) func(*world.Registry) G
	if retSig, ok := res.Underlying().(*types.Signature); ok && isRegistryFactorySig(retSig, core, gameIface) {
		_, isNamed := res.(*types.Named)
		retGame := retSig.Results().At(0).Type()
		wrap := isNamed || !isNamedFrom(retGame, core, nameGame)

		return &gameSpec{fn: fn, direct: false, wrap: wrap}, nil
	}

	return nil, invalidGameFuncErr(where)
}

func invalidGameFuncErr(where string) error {
	return fmt.Errorf("%w: %s: //world:game requires a non-generic, non-variadic function "+
		"func(*world.Registry, ...) G or func(...) world.Factory", ErrSource, where)
}

func implementsGame(t types.Type, gameIface *types.Interface) bool {
	if t == nil || t == types.Typ[types.Invalid] || t == types.Typ[types.UntypedNil] {
		return false
	}

	return types.Implements(t, gameIface)
}

func isRegistryFactorySig(sig *types.Signature, core string, gameIface *types.Interface) bool {
	return sig.Recv() == nil && sig.TypeParams().Len() == 0 && !sig.Variadic() &&
		sig.Params().Len() == 1 && isRegistryPtr(sig.Params().At(0).Type(), core) &&
		sig.Results().Len() == 1 && implementsGame(sig.Results().At(0).Type(), gameIface)
}

func findWorldGameInterface(root *types.Package, core string) *types.Interface {
	worldPkg := findPackage(root, core)
	if worldPkg == nil {
		return nil
	}

	obj := worldPkg.Scope().Lookup(nameGame)
	if obj == nil {
		return nil
	}

	iface, _ := obj.Type().Underlying().(*types.Interface)

	return iface
}

func findPackage(root *types.Package, path string) *types.Package {
	if root == nil {
		return nil
	}

	if root.Path() == path {
		return root
	}

	seen := map[*types.Package]bool{root: true}
	queue := []*types.Package{root}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		for _, imp := range cur.Imports() {
			if imp.Path() == path {
				return imp
			}

			if !seen[imp] {
				seen[imp] = true
				queue = append(queue, imp)
			}
		}
	}

	return nil
}

func calleeIdent(expr ast.Expr) *ast.Ident {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.SelectorExpr:
			return e.Sel
		case *ast.Ident:
			return e
		default:
			return nil
		}
	}
}

func worldRegKind(fn *types.Func, core string) (wire.Kind, bool) {
	if fn.Pkg().Path() != core || fn.Signature().Recv() != nil {
		return "", false
	}

	switch fn.Name() {
	case fnNewTable:
		return wire.KindTable, true
	case fnNewVar:
		return wire.KindVar, true
	case fnNewTimers:
		return wire.KindTimers, true
	case fnNewOutbox:
		return wire.KindOutbox, true
	case fnNewCommand:
		return wire.KindCommand, true
	case fnNewInput:
		return wire.KindInput, true
	case fnNewEvent:
		return wire.KindEvent, true
	case fnRegisterSnapshotter:
		return wire.KindSnapshotter, true
	default:
		return "", false
	}
}

func isFrameworkCtor(fn *types.Func, core string) bool {
	if fn.Signature().Recv() != nil {
		return false
	}

	path, name := fn.Pkg().Path(), fn.Name()

	switch {
	case path == core+"/physics" && name == "NewSpace":
		return true
	case path == core+"/session" && (name == "NewSignals" || name == "NewRoster" || name == "NewPlayerCommand"):
		return true
	case path == core+"/intershard" && name == "NewState":
		return true
	default:
		return false
	}
}

func isForeignTarget(obj types.Object, core string) bool {
	switch o := obj.(type) {
	case *types.Func:
		return mentionsRegistryOrFactory(o.Type(), core)
	case *types.Var:
		return o.Parent() == o.Pkg().Scope() && mentionsRegistryOrFactory(o.Type(), core)
	default:
		return false
	}
}

// mentionsRegistryOrFactory reports whether a function or variable takes *world.Registry or
// yields a factory (world.Factory or func(*world.Registry)...). Consumers that merely accept a
// factory (such as server.Define or worldtest.New) return false.
func mentionsRegistryOrFactory(t types.Type, core string) bool {
	t = types.Unalias(t)
	if isFactoryOrRegistryFunc(t, core) {
		return true
	}

	sig, ok := t.Underlying().(*types.Signature)
	if !ok {
		return false
	}

	for param := range sig.Params().Variables() {
		if isRegistryPtr(param.Type(), core) {
			return true
		}
	}

	for res := range sig.Results().Variables() {
		if yieldsFactory(res.Type(), core) {
			return true
		}
	}

	return false
}

func yieldsFactory(t types.Type, core string) bool {
	t = types.Unalias(t)
	if isFactoryOrRegistryFunc(t, core) {
		return true
	}

	if sl, ok := t.Underlying().(*types.Slice); ok {
		return isFactoryOrRegistryFunc(sl.Elem(), core)
	}

	return false
}

func isFactoryOrRegistryFunc(t types.Type, core string) bool {
	t = types.Unalias(t)
	if isNamedFrom(t, core, nameFactory) {
		return true
	}

	sig, ok := t.Underlying().(*types.Signature)
	if !ok {
		return false
	}

	for param := range sig.Params().Variables() {
		if isRegistryPtr(param.Type(), core) {
			return true
		}
	}

	return false
}

func isRegistryPtr(t types.Type, core string) bool {
	ptr, ok := types.Unalias(t).(*types.Pointer)
	return ok && isNamedFrom(ptr.Elem(), core, nameRegistry)
}

func isNamedFrom(t types.Type, pkgPath, name string) bool {
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}

	obj := named.Origin().Obj()

	return obj.Pkg() != nil && obj.Pkg().Path() == pkgPath && obj.Name() == name
}

func recvTypeName(obj types.Object) string {
	fn, ok := obj.(*types.Func)
	if !ok {
		return ""
	}

	recv := fn.Signature().Recv()
	if recv == nil {
		return ""
	}

	rt := types.Unalias(recv.Type())
	if ptr, isPtr := rt.(*types.Pointer); isPtr {
		rt = types.Unalias(ptr.Elem())
	}

	if named, isNamed := rt.(*types.Named); isNamed {
		return named.Origin().Obj().Name()
	}

	return ""
}
