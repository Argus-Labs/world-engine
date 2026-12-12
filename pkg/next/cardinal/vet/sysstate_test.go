package vet_test

import (
	"go/types"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/vet"
)

// TestHandleTypesAreTheFrameworkBinders keeps the analyzers' view of the framework equal to the
// framework: its import path, and its handle types, the ones with the method the framework binds
// a system field through. A handle missing from the list would make its field look like
// configuration; a stale entry would hide configuration.
func TestHandleTypesAreTheFrameworkBinders(t *testing.T) {
	t.Parallel()

	pkgs, err := packages.Load(&packages.Config{Mode: packages.NeedName | packages.NeedTypes}, "..")
	require.NoError(t, err)
	require.Len(t, pkgs, 1)

	framework := pkgs[0]
	require.Empty(t, framework.Errors)
	require.Equal(t, vet.FrameworkPath, framework.PkgPath, "the analyzers look for the framework at another path")

	var binders []string

	scope := framework.Types.Scope()
	for _, name := range scope.Names() {
		typeName, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || !typeName.Exported() || typeName.IsAlias() {
			continue
		}

		for _, t := range []types.Type{typeName.Type(), types.NewPointer(typeName.Type())} {
			if types.NewMethodSet(t).Lookup(framework.Types, "bindField") != nil {
				binders = append(binders, name)

				break
			}
		}
	}

	require.NotEmpty(t, binders, "no framework type has a bindField method: the binder was renamed")

	handles := vet.HandleTypes()
	slices.Sort(handles)
	assert.Equal(t, binders, handles)
}
