package world_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

func TestIdentityKinds(t *testing.T) {
	t.Parallel()

	player := world.PlayerIdentity("auth0|123")
	assert.Equal(t, world.Identity("p:auth0|123"), player)

	sub, ok := player.Player()
	assert.True(t, ok)
	assert.Equal(t, "auth0|123", sub)

	_, ok = player.Address()
	assert.False(t, ok)
	assert.False(t, player.IsHost())

	other := world.Address("example.lobby").Identity()
	assert.Equal(t, world.Identity("s:example.lobby"), other)

	addr, ok := other.Address()
	assert.True(t, ok)
	assert.Equal(t, world.Address("example.lobby"), addr)

	sub, ok = other.Player()
	assert.False(t, ok)
	assert.Empty(t, sub)

	assert.True(t, world.HostIdentity.IsHost())
	assert.Equal(t, world.HostIdentity, world.Identity("host"))

	// A player cannot name themselves into another kind: the prefix is part of the identity.
	assert.False(t, world.PlayerIdentity("host").IsHost())
}

// TestAddressAndOutboxIDText: an address is the part of a shard identity after its prefix, and an
// ID's text form parses back to the ID.
func TestAddressAndOutboxIDText(t *testing.T) {
	t.Parallel()

	addr := world.ShardAddress("example", "gameplay-usw1-3")
	assert.Equal(t, world.Address("example.gameplay-usw1-3"), addr)
	assert.Equal(t, world.Identity("s:example.gameplay-usw1-3"), addr.Identity())

	project, shard, ok := addr.Split()
	assert.True(t, ok)
	assert.Equal(t, "example", project)
	assert.Equal(t, "gameplay-usw1-3", shard)

	for _, bad := range []world.Address{"", "example", ".x", "x.", "a.b.c"} {
		_, _, ok = bad.Split()
		assert.False(t, ok, "%q", bad)
	}

	_, ok = world.PlayerIdentity("p").Address()
	assert.False(t, ok)

	_, ok = world.HostIdentity.Address()
	assert.False(t, ok)

	id := world.OutboxID{Tick: 1234567890123, Seq: 4294967295}
	assert.Equal(t, "1234567890123/4294967295", id.String())

	parsed, err := world.ParseOutboxID(id.String())
	require.NoError(t, err)
	assert.Equal(t, id, parsed)

	for _, bad := range []string{"", "12", "1/", "/1", "1/2/3", "-1/2", "1/4294967296", "a/b"} {
		_, err = world.ParseOutboxID(bad)
		require.ErrorIs(t, err, world.ErrInvalidOutboxID, "%q", bad)
	}

	assert.Negative(t, obID(1, 9).Compare(obID(2, 0)))
	assert.Negative(t, obID(2, 0).Compare(obID(2, 1)))
	assert.Zero(t, obID(2, 1).Compare(obID(2, 1)))
	assert.Positive(t, obID(3, 0).Compare(obID(2, 1)))
}
