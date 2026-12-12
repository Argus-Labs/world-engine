package game_test

import (
	"flag"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/arena"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/shard/game"
)

var update = flag.Bool("update", false, "rewrite cardinal.lock instead of checking it")

const lockFile = "cardinal.lock"

// TestLockIsCurrent: the checked-in lock is what the shard's code gives. With -update it rewrites
// the lock.
func TestLockIsCurrent(t *testing.T) {
	mods, err := game.Modules(arena.TierS())
	require.NoError(t, err)

	want, err := game.DeriveLock(mods)
	require.NoError(t, err)

	if *update {
		require.NoError(t, os.WriteFile(lockFile, []byte(want), 0o644))
	}

	onDisk, err := os.ReadFile(lockFile)
	require.NoError(t, err)

	const howToFix = "run `go test ./pkg/next/examples/rampage/shard/game -run TestLockIsCurrent -update` " +
		"and commit the result"

	require.Equal(t, want, string(onDisk), "cardinal.lock is stale: "+howToFix)

	if !*update {
		require.Equal(t, want, game.WireLock(), "the binary embeds another lock than the one on disk")
	}
}

// TestLockDoesNotDependOnTheTier: an arena's size is configuration, not schema.
func TestLockDoesNotDependOnTheTier(t *testing.T) {
	t.Parallel()

	for _, cfg := range []arena.Config{arena.TierS(), arena.TierR()} {
		mods, err := game.Modules(cfg)
		require.NoError(t, err)

		lock, err := game.DeriveLock(mods)
		require.NoError(t, err)
		assert.Equal(t, game.WireLock(), lock)
	}
}

// Extra is a type only the shard declares, as a later version of the shard might.
type Extra struct {
	Note string
}

// withExtra returns mods and a module that declares Extra.
func withExtra(mods []cardinal.ModuleDef) []cardinal.ModuleDef {
	return append(slices.Clone(mods), cardinal.Module("extra", cardinal.Signal[Extra](cardinal.External)))
}

// TestADerivedLockContinuesItsHistory: the shard's lock keeps the history of the lock it was
// derived from, as a lock `world gen` writes does. A derivation that changes nothing adds no
// revision. One that adds a type adds one revision, chained onto the old lock's: the new lock
// descends from the old one, and the shard serves a client generated from the old one. A type that
// goes is retired, and its number is not handed out again. Before the fix every derivation started
// the history afresh, and the lock of a changed shard did not descend from the lock before it.
func TestADerivedLockContinuesItsHistory(t *testing.T) {
	t.Parallel()

	mods, err := game.Modules(arena.TierS())
	require.NoError(t, err)

	checkedIn, err := wire.ParseLock(game.WireLock())
	require.NoError(t, err)

	same, err := game.DeriveLockFrom(game.WireLock(), mods)
	require.NoError(t, err)
	assert.Equal(t, game.WireLock(), same, "nothing changed: no revision")

	// The shard declares one more type.
	text, err := game.DeriveLockFrom(game.WireLock(), withExtra(mods))
	require.NoError(t, err)

	grown, err := wire.ParseLock(text)
	require.NoError(t, err)
	assert.Equal(t, append(checkedIn.History(), grown.Revision()), grown.History(), "one revision more")
	require.NoError(t, grown.CheckLineage(checkedIn), "the shard's lock descends from the one before it")
	assert.Contains(t, grown.Accepted(), checkedIn.Revision(), "the shard serves a client of the lock before")

	extra, ok := grown.Type("extra.Extra")
	require.True(t, ok)
	assert.Greater(t, extra.ID, uint32(game.ShardFirstID)-1)

	again, err := game.DeriveLockFrom(text, withExtra(mods))
	require.NoError(t, err)
	assert.Equal(t, text, again, "derived again from the new lock, nothing changed")

	// The type goes again: its number is retired, after one more revision.
	text, err = game.DeriveLockFrom(text, mods)
	require.NoError(t, err)

	shrunk, err := wire.ParseLock(text)
	require.NoError(t, err)
	assert.Equal(t, append(grown.History(), shrunk.Revision()), shrunk.History())
	require.NoError(t, shrunk.CheckLineage(grown))
	assert.Contains(t, shrunk.Retired, wire.Retired{ID: extra.ID, Name: "extra.Extra"})

	// A shard with no lock yet starts the history: one revision.
	fresh, err := game.DeriveLockFrom("", mods)
	require.NoError(t, err)

	started, err := wire.ParseLock(fresh)
	require.NoError(t, err)
	assert.Len(t, started.History(), 1)
	assert.Equal(t, checkedIn.Hash(), started.Hash(), "the same pins")
}

