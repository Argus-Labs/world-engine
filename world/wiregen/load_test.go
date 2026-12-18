package wiregen_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/kitchen"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/physicsgame"
)

const (
	kitchenPkg     = "github.com/argus-labs/world-engine/world/wiregen/testdata/kitchen"
	pantryPkg      = kitchenPkg + "/pantry"
	physicsGamePkg = "github.com/argus-labs/world-engine/world/wiregen/testdata/physicsgame"
)

// reflected returns the schema of a running shard built from factory.
func reflected(t *testing.T, factory world.Factory, snapshotters ...string) wire.Schema {
	t.Helper()

	shard, err := world.New(factory)
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema(), snapshotters...)
	require.NoError(t, err)

	return schema
}

// static returns the schema the generator reads from source.
func static(t *testing.T, patterns ...string) wire.Schema {
	t.Helper()

	source, err := wiregen.Load(".", patterns...)
	require.NoError(t, err)

	schema, err := wire.Build(source.Decls)
	require.NoError(t, err)

	return schema
}

// TestStaticSchemaEqualsReflectedSchemaKitchen verifies that static wiregen agrees 100% with
// wire.Reflect over a multi-package shard exercising every v3 kind, visibility, collection shape,
// structural nested struct name, unexported sub-package type, and snapshotter.
func TestStaticSchemaEqualsReflectedSchemaKitchen(t *testing.T) {
	t.Parallel()

	fromSource := static(t, kitchenPkg, pantryPkg)
	running := reflected(t, world.MakeFactory(kitchen.NewGame), "kitchen.Notes")

	require.Equal(t, running, fromSource)
	assert.Empty(t, wire.Check(fromSource, wire.NewLock(running)))

	kinds := make(map[wire.Kind]int)
	for _, typ := range fromSource.Types {
		kinds[typ.Kind]++
	}

	assert.Equal(t, 6, kinds[wire.KindTable])
	assert.Equal(t, 3, kinds[wire.KindVar])
	assert.Equal(t, 1, kinds[wire.KindTimers])
	assert.Equal(t, 1, kinds[wire.KindOutbox])
	assert.Equal(t, 1, kinds[wire.KindCommand])
	assert.Equal(t, 1, kinds[wire.KindInput])
	assert.Equal(t, 1, kinds[wire.KindEvent])
	assert.Equal(t, 1, kinds[wire.KindSnapshotter])
	assert.Positive(t, kinds[wire.KindStruct])

	// Bytes are bytes whichever way the type was read, and a named uint8 is a number.
	shapes, ok := fromSource.Type("kitchen.Shapes")
	require.True(t, ok)

	for name, want := range map[string]string{
		"Blob": "bytes", "Raw": "bytes<5>", "Hash": "bytes<8>", "Levels": "array<3,uint8>",
		"Blobs": "list<bytes>", "OfHash": "map<sint8,bytes<8>>",
		"Pos": "kitchen.Shapes.Pos", "Aim": "kitchen.Shapes.Aim", "Corners": "array<2,kitchen.Shapes.Corners>",
	} {
		field, found := shapes.Field(name)
		require.True(t, found, name)
		assert.Equal(t, want, field.Type.String(), name)
	}
}

// TestStaticSchemaEqualsReflectedSchemaPhysics verifies that physics.NewSpace matches
// wire.Reflect byte-for-byte.
func TestStaticSchemaEqualsReflectedSchemaPhysics(t *testing.T) {
	t.Parallel()

	fromSource := static(t, physicsGamePkg)
	running := reflected(t, world.MakeFactory(physicsgame.NewGame))

	require.Equal(t, running, fromSource)
	assert.Empty(t, wire.Check(fromSource, wire.NewLock(running)))
}

