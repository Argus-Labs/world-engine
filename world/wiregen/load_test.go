package wiregen_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/tests/fixtures/combat"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"
)

const combatPkg = "github.com/argus-labs/world-engine/tests/fixtures/combat"

// reflected returns the schema of a running shard built from the given modules.
func reflected(t *testing.T, mods ...world.ModuleDef) wire.Schema {
	t.Helper()

	shard, err := world.NewWithOptions(world.Options{}, mods...)
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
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

// TestStaticSchemaEqualsReflectedSchemaCombat: the generator reads the combat example's manifest
// from source and the host reads it from the running shard. The two must describe the same
// schema, or generated code and the boot check would disagree.
func TestStaticSchemaEqualsReflectedSchemaCombat(t *testing.T) {
	t.Parallel()

	fromSource := static(t, combatPkg)
	running := reflected(t, combat.Module())

	require.Equal(t, running, fromSource)
	assert.Empty(t, wire.Check(fromSource, wire.NewLock(running)))

	// The schema is not trivially empty: it has the tables, the messages and the structs they hold.
	kinds := make(map[wire.Kind]int)
	for _, typ := range fromSource.Types {
		kinds[typ.Kind]++
	}

	assert.Equal(t, 6, kinds[wire.KindComponent])
	assert.Equal(t, 2, kinds[wire.KindSingleton])
	assert.Equal(t, 1, kinds[wire.KindQueue])
	assert.Equal(t, 1, kinds[wire.KindCommand])
	assert.Equal(t, 2, kinds[wire.KindEvent])
	assert.Equal(t, 1, kinds[wire.KindSignal], "only External signals are in the schema")
	assert.Positive(t, kinds[wire.KindStruct])
}

func tempPackage(t *testing.T, source string) string {
	t.Helper()

	//nolint:usetesting // must stay inside the Go module so packages.Load resolves world imports
	dir, err := os.MkdirTemp("testdata", "load-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })

	require.NoError(t, os.WriteFile(filepath.Join(dir, "pkg.go"), []byte(source), 0o600))

	return "./" + filepath.ToSlash(dir)
}

func TestLoadExternalSignalOptions(t *testing.T) {
	t.Parallel()

	t.Run("accepts constant alias of world.External and world.From", func(t *testing.T) {
		t.Parallel()

		pat := tempPackage(t, `package sigok

import "github.com/argus-labs/world-engine/world"

type Ping struct{ N int32 }

const ext = world.External

func Module() world.ModuleDef {
	return world.Module("sigok",
		world.Signal[Ping](ext, world.From(world.Shards)),
	)
}
`)
		schema := static(t, pat)
		require.Len(t, schema.Types, 1)
		assert.Equal(t, wire.KindSignal, schema.Types[0].Kind)
		assert.Equal(t, "sigok.Ping", schema.Types[0].Name)
	})

	t.Run("rejects dynamic option after world.External", func(t *testing.T) {
		t.Parallel()

		pat := tempPackage(t, `package sigvar

import "github.com/argus-labs/world-engine/world"

type Ping struct{ N int32 }

var extra world.Option

func Module() world.ModuleDef {
	return world.Module("sigvar",
		world.Signal[Ping](world.External, extra),
	)
}
`)
		_, err := wiregen.Load(".", pat)
		require.ErrorIs(t, err, wiregen.ErrSource)
		require.ErrorContains(t, err, "signal's options")
	})

	t.Run("rejects helper function call returning signal option", func(t *testing.T) {
		t.Parallel()

		pat := tempPackage(t, `package sigcall

import "github.com/argus-labs/world-engine/world"

type Ping struct{ N int32 }

func opt() world.Option { return world.External }

func Module() world.ModuleDef {
	return world.Module("sigcall",
		world.Signal[Ping](opt()),
	)
}
`)
		_, err := wiregen.Load(".", pat)
		require.ErrorIs(t, err, wiregen.ErrSource)
		require.ErrorContains(t, err, "signal's options")
	})
}

func TestLoadDeterministicErrorOrder(t *testing.T) {
	t.Parallel()

	t.Run("multiple world:game directives report in declaration order", func(t *testing.T) {
		t.Parallel()

		pat := tempPackage(t, `package multigame

import "github.com/argus-labs/world-engine/world"

type Pos struct{ X int32 }

//world:game
func First() []world.ModuleDef {
	return []world.ModuleDef{world.Module("g", world.Component[Pos]())}
}

//world:game
func Second() int { return 0 }
`)
		first, err := wiregen.Load(".", pat)
		require.Nil(t, first)
		require.ErrorIs(t, err, wiregen.ErrSource)
		require.ErrorContains(t, err, "only one //world:game")

		for range 5 {
			_, again := wiregen.Load(".", pat)
			require.EqualError(t, again, err.Error())
		}
	})

	t.Run("multiple unowned registrations report in declaration order", func(t *testing.T) {
		t.Parallel()

		pat := tempPackage(t, `package multiloose

import "github.com/argus-labs/world-engine/world"

type A struct{ X int32 }
type B struct{ Y int32 }

func first() world.Part  { return world.Component[A]() }
func second() world.Part { return world.Component[B]() }
`)
		_, err := wiregen.Load(".", pat)
		require.ErrorIs(t, err, wiregen.ErrSource)
		require.ErrorContains(t, err, "first registers")

		for range 5 {
			_, again := wiregen.Load(".", pat)
			require.EqualError(t, again, err.Error())
		}
	})
}
