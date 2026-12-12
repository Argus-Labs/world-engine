package cardinal_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"
)

type durAdd struct{ Amount int64 }

type durTotal struct{ Sum int64 }

type durSystem struct {
	Adds  cardinal.Cmds[durAdd]
	Total cardinal.WriteSingleton[durTotal]
}

func (s durSystem) Run(cardinal.Tick) {
	s.Adds.Each(func(c cardinal.Cmd[durAdd]) error {
		if c.Body.Amount < 0 {
			return cardinal.Reject("negative")
		}

		s.Total.Mut().Sum += c.Body.Amount

		return nil
	})
}

// durableModule declares its one command with the options a test gives.
func durableModule(opts ...cardinal.Option) cardinal.ModuleDef {
	return cardinal.Module("dur",
		cardinal.Singleton[durTotal](),
		cardinal.Command[durAdd](opts...),
		cardinal.System[durSystem](),
	)
}

// TestDurable: Durable is valid on a command and on nothing else, and shows in the schema entry
// of the command it marks. It is no part of what a shard computes or holds: a shard built with
// the mark and one built without it run the same commands to the same replies and the same
// digest, and each loads the other's state.
func TestDurable(t *testing.T) {
	t.Parallel()

	for name, part := range map[string]cardinal.Part{
		"on a component": cardinal.Component[hpComp](cardinal.Durable()),
		"on a singleton": cardinal.Singleton[counterSingleton](cardinal.Durable()),
		"on a signal":    cardinal.Signal[sigExt](cardinal.External, cardinal.Durable()),
		"on an event":    cardinal.Event[didDamage](cardinal.Durable()),
		"on a queue":     cardinal.Queue[durAdd](cardinal.Durable()),
		"on an outbox":   cardinal.Outbox[durAdd](cardinal.Durable()),
	} {
		_, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("opt", part))
		require.ErrorIs(t, err, cardinal.ErrInvalidOption, name)
	}

	// It goes with the other options of a command.
	both, err := cardinal.NewShard(cardinal.ShardOptions{},
		durableModule(cardinal.From(cardinal.Players|cardinal.Shards), cardinal.Durable()))
	require.NoError(t, err)

	for _, entry := range both.Schema() {
		if entry.Kind == cardinal.KindCommand {
			assert.True(t, entry.Durable)
			assert.Equal(t, cardinal.Players|cardinal.Shards, entry.From)
		}
	}

	marked := cardinaltest.New(t, durableModule(cardinal.Durable()))
	plain := cardinaltest.New(t, durableModule())

	// The schema says which command is durable, and is the same otherwise.
	with, without := marked.Shard().Schema(), plain.Shard().Schema()
	require.Len(t, with, len(without))

	for i := range with {
		assert.Equal(t, with[i].Kind == cardinal.KindCommand, with[i].Durable, with[i].Name)
		assert.False(t, without[i].Durable, without[i].Name)

		assert.Equal(t, without[i].Name, with[i].Name)
		assert.Equal(t, without[i].Kind, with[i].Kind)
		assert.Equal(t, without[i].Type, with[i].Type)
		assert.Equal(t, without[i].Visibility, with[i].Visibility)
		assert.Equal(t, without[i].From, with[i].From)
	}

	// The same commands, the same replies and the same digest, tick for tick.
	for tick := range 4 {
		for _, w := range []*cardinaltest.World{marked, plain} {
			accepted := w.Send(w.Player("alice"), durAdd{Amount: int64(tick + 1)})
			rejected := w.Send(w.Player("bob"), durAdd{Amount: -1})

			w.Tick()

			require.NoError(t, accepted.Err())
			require.ErrorContains(t, rejected.Err(), "negative")
		}

		require.Equal(t, plain.Digest(), marked.Digest(), "tick %d", tick+1)
	}

	assert.Equal(t, int64(1+2+3+4), cardinaltest.GetSingleton[durTotal](marked).Sum)

	// What one holds is what the other loads: the mark is not in the state.
	for _, pair := range []struct {
		from *cardinaltest.World
		into cardinal.ModuleDef
	}{
		{from: plain, into: durableModule(cardinal.Durable())},
		{from: marked, into: durableModule()},
	} {
		fresh, err := cardinal.NewShard(cardinal.ShardOptions{}, pair.into)
		require.NoError(t, err)
		require.NoError(t, fresh.Load(pair.from.Shard().View()))
		assert.Equal(t, pair.from.Digest(), fresh.Digest())
		assert.Equal(t, fresh.Digest(), fresh.RecomputeDigest())
	}
}
