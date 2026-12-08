package vet

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

// newFloatConvAnalyzer reports conversions from a floating-point type to an integer type.
//
// The Go specification leaves the result implementation-defined when the value does not fit, and
// the two supported architectures differ: for NaN, an infinity or an out-of-range value, arm64
// saturates and amd64 returns the minimum integer or zero. A constant conversion is checked by
// the compiler and is not reported. Nothing else is: the analyzer does not try to prove that a
// value is in range.
func newFloatConvAnalyzer() *analysis.Analyzer {
	return &analysis.Analyzer{
		Name: RuleFloatConv,
		Doc: "report float-to-integer conversions, whose result for NaN and out-of-range values " +
			"differs between amd64 and arm64; detmath.ToInt64 and friends are defined everywhere",
		Run: runFloatConv,
	}
}

func runFloatConv(pass *analysis.Pass) (any, error) {
	rep := newReporter(pass, RuleFloatConv)

	for _, file := range sourceFiles(pass) {
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}

			target, ok := pass.TypesInfo.Types[call.Fun]
			if !ok || !target.IsType() {
				return true
			}

			arg, ok := pass.TypesInfo.Types[call.Args[0]]
			if !ok || arg.Value != nil { // a constant: the compiler rejects one that does not fit
				return true
			}

			if typeSetHas(target.Type, types.IsInteger) && typeSetHas(arg.Type, types.IsFloat) {
				rep.report(call,
					"conversion from "+typeName(arg.Type)+" to "+typeName(target.Type)+
						" differs between architectures for NaN and out-of-range values",
					convertWith(target.Type))
			}

			return true
		})
	}

	return nil, nil //nolint:nilnil // an analyzer without a result returns (nil, nil) by contract
}

func typeName(t types.Type) string {
	return types.TypeString(t, func(p *types.Package) string { return p.Name() })
}

// convertWith names the detmath conversion for an integer type.
func convertWith(target types.Type) string {
	const (
		fallback       = "convert with detmath.ToInt64 or detmath.ToUint64, then narrow"
		narrowSigned   = "use detmath.ToInt32(x), check the range, then narrow"
		narrowUnsigned = "use detmath.ToUint32(x), check the range, then narrow"
		widerUnsigned  = "use detmath.ToUint64(x), then convert"
	)

	basic, ok := target.Underlying().(*types.Basic)
	if !ok {
		return fallback
	}

	// By name, which is the predeclared spelling whatever the kind constant is called.
	switch basic.Name() {
	case "int64":
		return "use detmath.ToInt64(x)"
	case "int32", "rune":
		return "use detmath.ToInt32(x)"
	case "uint64":
		return "use detmath.ToUint64(x)"
	case "uint32":
		return "use detmath.ToUint32(x)"
	case "int":
		return "use int(detmath.ToInt64(x))"
	case "uint", "uintptr":
		return widerUnsigned
	case "int8", "int16":
		return narrowSigned
	case "uint8", "byte", "uint16":
		return narrowUnsigned
	default:
		return fallback
	}
}
