package wire_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// siblingShards are the shards of the review's sibling scenario (F3): one parent with a score,
// and two projects that each started from its lock and added a different empty command.
type siblingShards struct {
	parent, bank, collect *cardinal.Shard
}

// The types of the sibling scenario. A type's wire name is its module's name and its Go name.
type (
	Points  struct{ Points uint32 }
	Bank    struct{}
	Collect struct{}
)

type bankSystem struct{ Cmds cardinal.Cmds[Bank] }

func (bankSystem) Run(cardinal.Tick) {}

type collectSystem struct{ Cmds cardinal.Cmds[Collect] }

func (collectSystem) Run(cardinal.Tick) {}

func newSiblingShards(t *testing.T) siblingShards {
	t.Helper()

	shard := func(parts ...cardinal.Part) *cardinal.Shard {
		parts = append([]cardinal.Part{cardinal.Component[Points](cardinal.Public)}, parts...)

		s, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("game", parts...))
		require.NoError(t, err)

		return s
	}

	return siblingShards{
		parent:  shard(),
		bank:    shard(cardinal.Command[Bank](), cardinal.System[bankSystem]()),
		collect: shard(cardinal.Command[Collect](), cardinal.System[collectSystem]()),
	}
}

func reflectShard(t *testing.T, shard *cardinal.Shard) wire.Schema {
	t.Helper()

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	return schema
}

// TestSiblingLocksAreToldApart is the review's sibling scenario (F3). Two projects start from one
// lock and each adds a different empty command. Both hand out the same type ID at the same epoch,
// and nothing the locks pin tells them apart: each even reads as a descendant of the other, since
// a renamed type keeps its ID. A client of one would name the other's command with a valid body.
// Their histories tell them apart: each descends from the released parent, neither from the
// other, and a shard on either serves a client of the parent or of its own lock, never one of the
// other.
func TestSiblingLocksAreToldApart(t *testing.T) {
	t.Parallel()

	shards := newSiblingShards(t)

	parent := wire.NewLock(reflectShard(t, shards.parent))
	bank, findings := parent.Update(reflectShard(t, shards.bank))
	require.False(t, wire.Breaking(findings))

	collect, findings := parent.Update(reflectShard(t, shards.collect))
	require.False(t, wire.Breaking(findings))

	// What the review found: one ID, one epoch, two schema hashes, and no way to tell from what
	// is pinned which lock came first.
	b, ok := bank.Type("game.Bank")
	require.True(t, ok)

	c, ok := collect.Type("game.Collect")
	require.True(t, ok)
	require.Equal(t, b.ID, c.ID)
	require.Equal(t, bank.Epoch, collect.Epoch)
	require.NotEqual(t, bank.Hash(), collect.Hash())
	require.NoError(t, bank.DescendsFrom(collect), "the structural check alone cannot tell siblings apart")
	require.NoError(t, collect.DescendsFrom(bank), "the structural check alone cannot tell siblings apart")

	// The identities differ, and both name the parent as theirs.
	assert.NotEqual(t, bank.Revision().ID, collect.Revision().ID)
	assert.Equal(t, []wire.Revision{parent.Revision(), bank.Revision()}, bank.History())
	assert.Equal(t, []wire.Revision{parent.Revision(), collect.Revision()}, collect.History())

	// Checked against the released parent, each passes on its own.
	require.NoError(t, bank.CheckLineage(parent))
	require.NoError(t, collect.CheckLineage(parent))

	// Checked against the other, each is refused, and told where they forked.
	for _, pair := range [][2]*wire.Lock{{bank, collect}, {collect, bank}} {
		err := pair[0].CheckLineage(pair[1])
		require.ErrorIs(t, err, wire.ErrLineage)
		require.ErrorContains(t, err, "generated separately from revision "+parent.Revision().String())
	}

	// The parent is behind either of them.
	err := parent.CheckLineage(bank)
	require.ErrorIs(t, err, wire.ErrLineage)
	require.ErrorContains(t, err, "is behind the released one")

	// What the handshake asks of a shard's catalog: the epoch rule, and a schema hash among the
	// revisions its lock accepts. The catalog is bound from the lock's text, as a host binds the
	// lock it embeds.
	parentHash, bankHash, collectHash := parent.Hash(), bank.Hash(), collect.Hash()

	for _, tc := range []struct {
		shard   *cardinal.Shard
		lock    *wire.Lock
		serves  [][]byte
		refuses [][]byte
	}{
		{shards.bank, bank, [][]byte{parentHash[:], bankHash[:]}, [][]byte{collectHash[:]}},
		{shards.collect, collect, [][]byte{parentHash[:], collectHash[:]}, [][]byte{bankHash[:]}},
		{shards.parent, parent, [][]byte{parentHash[:]}, [][]byte{bankHash[:], collectHash[:]}},
	} {
		catalog, err := wire.BindText(tc.shard.Schema(), string(tc.lock.Format()))
		require.NoError(t, err)
		assert.Equal(t, tc.lock.Revision(), catalog.Revision())
		assert.Equal(t, tc.lock.Accepted(), catalog.Accepted())

		for _, hash := range tc.serves {
			assert.True(t, catalog.AcceptsClient(1, hash), "%x", hash[:6])
			assert.False(t, catalog.AcceptsClient(2, hash), "another epoch: %x", hash[:6])
		}

		for _, hash := range tc.refuses {
			assert.False(t, catalog.AcceptsClient(1, hash), "%x", hash[:6])
		}

		assert.False(t, catalog.AcceptsClient(1, nil))
		assert.False(t, catalog.AcceptsClient(1, parentHash[:6]))
	}
}

