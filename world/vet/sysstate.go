package vet

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// frameworkPath is the import path of the framework package, which declares Tick and the handle
// types. A type is the framework's when its package has this path: a game package may have the
// framework's name, and its own types are then still configuration.
const frameworkPath = "github.com/argus-labs/world-engine/world"

// handleTypeNames are the framework types the framework binds in a system: its access to the shard.
// Every other field of a system is configuration, framework values such as an Entity or a List
// included. The list is the framework's set of binder types; TestHandleTypesAreTheFrameworkBinders
// keeps the two equal.
//
//nolint:gochecknoglobals // read-only list of framework handle type names
var handleTypeNames = []string{
	"Cmds", "Drain", "Emit", "Entities", "Log", "Post", "Push", "Read", "ReadSingleton", "Recv",
	"Removed", "Res", "Reset", "Send", "Write", "WriteSingleton",
}

func handleTypes() []string {
	return slices.Clone(handleTypeNames)
}

// newSysStateAnalyzer reports a write to a field of a system from one of its own methods, when
// the field is not a handle.
//
// A system is a type with a method Run(world.Tick). The framework binds its handle fields
// (tables, signals, commands) and treats every other field as immutable configuration: the
// configuration is hashed into the journal header, and nothing a system keeps in a plain field is
// in a snapshot, so a value carried there from tick to tick is lost on restore and makes a replay
// diverge.
//
// A write through a pointer receiver is reported whatever it reaches. A write through a value
// receiver is reported only when it lands in memory the copies share: a slice element, a map
// entry or something behind a pointer. A plain field kept beside handles, in a struct that groups
// them, is configuration like any other. Writes hidden behind a method call or an alias are not
// found; the rule reports what it can prove.
func newSysStateAnalyzer(allow *analysis.Analyzer) *analysis.Analyzer {
	return &analysis.Analyzer{
		Name:     RuleSysState,
		Doc:      "report writes to non-handle fields of a system from its methods: such fields are immutable config",
		Requires: []*analysis.Analyzer{allow},
		Run: func(pass *analysis.Pass) (any, error) {
			return runSysState(pass, allow)
		},
	}
}

func runSysState(pass *analysis.Pass, allow *analysis.Analyzer) (any, error) {
	rep := newReporter(pass, allow, RuleSysState)

	for _, file := range sourceFiles(pass) {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Body == nil || len(fn.Recv.List) != 1 || len(fn.Recv.List[0].Names) != 1 {
				continue
			}

			recv, ok := pass.TypesInfo.Defs[fn.Recv.List[0].Names[0]].(*types.Var)
			if !ok || !isSystem(recv.Type()) {
				continue
			}

			_, byPointer := recv.Type().(*types.Pointer)
			checkSystemWrites(pass.TypesInfo, rep, fn.Body, recv, byPointer)
		}
	}

	return nil, nil //nolint:nilnil // an analyzer without a result returns (nil, nil) by contract
}

// isSystem reports whether t, or the type t points to, has a method Run(world.Tick).
func isSystem(t types.Type) bool {
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}

	if _, ok := types.Unalias(t).(*types.Named); !ok {
		return false
	}

	method := types.NewMethodSet(types.NewPointer(t)).Lookup(nil, "Run")
	if method == nil {
		return false
	}

	run, ok := method.Obj().(*types.Func)
	if !ok {
		return false
	}

	sig := run.Signature()

	return sig.Params().Len() == 1 && sig.Results().Len() == 0 && isFrameworkType(sig.Params().At(0).Type(), "Tick")
}

// isFrameworkType reports whether t is a named type of the framework package; name limits it to
// one type when it is not empty.
func isFrameworkType(t types.Type, name string) bool {
	named, ok := types.Unalias(t).(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != frameworkPath {
		return false
	}

	return name == "" || named.Obj().Name() == name
}

// isHandle reports whether t, or the type t points to, is one of the framework's handle types.
func isHandle(t types.Type) bool {
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		t = ptr.Elem()
	}

	named, ok := types.Unalias(t).(*types.Named)

	return ok && isFrameworkType(named, "") && slices.Contains(handleTypeNames, named.Obj().Name())
}

// holdsHandles reports whether a field of type t is bound by the framework: a handle, or a struct
// that has one somewhere inside.
func holdsHandles(t types.Type, seen map[types.Type]bool) bool {
	if isHandle(t) {
		return true
	}

	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		t = ptr.Elem()
	}

	st, ok := t.Underlying().(*types.Struct)
	if !ok || seen[st] {
		return false
	}

	if seen == nil {
		seen = map[types.Type]bool{}
	}

	seen[st] = true

	for field := range st.Fields() {
		if holdsHandles(field.Type(), seen) {
			return true
		}
	}

	return false
}

const (
	writtenBySystem    = " is written by a method of the system; non-handle fields are immutable config"
	keepStateElsewhere = "keep scratch values in locals, and anything that must survive the tick in a " +
		"component, singleton or resource"
)

