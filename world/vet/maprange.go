package vet

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

const (
	pkgMaps   = "maps"
	pkgSlices = "slices"
	pkgSort   = "sort"

	sortedKeysFix = "iterate over sorted keys: for _, k := range slices.Sorted(maps.Keys(m))"
)

// newMapRangeAnalyzer reports iteration over a Go map in map order, which the runtime randomises
// on every run.
//
// It reports a range statement over a map, a call to [maps.Keys], [maps.Values] or [maps.All] (the
// same order, as an iterator), reflect's MapKeys and MapRange, and [sync.Map.Range]. It accepts two
// shapes as provably sorted, and nothing else:
//
//	for _, k := range slices.Sorted(maps.Keys(m)) { ... }
//
//	for k := range m {
//		keys = append(keys, k)
//	}
//	slices.Sort(keys) // or sort.Strings, sort.Ints, sort.Float64s
//
// The second needs the loop body to be exactly that append and the sort to be the next statement.
// A sort with a comparator is not accepted: a comparator that looks at part of the key leaves
// ties in map order. A loop whose result does not depend on order (a sum, a lookup, a deletion of
// every match) needs a //world:allow maprange comment that says so.
func newMapRangeAnalyzer(allow *analysis.Analyzer) *analysis.Analyzer {
	return &analysis.Analyzer{
		Name:     RuleMapRange,
		Doc:      "report iteration over a Go map in map order, unless the keys are sorted first",
		Requires: []*analysis.Analyzer{allow},
		Run: func(pass *analysis.Pass) (any, error) {
			return runMapRange(pass, allow)
		},
	}
}

func runMapRange(pass *analysis.Pass, allow *analysis.Analyzer) (any, error) {
	rep := newReporter(pass, allow, RuleMapRange)

	for _, file := range sourceFiles(pass) {
		sorted := sortedShapes(pass.TypesInfo, file)

		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.RangeStmt:
				if isMap(pass.TypesInfo.TypeOf(node.X)) && !sorted[node] {
					rep.report(nodeRange{pos: node.For, end: node.X.End()},
						"range over a map visits keys in a different order on every run", sortedKeysFix)
				}
			case *ast.CallExpr:
				if !sorted[node] {
					reportMapOrderCall(pass.TypesInfo, rep, node)
				}
			}

			return true
		})
	}

	return nil, nil //nolint:nilnil // an analyzer without a result returns (nil, nil) by contract
}

// reportMapOrderCall reports a call that yields the entries of a map in map order.
func reportMapOrderCall(info *types.Info, rep *reporter, call *ast.CallExpr) {
	if path, name, ok := calledFunc(info, call); ok {
		switch {
		case path == pkgMaps && (name == "Keys" || name == "Values" || name == "All"):
			rep.report(call, "maps."+name+" yields entries in a different order on every run",
				"sort them: slices.Sorted(maps.Keys(m))")
		case path == "golang.org/x/exp/maps" && (name == "Keys" || name == "Values"):
			rep.report(call, "maps."+name+" returns entries in a different order on every run",
				"sort them: slices.Sorted(maps.Keys(m)) with the standard maps package")
		}

		return
	}

	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return
	}

	method, ok := info.Uses[sel.Sel].(*types.Func)
	if !ok {
		return
	}

	switch method.FullName() {
	case "(reflect.Value).MapKeys", "(reflect.Value).MapRange":
		rep.report(call, "reflect "+method.Name()+" visits map entries in a different order on every run",
			"sort the keys before using them")
	case "(*sync.Map).Range":
		rep.report(call, "sync.Map.Range visits entries in a different order on every run",
			"keep an ordered collection instead")
	}
}

// isMap reports whether t is a map, or a type parameter whose every type is a map.
func isMap(t types.Type) bool {
	if t == nil {
		return false
	}

	if _, ok := t.Underlying().(*types.Map); ok {
		return true
	}

	param, ok := types.Unalias(t).(*types.TypeParam)
	if !ok {
		return false
	}

	iface, ok := param.Constraint().Underlying().(*types.Interface)
	if !ok {
		return false
	}

	// A range over a type parameter needs a core type, so one map term means all are maps.
	for embedded := range iface.EmbeddedTypes() {
		if union, isUnion := types.Unalias(embedded).(*types.Union); isUnion && union.Len() > 0 {
			return isMap(union.Term(0).Type())
		}
	}

	return false
}

