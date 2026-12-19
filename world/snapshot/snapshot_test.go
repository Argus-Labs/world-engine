package snapshot_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
	"github.com/argus-labs/world-engine/world/snapshot"
)

type counterVar struct{ N int32 }

type snapGame struct {
	Counter world.SyncVar[counterVar]
	secret  string
}

func newSnapGame(reg *world.Registry) *snapGame {
	return &snapGame{Counter: world.NewSyncVar[counterVar](reg, "game.Counter")}
}

func (g *snapGame) Update(ctx *world.Context) {
	g.Counter.Set(counterVar{N: int32(ctx.Tick)})
}

func (g *snapGame) Snapshot(w io.Writer) error {
	_, err := w.Write(msgpack.AppendString(nil, g.secret))
	return err
}

func (g *snapGame) Restore(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	rd := msgpack.NewReader(raw)

	s, err := rd.ReadString()
	if err != nil {
		return err
	}

	g.secret = s

	return nil
}

func TestSnapshotRoundTripStampMismatchCorruptionAndQuarantine(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	w1, err := world.New(world.MakeFactory(newSnapGame))
	require.NoError(t, err)

	g1 := w1.Game().(*snapGame)
	g1.secret = "private-state"

	_, err = w1.Tick()
	require.NoError(t, err)
	_, err = w1.Tick()
	require.NoError(t, err)

	var durable atomic.Uint64

	writer := snapshot.NewWriter(dir, func(tick world.TickNum) {
		durable.Store(uint64(tick))
	})

	data, err := snapshot.Encode(w1, "build-v1")
	require.NoError(t, err)
	require.NoError(t, writer.Submit(w1.TickNum(), data))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	require.NoError(t, writer.Close(ctx))
	assert.Equal(t, uint64(2), durable.Load())

	// Same buildStamp restores engine + game state.
	w2, err := world.New(world.MakeFactory(newSnapGame))
	require.NoError(t, err)
	restored, err := snapshot.LoadLatest(dir, w2, "build-v1")
	require.NoError(t, err)
	assert.True(t, restored)
	assert.Equal(t, world.TickNum(2), w2.TickNum())
	assert.Equal(t, int32(2), w2.Game().(*snapGame).Counter.Get().N)
	assert.Equal(t, "private-state", w2.Game().(*snapGame).secret)

	// Different buildStamp discards cleanly without error.
	w3, err := world.New(world.MakeFactory(newSnapGame))
	require.NoError(t, err)
	restored, err = snapshot.LoadLatest(dir, w3, "build-v2")
	require.NoError(t, err)
	assert.False(t, restored)
	assert.Equal(t, world.TickNum(0), w3.TickNum())

	// Bit flip triggers ErrCorrupt.
	bad := append([]byte(nil), data...)
	bad[len(bad)-6] ^= 0xff
	_, err = snapshot.Restore(w3, bad, "build-v1")
	require.ErrorIs(t, err, snapshot.ErrCorrupt)

	// Quarantine renames latest.snap aside so next boot starts clean.
	require.NoError(t, snapshot.Quarantine(dir))
	_, statErr := os.Stat(filepath.Join(dir, snapshot.LatestFilename))
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}
