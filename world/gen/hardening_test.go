package gen_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world/gen"
	"github.com/argus-labs/world-engine/world/msgpack"
)

// #13: Struct with two map fields must emit unique loop variable names in TypeScript.
func TestTypeScriptTwoMapFieldsUniqueIdentifiers(t *testing.T) {
	type dualMaps struct {
		A map[string]int32
		B map[string]string
	}

	s, err := msgpack.BuildSchema([]msgpack.Registration{
		{Name: "game.DualMaps", Kind: msgpack.KindEvent, ValueType: reflect.TypeFor[dualMaps]()},
	}, msgpack.SchemaOptions{})
	require.NoError(t, err)

	ts, err := gen.GenerateTypeScript(s)
	require.NoError(t, err)

	code := string(ts)
	require.Equal(t, 1, strings.Count(code, "const _entries0 ="), "duplicate _entries0 in TS output:\n%s", code)
	require.Equal(t, 1, strings.Count(code, "const _entries1 ="), "missing _entries1 in TS output:\n%s", code)
}

func TestCodegenCollisionChecksAndNonNullCSharpNestedDefaults(t *testing.T) {
	t.Run("CS0542 field matches enclosing struct name", func(t *testing.T) {
		type Foo struct{ Foo int32 }

		s, err := msgpack.BuildSchema([]msgpack.Registration{
			{Name: "Foo", Kind: msgpack.KindEvent, ValueType: reflect.TypeFor[Foo]()},
		}, msgpack.SchemaOptions{})
		require.NoError(t, err)

		_, err = gen.GenerateCSharp(s, gen.CSharpOptions{})
		require.ErrorIs(t, err, gen.ErrIdentCollision)
	})

	t.Run("CS0101 type collides with generated Schema class", func(t *testing.T) {
		type GameSchema struct{ X int32 }

		s, err := msgpack.BuildSchema([]msgpack.Registration{
			{Name: "GameSchema", Kind: msgpack.KindEvent, ValueType: reflect.TypeFor[GameSchema]()},
		}, msgpack.SchemaOptions{})
		require.NoError(t, err)

		_, err = gen.GenerateCSharp(s, gen.CSharpOptions{ClassName: "Game"})
		require.ErrorIs(t, err, gen.ErrIdentCollision)
	})

	t.Run("TS2315 reserved built-in type name", func(t *testing.T) {
		type Record struct{ X int32 }

		s, err := msgpack.BuildSchema([]msgpack.Registration{
			{Name: "Record", Kind: msgpack.KindEvent, ValueType: reflect.TypeFor[Record]()},
		}, msgpack.SchemaOptions{})
		require.NoError(t, err)

		_, err = gen.GenerateTypeScript(s)
		require.ErrorIs(t, err, gen.ErrIdentCollision)
	})

	t.Run("C# missing nested struct uses non-null Default helper", func(t *testing.T) {
		type Inner struct {
			Label string
			Tags  []string
		}

		type Outer struct {
			Child Inner
		}

		s, err := msgpack.BuildSchema([]msgpack.Registration{
			{Name: "Outer", Kind: msgpack.KindEvent, ValueType: reflect.TypeFor[Outer]()},
		}, msgpack.SchemaOptions{})
		require.NoError(t, err)

		cs, err := gen.GenerateCSharp(s, gen.CSharpOptions{})
		require.NoError(t, err)

		code := string(cs)
		require.Contains(
			t,
			code,
			"public static Inner DefaultInner() => new Inner(string.Empty, WorldList<string>.Empty);",
		)
		require.Contains(t, code, "Inner _f0 = DefaultInner();")
	})
}
