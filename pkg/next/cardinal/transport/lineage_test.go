package transport_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// The commands of the sibling scenario: two projects that started from one lock and each added
// one, which both get the next type ID.
type (
	Bank    struct{}
	Collect struct{}
)

type bankSystem struct{ Cmds cardinal.Cmds[Bank] }

func (bankSystem) Run(cardinal.Tick) {}

type collectSystem struct{ Cmds cardinal.Cmds[Collect] }

func (collectSystem) Run(cardinal.Tick) {}

// siblingLocks are the locks of the review's sibling scenario (F3): the parent, the probe module
// as it is, and two locks generated separately from it, one that adds Bank and one that adds
// Collect.
type siblingLocks struct {
	parent, bank, collect *wire.Lock
}

func newSiblingLocks(t *testing.T) siblingLocks {
	t.Helper()

	schema := func(extra ...cardinal.Part) wire.Schema {
		shard, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: testTickRate}, probeModule(extra...),
			transport.Module())
		require.NoError(t, err)

		s, err := wire.Reflect(shard.Schema())
		require.NoError(t, err)

		return s
	}

	parent := wire.NewLock(schema())

	bank, findings := parent.Update(schema(cardinal.Command[Bank](), cardinal.System[bankSystem]()))
	require.False(t, wire.Breaking(findings))

	collect, findings := parent.Update(schema(cardinal.Command[Collect](), cardinal.System[collectSystem]()))
	require.False(t, wire.Breaking(findings))

	// What makes them siblings: one type ID for two commands, at one epoch.
	b, _ := bank.Type("probe.Bank")
	c, _ := collect.Type("probe.Collect")
	require.Equal(t, b.ID, c.ID)
	require.Equal(t, bank.Epoch, collect.Epoch)

	return siblingLocks{parent: parent, bank: bank, collect: collect}
}

func hashOf(l *wire.Lock) *[]byte {
	hash := l.Hash()
	b := hash[:]

	return &b
}

// TestSessionServesOnlyItsLocksLine is the review's sibling scenario (F3) at the handshake. A
// shard built from one of two sibling locks serves a client generated from its own lock or from
// the parent they share, and refuses a client generated from the other sibling, which would name
// the other's command by the type ID the shard gave its own. The refusal says which case it is.
func TestSessionServesOnlyItsLocksLine(t *testing.T) {
	t.Parallel()

	locks := newSiblingLocks(t)

	h := newHarnessOf(t, harnessGame{
		extra: []cardinal.Part{cardinal.Command[Bank](), cardinal.System[bankSystem]()},
		lock: func(schema wire.Schema) *wire.Lock {
			require.Empty(t, wire.Check(schema, locks.bank), "the shard is the bank sibling's")

			return locks.bank
		},
	}, nil)

	// A client of the shard's own lock, and one of the parent: both get their baseline.
	own := h.open("alice", clientOptions{hash: hashOf(locks.bank)}).join()
	parent := h.open("bob", clientOptions{hash: hashOf(locks.parent)}).join()

	own.awaitTick(h.tick())
	parent.awaitTick(h.tick())
	assert.Equal(t, 2, h.srv.Sessions())

	// A client of the sibling, at the same epoch, is refused, and told why.
	sibling := h.open("carol", clientOptions{hash: hashOf(locks.collect)})
	err := sibling.ended()
	require.ErrorIs(t, err, replica.ErrRefused)
	require.ErrorContains(t, err, "UPDATE_REQUIRED")
	require.ErrorContains(t, err, "sibling")

	// So is a hello with no schema hash, or a hash cut short.
	empty := []byte{}
	short := (*hashOf(locks.bank))[:6]

	for _, hash := range []*[]byte{&empty, &short} {
		c := h.open("dave", clientOptions{hash: hash})
		err := c.ended()
		require.ErrorIs(t, err, replica.ErrRefused)
		require.ErrorContains(t, err, "no schema hash")
	}

	// A client of an earlier epoch is told to update.
	earlier := h.catalog.Epoch() - 1
	err = h.open("erin", clientOptions{epoch: &earlier}).ended()
	require.ErrorIs(t, err, replica.ErrRefused)
	require.ErrorContains(t, err, "update the client")

	assert.Equal(t, uint64(4), h.srv.Stats().Refused)
	assert.Equal(t, 2, h.srv.Sessions())
}

// TestSessionRefusesAClientAheadOfIt: a shard on the parent lock refuses a client generated from
// a lock that descends from it, which may name a type the shard does not have, and says that the
// client may be the newer of the two.
func TestSessionRefusesAClientAheadOfIt(t *testing.T) {
	t.Parallel()

	locks := newSiblingLocks(t)

	h := newHarnessOf(t, harnessGame{lock: func(wire.Schema) *wire.Lock { return locks.parent }}, nil)

	for _, lock := range []*wire.Lock{locks.bank, locks.collect} {
		c := h.open("alice", clientOptions{hash: hashOf(lock)})
		err := c.ended()
		require.ErrorIs(t, err, replica.ErrRefused)
		require.ErrorContains(t, err, "newer revision")
	}

	// A client of the epoch after the shard's is newer for certain.
	next := h.catalog.Epoch() + 1
	err := h.open("bob", clientOptions{epoch: &next}).ended()
	require.ErrorIs(t, err, replica.ErrRefused)
	require.ErrorContains(t, err, "update the shard")

	// The shard's own client is served.
	h.open("carol", clientOptions{}).join()
	assert.Equal(t, uint64(3), h.srv.Stats().Refused)
}