// TestAncestorsAreAccepted: a lock descends from every lock it was generated from, and accepts a
// client of any of them at its epoch. A breaking change raises the epoch: the lock still descends
// from the locks before it, since nothing they numbered was handed out again, but no client of an
// earlier epoch is accepted.
func TestAncestorsAreAccepted(t *testing.T) {
	t.Parallel()

	first := wire.NewLock(baseSchema(t))
	second, _ := first.Update(schemaOf(t,
		"public component game.Health: HP sint64, Max sint64, Regen sint64",
		"public component game.Pos: At game.Vec, Tags list<string>",
		"struct game.Vec: X double, Y double",
		"command game.Move: To game.Vec, Run bool",
		"event game.Hit: Target entity, Amount sint32",
		"public singleton game.Round: Number uint32",
	))
	third, _ := second.Update(schemaOf(t,
		"public component game.Health: HP sint64, Max sint64, Regen sint64",
		"public component game.Pos: At game.Vec, Tags list<string>",
		"struct game.Vec: X double, Y double",
		"command game.Move: To game.Vec, Run bool",
		"command game.Jump: Height uint32",
		"event game.Hit: Target entity, Amount sint32",
		"public singleton game.Round: Number uint32",
	))
	require.Equal(t, uint32(1), third.Epoch)

	// A run that changes nothing adds no revision.
	same, _ := third.Update(third.Schema())
	assert.Equal(t, third.History(), same.History())

	for _, older := range []*wire.Lock{first, second, third} {
		require.NoError(t, third.CheckLineage(older))
	}

	assert.Equal(t, []wire.Revision{first.Revision(), second.Revision(), third.Revision()}, third.Accepted())

	// Removing a type breaks and raises the epoch.
	fourth, findings := third.Update(schemaOf(t,
		"public component game.Health: HP sint64, Max sint64, Regen sint64",
		"struct game.Vec: X double, Y double",
		"command game.Move: To game.Vec, Run bool",
		"command game.Jump: Height uint32",
		"event game.Hit: Target entity, Amount sint32",
		"public singleton game.Round: Number uint32",
	))
	require.True(t, wire.RaisesEpoch(findings))
	require.Equal(t, uint32(2), fourth.Epoch)

	for _, older := range []*wire.Lock{first, second, third} {
		require.NoError(t, fourth.CheckLineage(older))
	}

	assert.Equal(t, []wire.Revision{fourth.Revision()}, fourth.Accepted())
	assert.Len(t, fourth.History(), 4)

	// The history survives the text form.
	parsed, err := wire.ParseLock(string(fourth.Format()))
	require.NoError(t, err)
	assert.Equal(t, fourth.History(), parsed.History())
	require.NoError(t, parsed.CheckLineage(first))

	// Every column of the history is bound into the IDs: an epoch edited where the epochs stay in
	// order is refused too.
	r3 := fourth.History()[2]
	text := string(fourth.Format())
	edited := strings.Replace(text,
		fmt.Sprintf("revision %x epoch 1 ", r3.ID), fmt.Sprintf("revision %x epoch 2 ", r3.ID), 1)
	require.NotEqual(t, text, edited)

	_, err = wire.ParseLock(edited)
	require.ErrorIs(t, err, wire.ErrLockHistory)
}

