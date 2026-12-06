package game_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/template/bare-bone/shards/game/game"
)

// TestLockMatchesTheGame is the host's boot check: the types the manifest registers are the ones
// cardinal.lock pins, and the generated codecs were generated from that lock. It fails when a
// type changed and `world gen` was not run.
func TestLockMatchesTheGame(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, game.Modules()...)
	require.NoError(t, err)

	_, err = wire.BindText(shard.Schema(), game.WireLock(), game.WireCodecs()...)
	require.NoError(t, err, "run `world gen ./shards/game/game` and commit what it writes")
}

// TestTheShardTicks runs the manifest in a test world, which is where a system test starts:
// seed state, send commands, tick, and read back.
func TestTheShardTicks(t *testing.T) {
	t.Parallel()

	w := cardinaltest.New(t, game.Modules()...)
	w.TickN(3)

	assert.Equal(t, cardinal.TickNum(3), w.TickNum())
}