// checkSystemWrites reports the mutations in body that write a non-handle field of recv.
func checkSystemWrites(info *types.Info, rep *reporter, body *ast.BlockStmt, recv *types.Var, byPointer bool) {
	check := func(target ast.Expr, sharedMut bool) {
		if target == nil {
			return
		}

		fields, shared := receiverPath(info, target, recv)
		if !byPointer && !shared && !sharedMut {
			return
		}

		if name := configField(fields); name != "" {
			rep.report(target, "system field "+name+writtenBySystem, keepStateElsewhere)
		}
	}

	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				check(lhs, false)
			}
		case *ast.IncDecStmt:
			check(node.X, false)
		case *ast.RangeStmt:
			if node.Tok == token.ASSIGN {
				check(node.Key, false)
				check(node.Value, false)
			}
		case *ast.CallExpr:
			check(mutatingBuiltinTarget(info, node), true)
		}

		return true
	})
}

// mutatingBuiltinTarget returns the container argument of a builtin delete or clear call, or nil.
func mutatingBuiltinTarget(info *types.Info, call *ast.CallExpr) ast.Expr {
	if len(call.Args) == 0 {
		return nil
	}

	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok {
		return nil
	}

	builtin, ok := info.Uses[id].(*types.Builtin)
	if !ok || (builtin.Name() != "delete" && builtin.Name() != "clear") {
		return nil
	}

	return call.Args[0]
}

// configField names the configuration a write through fields lands in, as the path of field
// names from the system to the first field that holds no handle: Tuning for s.Tuning.Scale, or
// group.Weights for a slice kept in a struct beside handles. It returns "" when the write lands in
// a handle, or replaces a whole struct of handles, which the framework binds.
func configField(fields []*types.Var) string {
	names := make([]string, 0, len(fields))

	for _, field := range fields {
		if isHandle(field.Type()) {
			return ""
		}

		names = append(names, field.Name())

		if !holdsHandles(field.Type(), nil) {
			return strings.Join(names, ".")
		}
	}

	return ""
}

// receiverPath resolves an assignment target of the form recv.field, recv.field.x, recv.field[i]
// or *recv.field to the fields it goes through from the receiver, outermost first, with the
// embedded fields a promoted selector passes through spelled out. shared reports whether the
// target lies in memory that copies of the receiver share. It returns no fields when the target
// does not start at the receiver.
func receiverPath(info *types.Info, target ast.Expr, recv *types.Var) ([]*types.Var, bool) {
	var (
		selectors []*types.Selection
		shared    bool
	)

	for {
		switch expr := ast.Unparen(target).(type) {
		case *ast.SelectorExpr:
			sel := info.Selections[expr]
			if sel == nil || sel.Kind() != types.FieldVal {
				return nil, false
			}

			selectors = append(selectors, sel)

			if root := rootIdent(expr.X); root != nil {
				if info.Uses[root] != recv {
					return nil, false
				}

				slices.Reverse(selectors)

				fields, viaPointer := expandSelections(selectors)

				return fields, shared || viaPointer
			}

			_, viaPointer := info.TypeOf(expr.X).Underlying().(*types.Pointer)
			shared = shared || viaPointer
			target = expr.X
		case *ast.IndexExpr:
			// A slice element, a map entry, or an array behind a pointer.
			_, isArray := info.TypeOf(expr.X).Underlying().(*types.Array)
			shared = shared || !isArray
			target = expr.X
		case *ast.StarExpr:
			shared = true
			target = expr.X
		default:
			return nil, false
		}
	}
}

// expandSelections lists the fields a chain of field selections goes through, including the
// embedded fields of promoted ones. viaPointer reports whether one of those embedded fields is a
// pointer, which puts what lies past it in memory the copies of the receiver share.
func expandSelections(selectors []*types.Selection) ([]*types.Var, bool) {
	var (
		fields     []*types.Var
		viaPointer bool
	)

	for _, sel := range selectors {
		t := sel.Recv()

		for i, index := range sel.Index() {
			if ptr, ok := t.Underlying().(*types.Pointer); ok {
				t = ptr.Elem()
				viaPointer = viaPointer || i > 0
			}

			st, ok := t.Underlying().(*types.Struct)
			if !ok {
				return fields, viaPointer
			}

			field := st.Field(index)
			fields = append(fields, field)
			t = field.Type()
		}
	}

	return fields, viaPointer
}

// rootIdent returns the identifier when expr is a plain name, written s or (*s), and nil when it
// is a longer expression.
func rootIdent(expr ast.Expr) *ast.Ident {
	base := ast.Unparen(expr)
	if star, isStar := base.(*ast.StarExpr); isStar {
		base = ast.Unparen(star.X)
	}

	id, _ := base.(*ast.Ident)

	return id
}
