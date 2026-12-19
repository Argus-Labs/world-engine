package sync_test

import (
	"fmt"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
	worldsync "github.com/argus-labs/world-engine/world/sync"
)

type unitRow struct {
	Name string
	X, Y float64
}

type roundVar struct{ Round uint32 }

type handVal struct{ Gold int32 }

type pingEvent struct{ Tag string }

type moveCmd struct{ DX int32 }

type syncTestGame struct {
	Units  world.SyncMap[world.ID, unitRow]
	Extra  world.SyncMap[world.ID, unitRow]
	Round  world.SyncVar[roundVar]
	Hands  world.SyncPlayer[handVal]
	Move   world.Command[moveCmd]
	Ping   world.Event[pingEvent]
	toggle bool
}

func newSyncTestGame(reg *world.Registry) *syncTestGame {
	return &syncTestGame{
		Units: world.NewSyncMap[world.ID, unitRow](reg, "game.Unit"),
		Extra: world.NewSyncMap[world.ID, unitRow](reg, "game.Extra"),
		Round: world.NewSyncVar[roundVar](reg, "game.Round"),
		Hands: world.NewSyncPlayer[handVal](reg, "game.Hand"),
		Move:  world.NewCommand[moveCmd](reg, "game.Move"),
		Ping:  world.NewEvent[pingEvent](reg, "game.Ping"),
	}
}

func (g *syncTestGame) Update(ctx *world.Context) {
	for cmd := range g.Move.All(ctx) {
		g.Ping.Broadcast(ctx, pingEvent{Tag: "bcast-0"})
		g.Ping.To(ctx, cmd.Sender, pingEvent{Tag: "to-1"})
		g.Ping.Broadcast(ctx, pingEvent{Tag: "bcast-2"})
		g.Ping.To(ctx, cmd.Sender, pingEvent{Tag: "to-3"})
		g.Hands.Set(cmd.Sender, handVal{Gold: cmd.Body.DX})
	}

	g.toggle = !g.toggle
	if g.toggle {
		g.Round.Set(roundVar{Round: uint32(ctx.Tick)})
	}
}

func TestCompressedBaselineUnknownSkipAndOrderIdxMerge(t *testing.T) {
	t.Parallel()

	w, err := world.New(world.MakeFactory(newSyncTestGame))
	require.NoError(t, err)

	g := w.Game().(*syncTestGame)
	alice := world.Identity("alice")
	bob := world.Identity("bob")

	// Populate >4 KiB baseline across two SyncMaps.
	w.Do(func(ctx *world.Context) {
		for i := range 150 {
			id := ctx.NextID()
			g.Units.Set(id, unitRow{Name: fmt.Sprintf("unit-with-long-name-%03d", i), X: float64(i), Y: -float64(i)})
		}

		g.Extra.Set(ctx.NextID(), unitRow{Name: "future-store-row"})
		g.Hands.Set(alice, handVal{Gold: 77})
	})

	b := worldsync.NewBuilder(w)
	baseFrame, err := b.BuildBaseline(alice)
	require.NoError(t, err)

	// Older client only knows game.Unit (skips game.Extra cleanly!).
	mAlice := worldsync.NewMirror()
	mAlice.KnownMaps = map[uint32]bool{msgpack.TypeID("game.Unit"): true}

	kind, _, err := mAlice.ApplyFrame(baseFrame)
	require.NoError(t, err)
	assert.Equal(t, worldsync.ServerFrameCompressedBaseline, kind)
	assert.Len(t, mAlice.Maps[msgpack.TypeID("game.Unit")], 150)
	assert.NotContains(t, mAlice.Maps, msgpack.TypeID("game.Extra"))
	assert.Contains(t, mAlice.PlayerVars, msgpack.TypeID("game.Hand"))

	// Tick with Alice's command: Alice gets Broadcast+To merged in exact order; Bob gets SharedFrame.
	res, err := w.Tick(world.InputItem{Sender: alice, Seq: 1, Body: moveCmd{DX: 99}})
	require.NoError(t, err)

	frames := b.BuildTick(res)
	require.Contains(t, frames.PerPlayer, alice)
	assert.NotContains(t, frames.PerPlayer, bob)

	_, dtAlice, err := mAlice.ApplyFrame(frames.FrameFor(alice))
	require.NoError(t, err)
	require.Len(t, dtAlice.Events, 4)
	require.Len(t, dtAlice.Replies, 1)
	assert.Equal(t, uint64(1), dtAlice.Replies[0].Seq)
	assert.Equal(t, world.ReplyOK, dtAlice.Replies[0].Code)

	coder, err := msgpack.CompileTyped[pingEvent]()
	require.NoError(t, err)

	gotTags := make([]string, 0, 4)

	for i, ev := range dtAlice.Events {
		assert.Equal(t, uint32(i), ev.OrderIdx)

		var p pingEvent
		require.NoError(t, coder.Decode(ev.Payload, unsafe.Pointer(&p)))
		gotTags = append(gotTags, p.Tag)
	}

	assert.Equal(t, []string{"bcast-0", "to-1", "bcast-2", "to-3"}, gotTags)

	// Bob only gets the two Broadcast events via SharedFrame.
	mBob := worldsync.NewMirror()
	_, dtBob, err := mBob.ApplyFrame(frames.FrameFor(bob))
	require.NoError(t, err)
	require.Len(t, dtBob.Events, 2)
	assert.Empty(t, dtBob.Replies)
}

func TestBuildTickReuseZeroAllocations(t *testing.T) {
	w, err := world.New(world.MakeFactory(newSyncTestGame))
	require.NoError(t, err)

	b := worldsync.NewBuilder(w)

	// Warm up buffers on tick 1.
	res, err := w.Tick()
	require.NoError(t, err)

	_ = b.BuildTickReuse(res)

	allocs := testing.AllocsPerRun(50, func() {
		tickRes, tickErr := w.Tick()
		if tickErr != nil {
			t.Fatal(tickErr)
		}

		_ = b.BuildTickReuse(tickRes)
	})
	assert.Zero(t, allocs)
}
