package vet

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/analysis"
)

func TestReportCgoCatchesRawStringImport(t *testing.T) {
	t.Parallel()

	src := "package p\n\nimport `C`\n"
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "rawcgo.go", src, parser.ParseComments)
	require.NoError(t, err)

	var reported []analysis.Diagnostic

	pass := &analysis.Pass{
		Fset:   fset,
		Files:  []*ast.File{file},
		Report: func(d analysis.Diagnostic) { reported = append(reported, d) },
	}
	rep := &reporter{pass: pass, allow: &allowances{fset: fset}, rule: RuleNondet}

	reportCgo(rep, file)

	require.Len(t, reported, 1)
	assert.Contains(t, reported[0].Message, "cgo")
}

func TestNewAllowancesPropagatesReadFileError(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "broken.go", "package p\n", parser.ParseComments)
	require.NoError(t, err)

	pass := &analysis.Pass{
		Fset:     fset,
		Files:    []*ast.File{file},
		ReadFile: func(string) ([]byte, error) { return nil, fs.ErrPermission },
	}

	_, err = newAllowances(pass)
	require.ErrorIs(t, err, fs.ErrPermission)
}

func TestAllowancesHandlesLineDirectives(t *testing.T) {
	t.Parallel()

	// The //line directive shifts logical line numbers far beyond the physical line count.
	// Standalone and trailing //world:allow directives must still resolve safely by physical line.
	src := []byte("package p\n\n" +
		"//line virtual.go:500\n" +
		"func f() {\n" +
		"\t//world:allow nondet test standalone under line directive\n" +
		"\t_ = 1\n" +
		"\t_ = 2 //world:allow maprange test trailing under line directive\n" +
		"\t_ = 3\n" +
		"}\n")

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "gen.go", src, parser.ParseComments)
	require.NoError(t, err)

	pass := &analysis.Pass{
		Fset:     fset,
		Files:    []*ast.File{file},
		ReadFile: func(string) ([]byte, error) { return src, nil },
	}

	allow, err := newAllowances(pass)
	require.NoError(t, err)

	fn := file.Decls[0].(*ast.FuncDecl)
	require.Len(t, fn.Body.List, 3)

	assert.True(t, allow.allowed(RuleNondet, fn.Body.List[0].Pos()), "standalone directive should cover next line")
	assert.True(t, allow.allowed(RuleMapRange, fn.Body.List[1].Pos()), "trailing directive should cover its own line")
	assert.False(t, allow.allowed(RuleNondet, fn.Body.List[2].Pos()), "uncovered line should not be allowed")
}
