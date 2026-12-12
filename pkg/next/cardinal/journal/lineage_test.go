package journal_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// The types of the sibling scenario (the review's F3, for snapshots). A parent shard has wallets;
// two projects start from its lock, and each adds a table of the same shape under another name.
type (
	Wallet struct{ Coins uint64 }
	Vault  struct{ Coins uint64 }
	Purse  struct{ Coins uint64 }
	Ledger struct{ Lines uint32 }
)

// lineageBuild is a shard of the sibling scenario with its lock.
type lineageBuild struct {
	shard *cardinal.Shard
	lock  *wire.Lock
}

func lineageShard(t *testing.T, parts ...cardinal.Part) *cardinal.Shard {
	t.Helper()

	parts = append([]cardinal.Part{cardinal.Component[Wallet]()}, parts...)

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("game", parts...))
	require.NoError(t, err)

	return shard
}

// derive returns a build of shard whose lock `world gen` made from parent's.
func derive(t *testing.T, parent *wire.Lock, shard *cardinal.Shard) lineageBuild {
	t.Helper()

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	lock, findings := parent.Update(schema)
	require.False(t, wire.Breaking(findings), "%v", findings)

	return lineageBuild{shard: shard, lock: lock}
}

func (b lineageBuild) open(t *testing.T, storage journal.Storage) *journal.Journal {
	t.Helper()

	catalog, err := wire.BindText(b.shard.Schema(), string(b.lock.Format()))
	require.NoError(t, err)

	j, err := journal.Open(storage, journal.Options{Catalog: catalog, Lock: string(b.lock.Format())})
	require.NoError(t, err)

	return j
}

// TestSnapshotNamesItsLockRevision: a snapshot names the revision of the lock it was written
// under, and a build loads it only when that revision is in its own lock's history. Two locks
// generated separately from one parent give the same type ID to a vault in one and a purse in the
// other, and nothing the locks pin tells them apart: each reads as a descendant of the other, so
// the state decoder alone loaded the vaults as purses. A lock that descends from the writer's
// still loads it, with what it added empty.
func TestSnapshotNamesItsLockRevision(t *testing.T) {
	t.Parallel()

	ctx := testContext(t)

	parentSchema, err := wire.Reflect(lineageShard(t).Schema())
	require.NoError(t, err)

	parent := wire.NewLock(parentSchema)
	vaults := derive(t, parent, lineageShard(t, cardinal.Component[Vault]()))
	purses := derive(t, parent, lineageShard(t, cardinal.Component[Purse]()))
	ledgers := derive(t, vaults.lock, lineageShard(t, cardinal.Component[Vault](), cardinal.Component[Ledger]()))

	// The siblings of the review: one ID at one epoch, under two names.
	v, ok := vaults.lock.Type("game.Vault")
	require.True(t, ok)

	p, ok := purses.lock.Type("game.Purse")
	require.True(t, ok)
	require.Equal(t, v.ID, p.ID)
	require.Equal(t, vaults.lock.Epoch, purses.lock.Epoch)

	// The vault build writes two vaults and runs, and stops cleanly: its last snapshot is all
	// there is to load.
	storage := journal.NewMemStorage()

	for _, coins := range []uint64{7, 11} {
		_, err := vaults.shard.Spawn(cardinal.PlayerIdentity(fmt.Sprint("p", coins)), Vault{Coins: coins})
		require.NoError(t, err)
	}

	j := vaults.open(t, storage)
	_, err = j.Recover(vaults.shard)
	require.NoError(t, err)

	driver, err := journal.NewDriver(j, vaults.shard)
	require.NoError(t, err)

	for range 3 {
		_, err := driver.Tick(cardinal.TickInput{})
		require.NoError(t, err)
	}

	require.NoError(t, driver.Close(ctx))

	// The sibling refuses it, in Recover and in Replay, and names both revisions.
	js := purses.open(t, storage.Clone())
	_, err = js.Recover(purses.shard)
	require.ErrorIs(t, err, journal.ErrLockRevision)
	require.ErrorContains(t, err, "lock revision "+vaults.lock.Revision().String())
	require.ErrorContains(t, err, "(revision "+purses.lock.Revision().String()+")")

	assert.Zero(t, rowsOf(t, purses.shard, "game.Purse"), "no vault was loaded as a purse")

	replay := lineageShard(t, cardinal.Component[Purse]())
	require.ErrorIs(t, js.Replay(replay, 1, 3, nil), journal.ErrLockRevision)

	// So does the parent, whose lock is behind the snapshot's.
	parentBuild := lineageBuild{shard: lineageShard(t), lock: parent}
	jp := parentBuild.open(t, storage.Clone())
	_, err = jp.Recover(parentBuild.shard)
	require.ErrorIs(t, err, journal.ErrLockRevision)

	// A build whose lock descends from the writer's loads it: the vaults are there, and the table
	// it added is empty.
	jl := ledgers.open(t, storage.Clone())
	recovery, err := jl.Recover(ledgers.shard)
	require.NoError(t, err)
	assert.True(t, recovery.Migrated)
	assert.Equal(t, cardinal.TickNum(3), recovery.Tick)

	assert.Equal(t, 2, rowsOf(t, ledgers.shard, "game.Vault"))
	assert.Zero(t, rowsOf(t, ledgers.shard, "game.Ledger"))
	require.NoError(t, jl.Close(ctx))

	// And so does the writer's own build.
	again := lineageBuild{shard: lineageShard(t, cardinal.Component[Vault]()), lock: vaults.lock}
	ja := again.open(t, storage.Clone())
	recovery, err = ja.Recover(again.shard)
	require.NoError(t, err)
	assert.False(t, recovery.Migrated)
	assert.Equal(t, vaults.shard.Digest(), again.shard.Digest())
	require.NoError(t, ja.Close(ctx))
}

// rowsOf counts the rows of a shard's table.
func rowsOf(t *testing.T, shard *cardinal.Shard, table string) int {
	t.Helper()

	tbl, ok := shard.View().TableByName(table)
	require.True(t, ok, table)

	return len(tbl.Entities())
}
