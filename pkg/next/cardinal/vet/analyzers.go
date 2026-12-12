package vet

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// Rule names. Each analyzer is named after the rule it reports, and the same name goes in a
// //cardinal:allow comment and in [Finding.Rule].
const (
	// RuleMapRange is an iteration over a Go map in map order.
	RuleMapRange = "maprange"
	// RuleNondet is a source of nondeterminism: wall clock, global or crypto randomness,
	// goroutines, channels, I/O, environment reads.
	RuleNondet = "nondet"
	// RuleSysState is a write to a non-handle field of a system from one of its methods.
	RuleSysState = "sysstate"
	// RuleDirective is a malformed //cardinal:allow comment.
	RuleDirective = "directive"
)

// suppressibleRules are the rules a //cardinal:allow comment may name. RuleAssembly is not one of
// them: nothing here can vouch for what an assembly file computes.
func suppressibleRules() []string {
	return []string{RuleMapRange, RuleNondet, RuleSysState}
}

// Analyzers returns the source analyzers, one per rule, plus the one that checks the
// //cardinal:allow comments themselves. Each call returns new values.
func Analyzers() []*analysis.Analyzer {
	return []*analysis.Analyzer{
		newMapRangeAnalyzer(),
		newNondetAnalyzer(),
		newSysStateAnalyzer(),
		newDirectiveAnalyzer(),
	}
}

// sourceFiles returns the files the rules apply to: everything in the package except tests.
// Tests legitimately read the clock, start goroutines and range over maps.
func sourceFiles(pass *analysis.Pass) []*ast.File {
	files := make([]*ast.File, 0, len(pass.Files))

	for _, file := range pass.Files {
		if !strings.HasSuffix(pass.Fset.File(file.Pos()).Name(), "_test.go") {
			files = append(files, file)
		}
	}

	return files
}

// reporter reports the findings of one rule, minus the ones a directive allows.
type reporter struct {
	pass  *analysis.Pass
	allow *allowances
	rule  string
}

func newReporter(pass *analysis.Pass, rule string) *reporter {
	return &reporter{pass: pass, allow: newAllowances(pass), rule: rule}
}

// report files a finding at at. The suggestion travels as a fix without edits: it says what to
// write instead, and leaves the writing to the author.
func (r *reporter) report(at analysis.Range, message, suggestion string) {
	if r.allow.allowed(r.rule, at.Pos()) {
		return
	}

	d := analysis.Diagnostic{Pos: at.Pos(), End: at.End(), Category: r.rule, Message: message}
	if suggestion != "" {
		d.SuggestedFixes = []analysis.SuggestedFix{{Message: suggestion}}
	}

	r.pass.Report(d)
}

// packageLevel returns the package path and name of obj when it is a package-level function or
// variable of another package.
func packageLevel(obj types.Object) (string, string, bool) {
	if obj == nil || obj.Pkg() == nil || obj.Parent() != obj.Pkg().Scope() {
		return "", "", false
	}

	switch obj.(type) {
	case *types.Func, *types.Var:
		return obj.Pkg().Path(), obj.Name(), true
	default:
		return "", "", false
	}
}

// methodReceiver returns the package path and the name of the type that declares the method obj,
// or two empty strings when obj is not a method of a named type. For a method an interface gets
// by embedding, that is the interface it was declared in.
func methodReceiver(obj types.Object) (string, string) {
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Signature().Recv() == nil {
		return "", ""
	}

	recv := fn.Signature().Recv().Type()
	if ptr, isPtr := recv.(*types.Pointer); isPtr {
		recv = ptr.Elem()
	}

	named, ok := types.Unalias(recv).(*types.Named)
	if !ok {
		return "", ""
	}

	return fn.Pkg().Path(), named.Obj().Name()
}

// calledFunc returns the package-level function a call invokes, as path and name.
func calledFunc(info *types.Info, call *ast.CallExpr) (string, string, bool) {
	var id *ast.Ident

	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		id = fun
	case *ast.SelectorExpr:
		id = fun.Sel
	case *ast.IndexExpr: // explicit instantiation: slices.Sorted[K](...)
		if sel, ok := fun.X.(*ast.SelectorExpr); ok {
			id = sel.Sel
		}
	}

	if id == nil {
		return "", "", false
	}

	fn, ok := info.Uses[id].(*types.Func)
	if !ok || fn.Signature().Recv() != nil {
		return "", "", false
	}

	return packageLevel(fn)
}

// nodeRange is an [analysis.Range] for a position that is not a node.
type nodeRange struct{ pos, end token.Pos }

func (r nodeRange) Pos() token.Pos { return r.pos }
func (r nodeRange) End() token.Pos { return r.end }
