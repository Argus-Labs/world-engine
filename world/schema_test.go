package world_test

import (
	"math"
	"reflect"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

// TestOptions: an option that does not apply to the kind it is given to is a startup error, and
// the ones that do apply show up in the schema.
func TestOptions(t *testing.T) {
	t.Parallel()

	about := world.About(func(e didDamage) world.Entity { return e.Target })
	to := world.To(func(didDamage) world.Identity { return world.PlayerIdentity("bob") })

	for name, part := range map[string]world.Part{
		"External on a component":    world.Component[hpComp](world.External),
		"SyncEvery(0)":               world.Component[hpComp](world.SyncEvery(0)),
		"SyncEvery on a singleton":   world.Singleton[counterSingleton](world.SyncEvery(2)),
		"PerWorld on a component":    world.Component[hpComp](world.PerWorld),
		"visibility on a command":    world.Command[panicCmd](world.Public),
		"Owner on a singleton":       world.Singleton[counterSingleton](world.Owner),
		"visibility on an event":     world.Event[didDamage](world.Owner),
		"From on an internal signal": world.Signal[sigPing](world.From(world.Players)),
		"From on a component":        world.Component[hpComp](world.From(world.Players)),
		"About on a component":       world.Component[hpComp](about),
		"About for another event":    world.Event[sigPing](about),
		"To on a singleton":          world.Singleton[counterSingleton](to),
		"missing part":               nil,
		"missing part in stage":      world.Stage("sim", nil),
		"invalid visibility":         world.Component[hpComp](world.Visibility(99)),
		"duplicate visibility":       world.Component[hpComp](world.Private, world.Public),
		"duplicate sender rules":     world.Command[panicCmd](world.From(world.Host), world.From(world.Shards)),
		"unknown sender kind":        world.Command[panicCmd](world.From(128)),
		"empty sender rule":          world.Command[panicCmd](world.From(0)),
		"duplicate sync interval":    world.Component[hpComp](world.SyncEvery(1), world.SyncEvery(2)),
		"duplicate scope":            world.Singleton[counterSingleton](world.PerWorld, world.PerWorld),
		"duplicate external":         world.Signal[sigExt](world.External, world.External),
		"duplicate event recipient":  world.Event[didDamage](to, to),
		"duplicate event subject":    world.Event[didDamage](about, about),
		"a nil About":                world.Event[didDamage](world.About[didDamage](nil)),
	} {
		_, err := world.New(world.Module("opt", part))
		require.ErrorIs(t, err, world.ErrInvalidOption, name)
	}

	shard, err := world.New(world.Module("opt",
		world.Component[hpComp](world.Owner, world.SyncEvery(4)),
		world.Component[tagComp](),
		world.Singleton[counterSingleton](world.Public, world.PerWorld),
		world.Signal[sigExt](world.External, world.From(world.Shards)),
		world.Event[didDamage](about, to),
	))
	require.NoError(t, err)

	schema := shard.Schema()
	require.Len(t, schema, 5)

	hp, tag, counter, ext, ev := schema[0], schema[1], schema[2], schema[3], schema[4]

	assert.Equal(t, "opt.hpComp", hp.Name)
	assert.Equal(t, "opt", hp.Module)
	assert.Equal(t, world.KindComponent, hp.Kind)
	assert.Equal(t, reflect.TypeFor[hpComp](), hp.Type)
	assert.Equal(t, world.Owner, hp.Visibility)
	assert.Equal(t, 4, hp.SyncEvery)

	assert.Equal(t, world.Private, tag.Visibility, "private unless declared otherwise")
	assert.Zero(t, tag.SyncEvery)

	assert.Equal(t, world.KindSingleton, counter.Kind)
	assert.Equal(t, world.Public, counter.Visibility)
	assert.True(t, counter.PerWorld)

	assert.Equal(t, world.KindSignal, ext.Kind)
	assert.True(t, ext.External)
	assert.Equal(t, world.Shards, ext.From)

	assert.Equal(t, world.KindEvent, ev.Kind)

	event := didDamage{Target: 77}
	assert.Equal(t, world.Entity(77), ev.About(reflect.ValueOf(&event).UnsafePointer()))
	assert.Equal(t, world.PlayerIdentity("bob"), ev.To(reflect.ValueOf(&event).UnsafePointer()))

	assert.Equal(t, "public", world.Public.String())
	assert.Equal(t, "owner", world.Owner.String())
	assert.Equal(t, "private", world.Private.String())
}

// TestSchemaEntrySame: Same compares two values of a registered type by the rule the shard goes
// by, without the caller knowing the type.
func TestSchemaEntrySame(t *testing.T) {
	t.Parallel()

	shard, err := world.New(goldModule(false))
	require.NoError(t, err)

	var entry world.SchemaEntry

	for _, e := range shard.Schema() {
		if e.Name == "gold.goldRow" {
			entry = e
		}
	}

	require.Equal(t, reflect.TypeFor[goldRow](), entry.Type)

	same := func(a, b goldRow) bool {
		return entry.Same(unsafe.Pointer(&a), unsafe.Pointer(&b))
	}

	// Built twice: the same contents in storage the two do not share.
	a, b := goldRowFor(2), goldRowFor(2)
	assert.True(t, same(a, b))
	assert.True(t, same(a, a))

	// Every NaN is one value; the two zeros are two.
	a.Pos[0], b.Pos[0] = math.Float32frombits(0x7fc00000), math.Float32frombits(0xffa00001)
	assert.True(t, same(a, b))

	b.Pos[0] = float32(math.Inf(1))
	assert.False(t, same(a, b))

	b.Pos[0] = a.Pos[0]
	a.Pos[1], b.Pos[1] = 0, float32(math.Copysign(0, -1))
	assert.False(t, same(a, b))

	b.Pos[1] = 0
	assert.True(t, same(a, b))

	// A List and a Map by what they hold.
	b.Tags.Append("one more")
	assert.False(t, same(a, b))

	b.Tags.Delete(b.Tags.Len()-1, b.Tags.Len())
	assert.True(t, same(a, b))

	b.Stats.Set("k0007", -1)
	assert.False(t, same(a, b))

	// An entry no shard registered has nothing to compare with.
	assert.Panics(t, func() {
		(&world.SchemaEntry{Type: reflect.TypeFor[goldRow]()}).Same(unsafe.Pointer(&a), unsafe.Pointer(&b))
	})
}
