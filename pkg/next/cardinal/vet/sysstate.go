package vet

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

// frameworkPackage is the name of the package that declares Tick and the handle types. The
// analyzer matches it by name, not by import path, so it keeps working when the framework moves.
const frameworkPackage = "cardinal"

// newSysStateAnalyzer reports a write to a field of a system from one of its own methods, when
// the field is not a handle.
//
// A system is a type with a method Run(cardinal.Tick). The framework binds its handle fields
// (tables, signals, commands) and treats every other field as immutable configuration: the
// configuration is hashed into the journal header, and nothing a system keeps in a plain field is
// in a snapshot, so a value carried there from tick to tick is lost on restore and makes a replay
// diverge.
//
// A write through a pointer receiver is reported whatever it reaches. A write through a value
// receiver is reported only when it lands in memory the copies share: a slice element, a map
// entry or something behind a pointer. Writes hidden behind a method call or an alias are not
// found; the rule reports what it can prove.
func newSysStateAnalyzer() *analysis.Analyzer {
	return &analysis.Analyzer{
		Name: RuleSysState,
		Doc:  "report writes to non-handle fields of a system from its methods: such fields are immutable config",
		Run:  runSysState,
	}
}

func runSysState(pass *analysis.Pass) (any, error) {
	rep := newReporter(pass, RuleSysState)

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

// isSystem reports whether t, or the type t points to, has a method Run(cardinal.Tick).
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
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Name() != frameworkPackage {
		return false
	}

	return name == "" || named.Obj().Name() == name
}

// holdsHandles reports whether a field of type t is bound by the framework: a framework type, or
// a struct that has one somewhere inside.
func holdsHandles(t types.Type, depth int) bool {
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		t = ptr.Elem()
	}

	if isFrameworkType(t, "") {
		return true
	}

	st, ok := t.Underlying().(*types.Struct)
	if !ok || depth == 0 {
		return false
	}

	for field := range st.Fields() {
		if holdsHandles(field.Type(), depth-1) {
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

// checkSystemWrites reports the assignments in body that write a non-handle field of recv.
func checkSystemWrites(info *types.Info, rep *reporter, body *ast.BlockStmt, recv *types.Var, byPointer bool) {
	check := func(target ast.Expr) {
		field, shared := receiverField(info, target, recv)
		if field == nil || holdsHandles(field.Type(), 4) || (!byPointer && !shared) {
			return
		}

		rep.report(target, "system field "+field.Name()+writtenBySystem, keepStateElsewhere)
	}

	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				check(lhs)
			}
		case *ast.IncDecStmt:
			check(node.X)
		}

		return true
	})
}

// receiverField resolves an assignment target of the form recv.field, recv.field.x, recv.field[i]
// or *recv.field to the field of the receiver it starts from. shared reports whether the target
// lies in memory that copies of the receiver share.
func receiverField(info *types.Info, target ast.Expr, recv *types.Var) (*types.Var, bool) {
	shared := false

	for {
		switch expr := ast.Unparen(target).(type) {
		case *ast.SelectorExpr:
			sel := info.Selections[expr]
			if sel == nil || sel.Kind() != types.FieldVal {
				return nil, false
			}

			if root := rootIdent(expr.X); root != nil {
				if info.Uses[root] != recv {
					return nil, false
				}

				field, _ := sel.Obj().(*types.Var)

				return field, shared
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