// TestShardBindsItsLockAndCodecs is the boot check a host makes, on the shard's own lock: the
// schema matches it, and every generated codec of both packages is the one the lock asks for.
func TestShardBindsItsLockAndCodecs(t *testing.T) {
	t.Parallel()

	mods, err := game.Modules(arena.TierS())
	require.NoError(t, err)

	_, catalog, err := game.Bind(cardinal.ShardOptions{}, mods)
	require.NoError(t, err)

	generated := make(map[string]bool)
	for _, g := range game.WireCodecs() {
		generated[g.Type().String()] = true
	}

	for _, entry := range catalog.Entries() {
		// The session signals are the framework's, never travel, and have no generated codec.
		if entry.Type.PkgPath() == "github.com/argus-labs/world-engine/pkg/next/cardinal/transport" {
			continue
		}

		assert.True(t, generated[entry.Type.String()], "%s has no generated codec", entry.Name)
	}

	assert.True(t, transport.HasModule(mustShard(t, mods).Schema()), "the shard takes the session signals")
}

func mustShard(t *testing.T, mods []cardinal.ModuleDef) *cardinal.Shard {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, mods...)
	require.NoError(t, err)

	return shard
}

// TestCombatTypesKeepTheirNumbers: every type of combat's own lock has the same type ID and the
// same fingerprint in the shard's lock, and the protocol epoch is combat's while the arena's is
// still its first. A client generated from combat's lock alone can therefore read a frame of this
// shard: what it does not know, the arena's types, have other numbers, and it skips them.
func TestCombatTypesKeepTheirNumbers(t *testing.T) {
	t.Parallel()

	base, err := wire.ParseLock(combat.WireLock())
	require.NoError(t, err)

	arenas, err := wire.ParseLock(arena.WireLock())
	require.NoError(t, err)

	whole, err := wire.ParseLock(game.WireLock())
	require.NoError(t, err)

	assert.Equal(t, base.Epoch+arenas.Epoch-1, whole.Epoch)

	// The arena's types keep the numbers of their own lock too, in the arena's block, and what
	// only the shard pins comes after both.
	for i := range whole.Types {
		typ := &whole.Types[i]
		if !typ.Kind.Registered() {
			continue
		}

		own, isArenas := arenas.Type(typ.Name)
		_, isCombats := base.Type(typ.Name)

		switch {
		case isArenas:
			assert.Equal(t, own.ID, typ.ID, typ.Name)
			assert.GreaterOrEqual(t, typ.ID, uint32(game.ArenaFirstID), typ.Name)
			assert.Less(t, typ.ID, uint32(game.ShardFirstID), typ.Name)
		case isCombats:
			assert.Less(t, typ.ID, uint32(game.ArenaFirstID), typ.Name)
		default:
			assert.GreaterOrEqual(t, typ.ID, uint32(game.ShardFirstID), typ.Name)
		}
	}

	combatShard, err := cardinal.NewShard(
		cardinal.ShardOptions{}, combat.Module(combat.Config{}), combat.ProjectileStub())
	require.NoError(t, err)

	combatCatalog, err := wire.Bind(combatShard.Schema(), base, combat.WireCodecs()...)
	require.NoError(t, err)

	mods, err := game.Modules(arena.TierS())
	require.NoError(t, err)

	_, catalog, err := game.Bind(cardinal.ShardOptions{}, mods)
	require.NoError(t, err)

	highest := uint32(0)

	for _, entry := range combatCatalog.Entries() {
		highest = max(highest, entry.ID)

		same, ok := catalog.ByName(entry.Name)
		require.True(t, ok, entry.Name)
		assert.Equal(t, entry.ID, same.ID, entry.Name)

		want, _ := base.Fingerprint(entry.Name)
		got, _ := whole.Fingerprint(entry.Name)
		assert.Equal(t, want, got, entry.Name)
	}

	for _, entry := range catalog.Entries() {
		if _, combats := combatCatalog.ByName(entry.Name); !combats {
			assert.Greater(t, entry.ID, highest, "%s took a number combat's lock may yet use", entry.Name)
		}
	}
}

func TestConfigFromEnv(t *testing.T) {
	cfg, err := game.ConfigFromEnv()
	require.NoError(t, err)
	assert.Equal(t, arena.TierS(), cfg)

	t.Setenv("RAMPAGE_TIER", "r")
	t.Setenv("RAMPAGE_SEATS", "8")
	t.Setenv("RAMPAGE_RUN_TICKS", "600")
	t.Setenv("RAMPAGE_CHAOS", "true")

	cfg, err = game.ConfigFromEnv()
	require.NoError(t, err)

	want := arena.TierR()
	want.Seats, want.RunTicks, want.Chaos = 8, 600, true
	assert.Equal(t, want, cfg)

	t.Setenv("RAMPAGE_TIER", "huge")

	_, err = game.ConfigFromEnv()
	require.ErrorContains(t, err, "RAMPAGE_TIER")

	t.Setenv("RAMPAGE_TIER", "S")
	t.Setenv("RAMPAGE_SEATS", "1000")

	_, err = game.ConfigFromEnv()
	require.ErrorContains(t, err, "seats")
}
