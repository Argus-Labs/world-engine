package world_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/worldtest"
)

type durAdd struct{ Amount int64 }

type durTotal struct{ Sum int64 }

type durSystem struct {
	Adds  world.Cmds[durAdd]
	Total world.WriteSingleton[durTotal]
}

func (s durSystem) Run(world.Tick) {
	s.Adds.Each(func(c world.Cmd[durAdd]) error {
		if c.Body.Amount < 0 {
			return world.Reject("negative")
		}

		s.Total.Mut().Sum += c.Body.Amount

		return nil
	})
}

// durableModule declares its one command with the options a test gives.
func durableModule(opts ...world.Option) world.ModuleDef {
	return world.Module("dur",
		world.Singleton[durTotal](),
		world.Command[durAdd](opts...),
		world.System[durSystem](),
	)
}

// TestDurable: Durable is valid on a command and on nothing else, and shows in the schema entry
// of the command it marks. It is no part of what a shard computes or holds: a shard built with
// the mark and one built without it run the same commands to the same replies and the same
// digest, and each loads the other's state.
func TestDurable(t *testing.T) {
	t.Parallel()

	for name, part := range map[string]world.Part{
		"on a component": world.Component[hpComp](world.Durable()),
		"on a singleton": world.Singleton[counterSingleton](world.Durable()),
		"on a signal":    world.Signal[sigExt](world.External, world.Durable()),
		"on an event":    world.Event[didDamage](world.Durable()),
		"on a queue":     world.Queue[durAdd](world.Durable()),
		"on an outbox":   world.Outbox[durAdd](world.Durable()),
	} {
		_, err := world.NewShard(world.ShardOptions{}, world.Module("opt", part))
		require.ErrorIs(t, err, world.ErrInvalidOption, name)
	}

	// It goes with the other options of a command.
	both, err := world.NewShard(world.ShardOptions{},
		durableModule(world.From(world.Players|world.Shards), world.Durable()))
	require.NoError(t, err)

	for _, entry := range both.Schema() {
		if entry.Kind == world.KindCommand {
			assert.True(t, entry.Durable)
			assert.Equal(t, world.Players|world.Shards, entry.From)
		}
	}

	marked := worldtest.New(t, durableModule(world.Durable()))
	plain := worldtest.New(t, durableModule())

	// The schema says which command is durable, and is the same otherwise.
	with, without := marked.Shard().Schema(), plain.Shard().Schema()
	require.Len(t, with, len(without))

	for i := range with {
		assert.Equal(t, with[i].Kind == world.KindCommand, with[i].Durable, with[i].Name)
		assert.False(t, without[i].Durable, without[i].Name)

		assert.Equal(t, without[i].Name, with[i].Name)
		assert.Equal(t, without[i].Kind, with[i].Kind)
		assert.Equal(t, without[i].Type, with[i].Type)
		assert.Equal(t, without[i].Visibility, with[i].Visibility)
		assert.Equal(t, without[i].From, with[i].From)
	}

	// The same commands, the same replies and the same digest, tick for tick.
	for tick := range 4 {
		for _, w := range []*worldtest.World{marked, plain} {
			accepted := w.Send(w.Player("alice"), durAdd{Amount: int64(tick + 1)})
			rejected := w.Send(w.Player("bob"), durAdd{Amount: -1})

			w.Tick()

			require.NoError(t, accepted.Err())
			require.ErrorContains(t, rejected.Err(), "negative")
		}

		require.Equal(t, plain.Digest(), marked.Digest(), "tick %d", tick+1)
	}

	assert.Equal(t, int64(1+2+3+4), worldtest.GetSingleton[durTotal](marked).Sum)

	// What one holds is what the other loads: the mark is not in the state.
	for _, pair := range []struct {
		from *worldtest.World
		into world.ModuleDef
	}{
		{from: plain, into: durableModule(world.Durable())},
		{from: marked, into: durableModule()},
	} {
		fresh, err := world.NewShard(world.ShardOptions{}, pair.into)
		require.NoError(t, err)
		require.NoError(t, fresh.Load(pair.from.Shard().View()))
		assert.Equal(t, pair.from.Digest(), fresh.Digest())
		assert.Equal(t, fresh.Digest(), fresh.RecomputeDigest())
	}
}