func tempPackage(t *testing.T, source string) string {
	t.Helper()

	//nolint:usetesting // must stay inside the Go module so packages.Load resolves world imports
	dir, err := os.MkdirTemp("testdata", "run-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })

	require.NoError(t, os.WriteFile(filepath.Join(dir, "pkg.go"), []byte(source), 0o600))

	return "./" + filepath.ToSlash(dir)
}

func TestLoadRegistrationOptions(t *testing.T) {
	t.Parallel()

	t.Run("accepts constant wire name expressions and constant visibility options", func(t *testing.T) {
		t.Parallel()

		pat := tempPackage(t, `package optok

import "github.com/argus-labs/world-engine/world"

type Pos struct{ X int32 }
type Score struct{ N int64 }
type Ping struct{ N int32 }

const (
	prefix = "optok."
	pub    = world.Public
	keep   = world.PerWorld
)

func Register(reg *world.Registry) {
	world.NewTable[Pos](reg, prefix+"Pos", pub)
	world.NewVar[Score](reg, prefix+"Score", pub, keep)
	world.NewInput[Ping](reg, prefix+"Ping", world.From(world.Shards|world.Host))
}
`)
		schema := static(t, pat)
		require.Len(t, schema.Types, 3)

		pos, ok := schema.Type("optok.Pos")
		require.True(t, ok)
		assert.Equal(t, wire.VisibilityPublic, pos.Visibility)

		score, ok := schema.Type("optok.Score")
		require.True(t, ok)
		assert.Equal(t, wire.KindVar, score.Kind)
		assert.Equal(t, wire.VisibilityPublic, score.Visibility)

		ping, ok := schema.Type("optok.Ping")
		require.True(t, ok)
		assert.Equal(t, wire.KindInput, ping.Kind)
	})

	t.Run("rejects non-constant wire name with exact file and line", func(t *testing.T) {
		t.Parallel()

		pat := tempPackage(t, `package badname

import "github.com/argus-labs/world-engine/world"

type Pos struct{ X int32 }

func Register(reg *world.Registry, suffix string) {
	world.NewTable[Pos](reg, "bad."+suffix)
}
`)
		_, err := wiregen.Load(".", pat)
		require.ErrorIs(t, err, wiregen.ErrSource)
		require.ErrorContains(t, err, "pkg.go:8:")
		require.ErrorContains(t, err, "constant string")
	})

	t.Run("rejects dynamic visibility variable and helper call", func(t *testing.T) {
		t.Parallel()

		for name, optExpr := range map[string]string{
			"visibility var":  "visVar",
			"option var":      "optVar",
			"helper call":     "getOpt()",
			"ellipsis spread": "opts...",
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				pat := tempPackage(t, fmt.Sprintf(`package badvis

import "github.com/argus-labs/world-engine/world"

type Pos struct{ X int32 }

var visVar = world.Public
var optVar world.Option = world.Public
var opts = []world.Option{world.Public}
func getOpt() world.Option { return world.Public }

func Register(reg *world.Registry) {
	world.NewTable[Pos](reg, "badvis.Pos", %s)
}
`, optExpr))
				_, err := wiregen.Load(".", pat)
				require.ErrorIs(t, err, wiregen.ErrSource)
				require.ErrorContains(t, err, "pkg.go:13:")
				require.ErrorContains(t, err, "visibility")
			})
		}
	})

	t.Run("rejects generic type parameter in registration", func(t *testing.T) {
		t.Parallel()

		pat := tempPackage(t, `package genericreg

import "github.com/argus-labs/world-engine/world"

func Register[T any](reg *world.Registry) {
	world.NewTable[T](reg, "genericreg.Row")
}
`)
		_, err := wiregen.Load(".", pat)
		require.ErrorIs(t, err, wiregen.ErrSource)
		require.ErrorContains(t, err, "generic type parameter")
	})
}

func TestLoadDeterministicErrorOrder(t *testing.T) {
	t.Parallel()

	t.Run("multiple world:game directives report in declaration order", func(t *testing.T) {
		t.Parallel()

		var b strings.Builder
		b.WriteString(`package multigame

import "github.com/argus-labs/world-engine/world"

type Pos struct{ X int32 }
type Game struct{}
func (*Game) Update(*world.Context) {}

//world:game
func First(reg *world.Registry) *Game {
	world.NewTable[Pos](reg, "g.Pos")
	return &Game{}
}
`)

		for i := 1; i <= 20; i++ {
			fmt.Fprintf(&b, "\n//world:game\nfunc Invalid%02d() int { return %d }\n", i, i)
		}

		pat := tempPackage(t, b.String())

		first, err := wiregen.Load(".", pat)
		require.Nil(t, first)
		require.ErrorIs(t, err, wiregen.ErrSource)
		require.ErrorContains(t, err, "pkg.go:16: only one //world:game")

		for range 5 {
			_, again := wiregen.Load(".", pat)
			require.EqualError(t, again, err.Error())
		}
	})
}