// TestParseLockRefusesAHistoryThatDoesNotLeadToIt: a lock whose revision lines do not lead to
// what it pins was not written by `world gen`, and its history cannot name its ancestors. The case
// that matters is two siblings' locks merged: their histories side by side over one sibling's
// types would claim the other as an ancestor, and so accept its clients, which give its command
// the ID this lock gave another. ParseLock refuses it, so `world gen`, `world gen --check`, the
// lineage check and the boot check (BindText) all do, and says how to recover.
func TestParseLockRefusesAHistoryThatDoesNotLeadToIt(t *testing.T) {
	t.Parallel()

	shards := newSiblingShards(t)

	parent := wire.NewLock(reflectShard(t, shards.parent))
	bank, _ := parent.Update(reflectShard(t, shards.bank))
	collect, _ := parent.Update(reflectShard(t, shards.collect))

	revisionLine := func(r wire.Revision) string {
		return fmt.Sprintf("revision %x epoch %d schema %x\n", r.ID, r.Epoch, r.SchemaHash)
	}

	bankText := string(bank.Format())
	collectLine := revisionLine(collect.Revision())

	cases := map[string]string{
		// Both histories kept, in either order, over either sibling's types.
		"bank's types, collect's revision last": bankText + collectLine,
		"bank's types, bank's revision last": strings.Replace(bankText, revisionLine(bank.Revision()),
			collectLine+revisionLine(bank.Revision()), 1),
		"collect's types, bank's history": body(collect) + "\n" + revisionLine(parent.Revision()) +
			revisionLine(bank.Revision()),
		// A number edited by hand.
		"a number edited": strings.Replace(bankText, "Points uint32 = 1", "Points uint32 = 2", 1),
		// A revision dropped from the middle.
		"a revision dropped": strings.Replace(string(collect.Format()), revisionLine(parent.Revision()), "", 1),
		// An epoch edited without the content.
		"an epoch edited": strings.Replace(bankText, " epoch 1 schema ", " epoch 2 schema ", 1),
	}
	for name, text := range cases {
		_, err := wire.ParseLock(text)
		require.ErrorIs(t, err, wire.ErrLockHistory, name)
		require.ErrorContains(t, err, "take the lock of the branch you merge into", name)

		_, err = wire.BindText(shards.bank.Schema(), text)
		require.ErrorIs(t, err, wire.ErrLockHistory, name)
	}

	// Without its revision lines a lock is the first revision of a new history: what it pins is
	// unchanged, and no released lock is its ancestor.
	unsealed, err := wire.ParseLock(body(bank))
	require.NoError(t, err)
	assert.Equal(t, bank.Hash(), unsealed.Hash())
	assert.Len(t, unsealed.History(), 1)
	require.ErrorIs(t, unsealed.CheckLineage(parent), wire.ErrLineage)
	require.ErrorContains(t, unsealed.CheckLineage(parent), "shares no revision with the released one")

	// Comments and blank lines are not part of the history.
	commented, err := wire.ParseLock(
		"# reviewed\n\n" + strings.ReplaceAll(bankText, "\nrevision", "\n\n# kept\nrevision"),
	)
	require.NoError(t, err)
	assert.Equal(t, bank.History(), commented.History())
}

// TestParseLockRejectsMalformedRevisions: a revision line that cannot be read is a syntax error.
func TestParseLockRejectsMalformedRevisions(t *testing.T) {
	t.Parallel()

	const (
		head = "version 1\nepoch 1\n\n"
		hash = "1111111111111111111111111111111111111111111111111111111111111111"
	)

	for name, line := range map[string]string{
		"no ID":              "revision epoch 1 schema " + hash,
		"no schema hash":     "revision " + hash + " epoch 1",
		"a word too many":    "revision " + hash + " epoch 1 schema " + hash + " " + hash,
		"words out of order": "revision " + hash + " schema " + hash + " epoch 1",
		"epoch zero":         "revision " + hash + " epoch 0 schema " + hash,
		"an epoch not one":   "revision " + hash + " epoch one schema " + hash,
		"a short ID":         "revision " + hash[:62] + " epoch 1 schema " + hash,
		"a long schema hash": "revision " + hash + " epoch 1 schema " + hash + "11",
		"an ID not hex":      "revision " + strings.Repeat("g", 64) + " epoch 1 schema " + hash,
	} {
		_, err := wire.ParseLock(head + line + "\n")
		require.ErrorIs(t, err, wire.ErrLockSyntax, name)
	}
}
