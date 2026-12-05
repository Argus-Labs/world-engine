package vet

import (
	"go/ast"
	"go/types"
	"slices"

	"golang.org/x/tools/go/analysis"
)

// exactMath is the set of math functions with one possible result on every architecture: they
// are exact, or correctly rounded, or they only move bits. Nothing else in package math may be
// used by deterministic code.
func exactMath() []string {
	return []string{
		// Correctly rounded or exact arithmetic.
		"Sqrt", "Abs", "Floor", "Ceil", "Trunc", "Round", "RoundToEven", "Mod", "Remainder", "Min", "Max",
		"Copysign",
		// Bits and classification.
		"Signbit", "IsNaN", "IsInf", "Float64bits", "Float64frombits", "Float32bits", "Float32frombits",
		// Constructors of one fixed bit pattern each.
		"Inf", "NaN",
	}
}

// exactCmplx is the same for math/cmplx, whose other functions all go through Hypot, Atan2, Exp
// or Log.
func exactCmplx() []string {
	return []string{"IsNaN", "IsInf", "Inf", "NaN", "Conj"}
}

// detmathFor names the detmath replacement of a math function, where one exists.
func detmathFor(name string) string {
	switch name {
	case "Hypot", "Exp", "Log":
		return "use detmath." + name
	case "Sin", "Cos", "Sincos":
		return "use detmath." + name + " (an approximation, within 0.0017)"
	case "Atan2":
		return "use detmath.Atan2 (an approximation, within 0.00004 radians)"
	case "Pow":
		return "use detmath.PowInt when the exponent is a whole number; a fractional power has no deterministic " +
			"replacement yet"
	case "FMA":
		return "write float64(x*y) + z: the assembly scan cannot tell a deliberate fused multiply-add from an " +
			"accidental one"
	case "Atan":
		return "use detmath.Atan2(x, 1) (an approximation, within 0.00004 radians)"
	default:
		return ""
	}
}

// newMathCallAnalyzer reports references to math functions outside the exact set. It reports
// every reference, not only calls: a function stored in a variable is called later, where no
// analyzer can see what it is.
func newMathCallAnalyzer() *analysis.Analyzer {
	return &analysis.Analyzer{
		Name: RuleMathCall,
		Doc: "report math functions that are not bit-identical across architectures " +
			"(everything outside Sqrt, Abs, Floor, Ceil, Trunc, Round, RoundToEven, Mod, Remainder, Min, " +
			"Max, Copysign and the bit and classification functions)",
		Run: runMathCall,
	}
}

func runMathCall(pass *analysis.Pass) (any, error) {
	rep := newReporter(pass, RuleMathCall)
	exact, exactComplex := exactMath(), exactCmplx()

	for _, file := range sourceFiles(pass) {
		ast.Inspect(file, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}

			fn, ok := pass.TypesInfo.Uses[id].(*types.Func)
			if !ok {
				return true
			}

			path, name, ok := packageLevel(fn)
			if !ok {
				return true
			}

			switch {
			case path == "math" && !slices.Contains(exact, name):
				rep.report(id, "math."+name+" is not bit-identical across architectures", detmathFor(name))
			case path == "math/cmplx" && !slices.Contains(exactComplex, name):
				rep.report(id, "cmplx."+name+" is not bit-identical across architectures", "")
			}

			return true
		})
	}

	return nil, nil //nolint:nilnil // an analyzer without a result returns (nil, nil) by contract
}
