package wiregen_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/wiregen"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

const combatPkg = "github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"

// reflected returns the schema of a running shard built from the given modules.
func reflected(t *testing.T, mods ...cardinal.ModuleDef) wire.Schema {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, mods...)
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
	running := reflected(t, combat.Module(combat.Config{}), combat.ProjectileStub())

	require.Equal(t, running, fromSource)
	assert.Empty(t, wire.Check(fromSource, wire.NewLock(running)))

	// The schema is not trivially empty: it has the tables, the messages and the structs they hold.
	kinds := make(map[wire.Kind]int)
	for _, typ := range fromSource.Types {
		kinds[typ.Kind]++
	}

	assert.Equal(t, 29, kinds[wire.KindComponent])
	assert.Equal(t, 5, kinds[wire.KindSingleton])
	assert.Equal(t, 1, kinds[wire.KindQueue])
	assert.Equal(t, 2, kinds[wire.KindCommand])
	assert.Equal(t, 16, kinds[wire.KindEvent])
	assert.Equal(t, 3, kinds[wire.KindSignal], "only External signals are in the schema")
	assert.Positive(t, kinds[wire.KindStruct])
}