// sortedShapes returns the nodes of file that iterate a map but are provably sorted: the range
// statement of a collect-then-sort pair, and a [maps.Keys] or [maps.Values] call wrapped directly in
// [slices.Sorted].
func sortedShapes(info *types.Info, file *ast.File) map[ast.Node]bool {
	sorted := map[ast.Node]bool{}

	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BlockStmt:
			markCollectThenSort(info, node.List, sorted)
		case *ast.CaseClause:
			markCollectThenSort(info, node.Body, sorted)
		case *ast.CommClause:
			markCollectThenSort(info, node.Body, sorted)
		case *ast.CallExpr:
			path, name, ok := calledFunc(info, node)
			if !ok || path != pkgSlices || name != "Sorted" || len(node.Args) != 1 {
				break
			}

			if inner, isCall := ast.Unparen(node.Args[0]).(*ast.CallExpr); isCall {
				sorted[inner] = true
			}
		}

		return true
	})

	return sorted
}

// markCollectThenSort marks each range statement in stmts that only appends its key or its value
// to a slice which the very next statement sorts.
func markCollectThenSort(info *types.Info, stmts []ast.Stmt, sorted map[ast.Node]bool) {
	for i := 0; i+1 < len(stmts); i++ {
		loop, ok := stmts[i].(*ast.RangeStmt)
		if !ok {
			continue
		}

		collected := collectedInto(info, loop)
		if collected != nil && sortsSlice(info, stmts[i+1], collected) {
			sorted[loop] = true
		}
	}
}

// collectedInto returns the slice variable a loop appends to, when the loop body is exactly
// "s = append(s, v)" and v is the loop's key or value variable.
func collectedInto(info *types.Info, loop *ast.RangeStmt) types.Object {
	if len(loop.Body.List) != 1 {
		return nil
	}

	assign, ok := loop.Body.List[0].(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return nil
	}

	target, ok := assign.Lhs[0].(*ast.Ident)
	if !ok {
		return nil
	}

	call, ok := assign.Rhs[0].(*ast.CallExpr)
	if !ok || len(call.Args) != 2 || call.Ellipsis.IsValid() {
		return nil
	}

	if fn, isIdent := call.Fun.(*ast.Ident); !isIdent || info.Uses[fn] != types.Universe.Lookup("append") {
		return nil
	}

	slice := info.ObjectOf(target)
	if first, isIdent := call.Args[0].(*ast.Ident); !isIdent || slice == nil || info.ObjectOf(first) != slice {
		return nil
	}

	element, ok := call.Args[1].(*ast.Ident)
	if !ok {
		return nil
	}

	appended := info.ObjectOf(element)
	if appended == nil || (appended != loopVar(info, loop.Key) && appended != loopVar(info, loop.Value)) {
		return nil
	}

	return slice
}

// loopVar returns the variable a range clause declares or assigns, or nil.
func loopVar(info *types.Info, expr ast.Expr) types.Object {
	id, ok := expr.(*ast.Ident)
	if !ok || id.Name == "_" {
		return nil
	}

	return info.ObjectOf(id)
}

// sortsSlice reports whether stmt is a comparator-free sort of the slice variable.
func sortsSlice(info *types.Info, stmt ast.Stmt, slice types.Object) bool {
	expr, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return false
	}

	call, ok := expr.X.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}

	arg, ok := call.Args[0].(*ast.Ident)
	if !ok || info.ObjectOf(arg) != slice {
		return false
	}

	path, name, ok := calledFunc(info, call)
	if !ok {
		return false
	}

	switch path {
	case pkgSlices:
		return name == "Sort"
	case pkgSort:
		return name == "Strings" || name == "Ints" || name == "Float64s"
	default:
		return false
	}
}
