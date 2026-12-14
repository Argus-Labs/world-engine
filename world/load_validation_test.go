package world_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

type rvWide struct{ W int64 }

// rvLocalShard builds a shard whose one table has the wire name "rv.rvLocal". A type declared in
// a function has the name of every other type so declared, so the two shards this returns give
// one wire name to two Go types.
func rvLocalShard(t *testing.T, text bool) *world.World {
	t.Helper()

	if text {
		type rvLocal struct{ V string }

		s := rvShard(t, world.Module("rv", world.Component[rvLocal]()))
		rvSpawn(t, s, "p:text", rvLocal{V: "kept"})

		return s
	}

	type rvLocal struct{ V int64 }

	s := rvShard(t, world.Module("rv", world.Component[rvLocal]()))
	rvSpawn(t, s, "p:number", rvLocal{V: 7})

	return s
}

// TestLoadFromShardWithOtherTypes records what Load(View) does when the two shards do
// not register the same types. A table or singleton only the destination has is left empty or
// zero. One only the source has is dropped without an error: StateSource is asked for the
// destination's types and has no way to say it holds more, so telling a migration that drops a
// table from a load into the wrong shard is left to the caller. The same wire name with another
// Go type is refused and the shard keeps its state.
func TestLoadFromShardWithOtherTypes(t *testing.T) {
	t.Parallel()

	src := rvShard(t, world.Module("rv",
		world.Component[rvHP](),
		world.Component[rvWide](),
		world.Singleton[rvTally](),
	))
	e := rvSpawn(t, src, "p:a", rvHP{V: 4}, rvWide{W: 9})
	require.NoError(t, world.SetSingleton(src, rvTally{Sum: 3}))

	dst := rvShard(t, world.Module("rv",
		world.Component[rvPos](),
		world.Component[rvHP](),
		world.Singleton[rvClock](),
	))
	rvSpawn(t, dst, "p:old", rvPos{X: 1}, rvHP{V: 1})
	require.NoError(t, world.SetSingleton(dst, rvClock{Count: 5}))

	require.NoError(t, dst.Load(src.View()))

	state := rvStateOf(dst)
	assert.Equal(t, []rvRow{{E: e, V: rvHP{V: 4}}}, state.Tables["rv.rvHP"])
	assert.Empty(t, state.Tables["rv.rvPos"], "a table the source lacks is empty")
	assert.NotContains(t, state.Tables, "rv.rvWide", "a table the destination lacks is dropped")
	assert.Equal(t, rvClock{}, state.Singles["rv.rvClock"], "a singleton the source lacks is zero")
	assert.Equal(t, world.Identity("p:a"), dst.Owner(e))
	assert.Equal(t, dst.Digest(), dst.RecomputeDigest())
	assert.NotEqual(t, src.Digest(), dst.Digest(), "the digest depends on the registered types")

	// The same wire name for another Go type: refused, and nothing changes.
	number, text := rvLocalShard(t, false), rvLocalShard(t, true)
	before := rvStateOf(text)

	require.ErrorIs(t, text.Load(number.View()), world.ErrInvalidState)
	assert.Equal(t, before, rvStateOf(text))
	assert.Equal(t, text.Digest(), text.RecomputeDigest())
}

// TestLoadOfOwnViewWipesTables: Load "replaces the shard's whole state with src ...
// If src is not a valid state, Load returns an error ... and the shard is unchanged". A view reads
// the shard live, and load clears each table before asking the source for its rows (view.go load:
// tbl.clearRows(); src.LoadTable(...)), so s.Load(s.View()) returns nil and leaves every table
// empty while the entities stay alive.
func TestLoadOfOwnViewWipesTables(t *testing.T) {
	t.Parallel()

	s := rvShard(t, rvPlainModule())
	for i := range 5 {
		rvSpawn(t, s, "p:a", rvHP{V: int64(i)})
	}

	before := rvStateOf(s)
	require.Len(t, before.Tables["rv.rvHP"], 5)

	if err := s.Load(s.View()); err != nil {
		require.ErrorIs(t, err, world.ErrInvalidState)
	}

	assert.Equal(t, before, rvStateOf(s), "loading a shard's own view must be refused or change nothing")
	assert.Equal(t, s.Digest(), s.RecomputeDigest())
}

// TestLoadPanicsOnMalformedSource: a source that is not a valid state must get
// "an error wrapping ErrInvalidState and the shard is unchanged". Load restores its undo
// checkpoint only on a returned error (view.go Load), and validates nothing about the source
// before using it, so these sources panic instead, and the last one leaves the entity store
// half overwritten.
func TestLoadPanicsOnMalformedSource(t *testing.T) {
	t.Parallel()

	build := func(t *testing.T) (*world.World, rvState) {
		t.Helper()

		s := rvShard(t, rvPlainModule())
		for i := range 3 {
			rvSpawn(t, s, "p:a", rvHP{V: int64(i)})
		}

		return s, rvStateOf(s)
	}

	t.Run("nil source", func(t *testing.T) {
		t.Parallel()

		s, before := build(t)

		var err error

		escaped := rvPanicOf(func() { err = s.Load(nil) })
		assert.Nil(t, escaped, "Load(nil) panicked")

		if escaped == nil {
			require.ErrorIs(t, err, world.ErrInvalidState)
		}

		assert.Equal(t, before, rvStateOf(s))
	})

	t.Run("negative slot count", func(t *testing.T) {
		t.Parallel()

		s, before := build(t)

		var err error

		escaped := rvPanicOf(func() { err = s.Load(&rvSource{count: -1}) })
		assert.Nil(t, escaped, "Load panicked on a negative EntitySlots")

		if escaped == nil {
			require.ErrorIs(t, err, world.ErrInvalidState)
		}

		assert.Equal(t, before, rvStateOf(s))
	})

	t.Run("a source that fails part way leaves the shard changed", func(t *testing.T) {
		t.Parallel()

		s, before := build(t)

		// The source says it has five slots and holds two: a truncated snapshot.
		src := &rvSource{count: 5, slots: []world.EntitySlot{{Generation: 7}, {Generation: 7}}, free: []uint32{0, 1}}

		_ = rvPanicOf(func() { _ = s.Load(src) })

		assert.Equal(t, before, rvStateOf(s), "a Load that did not succeed changed the shard")
		assert.Equal(t, s.Digest(), s.RecomputeDigest())
	})
}
