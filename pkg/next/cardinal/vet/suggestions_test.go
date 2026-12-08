package vet_test

import (
	"go/types"
	"regexp"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/vet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// TestSuggestionsNameRealFunctions keeps the suggested fixes honest. It asks for the replacement
// of every function of package math and of every integer type, and requires each detmath.X a
// suggestion names to be an exported function of package detmath as it is today.
func TestSuggestionsNameRealFunctions(t *testing.T) {
	t.Parallel()

	cfg := &packages.Config{Mode: packages.NeedName | packages.NeedTypes | packages.NeedImports}

	pkgs, err := packages.Load(cfg, "math", "../detmath")
	require.NoError(t, err)
	require.Len(t, pkgs, 2)

	scopes := map[string]*types.Scope{}

	for _, pkg := range pkgs {
		require.Empty(t, pkg.Errors, pkg.PkgPath)

		scopes[pkg.Name] = pkg.Types.Scope()
	}

	mathScope, detmathScope := scopes["math"], scopes["detmath"]
	require.NotNil(t, mathScope)
	require.NotNil(t, detmathScope)

	var suggestions []string

	for _, name := range mathScope.Names() {
		if fn, isFunc := mathScope.Lookup(name).(*types.Func); isFunc && fn.Exported() {
			suggestions = append(suggestions, vet.DetmathFor(name))
		}
	}

	require.Greater(t, len(suggestions), 50, "package math has more functions than that")

	for _, basic := range types.Typ {
		if basic.Info()&types.IsInteger != 0 {
			suggestions = append(suggestions, vet.ConvertWith(basic))
		}
	}

	// A type that is no basic integer gets the general advice.
	suggestions = append(suggestions, vet.ConvertWith(types.NewStruct(nil, nil)))

	named := regexp.MustCompile(`detmath\.(\w+)`)
	suggested := map[string]bool{}

	for _, suggestion := range suggestions {
		for _, match := range named.FindAllStringSubmatch(suggestion, -1) {
			suggested[match[1]] = true

			fn, isFunc := detmathScope.Lookup(match[1]).(*types.Func)
			assert.True(t, isFunc && fn.Exported(),
				"the suggestion %q names detmath.%s, which is no exported function of detmath", suggestion, match[1])
		}
	}

	// And nothing detmath offers as a replacement goes unsuggested.
	for _, name := range []string{
		"Sin", "Cos", "Sincos", "Tan", "Atan", "Atan2", "Hypot", "Exp", "Log", "PowInt",
		"ToInt64", "ToInt32", "ToUint64", "ToUint32",
	} {
		assert.True(t, suggested[name], "no suggestion names detmath.%s", name)
	}
}
