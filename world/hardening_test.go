package world_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
)

type breakCmd struct{ N int32 }

type breakGame struct {
	cmd      world.Command[breakCmd]
	retained *world.Cmd[breakCmd]
	varStore world.SyncVar[int32]
	mapStore world.SyncMap[uint64, int32]
	mutPtr   *int32
}

func (g *breakGame) Update(ctx *world.Context) {
	if g.retained != nil {
		// Attempting to reject a retained Cmd from a previous tick must have no effect.
		g.retained.Reject("stale reject")
		g.retained = nil
	}

	for c := range g.cmd.All(ctx) {
		cp := c
		g.retained = &cp

		if c.Body.N == 1 {
			break // Leave remaining commands unvisited -> ReplyUnhandled!
		}
	}

	if g.mutPtr != nil {
		// Mutating a retained pointer on a plain-value SyncMap must be caught by audit mode.
		*g.mutPtr = 999
		g.mutPtr = nil
	}
}

func TestCommandBreakMarksSkippedUnhandledAndRetainedCannotMutateNextTick(t *testing.T) {
	w, err := world.New(world.MakeFactory(func(reg *world.Registry) *breakGame {
		return &breakGame{
			cmd:      world.NewCommand[breakCmd](reg, "test.Break"),
			varStore: world.NewSyncVar[int32](reg, "test.Var"),
			mapStore: world.NewSyncMap[uint64, int32](reg, "test.Map"),
		}
	}))
	require.NoError(t, err)

	res1, err := w.Tick(
		world.InputItem{Sender: "a", Seq: 1, Body: breakCmd{N: 1}},
		world.InputItem{Sender: "b", Seq: 2, Body: breakCmd{N: 2}},
	)
	require.NoError(t, err)
	require.Len(t, res1.Replies, 2)
	require.Equal(t, world.ReplyOK, res1.Replies[0].Code)
	require.Equal(t, world.ReplyUnhandled, res1.Replies[1].Code)

	// Next tick: retained Cmd from tick 1 calls Reject, which must NOT corrupt tick 2's reply.
	res2, err := w.Tick(
		world.InputItem{Sender: "c", Seq: 1, Body: breakCmd{N: 2}},
	)
	require.NoError(t, err)
	require.Len(t, res2.Replies, 1)
	require.Equal(t, world.ReplyOK, res2.Replies[0].Code)
}

func TestDuplicateRegistrationsFailBoot(t *testing.T) {
	type dupInput struct{ X int32 }

	_, err := world.New(world.MakeFactory(func(reg *world.Registry) *breakGame {
		_ = world.NewInput[dupInput](reg, "host.Dup")
		_ = world.NewInput[dupInput](reg, "host.Dup")

		return &breakGame{}
	}))
	require.ErrorIs(t, err, msgpack.ErrDuplicateName)

	_, err = world.New(world.MakeFactory(func(reg *world.Registry) *breakGame {
		_ = world.NewCommand[breakCmd](reg, "cmd.One")
		_ = world.NewCommand[breakCmd](reg, "cmd.Two")

		return &breakGame{}
	}))
	require.Error(t, err)
}

func TestSyncVarDirtyAfterResetAndValueOnlyAliasingAudit(t *testing.T) {
	var g *breakGame

	w, err := world.New(world.MakeFactory(func(reg *world.Registry) *breakGame {
		g = &breakGame{
			cmd:      world.NewCommand[breakCmd](reg, "test.Break"),
			varStore: world.NewSyncVar[int32](reg, "test.Var"),
			mapStore: world.NewSyncMap[uint64, int32](reg, "test.Map"),
		}

		return g
	}), world.Options{})
	require.NoError(t, err)
	w.EnableAliasingAudit()

	w.Do(func(ctx *world.Context) {
		g.varStore.Set(7)
		g.mapStore.Set(1, 10)
		p, ok := g.mapStore.Mut(1)
		require.True(t, ok)

		g.mutPtr = p
	})

	// Retaining a *int32 pointer across ticks and mutating without Set/Mut must trip audit mode.
	_, err = w.Tick()
	require.ErrorIs(t, err, world.ErrAliasedMutation)

	// After RequestReset, SyncVar must be marked dirty so live clients receive the reset zero value.
	w.Do(func(ctx *world.Context) {
		g.varStore.Set(123)
	})
	_, err = w.Tick()
	require.NoError(t, err)

	w.Do(func(ctx *world.Context) {
		ctx.RequestReset()
	})
	// Trigger reset inside Tick.
	res, err := w.Tick()
	require.NoError(t, err)
	require.True(t, res.Reset)
	require.True(t, w.SyncVars()[0].Dirty(), "SyncVar must be dirty on reset tick")
}
